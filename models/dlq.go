package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// DeadLetterLead records a lead whose enrichment failed consistently
// (Asynq's own retry policy exhausted, see workflow/task_queue.go) — kept
// as its own document, independent of the still-live Lead/EnrichmentRun
// records, so it remains forensically inspectable even if the underlying
// lead is later deleted or its batch cleaned up.
type DeadLetterLead struct {
	ID            bson.ObjectID `bson:"_id,omitempty"`
	LeadID        bson.ObjectID `bson:"lead_id"`
	BatchID       bson.ObjectID `bson:"batch_id"`
	UserID        bson.ObjectID `bson:"user_id"`
	CompanyName   string        `bson:"company_name"`
	FailureReason string        `bson:"failure_reason"`
	AttemptCount  int           `bson:"attempt_count"`
	LastAttemptAt time.Time     `bson:"last_attempt_at"`
	CreatedAt     time.Time     `bson:"created_at"`
}
