package workflow

import (
	"context"
	"fmt"
	"log"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/yogprajapati/sales-agentic/models"
	"github.com/yogprajapati/sales-agentic/services"
)

// enrichmentUserID is fixed since there's no multi-tenant user concept yet;
// each lead gets its own session (sessionID = lead ID), which is what
// actually isolates one lead's state from another's.
const enrichmentUserID = "system"

// enrichmentAppName identifies this app to ADK's session services; shared
// with the per-branch runners in parallel_node.go.
const enrichmentAppName = "sales-agentic"

// EnrichmentService runs the enrichment graph for a single lead at a
// time. It no longer owns a worker pool or batch lifecycle itself — those
// now live in workflow.EnrichmentQueue (Asynq-backed), which calls runOne
// once per lead task. Keeping the ADK runner/session wiring here (rather
// than in task_queue.go) keeps this file focused on "how one lead runs
// through the graph", independent of how that run gets scheduled.
type EnrichmentService struct {
	repo   *services.MongoRepo
	runner *runner.Runner
}

// NewEnrichmentService builds the runner around graphAgent.
func NewEnrichmentService(repo *services.MongoRepo, graphAgent agent.Agent) (*EnrichmentService, error) {
	r, err := runner.New(runner.Config{
		AppName:           enrichmentAppName,
		Agent:             graphAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		return nil, fmt.Errorf("build enrichment runner: %w", err)
	}
	return &EnrichmentService{repo: repo, runner: r}, nil
}

// runOne runs the enrichment graph for a single lead to completion.
// companyProfile is the uploading user's own company profile (see
// EnrichmentQueue.EnqueueBatch), threaded into the seed prompt so
// RecommendationAgent's output reflects the actual logged-in company
// rather than a global constant. On success, persistNode (inside the
// graph) has already written ResearchData/FinancialData/Report/
// EnrichmentRun; on failure, runOne records the failure itself since
// persistNode never ran. The returned error, if any, is what Asynq uses
// to decide whether to retry the task (see workflow/task_queue.go).
func (s *EnrichmentService) runOne(ctx context.Context, lead models.Lead, companyProfile string) error {
	if err := s.repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: lead.ID, BatchID: lead.BatchID,
		Stage: models.StageResearching, Status: models.RunStatusRunning,
	}); err != nil {
		log.Printf("set initial enrichment run for lead %s: %v", lead.ID.Hex(), err)
	}

	seed := genai.NewContentFromText(leadSeedPrompt(lead, companyProfile), genai.RoleUser)

	var runErr error
	for _, err := range s.runner.Run(ctx, enrichmentUserID, lead.ID.Hex(), seed, agent.RunConfig{}) {
		if err != nil {
			runErr = err
			break
		}
	}
	if runErr == nil {
		return nil
	}

	if err := s.repo.UpdateLeadStatus(ctx, lead.ID, models.LeadStatusFailed); err != nil {
		log.Printf("mark lead %s failed: %v", lead.ID.Hex(), err)
	}
	if err := s.repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: lead.ID, BatchID: lead.BatchID,
		Stage: models.StageResearching, Status: models.RunStatusFailed, Error: runErr.Error(),
	}); err != nil {
		log.Printf("record enrichment failure for lead %s: %v", lead.ID.Hex(), err)
	}
	return runErr
}

// leadSeedPrompt builds the text that seeds the graph's Start node — the
// Research and Financial agents each parse what they need from it, and
// RecommendationAgent reads the "Our Company" block for its own-company
// framing (see NewRecommendationAgent's instruction).
func leadSeedPrompt(lead models.Lead, companyProfile string) string {
	var b strings.Builder
	if companyProfile != "" {
		fmt.Fprintf(&b, "Our Company: %s\n\n", companyProfile)
	}
	fmt.Fprintf(&b, "Company Name: %s\n", lead.CompanyName)
	if lead.ContactPerson != "" {
		fmt.Fprintf(&b, "Contact Person: %s\n", lead.ContactPerson)
	}
	if lead.Website != "" {
		fmt.Fprintf(&b, "Website: %s\n", lead.Website)
	}
	if lead.GSTNumber != "" {
		fmt.Fprintf(&b, "GST Number: %s\n", lead.GSTNumber)
	}
	if lead.LinkedInURL != "" {
		fmt.Fprintf(&b, "LinkedIn: %s\n", lead.LinkedInURL)
	}
	if lead.FacebookURL != "" {
		fmt.Fprintf(&b, "Facebook: %s\n", lead.FacebookURL)
	}
	return b.String()
}
