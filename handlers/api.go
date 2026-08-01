// Package handlers wires HTTP routes to the services layer.
package handlers

import (
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/sales-agentic/config"
	"github.com/yogprajapati/sales-agentic/middleware"
	"github.com/yogprajapati/sales-agentic/models"
	"github.com/yogprajapati/sales-agentic/response"
	"github.com/yogprajapati/sales-agentic/services"
	"github.com/yogprajapati/sales-agentic/workflow"
)

// API holds the dependencies HTTP handlers need.
type API struct {
	repo            *services.MongoRepo
	enrichmentQueue *workflow.EnrichmentQueue
	eventBroker     *workflow.EventBroker
	companyLookup   *workflow.CompanyLookupService
	uploadsDir      string
	maxUploadSizeMB int64
	tokenService    *services.TokenService
	authCfg         config.Auth
	redisClient     *redis.Client
	// ipLoginLimiter is the secondary, IP-only login throttle — the
	// primary per-account lockout lives in MongoDB (see
	// services.RecordLoginFailure), not here. See middleware.LoginLimiter
	// and handlers/auth.go's login() for the full two-layer rationale.
	ipLoginLimiter *middleware.LoginLimiter
}

// NewAPI builds an API. repo must be a live, connected MongoRepo.
func NewAPI(repo *services.MongoRepo, enrichmentQueue *workflow.EnrichmentQueue, eventBroker *workflow.EventBroker, companyLookup *workflow.CompanyLookupService, uploadsDir string, maxUploadSizeMB int64, tokenService *services.TokenService, authCfg config.Auth, redisClient *redis.Client) *API {
	return &API{
		repo:            repo,
		enrichmentQueue: enrichmentQueue,
		eventBroker:     eventBroker,
		companyLookup:   companyLookup,
		uploadsDir:      uploadsDir,
		maxUploadSizeMB: maxUploadSizeMB,
		tokenService:    tokenService,
		authCfg:         authCfg,
		redisClient:     redisClient,
		ipLoginLimiter:  middleware.NewLoginLimiter(20, services.LoginLockoutWindow),
	}
}

// RegisterRoutes attaches this API's routes to the given Gin engine.
func (a *API) RegisterRoutes(r *gin.Engine) {
	r.MaxMultipartMemory = a.maxUploadSizeMB << 20 // MB to bytes
	r.GET("/healthz", a.health)

	v1 := r.Group("/api/v1")

	auth := v1.Group("/auth")
	auth.POST("/register", a.register)
	auth.POST("/login", a.login)
	auth.POST("/refresh", a.refresh)

	protectedAuth := auth.Group("")
	protectedAuth.Use(middleware.RequireAuth(a.tokenService))
	protectedAuth.POST("/logout", a.logout)
	protectedAuth.GET("/me", a.me)
	protectedAuth.PATCH("/profile", a.updateProfile)

	// Batches/leads/events require an authenticated caller — every batch
	// is owned by the user who uploaded it (see uploadBatch/startBatch),
	// where previously any caller could reach any batch/lead unauthenticated.
	protected := v1.Group("")
	protected.Use(middleware.RequireAuth(a.tokenService))

	// Minting a ticket requires the normal bearer token above; the SSE
	// stream itself is registered separately, unprotected by
	// RequireAuth, since EventSource can't send one — it authenticates via
	// that one-time ticket instead (see handlers/events.go).
	protected.POST("/events/ticket", a.eventsTicket)
	v1.GET("/events", a.streamEvents)

	protected.POST("/batches/upload", middleware.Idempotency(a.redisClient), a.uploadBatch)
	protected.POST("/batches/:id/start", a.startBatch)
	protected.GET("/batches/:id/leads", a.listBatchLeads)
	protected.GET("/leads", a.listLeads)
	protected.GET("/leads/stats", a.leadStats)
	protected.GET("/leads/:id/status", a.leadStatus)
	protected.GET("/leads/:id/research-data", a.leadResearchData)
	protected.GET("/leads/:id/financial-data", a.leadFinancialData)
	protected.GET("/leads/:id/report", a.leadReport)
	protected.POST("/leads/:id/review", a.reviewLead)

	protected.GET("/companies/lookup", a.lookupCompany)
	protected.GET("/companies/recent-searches", a.recentSearches)
}

