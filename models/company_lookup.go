package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Business model classifications a FirmographicLookupDoc can carry —
// drives which catalog layout the frontend renders (see
// CompanyResultCard.tsx): a pure single-column service portfolio, a
// product tile grid, or a tab-based split between both.
const (
	BusinessModelProduct = "product"
	BusinessModelService = "service"
	BusinessModelHybrid  = "hybrid"
)

// CorporateCatalogItem is one entry in a company's product or service
// catalog.
type CorporateCatalogItem struct {
	Name        string `bson:"name" json:"name"`
	Description string `bson:"description" json:"description"`
}

// FirmographicLookupDoc is the cached, compiled result of a company
// lookup — one document per unique normalized search query (see
// SearchQuery), shared across every user who looks up the same company
// rather than scoped per-user, since the underlying facts don't change
// based on who asked.
type FirmographicLookupDoc struct {
	ID             bson.ObjectID          `bson:"_id,omitempty" json:"id,omitempty"`
	SearchQuery    string                 `bson:"search_query" json:"search_query"` // normalized (trimmed, lowercased) matching key
	CompanyName    string                 `bson:"company_name" json:"company_name"`
	Website        string                 `bson:"website,omitempty" json:"website,omitempty"`
	LogoURL        string                 `bson:"logo_url,omitempty" json:"logo_url,omitempty"`
	ContactPerson  string                 `bson:"contact_person,omitempty" json:"contact_person,omitempty"`
	ContactDetails string                 `bson:"contact_details,omitempty" json:"contact_details,omitempty"`
	Location       string                 `bson:"location,omitempty" json:"location,omitempty"`
	BusinessModel  string                 `bson:"business_model" json:"business_model"` // BusinessModelProduct/Service/Hybrid
	Products       []CorporateCatalogItem `bson:"products,omitempty" json:"products,omitempty"`
	Services       []CorporateCatalogItem `bson:"services,omitempty" json:"services,omitempty"`
	Verified       bool                   `bson:"verified" json:"verified"` // false when the search came back empty/thin and the LLM had to fall back on its own knowledge (see workflow/company_lookup.go)

	// UserID is who triggered the original compile (the first person to
	// search this query) — kept for audit only; it does not scope reads,
	// since this document is a shared, global cache.
	UserID bson.ObjectID `bson:"user_id" json:"-"`
	// LookupCount/LastSearchedAt are internal popularity/staleness
	// tracking, incremented on every hit (cache hit or fresh compile) —
	// never serialized to the API response. Distinct from the per-user
	// RecentSearch collection, which drives the dashboard's "Recent
	// Searches" row.
	LookupCount    int       `bson:"lookup_count" json:"-"`
	LastSearchedAt time.Time `bson:"last_searched_at" json:"-"`
	CreatedAt      time.Time `bson:"created_at" json:"created_at"`
}
