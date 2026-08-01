package services

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/config"
	"github.com/yogprajapati/truelead-backend/models"
)

// newTestRepo connects to the MongoDB configured via MONGO_URI (loaded from
// .env if present), skipping the test if none is set. This exercises the
// real driver and a real database rather than a mock, but never runs in an
// environment without Mongo configured.
func newTestRepo(t *testing.T) *MongoRepo {
	t.Helper()
	_ = godotenv.Load("../.env")

	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		t.Skip("MONGO_URI not set, skipping live Mongo integration test")
	}

	repo, err := NewMongoRepo(context.Background(), config.Mongo{
		URI:            uri,
		DBName:         "sales_agentic_test",
		ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("connect to test mongo: %v", err)
	}
	t.Cleanup(func() {
		_ = repo.Close(context.Background())
	})
	return repo
}

func TestEnrichmentRepo_ReportLifecycle(t *testing.T) {
	repo := newTestRepo(t)
	ctx := context.Background()
	leadID := bson.NewObjectID()
	batchID := bson.NewObjectID()

	t.Cleanup(func() {
		repo.reports.DeleteMany(ctx, bson.D{{Key: "lead_id", Value: leadID}})
		repo.researchData.DeleteMany(ctx, bson.D{{Key: "lead_id", Value: leadID}})
		repo.financialData.DeleteMany(ctx, bson.D{{Key: "lead_id", Value: leadID}})
		repo.enrichmentRuns.DeleteMany(ctx, bson.D{{Key: "lead_id", Value: leadID}})
	})

	if err := repo.UpsertResearchData(ctx, &models.ResearchData{
		LeadID: leadID, GeneratedAt: time.Now().UTC(), Summary: "v1",
	}); err != nil {
		t.Fatalf("UpsertResearchData: %v", err)
	}
	// Upsert again with different content — must replace, not duplicate.
	if err := repo.UpsertResearchData(ctx, &models.ResearchData{
		LeadID: leadID, GeneratedAt: time.Now().UTC(), Summary: "v2",
	}); err != nil {
		t.Fatalf("UpsertResearchData (2nd): %v", err)
	}
	count, err := repo.researchData.CountDocuments(ctx, bson.D{{Key: "lead_id", Value: leadID}})
	if err != nil {
		t.Fatalf("CountDocuments: %v", err)
	}
	if count != 1 {
		t.Errorf("expected exactly 1 research_data doc after 2 upserts, got %d", count)
	}

	report := &models.Report{
		LeadID: leadID, BatchID: batchID, GeneratedAt: time.Now().UTC(),
		ReportBody: "report text", ReviewStatus: models.ReviewStatusPendingReview,
	}
	if err := repo.InsertReport(ctx, report); err != nil {
		t.Fatalf("InsertReport: %v", err)
	}

	got, err := repo.GetReportByLeadID(ctx, leadID)
	if err != nil {
		t.Fatalf("GetReportByLeadID: %v", err)
	}
	if got.ReviewStatus != models.ReviewStatusPendingReview {
		t.Errorf("ReviewStatus = %q, want %q", got.ReviewStatus, models.ReviewStatusPendingReview)
	}

	applied, err := repo.UpdateReportReviewStatus(ctx, leadID, models.ReviewStatusApproved, "edited draft")
	if err != nil {
		t.Fatalf("UpdateReportReviewStatus: %v", err)
	}
	if !applied {
		t.Fatalf("UpdateReportReviewStatus: applied = false, want true (report was still pending_review)")
	}
	got, err = repo.GetReportByLeadID(ctx, leadID)
	if err != nil {
		t.Fatalf("GetReportByLeadID (after update): %v", err)
	}
	if got.ReviewStatus != models.ReviewStatusApproved {
		t.Errorf("ReviewStatus after update = %q, want %q", got.ReviewStatus, models.ReviewStatusApproved)
	}
	if got.EmailDraft != "edited draft" {
		t.Errorf("EmailDraft after update = %q, want %q", got.EmailDraft, "edited draft")
	}

	// A second decision on an already-decided report must be a no-op —
	// this is the actual guarantee behind the fix for repeated/replayed
	// approve-or-reject calls, not just a UI nicety.
	applied, err = repo.UpdateReportReviewStatus(ctx, leadID, models.ReviewStatusRejected, "different draft")
	if err != nil {
		t.Fatalf("UpdateReportReviewStatus (second decision): %v", err)
	}
	if applied {
		t.Errorf("UpdateReportReviewStatus: applied = true, want false (report was already approved)")
	}
	got, err = repo.GetReportByLeadID(ctx, leadID)
	if err != nil {
		t.Fatalf("GetReportByLeadID (after second decision attempt): %v", err)
	}
	if got.ReviewStatus != models.ReviewStatusApproved {
		t.Errorf("ReviewStatus after no-op update = %q, want unchanged %q", got.ReviewStatus, models.ReviewStatusApproved)
	}
	if got.EmailDraft != "edited draft" {
		t.Errorf("EmailDraft after no-op update = %q, want unchanged %q", got.EmailDraft, "edited draft")
	}
}

func TestEnrichmentRepo_UpsertEnrichmentRun_PreservesStartedAt(t *testing.T) {
	repo := newTestRepo(t)
	ctx := context.Background()
	leadID := bson.NewObjectID()

	t.Cleanup(func() {
		repo.enrichmentRuns.DeleteMany(ctx, bson.D{{Key: "lead_id", Value: leadID}})
	})

	if err := repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: leadID, Stage: models.StageResearching, Status: models.RunStatusRunning,
	}); err != nil {
		t.Fatalf("UpsertEnrichmentRun (1st): %v", err)
	}
	first, err := repo.GetEnrichmentRun(ctx, leadID)
	if err != nil {
		t.Fatalf("GetEnrichmentRun (1st): %v", err)
	}
	if first.StartedAt.IsZero() {
		t.Fatalf("expected StartedAt to be set on first insert")
	}
	firstStarted := first.StartedAt

	time.Sleep(10 * time.Millisecond) // ensure a later UpdatedAt would be measurably different

	if err := repo.UpsertEnrichmentRun(ctx, &models.EnrichmentRun{
		LeadID: leadID, Stage: models.StageAwaitingReview, Status: models.RunStatusSucceeded,
	}); err != nil {
		t.Fatalf("UpsertEnrichmentRun (2nd): %v", err)
	}
	second, err := repo.GetEnrichmentRun(ctx, leadID)
	if err != nil {
		t.Fatalf("GetEnrichmentRun (2nd): %v", err)
	}

	if !second.StartedAt.Equal(firstStarted) {
		t.Errorf("StartedAt changed across upserts: first=%v second=%v (should be preserved via $setOnInsert)",
			firstStarted, second.StartedAt)
	}
	if second.Stage != models.StageAwaitingReview || second.Status != models.RunStatusSucceeded {
		t.Errorf("expected stage/status to update to the latest values, got stage=%q status=%q", second.Stage, second.Status)
	}
}