func (a *API) health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// uploadBatch accepts a multipart lead sheet (.xlsx/.xls/.csv) under the
// "file" field, saves it to disk for audit purposes, streams it into
// leads in bounded chunks (see services.ParseUploadedFileStreaming — the
// whole file is never held in memory at once), and persists the batch +
// leads to MongoDB. Guarded by middleware.Idempotency upstream, so a
// retried request with the same X-Idempotency-Key never reaches here
// twice.
func (a *API) uploadBatch(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	fileHeader, err := c.FormFile("file")
	if err != nil {
		response.ThrowError(c, "a file is required in multipart field \"file\"", http.StatusBadRequest)
		return
	}

	maxBytes := a.maxUploadSizeMB << 20
	if fileHeader.Size > maxBytes {
		response.ThrowError(c, fmt.Sprintf("file exceeds max size of %dMB", a.maxUploadSizeMB), http.StatusBadRequest)
		return
	}

	storedPath, err := a.saveUpload(fileHeader)
	if err != nil {
		response.ThrowError(c, "failed to save uploaded file", http.StatusInternalServerError)
		return
	}

	parseFile, err := os.Open(storedPath)
	if err != nil {
		response.ThrowError(c, "failed to reopen uploaded file for parsing", http.StatusInternalServerError)
		return
	}
	defer parseFile.Close()

	batch := &models.Batch{
		UserID:           userID,
		OriginalFilename: fileHeader.Filename,
		StoredPath:       storedPath,
		UploadedAt:       time.Now().UTC(),
		Status:           models.BatchStatusUploaded,
	}
	ctx := c.Request.Context()
	if err := a.repo.InsertBatch(ctx, batch); err != nil {
		response.ThrowError(c, "failed to save batch", http.StatusInternalServerError)
		return
	}

	result, err := services.ParseUploadedFileStreaming(fileHeader.Filename, parseFile, func(chunk []models.Lead) error {
		for i := range chunk {
			chunk[i].BatchID = batch.ID
			chunk[i].UserID = userID
		}
		return a.repo.InsertLeadsBulk(ctx, chunk)
	})
	if err != nil {
		response.ThrowError(c, err.Error(), http.StatusBadRequest)
		return
	}

	batch.TotalLeads = result.TotalLeads
	batch.DuplicateCount = result.DuplicateCount
	batch.Warnings = result.Warnings
	if err := a.repo.UpdateBatchParseResult(ctx, batch.ID, batch.TotalLeads, batch.DuplicateCount, batch.Warnings); err != nil {
		response.ThrowError(c, "batch saved but its lead count failed to save", http.StatusInternalServerError)
		return
	}

	// A file that uploads and parses fine but yields zero usable leads is
	// still a successful upload, not an error — the batch record and its
	// warnings tell the caller why there's nothing to enrich.
	status := http.StatusCreated
	if batch.TotalLeads == 0 {
		status = http.StatusOK
	}

	response.SendSuccess(c, gin.H{
		"batch_id":        batch.ID.Hex(),
		"total_leads":     batch.TotalLeads,
		"duplicate_count": batch.DuplicateCount,
		"warnings":        batch.Warnings,
	}, status)
}

// saveUpload writes the incoming file to uploadsDir under a timestamped
// name, so the original upload is preserved for audit even after parsing.
func (a *API) saveUpload(fileHeader *multipart.FileHeader) (string, error) {
	src, err := fileHeader.Open()
	if err != nil {
		return "", fmt.Errorf("open uploaded file: %w", err)
	}
	defer src.Close()

	storedName := fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(fileHeader.Filename))
	storedPath := filepath.Join(a.uploadsDir, storedName)

	dst, err := os.Create(storedPath)
	if err != nil {
		return "", fmt.Errorf("create destination file: %w", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return "", fmt.Errorf("copy uploaded file: %w", err)
	}
	return storedPath, nil
}
