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
	CreatedAt     time.Time     `bson:"created_at"`
	UpdatedAt     time.Time     `bson:"updated_at"`
}
