package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yogprajapati/truelead-backend/models"
)

// recentSearchLimit bounds how many of a user's own past searches
// ListRecentSearches returns — enough for a horizontal pill row on the
// dashboard, not a full history view.
const recentSearchLimit = 8

// ErrCompanyLookupExists is returned by InsertCompanyLookup when another
// request compiled and inserted the same normalized query first — the
// unique index on search_query is the actual source of truth here, this
// error just lets the caller (CompanyLookupService.Lookup) translate that
// race into "fetch the record that just landed" instead of failing the
// request, mirroring ErrEmailTaken's role in registration.
var ErrCompanyLookupExists = errors.New("company lookup already exists for this query")

// GetCompanyLookupByQuery fetches a cached lookup by its normalized
// search query (exact match — see workflow/company_lookup.go for
// normalization), or (nil, nil) on a cache miss.
func (r *MongoRepo) GetCompanyLookupByQuery(ctx context.Context, searchQuery string) (*models.FirmographicLookupDoc, error) {
	var doc models.FirmographicLookupDoc
	err := r.companyLookups.FindOne(ctx, bson.D{{Key: "search_query", Value: searchQuery}}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get company lookup: %w", err)
	}
	return &doc, nil
}

// InsertCompanyLookup persists a freshly-compiled lookup (a cache miss
// that just finished the search + verification pipeline), stamping its ID
// and the initial popularity/timestamp fields.
func (r *MongoRepo) InsertCompanyLookup(ctx context.Context, doc *models.FirmographicLookupDoc) error {
	if doc.ID.IsZero() {
		doc.ID = bson.NewObjectID()
	}
	now := time.Now().UTC()
	doc.LookupCount = 1
	doc.LastSearchedAt = now
	doc.CreatedAt = now

	_, err := r.companyLookups.InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrCompanyLookupExists
		}
		return fmt.Errorf("insert company lookup: %w", err)
	}
	return nil
}

// BumpCompanyLookupHit records a cache hit against an already-compiled
// lookup — a lightweight $inc/$set rather than rewriting the whole
// document, since a hit changes nothing about the company itself.
func (r *MongoRepo) BumpCompanyLookupHit(ctx context.Context, id bson.ObjectID) error {
	_, err := r.companyLookups.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{
			{Key: "$inc", Value: bson.D{{Key: "lookup_count", Value: 1}}},
			{Key: "$set", Value: bson.D{{Key: "last_searched_at", Value: time.Now().UTC()}}},
		},
	)
	if err != nil {
		return fmt.Errorf("bump company lookup hit: %w", err)
	}
	return nil
}

// RecordRecentSearch upserts a user's search history entry for
// searchQuery — a repeat search updates the existing entry's timestamp
// (and refreshes company_name/website, in case the underlying lookup was
// since recompiled) rather than growing an unbounded duplicate list.
func (r *MongoRepo) RecordRecentSearch(ctx context.Context, userID bson.ObjectID, searchQuery, companyName, website string) error {
	_, err := r.recentSearches.UpdateOne(ctx,
		bson.D{
			{Key: "user_id", Value: userID},
			{Key: "search_query", Value: searchQuery},
		},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "company_name", Value: companyName},
				{Key: "website", Value: website},
				{Key: "searched_at", Value: time.Now().UTC()},
			}},
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "user_id", Value: userID},
				{Key: "search_query", Value: searchQuery},
			}},
		},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("record recent search: %w", err)
	}
	return nil
}

// ListRecentSearches returns a user's most recent distinct searches,
// newest first, for the dashboard's "Recent Searches" row.
func (r *MongoRepo) ListRecentSearches(ctx context.Context, userID bson.ObjectID) ([]models.RecentSearch, error) {
	cursor, err := r.recentSearches.Find(ctx,
		bson.D{{Key: "user_id", Value: userID}},
		options.Find().SetSort(bson.D{{Key: "searched_at", Value: -1}}).SetLimit(recentSearchLimit),
	)
	if err != nil {
		return nil, fmt.Errorf("list recent searches: %w", err)
	}
	defer cursor.Close(ctx)

	var searches []models.RecentSearch
	if err := cursor.All(ctx, &searches); err != nil {
		return nil, fmt.Errorf("decode recent searches: %w", err)
	}
	return searches, nil
}
