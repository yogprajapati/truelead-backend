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

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/services"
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
// EnrichmentRun. On failure, this only resets the run to "running" for
// the next attempt — it does NOT mark the lead failed or record the
// error as terminal, since Asynq may still retry this task (see
// RecordFailedAttempt, called from workflow/task_queue.go once the
// caller knows whether this was truly the final attempt). The returned
// error, if any, is what Asynq uses to decide whether to retry.
func (s *EnrichmentService) runOne(ctx context.Context, lead models.Lead, companyProfile string) error {
	if err := s.repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: lead.ID, BatchID: lead.BatchID,
		Stage: models.StageResearching, Status: models.RunStatusRunning,
	}); err != nil {
		log.Printf("set initial enrichment run for lead %s: %v", lead.ID.Hex(), err)
	}

	seed := genai.NewContentFromText(leadSeedPrompt(lead, companyProfile), genai.RoleUser)

	for _, err := range s.runner.Run(ctx, enrichmentUserID, lead.ID.Hex(), seed, agent.RunConfig{}) {
		if err != nil {
			return err
		}
	}
	return nil
}

// RecordFailedAttempt persists the outcome of one failed runOne attempt.
// Every attempt gets its error message and retry count recorded on the
// enrichment run (so it's visible even mid-retry, instead of getting
// silently wiped by the next attempt's "running" reset), but the lead
// itself is only marked failed once final is true — i.e. once the caller
// (workflow/task_queue.go, which owns Asynq's retry bookkeeping) knows no
// more retries are left. Marking the lead failed on every attempt,
// including ones about to be retried, would show a misleading "Failed"
// status in the UI for a lead that's actually still in flight.
func (s *EnrichmentService) RecordFailedAttempt(ctx context.Context, lead models.Lead, retryCount int, runErr error, final bool) {
	status := models.RunStatusRunning
	if final {
		status = models.RunStatusFailed
		if err := s.repo.UpdateLeadStatus(ctx, lead.ID, models.LeadStatusFailed); err != nil {
			log.Printf("mark lead %s failed: %v", lead.ID.Hex(), err)
		}
	}
	if err := s.repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: lead.ID, BatchID: lead.BatchID,
		Stage: models.StageResearching, Status: status, Error: runErr.Error(),
		RetryCount: retryCount,
	}); err != nil {
		log.Printf("record enrichment failure for lead %s: %v", lead.ID.Hex(), err)
	}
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
