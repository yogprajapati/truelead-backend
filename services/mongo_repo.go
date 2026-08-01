// Package services holds infrastructure-facing logic: persistence and
// file handling. Business/orchestration logic lives in workflow/handlers.
package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yogprajapati/truelead-backend/config"
	"github.com/yogprajapati/truelead-backend/models"
)

// MongoRepo wraps the MongoDB client and the collections this system uses.
type MongoRepo struct {
	client          *mongo.Client
	db              *mongo.Database
	leads           *mongo.Collection
	batches         *mongo.Collection
	searchCache     *mongo.Collection
	researchData    *mongo.Collection
	financialData   *mongo.Collection
	reports         *mongo.Collection
	enrichmentRuns  *mongo.Collection
	users               *mongo.Collection
	refreshTokens       *mongo.Collection
	passwordResetTokens *mongo.Collection
	deadLetterLeads     *mongo.Collection
	companyLookups      *mongo.Collection
	recentSearches      *mongo.Collection
}

// NewMongoRepo connects to MongoDB, verifies connectivity with a ping, and
// ensures the indexes this repo relies on exist. Connection failure here
// should be treated as fatal by the caller — the API must never start
// against a nil/broken repo.
func NewMongoRepo(ctx context.Context, cfg config.Mongo) (*MongoRepo, error) {
	connectCtx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(cfg.URI))
	if err != nil {
		return nil, fmt.Errorf("mongo connect: %w", err)
	}
	if err := client.Ping(connectCtx, nil); err != nil {
		return nil, fmt.Errorf("mongo ping: %w", err)
	}

	db := client.Database(cfg.DBName)
	repo := &MongoRepo{
		client:          client,
		db:              db,
		leads:           db.Collection("leads"),
		batches:         db.Collection("batches"),
		searchCache:     db.Collection("search_cache"),
		researchData:    db.Collection("research_data"),
		financialData:   db.Collection("financial_data"),
		reports:         db.Collection("reports"),
		enrichmentRuns:  db.Collection("enrichment_runs"),
		users:               db.Collection("users"),
		refreshTokens:       db.Collection("refresh_tokens"),
		passwordResetTokens: db.Collection("password_reset_tokens"),
		deadLetterLeads:     db.Collection("dead_letter_leads"),
		companyLookups:      db.Collection("company_lookups"),
		recentSearches:      db.Collection("recent_searches"),
	}

	if err := repo.ensureIndexes(connectCtx); err != nil {
		return nil, fmt.Errorf("mongo ensure indexes: %w", err)
	}
	return repo, nil
}

func (r *MongoRepo) ensureIndexes(ctx context.Context) error {
	_, err := r.leads.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "batch_id", Value: 1},
			{Key: "company_name", Value: 1},
		},
	})
	if err != nil {
		return fmt.Errorf("create leads index: %w", err)
	}

	// Backs the cross-batch lead listing's $match stage (see
	// mongo_repo_leads.go) — every request to that endpoint filters by
	// user_id first, sorted by created_at, before anything else runs.
	if _, err := r.leads.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	}); err != nil {
		return fmt.Errorf("create leads user_id index: %w", err)
	}

	// research_data, financial_data, reports, and enrichment_runs each hold
	// at most one document per lead — a unique index lets Upsert* replace
	// by lead_id instead of accumulating duplicates across re-runs.
	for _, coll := range []*mongo.Collection{r.researchData, r.financialData, r.reports, r.enrichmentRuns} {
		_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "lead_id", Value: 1}},
			Options: options.Index().SetUnique(true),
		})
		if err != nil {
			return fmt.Errorf("create lead_id index on %s: %w", coll.Name(), err)
		}
	}

	if _, err := r.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "email", Value: 1}},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("create users email index: %w", err)
	}

	if _, err := r.refreshTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "token_hash", Value: 1}},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("create refresh_tokens token_hash index: %w", err)
	}
	if _, err := r.refreshTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("create refresh_tokens user_id index: %w", err)
	}
	// Cleanup only — the app always checks ExpiresAt explicitly and never
	// relies on Mongo's TTL sweep (which runs on a ~60s cadence) for
	// security-critical expiry timing.
	if _, err := r.refreshTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	}); err != nil {
		return fmt.Errorf("create refresh_tokens expires_at ttl index: %w", err)
	}

	// Mirrors the refresh_tokens index block above exactly: unique on the
	// hash (lookup key), plain on user_id (backs InvalidatePriorTokensForUser's
	// bulk update), and a cleanup-only TTL on expires_at — the app always
	// checks ExpiresAt explicitly in ConsumePasswordResetToken and never
	// relies on Mongo's TTL sweep for security-critical expiry timing.
	if _, err := r.passwordResetTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "token_hash", Value: 1}},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("create password_reset_tokens token_hash index: %w", err)
	}
	if _, err := r.passwordResetTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("create password_reset_tokens user_id index: %w", err)
	}
	if _, err := r.passwordResetTokens.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	}); err != nil {
		return fmt.Errorf("create password_reset_tokens expires_at ttl index: %w", err)
	}

	if _, err := r.batches.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("create batches user_id index: %w", err)
	}

	if _, err := r.deadLetterLeads.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "batch_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("create dead_letter_leads batch_id index: %w", err)
	}

	// company_lookups is a global cache — one document per unique
	// normalized query, shared across every user.
	if _, err := r.companyLookups.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "search_query", Value: 1}},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("create company_lookups search_query index: %w", err)
	}

	// recent_searches is per-user — unique on (user_id, search_query) so
	// RecordRecentSearch's upsert moves a repeat search to the top instead
	// of accumulating duplicates; a separate (user_id, searched_at) index
	// backs ListRecentSearches' sorted-limit query.
	if _, err := r.recentSearches.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "search_query", Value: 1},
		},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("create recent_searches user_id+search_query index: %w", err)
	}
	if _, err := r.recentSearches.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "searched_at", Value: -1},
		},
	}); err != nil {
		return fmt.Errorf("create recent_searches user_id+searched_at index: %w", err)
	}

	return nil
}

