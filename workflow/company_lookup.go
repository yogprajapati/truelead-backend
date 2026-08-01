package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/workflowagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	wf "google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/services"
	"github.com/yogprajapati/truelead-backend/tools"
)

// companyLookupSearchTimeout bounds the single broadened SerpApi call this
// pipeline issues per fresh lookup (the spec's original 8s figure,
// applied to one call instead of parallel workers — see
// ORCHESTRATION_PLAN-style reasoning in the plan this was built from).
const companyLookupSearchTimeout = 8 * time.Second

// companyLookupSearchResultCount is deliberately higher than SerpApi's
// default (~10): this pipeline gets exactly one search call per fresh
// lookup, so that call needs to carry enough raw material for both the Go
// heuristics and the two LLM passes.
const companyLookupSearchResultCount = 20

// CompanyLookupService implements the cache-first hybrid company lookup:
// check the shared, global company_lookups cache first; on a miss, issue
// one broadened search, run it through a structuring pass and then a
// verification pass, validate the result, and cache it for every future
// caller who searches the same query.
type CompanyLookupService struct {
	repo         *services.MongoRepo
	searchTool   *tools.SearchTool
	structuring  *singleTurnAgentClient
	verification *singleTurnAgentClient
}

// NewCompanyLookupService builds the service, wrapping both new agents as
// directly-runnable single-turn clients (see singleTurnAgentClient) once
// at startup — the same fail-fast-at-construction pattern as the main
// enrichment graph.
func NewCompanyLookupService(repo *services.MongoRepo, searchTool *tools.SearchTool, webSearchADKTool tool.Tool, miniModel, gpt4oModel model.LLM) (*CompanyLookupService, error) {
	structuringAgent, err := NewFirmographicStructuringAgent(miniModel)
	if err != nil {
		return nil, fmt.Errorf("firmographic structuring agent: %w", err)
	}
	structuringClient, err := newSingleTurnAgentClient(structuringAgent, "lookup_structuring_output")
	if err != nil {
		return nil, fmt.Errorf("structuring agent client: %w", err)
	}

	verificationAgent, err := NewLookupVerificationAgent(gpt4oModel, webSearchADKTool)
	if err != nil {
		return nil, fmt.Errorf("lookup verification agent: %w", err)
	}
	verificationClient, err := newSingleTurnAgentClient(verificationAgent, "lookup_verification_output")
	if err != nil {
		return nil, fmt.Errorf("verification agent client: %w", err)
	}

	return &CompanyLookupService{
		repo:         repo,
		searchTool:   searchTool,
		structuring:  structuringClient,
		verification: verificationClient,
	}, nil
}

// Lookup resolves query to a firmographic profile: an exact cache hit
// returns instantly; a miss runs the full search + structuring +
// verification pipeline, persists the result, and returns it. Every path
// that succeeds records the caller's recent-search history. Respects
// ctx's deadline throughout — a client disconnect (canceled ctx) surfaces
// as an error from whichever step is in flight, same as every other
// outbound call in this codebase.
func (s *CompanyLookupService) Lookup(ctx context.Context, rawQuery string, userID bson.ObjectID) (*models.FirmographicLookupDoc, error) {
	normalized := normalizeLookupQuery(rawQuery)
	if normalized == "" {
		return nil, fmt.Errorf("search query is required")
	}

	if cached, err := s.repo.GetCompanyLookupByQuery(ctx, normalized); err == nil && cached != nil {
		if err := s.repo.BumpCompanyLookupHit(ctx, cached.ID); err != nil {
			log.Printf("bump company lookup hit for %q: %v", normalized, err)
		}
		s.recordRecentSearch(ctx, userID, normalized, cached.CompanyName, cached.Website)
		return cached, nil
	}

	doc, err := s.compile(ctx, rawQuery, normalized)
	if err != nil {
		return nil, err
	}
	doc.UserID = userID

	if err := s.repo.InsertCompanyLookup(ctx, doc); err != nil {
		if errors.Is(err, services.ErrCompanyLookupExists) {
			// Another request compiled the exact same query first, in the
			// window between our own cache check and this insert — fetch
			// what they landed rather than treating this as a failure.
			existing, getErr := s.repo.GetCompanyLookupByQuery(ctx, normalized)
			if getErr == nil && existing != nil {
				if bumpErr := s.repo.BumpCompanyLookupHit(ctx, existing.ID); bumpErr != nil {
					log.Printf("bump company lookup hit for %q: %v", normalized, bumpErr)
				}
				s.recordRecentSearch(ctx, userID, normalized, existing.CompanyName, existing.Website)
				return existing, nil
			}
		}
		return nil, fmt.Errorf("save compiled lookup: %w", err)
	}

	s.recordRecentSearch(ctx, userID, normalized, doc.CompanyName, doc.Website)
	return doc, nil
}

