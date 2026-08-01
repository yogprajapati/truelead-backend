package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// EnrichmentRun pipeline stages, tracking fine-grained progress distinct
// from Lead.Status (which stays coarse for simple UI use). The graph runs
// as one atomic call with no per-node progress hooks back to Mongo, so
// only the start ("researching") and end ("awaiting_review") stages are
// ever actually set — there's no "financial"/"reporting"/"recommending"
// stage in between.
const (
	StageResearching    = "researching"
	StageAwaitingReview = "awaiting_review"
)

// EnrichmentRun lifecycle statuses.
const (
	RunStatusRunning   = "running"
	RunStatusSucceeded = "succeeded"
	RunStatusFailed    = "failed"
)

// EnrichmentRun tracks one lead's progress through the enrichment graph.
// Stage records which pipeline step the run is at (or last reached before
// failing); Status is the run's overall lifecycle state.
type EnrichmentRun struct {
	ID      bson.ObjectID `bson:"_id,omitempty"`
	LeadID  bson.ObjectID `bson:"lead_id"`
	BatchID bson.ObjectID `bson:"batch_id"`
	Stage   string        `bson:"stage"`
	Status  string        `bson:"status"`
	Error   string        `bson:"error,omitempty"`
	// RetryCount mirrors Asynq's own task retry count (see
	// workflow/task_queue.go), kept here too so the app's own status
	// endpoints/UI can show it without querying Asynq's inspector.
	RetryCount int       `bson:"retry_count,omitempty"`
	StartedAt  time.Time `bson:"started_at"`
	UpdatedAt  time.Time `bson:"updated_at"`
}