// EnsureSearchCacheTTL creates a TTL index on the search cache so entries
// older than ttl are automatically dropped by MongoDB. Called once at
// startup with the configured cache TTL (not known at NewMongoRepo time,
// since that only receives config.Mongo).
func (r *MongoRepo) EnsureSearchCacheTTL(ctx context.Context, ttl time.Duration) error {
	_, err := r.searchCache.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "cached_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(int32(ttl.Seconds())),
	})
	if err != nil {
		return fmt.Errorf("create search cache ttl index: %w", err)
	}
	return nil
}

// GetCachedSearch returns a cached search result for the given key, or
// (nil, nil) if there is no cache entry (a miss is not an error).
func (r *MongoRepo) GetCachedSearch(ctx context.Context, key string) (*models.SearchCache, error) {
	var entry models.SearchCache
	err := r.searchCache.FindOne(ctx, bson.D{{Key: "_id", Value: key}}).Decode(&entry)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get cached search: %w", err)
	}
	return &entry, nil
}

// PutCachedSearch upserts a cached search result.
func (r *MongoRepo) PutCachedSearch(ctx context.Context, entry *models.SearchCache) error {
	_, err := r.searchCache.ReplaceOne(ctx,
		bson.D{{Key: "_id", Value: entry.ID}},
		entry,
		options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("put cached search: %w", err)
	}
	return nil
}

// Close disconnects the underlying MongoDB client.
func (r *MongoRepo) Close(ctx context.Context) error {
	return r.client.Disconnect(ctx)
}

// InsertBatch creates a new batch record and populates its generated ID.
func (r *MongoRepo) InsertBatch(ctx context.Context, batch *models.Batch) error {
	if batch.ID.IsZero() {
		batch.ID = bson.NewObjectID()
	}
	_, err := r.batches.InsertOne(ctx, batch)
	if err != nil {
		return fmt.Errorf("insert batch: %w", err)
	}
	return nil
}

// GetBatch fetches a batch by ID.
func (r *MongoRepo) GetBatch(ctx context.Context, id bson.ObjectID) (*models.Batch, error) {
	var batch models.Batch
	err := r.batches.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&batch)
	if err != nil {
		return nil, fmt.Errorf("get batch: %w", err)
	}
	return &batch, nil
}

