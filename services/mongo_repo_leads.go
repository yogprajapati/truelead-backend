package services

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/yogprajapati/truelead-backend/models"
)

// LeadListFilters controls the cross-batch lead listing (see
// ListLeadsForUser). SortField must already be validated against an
// allow-list by the caller (handlers/leads_list.go) before reaching here —
// this method trusts it as a literal Mongo field name.
type LeadListFilters struct {
	Search        string // case-insensitive substring match on company_name; "" = no filter
	ReviewStatus  string // models.ReviewStatusApproved/Rejected, or "" for no filter
	HasReportOnly bool   // true = only leads whose enrichment actually produced a report (the Reports section's listing)
	SortField     string // Mongo field name to sort by
	SortDir       int    // 1 or -1
	Page          int    // 1-indexed
	PageSize      int
}

// LeadListItem is one row of the cross-batch lead listing — a lead joined
// with its report's review status and its enrichment run's pipeline
// stage, in the single aggregation ListLeadsForUser runs.
type LeadListItem struct {
	LeadID       bson.ObjectID `bson:"_id" json:"lead_id"`
	BatchID      bson.ObjectID `bson:"batch_id" json:"batch_id"`
	CompanyName  string        `bson:"company_name" json:"company_name"`
	Website      string        `bson:"website" json:"website,omitempty"`
	Status       string        `bson:"status" json:"status"`
	CreatedAt    time.Time     `bson:"created_at" json:"created_at"`
	ReviewStatus string        `bson:"review_status" json:"review_status,omitempty"`
	Stage        string        `bson:"stage" json:"stage,omitempty"`
	RunStatus    string        `bson:"run_status" json:"run_status,omitempty"`
	// ManualRetryCount lets the UI disable the Retry button once
	// models.MaxManualLeadRetries is reached, instead of only finding out
	// after a 429. omitempty is fine here (unlike models.Lead's own
	// field): this is a read projection, never filtered on.
	ManualRetryCount int `bson:"manual_retry_count" json:"manual_retry_count,omitempty"`
}

// LeadListResult is ListLeadsForUser's return shape: the requested page of
// results plus the total count matching the filters (for pagination UI),
// computed in the same aggregation round trip via $facet — never a
// separate COUNT query, and never a per-row follow-up query.
type LeadListResult struct {
	Leads      []LeadListItem
	TotalCount int
}

// allowedReviewStatuses guards against passing an arbitrary string into
// the $match stage — the handler is expected to validate against this
// too, but this is the actual data-access boundary.
var allowedReviewStatuses = map[string]bool{
	models.ReviewStatusApproved: true,
	models.ReviewStatusRejected: true,
}

// ListLeadsForUser returns one page of a user's leads across every batch
// they own, each joined with its report's review status and its
// enrichment run's stage — via a single aggregation pipeline
// ($match → $lookup reports → $lookup enrichment_runs → $facet for
// {data, totalCount}), not one query per lead. UserID is denormalized
// directly onto Lead (see models/lead.go) so this $match never needs to
// join through Batch just to scope by owner.
func (r *MongoRepo) ListLeadsForUser(ctx context.Context, userID bson.ObjectID, f LeadListFilters) (*LeadListResult, error) {
	page, pageSize := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 20
	}

	match := bson.D{{Key: "user_id", Value: userID}}
	if f.Search != "" {
		// QuoteMeta escapes regex metacharacters so the search is always a
		// literal substring match — the caller is typing a company name,
		// not writing a regex, and an unescaped pattern is both a
		// correctness bug (e.g. "." matches any character) and a
		// ReDoS-style risk if a user ever supplies a pathological pattern.
		match = append(match, bson.E{Key: "company_name", Value: bson.D{
			{Key: "$regex", Value: regexp.QuoteMeta(f.Search)},
			{Key: "$options", Value: "i"},
		}})
	}

	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: match}},
		bson.D{{Key: "$lookup", Value: bson.D{
			{Key: "from", Value: "reports"},
			{Key: "localField", Value: "_id"},
			{Key: "foreignField", Value: "lead_id"},
			{Key: "as", Value: "report"},
		}}},
		bson.D{{Key: "$unwind", Value: bson.D{
			{Key: "path", Value: "$report"},
			{Key: "preserveNullAndEmptyArrays", Value: true},
		}}},
		bson.D{{Key: "$lookup", Value: bson.D{
			{Key: "from", Value: "enrichment_runs"},
			{Key: "localField", Value: "_id"},
			{Key: "foreignField", Value: "lead_id"},
			{Key: "as", Value: "run"},
		}}},
		bson.D{{Key: "$unwind", Value: bson.D{
			{Key: "path", Value: "$run"},
			{Key: "preserveNullAndEmptyArrays", Value: true},
		}}},
	}

	if f.HasReportOnly {
		// After $unwind with preserveNullAndEmptyArrays, a lead with no
		// matching report simply has no "report" field at all (not null) —
		// $exists is the correct check, not a $ne/$eq comparison.
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.D{
			{Key: "report", Value: bson.D{{Key: "$exists", Value: true}}},
		}}})
	}

	if f.ReviewStatus != "" && allowedReviewStatuses[f.ReviewStatus] {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.D{
			{Key: "report.review_status", Value: f.ReviewStatus},
		}}})
	}

	pipeline = append(pipeline, bson.D{{Key: "$project", Value: bson.D{
		{Key: "batch_id", Value: 1},
		{Key: "company_name", Value: 1},
		{Key: "website", Value: 1},
		{Key: "status", Value: 1},
		{Key: "created_at", Value: 1},
		{Key: "review_status", Value: "$report.review_status"},
		{Key: "stage", Value: "$run.stage"},
		{Key: "run_status", Value: "$run.status"},
		{Key: "manual_retry_count", Value: 1},
	}}})

	sortField, sortDir := f.SortField, f.SortDir
	if sortField == "" {
		sortField, sortDir = "created_at", -1
	}

	pipeline = append(pipeline, bson.D{{Key: "$facet", Value: bson.D{
		{Key: "data", Value: bson.A{
			bson.D{{Key: "$sort", Value: bson.D{{Key: sortField, Value: sortDir}}}},
			bson.D{{Key: "$skip", Value: (page - 1) * pageSize}},
			bson.D{{Key: "$limit", Value: pageSize}},
		}},
		{Key: "totalCount", Value: bson.A{
			bson.D{{Key: "$count", Value: "count"}},
		}},
	}}})

	cursor, err := r.leads.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate lead list: %w", err)
	}
	defer cursor.Close(ctx)

	var facetResult []struct {
		Data       []LeadListItem `bson:"data"`
		TotalCount []struct {
			Count int `bson:"count"`
		} `bson:"totalCount"`
	}
	if err := cursor.All(ctx, &facetResult); err != nil {
		return nil, fmt.Errorf("decode lead list: %w", err)
	}

	result := &LeadListResult{Leads: []LeadListItem{}}
	if len(facetResult) > 0 {
		result.Leads = facetResult[0].Data
		if len(facetResult[0].TotalCount) > 0 {
			result.TotalCount = facetResult[0].TotalCount[0].Count
		}
	}
	return result, nil
}