// compile runs the actual cache-miss pipeline: one broadened search, Go-side
// heuristic extraction, the structuring pass, then the verification pass.
func (s *CompanyLookupService) compile(ctx context.Context, rawQuery, normalized string) (*models.FirmographicLookupDoc, error) {
	searchCtx, cancel := context.WithTimeout(ctx, companyLookupSearchTimeout)
	defer cancel()

	broadenedQuery := rawQuery + " official website products services executives headquarters contact"
	results, searchErr := s.searchTool.SearchN(searchCtx, broadenedQuery, companyLookupSearchResultCount)
	if searchErr != nil {
		// A failed/empty search degrades to the LLM working from its own
		// knowledge (flagged via Verified=false below) rather than failing
		// the whole lookup outright — consistent with this codebase's
		// existing tolerance for partial agent input.
		log.Printf("company lookup search for %q: %v", rawQuery, searchErr)
		results = nil
	}

	heuristics := extractLookupHeuristics(results)
	snippets := formatSnippets(results)

	structuringSeed := fmt.Sprintf(
		"Company search query: %s\n\nDetected signals (best-guess only, may be wrong or absent):\n"+
			"- Candidate website: %s\n- LinkedIn: %s\n- Facebook: %s\n\nSearch result snippets:\n%s",
		rawQuery, orNone(heuristics.GuessedWebsite), orNone(heuristics.LinkedInURL), orNone(heuristics.FacebookURL), snippets,
	)
	structuringRaw, err := s.structuring.run(ctx, structuringSeed)
	if err != nil {
		return nil, fmt.Errorf("firmographic structuring: %w", err)
	}

	verificationSeed := fmt.Sprintf(
		"Draft structured profile (JSON):\n%s\n\nOriginal search snippets:\n%s",
		structuringRaw, snippets,
	)
	verificationRaw, verifyErr := s.verification.run(ctx, verificationSeed)
	if verifyErr != nil {
		// The verification pass's fallback web_search call can itself fail
		// (a transient SerpApi/network hiccup, most likely right after the
		// primary search above already timed out) — falling back to the
		// structuring draft keeps this consistent with the "degrade, don't
		// fail outright" tolerance already applied to that primary search,
		// instead of turning a downstream tool hiccup into a hard 500.
		log.Printf("lookup verification for %q: %v (falling back to unverified structuring draft)", rawQuery, verifyErr)
		verificationRaw = structuringRaw
	}

	doc, err := validateLookupPayload([]byte(verificationRaw))
	if err != nil {
		return nil, fmt.Errorf("compiled lookup returned an unusable payload: %w", err)
	}

	doc.SearchQuery = normalized
	// Verified means both a real search and a successful cross-verification
	// pass actually happened — a fallback to the (unverified) structuring
	// draft above must not be reported as verified.
	doc.Verified = verifyErr == nil && len(results) > 0
	return doc, nil
}

func (s *CompanyLookupService) recordRecentSearch(ctx context.Context, userID bson.ObjectID, normalized, companyName, website string) {
	if err := s.repo.RecordRecentSearch(ctx, userID, normalized, companyName, website); err != nil {
		log.Printf("record recent search for user %s: %v", userID.Hex(), err)
	}
}

// normalizeLookupQuery trims and lowercases rawQuery — the exact-match key
// company_lookups is keyed by (see the spec's "case-insensitive check").
func normalizeLookupQuery(rawQuery string) string {
	return strings.ToLower(strings.TrimSpace(rawQuery))
}

func orNone(s string) string {
	if s == "" {
		return "(none detected)"
	}
	return s
}

// singleTurnAgentClient runs one ModeSingleTurn agent directly, outside
// the main enrichment graph, each call getting its own throwaway session —
// mirrors parallelSubAgent's (parallel_node.go) lifecycle exactly: ADK
// only allows a workflow agent (not a bare chat-mode LlmAgent) as a
// runner's root, so the agent is first wrapped in a solo one-node graph.
// The runner/session service are built once and reused across many calls.
type singleTurnAgentClient struct {
	outputKey string
	runner    *runner.Runner
	sessions  session.Service
}

func newSingleTurnAgentClient(a agent.Agent, outputKey string) (*singleTurnAgentClient, error) {
	node, err := wf.NewAgentNode(a, wf.NodeConfig{})
	if err != nil {
		return nil, fmt.Errorf("build solo node for %q: %w", outputKey, err)
	}
	edges := wf.NewEdgeBuilder().Add(wf.Start, node).Build()
	soloGraph, err := workflowagent.New(workflowagent.Config{Name: outputKey + "_solo", Edges: edges})
	if err != nil {
		return nil, fmt.Errorf("build solo graph for %q: %w", outputKey, err)
	}

	sessions := session.InMemoryService()
	r, err := runner.New(runner.Config{
		AppName:           enrichmentAppName,
		Agent:             soloGraph,
		SessionService:    sessions,
		AutoCreateSession: true,
	})
	if err != nil {
		return nil, fmt.Errorf("build runner for %q: %w", outputKey, err)
	}
	return &singleTurnAgentClient{outputKey: outputKey, runner: r, sessions: sessions}, nil
}

func (c *singleTurnAgentClient) run(ctx context.Context, seedText string) (string, error) {
	sessionID := bson.NewObjectID().Hex()
	defer func() {
		_ = c.sessions.Delete(ctx, &session.DeleteRequest{
			AppName: enrichmentAppName, UserID: enrichmentUserID, SessionID: sessionID,
		})
	}()

	seed := genai.NewContentFromText(seedText, genai.RoleUser)
	for _, err := range c.runner.Run(ctx, enrichmentUserID, sessionID, seed, agent.RunConfig{}) {
		if err != nil {
			return "", err
		}
	}

	resp, err := c.sessions.Get(ctx, &session.GetRequest{
		AppName: enrichmentAppName, UserID: enrichmentUserID, SessionID: sessionID,
	})
	if err != nil {
		return "", fmt.Errorf("read output session: %w", err)
	}
	v, err := resp.Session.State().Get(c.outputKey)
	if err != nil {
		return "", fmt.Errorf("no output produced for %q", c.outputKey)
	}
	text, _ := v.(string)
	return text, nil
}
