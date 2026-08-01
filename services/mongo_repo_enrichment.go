package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yogprajapati/truelead-backend/models"
)

// UpsertResearchData replaces the research data for a lead (there is at
// most one per lead — re-running enrichment overwrites the prior result).
func (r *MongoRepo) UpsertResearchData(ctx context.Context, data *models.ResearchData) error {
	_, err := r.researchData.ReplaceOne(ctx,
		bson.D{{Key: "lead_id", Value: data.LeadID}}, data,
		options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("upsert research data: %w", err)
	}
	return nil
}

// UpsertFinancialData replaces the financial/GST data for a lead.
func (r *MongoRepo) UpsertFinancialData(ctx context.Context, data *models.FinancialData) error {
	_, err := r.financialData.ReplaceOne(ctx,
		bson.D{{Key: "lead_id", Value: data.LeadID}}, data,
		options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("upsert financial data: %w", err)
	}
	return nil
}

// GetResearchDataByLeadID fetches a lead's research data (Agent 1 output),
// or (nil, nil) if enrichment hasn't reached that stage yet.
func (r *MongoRepo) GetResearchDataByLeadID(ctx context.Context, leadID bson.ObjectID) (*models.ResearchData, error) {
	var data models.ResearchData
	err := r.researchData.FindOne(ctx, bson.D{{Key: "lead_id", Value: leadID}}).Decode(&data)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get research data: %w", err)
	}
	return &data, nil
}

// GetFinancialDataByLeadID fetches a lead's GST-linked financial data
// (Agent 2 output), or (nil, nil) if enrichment hasn't reached that stage yet.
func (r *MongoRepo) GetFinancialDataByLeadID(ctx context.Context, leadID bson.ObjectID) (*models.FinancialData, error) {
	var data models.FinancialData
	err := r.financialData.FindOne(ctx, bson.D{{Key: "lead_id", Value: leadID}}).Decode(&data)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get financial data: %w", err)
	}
	return &data, nil
}

// InsertReport upserts a lead's report (there is at most one per lead).
func (r *MongoRepo) InsertReport(ctx context.Context, report *models.Report) error {
	if report.ID.IsZero() {
		report.ID = bson.NewObjectID()
	}
	_, err := r.reports.ReplaceOne(ctx,
		bson.D{{Key: "lead_id", Value: report.LeadID}}, report,
		options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("insert report: %w", err)
	}
	return nil
}

// GetReportByLeadID fetches a lead's report.
func (r *MongoRepo) GetReportByLeadID(ctx context.Context, leadID bson.ObjectID) (*models.Report, error) {
	var report models.Report
	err := r.reports.FindOne(ctx, bson.D{{Key: "lead_id", Value: leadID}}).Decode(&report)
	if err != nil {
		return nil, fmt.Errorf("get report: %w", err)
	}
	return &report, nil
}

// UpdateReportReviewStatus updates a report's review status and, if
// editedEmailDraft is non-empty, overwrites the email draft with it — but
// only if the report is still pending_review. The filter's own
// review_status check (not a separate read-then-write) is what makes this
// atomic and race-free: two concurrent requests (e.g. two open tabs, or a
// retried/replayed request) can't both succeed in flipping an
// already-decided report to a different status. Returns applied=false
// (not an error) when the report had already been decided — the caller
// decides what that means for its response (see reviewLead's 409).
func (r *MongoRepo) UpdateReportReviewStatus(ctx context.Context, leadID bson.ObjectID, status, editedEmailDraft string) (applied bool, err error) {
	set := bson.D{{Key: "review_status", Value: status}}
	if editedEmailDraft != "" {
		set = append(set, bson.E{Key: "email_draft", Value: editedEmailDraft})
	}
	result, err := r.reports.UpdateOne(ctx,
		bson.D{
			{Key: "lead_id", Value: leadID},
			{Key: "review_status", Value: models.ReviewStatusPendingReview},
		},
		bson.D{{Key: "$set", Value: set}},
	)
	if err != nil {
		return false, fmt.Errorf("update report review status: %w", err)
	}
	return result.MatchedCount > 0, nil
}

// UpsertEnrichmentRun updates a lead's enrichment run record (there is at
// most one per lead — it reflects the most recent attempt). StartedAt is
// set only on first insert (via $setOnInsert): later stage/status updates
// for the same run must not reset when the run originally began.
func (r *MongoRepo) UpsertEnrichmentRun(ctx context.Context, run *models.EnrichmentRun) error {
	_, err := r.enrichmentRuns.UpdateOne(ctx,
		bson.D{{Key: "lead_id", Value: run.LeadID}},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "stage", Value: run.Stage},
				{Key: "status", Value: run.Status},
				{Key: "error", Value: run.Error},
				{Key: "retry_count", Value: run.RetryCount},
				{Key: "updated_at", Value: time.Now().UTC()},
			}},
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "lead_id", Value: run.LeadID},
				{Key: "batch_id", Value: run.BatchID},
				{Key: "started_at", Value: time.Now().UTC()},
			}},
		},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("upsert enrichment run: %w", err)
	}
	return nil
}

// GetEnrichmentRun fetches a lead's enrichment run record, or (nil, nil)
// if enrichment hasn't started for that lead yet.
func (r *MongoRepo) GetEnrichmentRun(ctx context.Context, leadID bson.ObjectID) (*models.EnrichmentRun, error) {
	var run models.EnrichmentRun
	err := r.enrichmentRuns.FindOne(ctx, bson.D{{Key: "lead_id", Value: leadID}}).Decode(&run)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get enrichment run: %w", err)
	}
	return &run, nil
}

// ListEnrichmentRunsByBatch returns every enrichment run recorded for a
// batch, so a caller can join lead + run status in one round trip instead
// of calling GetEnrichmentRun once per lead.
func (r *MongoRepo) ListEnrichmentRunsByBatch(ctx context.Context, batchID bson.ObjectID) ([]models.EnrichmentRun, error) {
	cursor, err := r.enrichmentRuns.Find(ctx, bson.D{{Key: "batch_id", Value: batchID}})
	if err != nil {
		return nil, fmt.Errorf("list enrichment runs by batch: %w", err)
	}
	defer cursor.Close(ctx)

	var runs []models.EnrichmentRun
	if err := cursor.All(ctx, &runs); err != nil {
		return nil, fmt.Errorf("decode enrichment runs: %w", err)
	}
	return runs, nil
}
