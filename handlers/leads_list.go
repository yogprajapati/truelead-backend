package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/response"
	"github.com/yogprajapati/truelead-backend/services"
)

// sortFieldAllowList maps a client-facing sort key to the literal Mongo
// field name ListLeadsForUser's $sort stage trusts as-is — never pass a
// raw query-param string into that pipeline directly.
var sortFieldAllowList = map[string]string{
	"company_name": "company_name",
	"created_at":   "created_at",
	"status":       "status",
}

// reviewStatusAllowList mirrors the UI's status filter — deliberately just
// "All" (empty/absent), "Approved", "Rejected", per this phase's spec;
// "pending" leads still show up under "All" and in the stats ribbon, but
// aren't a dedicated filter tab.
var reviewStatusAllowList = map[string]string{
	"approved": models.ReviewStatusApproved,
	"rejected": models.ReviewStatusRejected,
}

// listLeads returns one page of the authenticated user's leads across
// every batch they own, with full-text company-name search, a review
// status filter, and sorting — backed by a single aggregation (see
// services.ListLeadsForUser) rather than one query per lead.
func (a *API) listLeads(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	filters := services.LeadListFilters{
		Search:        c.Query("search"),
		ReviewStatus:  reviewStatusAllowList[c.Query("status")],
		HasReportOnly: c.Query("hasReport") == "true",
		SortField:     sortFieldAllowList[c.Query("sortBy")],
		SortDir:       1,
		Page:          queryInt(c, "page", 1),
		PageSize:      queryInt(c, "pageSize", 20),
	}
	if c.Query("sortDir") == "desc" {
		filters.SortDir = -1
	}

	result, err := a.repo.ListLeadsForUser(c.Request.Context(), userID, filters)
	if err != nil {
		response.ThrowError(c, "failed to load leads", http.StatusInternalServerError)
		return
	}

	response.SendSuccess(c, gin.H{
		"leads":       result.Leads,
		"total_count": result.TotalCount,
		"page":        filters.Page,
		"page_size":   filters.PageSize,
	}, http.StatusOK)
}

// leadStats returns the dashboard's stats-ribbon counts for the
// authenticated user (see services.GetLeadStats).
func (a *API) leadStats(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	stats, err := a.repo.GetLeadStats(c.Request.Context(), userID)
	if err != nil {
		response.ThrowError(c, "failed to load lead stats", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, stats, http.StatusOK)
}

// queryInt reads an int query param, falling back to fallback if it's
// absent or unparsable (never a 400 for this — a malformed page/pageSize
// just falls back to a sane default rather than blocking the request).
func queryInt(c *gin.Context, key string, fallback int) int {
	v := c.Query(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}