// UpdateBatchParseResult records a batch's parse outcome (total leads
// found, duplicates dropped, warnings) once streaming parse finishes.
// Split from InsertBatch because the batch document is now created
// up front — before parsing starts — so each streamed chunk of leads has
// a valid BatchID to reference as it's inserted (see handlers/api.go's
// uploadBatch), rather than only being known after the whole file parses.
func (r *MongoRepo) UpdateBatchParseResult(ctx context.Context, id bson.ObjectID, totalLeads, duplicateCount int, warnings []string) error {
	_, err := r.batches.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "total_leads", Value: totalLeads},
			{Key: "duplicate_count", Value: duplicateCount},
			{Key: "warnings", Value: warnings},
		}}},
	)
	if err != nil {
		return fmt.Errorf("update batch parse result: %w", err)
	}
	return nil
}

// IncrementBatchProgress atomically records one lead task's completion
// against its batch — incrementing CompletedCount always, and
// SucceededCount when succeeded is true — and returns the batch's
// resulting state in the same round trip (via FindOneAndUpdate's
// options.After), so the caller (the Asynq task handler) can decide
// whether the batch as a whole just finished without a separate read.
// This replaces the old in-process sync.WaitGroup-per-batch approach,
// which couldn't survive a backend restart mid-batch.
func (r *MongoRepo) IncrementBatchProgress(ctx context.Context, batchID bson.ObjectID, succeeded bool) (*models.Batch, error) {
	inc := bson.D{{Key: "completed_count", Value: 1}}
	if succeeded {
		inc = append(inc, bson.E{Key: "succeeded_count", Value: 1})
	}

	var batch models.Batch
	err := r.batches.FindOneAndUpdate(ctx,
		bson.D{{Key: "_id", Value: batchID}},
		bson.D{{Key: "$inc", Value: inc}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&batch)
	if err != nil {
		return nil, fmt.Errorf("increment batch progress: %w", err)
	}
	return &batch, nil
}

// UpdateBatchStatus updates a batch's status field.
func (r *MongoRepo) UpdateBatchStatus(ctx context.Context, id bson.ObjectID, status string) error {
	_, err := r.batches.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: status}}}},
	)
	if err != nil {
		return fmt.Errorf("update batch status: %w", err)
	}
	return nil
}

// InsertLeadsBulk inserts multiple leads, stamping IDs and timestamps.
// If leads is empty, this is a no-op (not an error) — an upload that
// parses to zero usable leads still results in a valid, empty batch.
func (r *MongoRepo) InsertLeadsBulk(ctx context.Context, leads []models.Lead) error {
	if len(leads) == 0 {
		return nil
	}

	now := time.Now().UTC()
	docs := make([]any, len(leads))
	for i := range leads {
		if leads[i].ID.IsZero() {
			leads[i].ID = bson.NewObjectID()
		}
		leads[i].CreatedAt = now
		leads[i].UpdatedAt = now
		docs[i] = leads[i]
	}

	_, err := r.leads.InsertMany(ctx, docs)
	if err != nil {
		return fmt.Errorf("insert leads: %w", err)
	}
	return nil
}

// GetLeadByID fetches a lead by ID.
func (r *MongoRepo) GetLeadByID(ctx context.Context, id bson.ObjectID) (*models.Lead, error) {
	var lead models.Lead
	err := r.leads.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&lead)
	if err != nil {
		return nil, fmt.Errorf("get lead: %w", err)
	}
	return &lead, nil
}

// ListLeadsByBatch returns all leads belonging to a batch.
func (r *MongoRepo) ListLeadsByBatch(ctx context.Context, batchID bson.ObjectID) ([]models.Lead, error) {
	cursor, err := r.leads.Find(ctx, bson.D{{Key: "batch_id", Value: batchID}})
	if err != nil {
		return nil, fmt.Errorf("list leads by batch: %w", err)
	}
	defer cursor.Close(ctx)

	var leads []models.Lead
	if err := cursor.All(ctx, &leads); err != nil {
		return nil, fmt.Errorf("decode leads: %w", err)
	}
	return leads, nil
}

// UpdateLeadStatus updates a single lead's status field.
func (r *MongoRepo) UpdateLeadStatus(ctx context.Context, id bson.ObjectID, status string) error {
	_, err := r.leads.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: status},
			{Key: "updated_at", Value: time.Now().UTC()},
		}}},
	)
	if err != nil {
		return fmt.Errorf("update lead status: %w", err)
	}
	return nil
}

