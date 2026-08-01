// Package models defines the domain types persisted to MongoDB.
package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Lead statuses track progress through the enrichment pipeline.
const (
	LeadStatusPending  = "pending"
	LeadStatusReported = "reported"
	LeadStatusFailed   = "failed"
)

// MaxManualLeadRetries bounds how many times a user can manually retry a
// single failed lead from the UI, independent of Asynq's own automatic
// retry budget (enrichLeadMaxRetry in workflow/task_queue.go) underneath
// each attempt. Exists because the Gemini free tier's daily quota is
// scarce enough (as low as 20 requests/day observed in practice) that
// unbounded retry-button-mashing on one stuck lead can burn through the
// whole day's budget for every other lead too.
const MaxManualLeadRetries = 3

// Lead represents a single sales lead uploaded from an Excel/CSV file.
// GSTNumber is stored as-is and is not validated in this slice; format
// checking and enrichment are handled by a later agent/tool increment.
type Lead struct {
	ID      bson.ObjectID `bson:"_id,omitempty"`
	BatchID bson.ObjectID `bson:"batch_id"`
	// UserID is denormalized from the owning Batch at insert time (see
	// handlers/api.go's uploadBatch) rather than joined via BatchID at
	// read time — the cross-batch lead listing (services/mongo_repo_leads.go)
	// filters by user on every request, so paying the join cost once at
	// write time avoids a $lookup into batches on every single read.
	UserID        bson.ObjectID `bson:"user_id"`
	CompanyName   string        `bson:"company_name"`
	ContactPerson string        `bson:"contact_person,omitempty"`
	Website       string        `bson:"website,omitempty"`
	GSTNumber     string        `bson:"gst_number,omitempty"`
	LinkedInURL   string        `bson:"linkedin_url,omitempty"`
	FacebookURL   string        `bson:"facebook_url,omitempty"`
	Status        string        `bson:"status"`
	// ManualRetryCount counts user-initiated retries via POST
	// /leads/:id/retry (see MaxManualLeadRetries) — distinct from
	// EnrichmentRun.RetryCount, which mirrors Asynq's automatic retries
	// within a single attempt. Deliberately no ",omitempty": RetryLead's
	// {manual_retry_count: {$lt: max}} filter (services/mongo_repo.go)
	// needs this field to always be present as an explicit 0 on every
	// lead — omitempty would drop it from freshly inserted documents
	// (int zero value), and Mongo's $lt does not match a missing field.
	ManualRetryCount int       `bson:"manual_retry_count"`
	CreatedAt        time.Time `bson:"created_at"`
	UpdatedAt        time.Time `bson:"updated_at"`
}