// LeadStats summarizes a user's leads for the dashboard's stats ribbon —
// computed via one aggregation ($facet, mirroring ListLeadsForUser) plus
// one CountDocuments against the separate dead_letter_leads collection
// (BlockedCount can't join into the same $facet, since it's a different
// collection — still exactly two aggregate-level queries total, never one
// per lead).
type LeadStats struct {
	TotalLeads   int `json:"total_leads"`
	Approved     int `json:"approved"`
	PendingCount int `json:"pending"`
	Blocked      int `json:"blocked"`
}

// GetLeadStats computes the dashboard stats ribbon's counts for userID.
func (r *MongoRepo) GetLeadStats(ctx context.Context, userID bson.ObjectID) (*LeadStats, error) {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.D{{Key: "user_id", Value: userID}}}},
		bson.D{{Key: "$lookup", Value: bson.D{
			{Key: "from", Value: "reports"},
			{Key: "localField", Value: "_id"},
			{Key: "foreignField", Value: "lead_id"},
			{Key: "as", Value: "report"},
		}}},
		bson.D{{Key: "$unwind", Value: bson.D{
			{Key: "path", Value: "$report"},
			{Key: "preserveNullAndEmptyArrays", Value: true},
		}}},
		bson.D{{Key: "$facet", Value: bson.D{
			{Key: "total", Value: bson.A{bson.D{{Key: "$count", Value: "count"}}}},
			{Key: "approved", Value: bson.A{
				bson.D{{Key: "$match", Value: bson.D{{Key: "report.review_status", Value: models.ReviewStatusApproved}}}},
				bson.D{{Key: "$count", Value: "count"}},
			}},
			{Key: "pending", Value: bson.A{
				bson.D{{Key: "$match", Value: bson.D{{Key: "report.review_status", Value: models.ReviewStatusPendingReview}}}},
				bson.D{{Key: "$count", Value: "count"}},
			}},
		}}},
	}

	cursor, err := r.leads.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate lead stats: %w", err)
	}
	defer cursor.Close(ctx)

	var facetResult []struct {
		Total []struct {
			Count int `bson:"count"`
		} `bson:"total"`
		Approved []struct {
			Count int `bson:"count"`
		} `bson:"approved"`
		Pending []struct {
			Count int `bson:"count"`
		} `bson:"pending"`
	}
	if err := cursor.All(ctx, &facetResult); err != nil {
		return nil, fmt.Errorf("decode lead stats: %w", err)
	}

	stats := &LeadStats{}
	if len(facetResult) > 0 {
		if len(facetResult[0].Total) > 0 {
			stats.TotalLeads = facetResult[0].Total[0].Count
		}
		if len(facetResult[0].Approved) > 0 {
			stats.Approved = facetResult[0].Approved[0].Count
		}
		if len(facetResult[0].Pending) > 0 {
			stats.PendingCount = facetResult[0].Pending[0].Count
		}
	}

	blocked, err := r.deadLetterLeads.CountDocuments(ctx, bson.D{{Key: "user_id", Value: userID}})
	if err != nil {
		return nil, fmt.Errorf("count dead letter leads: %w", err)
	}
	stats.Blocked = int(blocked)

	return stats, nil
}
