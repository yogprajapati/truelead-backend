package handlers

import (
	"log"
	"net/http"

	"github.com/gin-gonic/gin"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/response"
)

// lookupCompany handles GET /api/v1/companies/lookup?q=... — the
// cache-first hybrid company lookup (see
// workflow.CompanyLookupService.Lookup). c.Request.Context() is passed
// straight through, so a client disconnecting mid-request cancels the
// in-flight search/LLM calls rather than letting them run to completion
// for nobody — no separate cancellation plumbing needed here.
func (a *API) lookupCompany(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	query := c.Query("q")
	if query == "" {
		response.ThrowError(c, "query parameter \"q\" is required", http.StatusBadRequest)
		return
	}

	doc, err := a.companyLookup.Lookup(c.Request.Context(), query, userID)
	if err != nil {
		log.Printf("company lookup for %q: %v", query, err)
		response.ThrowError(c, "failed to look up this company right now", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, doc, http.StatusOK)
}

// recentSearches handles GET /api/v1/companies/recent-searches — the
// authenticated user's own recent lookup history for the dashboard's
// "Recent Searches" row.
func (a *API) recentSearches(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	searches, err := a.repo.ListRecentSearches(c.Request.Context(), userID)
	if err != nil {
		response.ThrowError(c, "failed to load recent searches", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, gin.H{"searches": searches}, http.StatusOK)
}
