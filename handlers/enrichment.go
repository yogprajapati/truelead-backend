package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/yogprajapati/sales-agentic/models"
	"github.com/yogprajapati/sales-agentic/response"
)

// startBatch kicks off background enrichment for every lead in a batch by
// enqueueing one Asynq task per lead (see workflow.EnrichmentQueue).
// Enrichment runs asynchronously; callers should poll leadStatus.
func (a *API) startBatch(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	batchID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid batch id", http.StatusBadRequest)
		return
	}

	ctx := c.Request.Context()
	batch, err := a.repo.GetBatch(ctx, batchID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		response.ThrowError(c, "batch not found", http.StatusNotFound)
		return
	}
	if err != nil {
		response.ThrowError(c, "failed to load batch", http.StatusInternalServerError)
		return
	}
	if batch.UserID != userID {
		// Mongo's _id lookup alone doesn't enforce ownership — a batch
		// existing is not the same as it belonging to the caller.
		response.ThrowError(c, "batch does not belong to the authenticated user", http.StatusForbidden)
		return
	}
	if batch.Status != models.BatchStatusUploaded {
		response.ThrowError(c, "batch has already been started", http.StatusConflict)
		return
	}

	leads, err := a.repo.ListLeadsByBatch(ctx, batchID)
	if err != nil {
		response.ThrowError(c, "failed to load leads", http.StatusInternalServerError)
		return
	}
	if len(leads) == 0 {
		response.ThrowError(c, "batch has no leads to enrich", http.StatusBadRequest)
		return
	}

	user, err := a.repo.GetUserByID(ctx, userID)
	if err != nil {
		response.ThrowError(c, "failed to load company profile", http.StatusInternalServerError)
		return
	}
	companyProfile := companyProfileText(user)

	if err := a.repo.UpdateBatchStatus(ctx, batchID, models.BatchStatusEnriching); err != nil {
		response.ThrowError(c, "failed to update batch status", http.StatusInternalServerError)
		return
	}

	if err := a.enrichmentQueue.EnqueueBatch(leads, userID, companyProfile); err != nil {
		response.ThrowError(c, "failed to enqueue leads for enrichment", http.StatusInternalServerError)
		return
	}

	response.SendSuccess(c, gin.H{
		"batch_id":   batchID.Hex(),
		"lead_count": len(leads),
		"status":     models.BatchStatusEnriching,
	}, http.StatusAccepted)
}

// companyProfileText formats the authenticated user's own company details
// (already collected at registration — see models.User) into the single
// text block RecommendationAgent expects at the start of a lead's seed
// prompt, replacing the old global OUR_COMPANY_PROFILE env var with the
// actual logged-in company's profile.
func companyProfileText(user *models.User) string {
	var b strings.Builder
	if user.Sector != "" {
		fmt.Fprintf(&b, "Sector: %s. ", user.Sector)
	}
	if user.CompanyOverview != "" {
		fmt.Fprintf(&b, "%s", user.CompanyOverview)
	}
	if user.Website != "" {
		fmt.Fprintf(&b, " Website: %s.", user.Website)
	}
	return strings.TrimSpace(b.String())
}

// batchLeadSummary is one lead's entry in the listBatchLeads response,
// joining Lead.Status with its EnrichmentRun (if one exists yet).
type batchLeadSummary struct {
	LeadID      string `json:"lead_id"`
	CompanyName string `json:"company_name"`
	Status      string `json:"status"`
	Stage       string `json:"stage,omitempty"`
	RunStatus   string `json:"run_status,omitempty"`
	Error       string `json:"error,omitempty"`
}

// listBatchLeads returns every lead in a batch with its status, joined
// against enrichment run progress — a single call a UI can poll instead of
// hitting leadStatus once per lead in the batch.
func (a *API) listBatchLeads(c *gin.Context) {
	batchID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid batch id", http.StatusBadRequest)
		return
	}

	ctx := c.Request.Context()
	batch, err := a.repo.GetBatch(ctx, batchID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		response.ThrowError(c, "batch not found", http.StatusNotFound)
		return
	}
	if err != nil {
		response.ThrowError(c, "failed to load batch", http.StatusInternalServerError)
		return
	}

	leads, err := a.repo.ListLeadsByBatch(ctx, batchID)
	if err != nil {
		response.ThrowError(c, "failed to load leads", http.StatusInternalServerError)
		return
	}
	runs, err := a.repo.ListEnrichmentRunsByBatch(ctx, batchID)
	if err != nil {
		response.ThrowError(c, "failed to load enrichment runs", http.StatusInternalServerError)
		return
	}
	runByLead := make(map[bson.ObjectID]models.EnrichmentRun, len(runs))
	for _, run := range runs {
		runByLead[run.LeadID] = run
	}

	summaries := make([]batchLeadSummary, len(leads))
	for i, lead := range leads {
		summary := batchLeadSummary{
			LeadID:      lead.ID.Hex(),
			CompanyName: lead.CompanyName,
			Status:      lead.Status,
		}
		if run, ok := runByLead[lead.ID]; ok {
			summary.Stage = run.Stage
			summary.RunStatus = run.Status
			summary.Error = run.Error
		}
		summaries[i] = summary
	}

	response.SendSuccess(c, gin.H{
		"batch_id":     batchID.Hex(),
		"batch_status": batch.Status,
		"leads":        summaries,
	}, http.StatusOK)
}

