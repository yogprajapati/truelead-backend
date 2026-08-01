package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// RecentSearch is one user's own lookup history entry, distinct from
// FirmographicLookupDoc's global cache — it's what powers the dashboard's
// per-user "Recent Searches" row. Upserted by (UserID, SearchQuery) (see
// MongoRepo.RecordRecentSearch) so searching the same company again moves
// it to the top instead of growing an unbounded duplicate list.
type RecentSearch struct {
	ID          bson.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	UserID      bson.ObjectID `bson:"user_id" json:"-"`
	SearchQuery string        `bson:"search_query" json:"search_query"`
	CompanyName string        `bson:"company_name" json:"company_name"`
	Website     string        `bson:"website,omitempty" json:"website,omitempty"`
	SearchedAt  time.Time     `bson:"searched_at" json:"searched_at"`
}
