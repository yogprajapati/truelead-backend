package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Batch statuses track the lifecycle of a single uploaded file.
const (
	BatchStatusUploaded  = "uploaded"
	BatchStatusEnriching = "enriching"
	BatchStatusComplete  = "complete"
	BatchStatusFailed    = "failed"
)

// Batch represents one uploaded lead file and the outcome of parsing it.
type Batch struct {
	ID               bson.ObjectID `bson:"_id,omitempty"`
	UserID           bson.ObjectID `bson:"user_id"`
	OriginalFilename string        `bson:"original_filename"`
	// StoredPath is where the uploaded file was written on disk during
	// parsing — a historical breadcrumb, not a live path. handlers/api.go's
	// uploadBatch deletes the file once parsing and persistence succeed, so
	// this path won't resolve to anything for a successfully processed
	// batch; it's left pointing at a real, inspectable file only if the
	// upload failed partway.
	StoredPath string `bson:"stored_path"`
	UploadedAt       time.Time     `bson:"uploaded_at"`
	TotalLeads       int           `bson:"total_leads"`
	DuplicateCount   int           `bson:"duplicate_count"`
	Status           string        `bson:"status"`
	Warnings         []string      `bson:"warnings,omitempty"`

	// CompletedCount and SucceededCount track per-lead task completion
	// under the Asynq-backed queue (see workflow/task_queue.go), which has
	// no single in-process goroutine left to "wait" on a batch the way the
	// old worker pool did. Each lead task atomically increments these via
	// MongoRepo.IncrementBatchProgress; once CompletedCount reaches
	// TotalLeads, the batch's Status is finalized (Complete if
	// SucceededCount > 0, Failed otherwise) — durable across restarts,
	// since the counters themselves live in Mongo, not process memory.
	CompletedCount int `bson:"completed_count,omitempty"`
	SucceededCount int `bson:"succeeded_count,omitempty"`
}
