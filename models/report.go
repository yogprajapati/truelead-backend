package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Review statuses support the human-in-the-loop step before outreach.
const (
	ReviewStatusPendingReview = "pending_review"
	ReviewStatusApproved      = "approved"
	ReviewStatusRejected      = "rejected"
)

// ResearchData holds the output of Agent 1 (public web research): a
// free-text overview plus structured fields extracted from the same
// research, when the agent was able to find them.
type ResearchData struct {
	LeadID        bson.ObjectID `bson:"lead_id" json:"lead_id"`
	GeneratedAt   time.Time     `bson:"generated_at" json:"generated_at"`
	Summary       string        `bson:"summary,omitempty" json:"summary,omitempty"`
	SourceURLs    []string      `bson:"source_urls,omitempty" json:"source_urls,omitempty"`
	Industry      string        `bson:"industry,omitempty" json:"industry,omitempty"`
	FoundedYear   string        `bson:"founded_year,omitempty" json:"founded_year,omitempty"`
	EmployeeRange string        `bson:"employee_range,omitempty" json:"employee_range,omitempty"`
	Products      string        `bson:"products,omitempty" json:"products,omitempty"`     // products/services offered
	KeyPeople     string        `bson:"key_people,omitempty" json:"key_people,omitempty"` // founders/leadership mentioned
	Headquarters  string        `bson:"headquarters,omitempty" json:"headquarters,omitempty"`
	RecentNews    string        `bson:"recent_news,omitempty" json:"recent_news,omitempty"`
}

// FinancialData holds the output of Agent 2 (GST-linked company data),
// populated from the gst_lookup tool's structured result. PAN and State
// are derived deterministically from the GSTIN itself (not LLM-extracted)
// since they're always accurate when the GSTIN is well-formed; the rest
// is best-effort LLM extraction from public search results.
type FinancialData struct {
	LeadID             bson.ObjectID `bson:"lead_id" json:"lead_id"`
	GeneratedAt        time.Time     `bson:"generated_at" json:"generated_at"`
	Summary            string        `bson:"summary,omitempty" json:"summary,omitempty"`
	SourceURLs         []string      `bson:"source_urls,omitempty" json:"source_urls,omitempty"`
	LegalName          string        `bson:"legal_name,omitempty" json:"legal_name,omitempty"`
	RegistrationStatus string        `bson:"registration_status,omitempty" json:"registration_status,omitempty"`
	Address            string        `bson:"address,omitempty" json:"address,omitempty"`
	IncorporationDate  string        `bson:"incorporation_date,omitempty" json:"incorporation_date,omitempty"`
	Confidence         string        `bson:"confidence,omitempty" json:"confidence,omitempty"`
	CompanyType        string        `bson:"company_type,omitempty" json:"company_type,omitempty"` // e.g. Public/Private Limited, LLP
	PAN                string        `bson:"pan,omitempty" json:"pan,omitempty"`                   // derived from the GSTIN, not extracted
	CIN                string        `bson:"cin,omitempty" json:"cin,omitempty"`                   // Corporate Identification Number
	State              string        `bson:"state,omitempty" json:"state,omitempty"`               // derived from the GSTIN, not extracted
	Industry           string        `bson:"industry,omitempty" json:"industry,omitempty"`
	Turnover           string        `bson:"turnover,omitempty" json:"turnover,omitempty"`             // revenue, as found (figure or range)
	EmployeeCount      string        `bson:"employee_count,omitempty" json:"employee_count,omitempty"` // headcount, as found (figure or range)
	Directors          string        `bson:"directors,omitempty" json:"directors,omitempty"`
}

// Report holds the combined output of Agents 3 and 4: the synthesized
// report plus the personalized outreach recommendation and email draft,
// pending human review before it is sent.
type Report struct {
	ID              bson.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	LeadID          bson.ObjectID `bson:"lead_id" json:"lead_id"`
	BatchID         bson.ObjectID `bson:"batch_id" json:"batch_id"`
	GeneratedAt     time.Time     `bson:"generated_at" json:"generated_at"`
	ReportBody      string        `bson:"report_body,omitempty" json:"report_body,omitempty"`
	Recommendations string        `bson:"recommendations,omitempty" json:"recommendations,omitempty"`
	EmailDraft      string        `bson:"email_draft,omitempty" json:"email_draft,omitempty"`
	ReviewStatus    string        `bson:"review_status" json:"review_status"`
}