// leadStatus reports a lead's coarse status plus the fine-grained pipeline
// stage/error from its EnrichmentRun, if one exists yet.
func (a *API) leadStatus(c *gin.Context) {
	leadID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid lead id", http.StatusBadRequest)
		return
	}

	ctx := c.Request.Context()
	lead, err := a.repo.GetLeadByID(ctx, leadID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		response.ThrowError(c, "lead not found", http.StatusNotFound)
		return
	}
	if err != nil {
		response.ThrowError(c, "failed to load lead", http.StatusInternalServerError)
		return
	}

	resp := gin.H{
		"lead_id": leadID.Hex(),
		"status":  lead.Status,
	}
	if run, err := a.repo.GetEnrichmentRun(ctx, leadID); err == nil && run != nil {
		resp["stage"] = run.Stage
		resp["run_status"] = run.Status
		if run.Error != "" {
			resp["error"] = run.Error
		}
	}
	response.SendSuccess(c, resp, http.StatusOK)
}

// leadResearchData returns a lead's Agent 1 (public web research) output.
func (a *API) leadResearchData(c *gin.Context) {
	leadID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid lead id", http.StatusBadRequest)
		return
	}

	data, err := a.repo.GetResearchDataByLeadID(c.Request.Context(), leadID)
	if err != nil {
		response.ThrowError(c, "failed to load research data", http.StatusInternalServerError)
		return
	}
	if data == nil {
		response.ThrowError(c, "research data not found (lead may not be enriched yet)", http.StatusNotFound)
		return
	}
	response.SendSuccess(c, data, http.StatusOK)
}

// leadFinancialData returns a lead's Agent 2 (GST-linked financial) output.
func (a *API) leadFinancialData(c *gin.Context) {
	leadID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid lead id", http.StatusBadRequest)
		return
	}

	data, err := a.repo.GetFinancialDataByLeadID(c.Request.Context(), leadID)
	if err != nil {
		response.ThrowError(c, "failed to load financial data", http.StatusInternalServerError)
		return
	}
	if data == nil {
		response.ThrowError(c, "financial data not found (lead may not be enriched yet)", http.StatusNotFound)
		return
	}
	response.SendSuccess(c, data, http.StatusOK)
}

// leadReport returns a lead's generated report.
func (a *API) leadReport(c *gin.Context) {
	leadID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid lead id", http.StatusBadRequest)
		return
	}

	report, err := a.repo.GetReportByLeadID(c.Request.Context(), leadID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		response.ThrowError(c, "report not found (lead may not be enriched yet)", http.StatusNotFound)
		return
	}
	if err != nil {
		response.ThrowError(c, "failed to load report", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, report, http.StatusOK)
}

// reviewRequest is the body for POST /leads/:id/review.
type reviewRequest struct {
	Action           string `json:"action" binding:"required,oneof=approve reject"`
	EditedEmailDraft string `json:"edited_email_draft"`
}

// reviewLead records a human's approve/reject decision on a lead's report,
// optionally overwriting the email draft. This is a plain Mongo update —
// the enrichment graph has already run to completion by this point, there
// is no paused graph/runner to resume. Only ever applies once: a report
// that's already approved or rejected can't be re-decided by a repeated or
// replayed call (see UpdateReportReviewStatus's atomic pending_review
// guard) — the frontend also hides the Approve/Reject controls once a
// report is decided, but that's a UX nicety, not the actual guarantee.
func (a *API) reviewLead(c *gin.Context) {
	leadID, err := bson.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		response.ThrowError(c, "invalid lead id", http.StatusBadRequest)
		return
	}

	var req reviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ThrowError(c, "action must be \"approve\" or \"reject\"", http.StatusBadRequest)
		return
	}

	status := models.ReviewStatusApproved
	if req.Action == "reject" {
		status = models.ReviewStatusRejected
	}

	applied, err := a.repo.UpdateReportReviewStatus(c.Request.Context(), leadID, status, req.EditedEmailDraft)
	if err != nil {
		response.ThrowError(c, "failed to update review status", http.StatusInternalServerError)
		return
	}
	if !applied {
		response.ThrowError(c, "this lead has already been reviewed", http.StatusConflict)
		return
	}

	response.SendSuccess(c, gin.H{
		"lead_id":       leadID.Hex(),
		"review_status": status,
	}, http.StatusOK)
}