// RetryLead atomically transitions a failed lead back to pending and bumps
// its manual retry count in one Mongo operation. The {status: "failed"}
// filter means two concurrent retry clicks can't both succeed — the
// second finds no matching document, since the first already flipped the
// status — and the manual_retry_count filter enforces maxRetries without
// a separate read-then-check race. The $or half of that filter covers
// leads inserted before ManualRetryCount existed, which lack the field
// entirely rather than holding an explicit 0 (Mongo's $lt does not match
// a missing field, so without this they could never be retried at all).
// Returns (nil, nil) if no document matched — the caller
// (handlers/enrichment.go) does its own read first to tell "not
// found"/"not owned" apart from "not failed" or "retry cap reached" for a
// precise error message.
func (r *MongoRepo) RetryLead(ctx context.Context, id, userID bson.ObjectID, maxRetries int) (*models.Lead, error) {
	var lead models.Lead
	err := r.leads.FindOneAndUpdate(ctx,
		bson.D{
			{Key: "_id", Value: id},
			{Key: "user_id", Value: userID},
			{Key: "status", Value: models.LeadStatusFailed},
			{Key: "$or", Value: bson.A{
				bson.D{{Key: "manual_retry_count", Value: bson.D{{Key: "$exists", Value: false}}}},
				bson.D{{Key: "manual_retry_count", Value: bson.D{{Key: "$lt", Value: maxRetries}}}},
			}},
		},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "status", Value: models.LeadStatusPending},
				{Key: "updated_at", Value: time.Now().UTC()},
			}},
			{Key: "$inc", Value: bson.D{{Key: "manual_retry_count", Value: 1}}},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&lead)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("retry lead: %w", err)
	}
	return &lead, nil
}

// DeleteLead removes a lead the caller owns, regardless of its status, and
// returns the deleted document (so the caller can clean up its
// dependents/decrement the owning batch's TotalLeads) or (nil, nil) if no
// document matched (not found, or not owned by userID).
//
// Deleting a lead that's actively mid-enrichment is allowed but not
// perfectly race-free: a task already in flight when this runs holds its
// own snapshot of the lead and doesn't re-check Mongo before writing back
// research_data/financial_data/reports/enrichment_runs, so a narrow window
// exists where those child records reappear after this delete. That
// write-back is keyed by lead_id with no foreign-key enforcement, so the
// practical effect is an orphaned, unreferenced document — not corrupted
// or resurrected-looking data, since every read path goes through the
// (now-gone) lead first. Accepted tradeoff for keeping delete available
// on any status rather than only "failed".
func (r *MongoRepo) DeleteLead(ctx context.Context, id, userID bson.ObjectID) (*models.Lead, error) {
	var lead models.Lead
	err := r.leads.FindOneAndDelete(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "user_id", Value: userID}},
	).Decode(&lead)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("delete lead: %w", err)
	}
	return &lead, nil
}

// DeleteLeadDependents removes every other collection's records tied to
// leadID (research_data, financial_data, reports, enrichment_runs) — best
// effort, since by the time this runs the lead document itself is already
// gone; a dependent that fails to clean up becomes an orphan, not a
// dangling reference anything else reads through. dead_letter_leads is
// deliberately excluded — see models.DeadLetterLead's doc comment, it's
// designed to outlive the lead it describes.
func (r *MongoRepo) DeleteLeadDependents(ctx context.Context, leadID bson.ObjectID) error {
	filter := bson.D{{Key: "lead_id", Value: leadID}}
	var errs []error
	for _, coll := range []*mongo.Collection{r.researchData, r.financialData, r.reports, r.enrichmentRuns} {
		if _, err := coll.DeleteMany(ctx, filter); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", coll.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// DecrementBatchTotalLeads reduces a batch's TotalLeads by one after a
// lead belonging to it is deleted. Best-effort/cosmetic — CompletedCount
// and SucceededCount are left untouched (they reflect enrichment attempts
// that already happened and shouldn't be rewritten retroactively), so a
// deleted lead can leave those slightly stale relative to TotalLeads. That
// mirrors this system's existing tolerance for eventual-consistency
// rough edges in batch-level aggregates (see IncrementBatchProgress).
func (r *MongoRepo) DecrementBatchTotalLeads(ctx context.Context, batchID bson.ObjectID) error {
	_, err := r.batches.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: batchID}},
		bson.D{{Key: "$inc", Value: bson.D{{Key: "total_leads", Value: -1}}}},
	)
	if err != nil {
		return fmt.Errorf("decrement batch total leads: %w", err)
	}
	return nil
}
