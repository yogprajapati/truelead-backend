package workflow

import (
	"context"
	"fmt"

	"google.golang.org/genai"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/workflowagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	wf "google.golang.org/adk/v2/workflow"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// parallelSubAgent drives one of the two independent lead-enrichment
// agents (Research, Financial) against its own private, throwaway ADK
// session instead of the workflow graph's shared session.
//
// Why: ADK v2.0.0's IncludeContents="none" content builder (used by
// ModeSingleTurn agents) finds where "the current turn" starts by
// scanning the session's entire event list for the latest event authored
// by anyone else, without filtering by branch first. Under ADK's native
// AddFanOut, two concurrent tool-calling agents sharing one session can
// race on that scan: a sibling's event gets picked as the pivot, cutting
// off this agent's own tool_calls message while its tool response
// survives — which the underlying model API then rejects as a malformed
// function-call/response pair. A private session per branch removes the
// shared event list the race depends on, while both agents still run as
// real concurrent goroutines.
type parallelSubAgent struct {
	mergeKey  string // key NewMergeNode reads this agent's output from
	outputKey string // session state key this agent's OutputKey writes to
	runner    *runner.Runner
	sessions  session.Service
}

// newParallelSubAgent builds a private runner for a. a is a ModeSingleTurn
// LlmAgent, and ADK only allows chat-mode LlmAgents as a runner's root
// agent directly — so a is first wrapped in a solo one-node graph
// (Start -> AgentNode(a)), which is not itself an LlmAgent and drives a
// through the same node runtime it already uses inside the main graph.
func newParallelSubAgent(a agent.Agent, mergeKey, outputKey string) (*parallelSubAgent, error) {
	node, err := wf.NewAgentNode(a, wf.NodeConfig{})
	if err != nil {
		return nil, fmt.Errorf("build solo node for %q: %w", mergeKey, err)
	}
	edges := wf.NewEdgeBuilder().Add(wf.Start, node).Build()
	soloGraph, err := workflowagent.New(workflowagent.Config{Name: mergeKey + "_solo", Edges: edges})
	if err != nil {
		return nil, fmt.Errorf("build solo graph for %q: %w", mergeKey, err)
	}

	sessions := session.InMemoryService()
	r, err := runner.New(runner.Config{
		AppName:           enrichmentAppName,
		Agent:             soloGraph,
		SessionService:    sessions,
		AutoCreateSession: true,
	})
	if err != nil {
		return nil, fmt.Errorf("build runner for %q: %w", mergeKey, err)
	}
	return &parallelSubAgent{mergeKey: mergeKey, outputKey: outputKey, runner: r, sessions: sessions}, nil
}

// run drives one turn of the sub-agent against a session scoped to this
// single call, then deletes it — the runner/session service are reused
// across every lead the graph ever processes, and this in-memory service
// never evicts sessions on its own, so the deferred Delete keeps its
// footprint bounded over the process lifetime.
func (p *parallelSubAgent) run(ctx context.Context, sessionID string, seed *genai.Content) (string, error) {
	defer func() {
		_ = p.sessions.Delete(ctx, &session.DeleteRequest{
			AppName: enrichmentAppName, UserID: enrichmentUserID, SessionID: sessionID,
		})
	}()

	for _, err := range p.runner.Run(ctx, enrichmentUserID, sessionID, seed, agent.RunConfig{}) {
		if err != nil {
			return "", fmt.Errorf("%s: %w", p.mergeKey, err)
		}
	}

	resp, err := p.sessions.Get(ctx, &session.GetRequest{
		AppName: enrichmentAppName, UserID: enrichmentUserID, SessionID: sessionID,
	})
	if err != nil {
		return "", fmt.Errorf("%s: read output session: %w", p.mergeKey, err)
	}
	v, err := resp.Session.State().Get(p.outputKey)
	if err != nil {
		// No output was written (e.g. the agent produced no OutputKey
		// state for some reason). NewPersistNode's stateString already
		// tolerates "" the same way it tolerates a missing key.
		return "", nil
	}
	text, _ := v.(string)
	return text, nil
}

// NewParallelResearchFinancialNode fans out to the Research and Financial
// agents concurrently, each in its own session (see parallelSubAgent). It
// writes each agent's output into the graph session's state under its
// OutputKey so NewPersistNode's reads keep working, and returns both as a
// map so NewMergeNode's input["research_agent"]/["financial_agent"] keeps
// working — replicating what ADK's AddFanIn + OutputKey wiring did before.
func NewParallelResearchFinancialNode(researchAgent, financialAgent agent.Agent) (*wf.FunctionNode, error) {
	research, err := newParallelSubAgent(researchAgent, "research_agent", stateResearchOutput)
	if err != nil {
		return nil, err
	}
	financial, err := newParallelSubAgent(financialAgent, "financial_agent", stateFinancialOutput)
	if err != nil {
		return nil, err
	}

	fn := func(ctx agent.Context, _ any) (map[string]any, error) {
		seed := ctx.UserContent()
		runID := bson.NewObjectID().Hex()

		type outcome struct {
			key  string
			text string
			err  error
		}
		results := make(chan outcome, 2)
		go func() {
			text, err := research.run(ctx, ctx.SessionID()+"-research-"+runID, seed)
			results <- outcome{research.mergeKey, text, err}
		}()
		go func() {
			text, err := financial.run(ctx, ctx.SessionID()+"-financial-"+runID, seed)
			results <- outcome{financial.mergeKey, text, err}
		}()

		out := make(map[string]any, 2)
		var firstErr error
		for i := 0; i < 2; i++ {
			r := <-results
			if r.err != nil {
				if firstErr == nil {
					firstErr = r.err
				}
				continue
			}
			out[r.key] = r.text
		}
		if firstErr != nil {
			return nil, firstErr
		}

		if err := ctx.State().Set(stateResearchOutput, out["research_agent"]); err != nil {
			return nil, fmt.Errorf("persist research output: %w", err)
		}
		if err := ctx.State().Set(stateFinancialOutput, out["financial_agent"]); err != nil {
			return nil, fmt.Errorf("persist financial output: %w", err)
		}
		return out, nil
	}

	return wf.NewFunctionNode("parallel_research_financial", fn, wf.NodeConfig{RetryConfig: wf.DefaultRetryConfig()}), nil
}
