// Package handlers wires HTTP routes to the services layer.
package handlers

import (
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/config"
	"github.com/yogprajapati/truelead-backend/middleware"
	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/response"
	"github.com/yogprajapati/truelead-backend/services"
	"github.com/yogprajapati/truelead-backend/workflow"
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
	// resetLimiter is the per-IP throttle shared by forgotPassword and
	// resetPassword — a separate LoginLimiter instance from ipLoginLimiter,
	// since login and password-reset abuse shouldn't share one budget.
	resetLimiter *middleware.LoginLimiter
	mailQueue    *workflow.MailQueue
}

// NewAPI builds an API. repo must be a live, connected MongoRepo.
func NewAPI(repo *services.MongoRepo, enrichmentQueue *workflow.EnrichmentQueue, eventBroker *workflow.EventBroker, companyLookup *workflow.CompanyLookupService, mailQueue *workflow.MailQueue, uploadsDir string, maxUploadSizeMB int64, tokenService *services.TokenService, authCfg config.Auth, redisClient *redis.Client) *API {
	return &API{
		repo:            repo,
		enrichmentQueue: enrichmentQueue,
		eventBroker:     eventBroker,
		companyLookup:   companyLookup,
		mailQueue:       mailQueue,
		uploadsDir:      uploadsDir,
		maxUploadSizeMB: maxUploadSizeMB,
		tokenService:    tokenService,
		authCfg:         authCfg,
		redisClient:     redisClient,
		ipLoginLimiter:  middleware.NewLoginLimiter(20, services.LoginLockoutWindow),
		resetLimiter:    middleware.NewLoginLimiter(20, services.LoginLockoutWindow),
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
	auth.POST("/forgot-password", a.forgotPassword)
	auth.POST("/reset-password", a.resetPassword)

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
	protected.POST("/leads/:id/retry", a.retryLead)
	protected.DELETE("/leads/:id", a.deleteLead)

	protected.GET("/companies/lookup", a.lookupCompany)
	protected.GET("/companies/recent-searches", a.recentSearches)
}

func (a *API) health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// uploadBatch accepts a multipart lead sheet (.xlsx/.xls/.csv) under the
// "file" field, saves it to disk only long enough to parse it, streams it
// into leads in bounded chunks (see services.ParseUploadedFileStreaming —
// the whole file is never held in memory at once), and persists the batch
// + leads to MongoDB. The on-disk copy is deleted once the whole operation
// succeeds — nothing in this codebase ever reads it back afterward, so
// keeping it around forever would only accumulate disk usage and a second
// copy of lead data (names, contacts, GST numbers) with no upside. It's
// deliberately left in place if anything fails partway, since at that
// point it's the only way to inspect exactly what was uploaded. Guarded by
// middleware.Idempotency upstream, so a retried request with the same
// X-Idempotency-Key never reaches here twice.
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
	// Closed explicitly here, not left to the deferred close at function
	// exit — parsing is fully done at this point, and the later os.Remove
	// needs the handle already released. On Windows in particular, a file
	// still open elsewhere in-process can't be deleted at all (unlike
	// POSIX, where an unlink on an open file just succeeds). The deferred
	// Close above still fires on every early-return path above this line;
	// closing an already-closed *os.File here is a harmless no-op error
	// that's discarded the same way every other deferred Close in this
	// codebase discards it.
	_ = parseFile.Close()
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

	// Every step above succeeded — the parsed leads are durably in Mongo,
	// so the on-disk copy has served its only purpose (letting parsing
	// happen) and can go. A failure to delete it doesn't get reported to
	// the caller: the upload itself genuinely succeeded, and a stray file
	// isn't worth turning that into an error response over.
	if err := os.Remove(storedPath); err != nil {
		log.Printf("upload batch %s: remove stored upload %s: %v", batch.ID.Hex(), storedPath, err)
	}

	response.SendSuccess(c, gin.H{
		"batch_id":        batch.ID.Hex(),
		"total_leads":     batch.TotalLeads,
		"duplicate_count": batch.DuplicateCount,
		"warnings":        batch.Warnings,
	}, status)
}

// saveUpload writes the incoming file to uploadsDir under a timestamped
// name — a working copy on disk so services.ParseUploadedFileStreaming can
// read it via a normal *os.File, not a permanent copy (see uploadBatch,
// which removes it once parsing and persistence both succeed).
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
