package models

import "time"

// SearchCache stores a cached SerpApi search result, keyed by a hash of the
// normalized query, so repeat lookups for the same company/GSTIN don't pay
// for another paid API call. ResultsJSON holds the tools package's search
// result slice, json-encoded — kept as raw bytes here so this package
// doesn't need to depend on the tools package.
type SearchCache struct {
	ID          string    `bson:"_id"` // sha256 hex of the normalized query
	Query       string    `bson:"query"`
	ResultsJSON []byte    `bson:"results_json"`
	CachedAt    time.Time `bson:"cached_at"`
}
