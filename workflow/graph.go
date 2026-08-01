package workflow

import (
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/workflowagent"
	wf "google.golang.org/adk/v2/workflow"

	"github.com/yogprajapati/truelead-backend/services"
)

// NewEnrichmentGraph builds the full lead enrichment graph:
//
//	Start -> parallel_research_financial -> merge -> report_agent
//	      -> recommendation_input -> recommendation_agent -> persist
//
// recommendation_input exists solely so the Recommendation agent's actual
// conversational input includes our own company's profile alongside the
// prospect report — see NewRecommendationInputNode's doc comment for why
// this can't just be "session state visibility" the way it might seem.
//
// research_agent and financial_agent run concurrently via
// NewParallelResearchFinancialNode rather than ADK's native
// AddFanOut/AddFanIn (see parallel_node.go for why).
//
// The graph runs start-to-finish per lead and terminates at persist, which
// writes the final Report to Mongo in a "pending review" state. There is no
// human-in-the-loop pause node in the graph itself — review happens as a
// separate Mongo-only step outside the graph/runner (see PROJECT_PLAN.md,
// "HITL / review durability").
func NewEnrichmentGraph(
	researchAgent, financialAgent, reportAgent, recommendationAgent agent.Agent,
	repo *services.MongoRepo,
) (agent.Agent, error) {
	parallelNode, err := NewParallelResearchFinancialNode(researchAgent, financialAgent)
	if err != nil {
		return nil, fmt.Errorf("build parallel research/financial node: %w", err)
	}
	reportNode, err := wf.NewAgentNode(reportAgent, wf.NodeConfig{})
	if err != nil {
		return nil, fmt.Errorf("build report node: %w", err)
	}
	recommendationNode, err := wf.NewAgentNode(recommendationAgent, wf.NodeConfig{})
	if err != nil {
		return nil, fmt.Errorf("build recommendation node: %w", err)
	}

	mergeNode := NewMergeNode()
	recommendationInputNode := NewRecommendationInputNode()
	persistNode := NewPersistNode(repo)

	edges := wf.NewEdgeBuilder().
		Add(wf.Start, parallelNode).
		Add(parallelNode, mergeNode).
		Add(mergeNode, reportNode).
		Add(reportNode, recommendationInputNode).
		Add(recommendationInputNode, recommendationNode).
		Add(recommendationNode, persistNode).
		Build()

	graphAgent, err := workflowagent.New(workflowagent.Config{
		Name:  "lead_enrichment",
		Edges: edges,
	})
	if err != nil {
		return nil, fmt.Errorf("build enrichment graph: %w", err)
	}
	return graphAgent, nil
}
