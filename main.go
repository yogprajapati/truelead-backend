// Command sales-agentic runs the lead enrichment API server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/gin-gonic/gin"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"

	"github.com/yogprajapati/truelead-backend/config"
	"github.com/yogprajapati/truelead-backend/handlers"
	"github.com/yogprajapati/truelead-backend/llm"
	"github.com/yogprajapati/truelead-backend/middleware"
	"github.com/yogprajapati/truelead-backend/scraper"
	"github.com/yogprajapati/truelead-backend/services"
	"github.com/yogprajapati/truelead-backend/tools"
	"github.com/yogprajapati/truelead-backend/workflow"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	ctx := context.Background()
	repo, err := services.NewMongoRepo(ctx, cfg.Mongo)
	if err != nil {
		log.Fatalf("mongo: %v", err)
	}

	if err := os.MkdirAll(cfg.Files.UploadsDir, 0o755); err != nil {
		log.Fatalf("create uploads dir: %v", err)
	}
	if err := os.MkdirAll(cfg.Files.ReportsDir, 0o755); err != nil {
		log.Fatalf("create reports dir: %v", err)
	}
	if err := repo.EnsureSearchCacheTTL(ctx, cfg.SerpApi.CacheTTL); err != nil {
		log.Fatalf("search cache ttl index: %v", err)
	}

	redisClient, err := services.NewRedisClient(ctx, cfg.Redis)
	if err != nil {
		log.Fatalf("redis: %v", err)
	}

	// Constructed here to validate Gemini API configuration/connectivity at
	// startup, consistent with the fail-fast Mongo check above. RPM values
	// reflect the Gemini free tier's per-model requests-per-minute cap as of
	// this writing — reconfirm at https://aistudio.google.com/rate-limit if
	// agents start seeing repeated 429s despite the built-in retry/backoff.
	flashLiteModel, err := llm.NewGeminiModel(ctx, cfg.Gemini, cfg.Gemini.ModelFlashLite, 15)
	if err != nil {
		log.Fatalf("gemini model (flash-lite): %v", err)
	}
	flashModel, err := llm.NewGeminiModel(ctx, cfg.Gemini, cfg.Gemini.ModelFlash, 10)
	if err != nil {
		log.Fatalf("gemini model (flash): %v", err)
	}
	log.Printf("gemini models ready: flash-lite=%s flash=%s", flashLiteModel.Name(), flashModel.Name())

	searchTool, err := tools.NewSearchTool(cfg.SerpApi, repo)
	if err != nil {
		log.Fatalf("search tool: %v", err)
	}
	searchADKTool, err := searchTool.Tool()
	if err != nil {
		log.Fatalf("search adk tool: %v", err)
	}

	graphAgent, err := buildEnrichmentGraph(cfg, repo, searchTool, searchADKTool, flashLiteModel, flashModel)
	if err != nil {
		log.Fatalf("enrichment graph: %v", err)
	}
	log.Printf("enrichment graph ready: %s", graphAgent.Name())

	enrichmentService, err := workflow.NewEnrichmentService(repo, graphAgent)
	if err != nil {
		log.Fatalf("enrichment service: %v", err)
	}

	eventBroker := workflow.NewEventBroker()
	enrichmentQueue := workflow.NewEnrichmentQueue(redisClient, repo, enrichmentService, eventBroker, cfg.MaxConcurrentEnrichments)

	// MailQueue reuses enrichmentQueue's Redis-backed Asynq server for its
	// worker pool (RegisterHandler must run before Start) rather than
	// standing up a second one for this one lightweight task type — see
	// workflow/mail_queue.go's doc comment.
	mailQueue := workflow.NewMailQueue(redisClient, services.NewSMTPMailer(cfg.SMTP))
	enrichmentQueue.RegisterHandler(workflow.TaskTypeSendPasswordResetEmail, mailQueue.ProcessSendResetEmail)

	if err := enrichmentQueue.Start(); err != nil {
		log.Fatalf("enrichment queue: %v", err)
	}

	companyLookup, err := workflow.NewCompanyLookupService(repo, searchTool, searchADKTool, flashLiteModel, flashModel)
	if err != nil {
		log.Fatalf("company lookup service: %v", err)
	}

	tokenService := services.NewTokenService(cfg.Auth)

	api := handlers.NewAPI(repo, enrichmentQueue, eventBroker, companyLookup, mailQueue, cfg.Files.UploadsDir, cfg.Files.MaxUploadSizeMB, tokenService, cfg.Auth, redisClient)
	router := gin.Default()
	// Without this, Gin trusts X-Forwarded-For/X-Real-IP from any peer,
	// letting a client spoof its own c.ClientIP() — which the login
	// handler's per-IP throttle relies on being the real socket address.
	if err := router.SetTrustedProxies(nil); err != nil {
		log.Fatalf("set trusted proxies: %v", err)
	}
	router.Use(middleware.CORS(cfg.Auth.FrontendOrigin))
	api.RegisterRoutes(router)

	srv := &http.Server{
		Addr:    ":" + cfg.Server.Port,
		Handler: router,
	}

	go func() {
		log.Printf("listening on %s", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-stopCtx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()

	// Drain in-flight HTTP requests before stopping the enrichment queue,
	// and stop the queue before closing Mongo/Redis — each later step
	// assumes the one before it can no longer produce new writes. Unlike
	// the old in-process worker pool, any task still queued (not yet
	// picked up) is left safely in Redis for the next process to resume,
	// so this shutdown only needs to wait for in-flight tasks.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("server shutdown: %v", err)
	}
	enrichmentQueue.Shutdown()
	if err := repo.Close(shutdownCtx); err != nil {
		log.Printf("mongo close: %v", err)
	}
	if err := redisClient.Close(); err != nil {
		log.Printf("redis close: %v", err)
	}
	log.Println("shutdown complete")
}

// buildEnrichmentGraph wires the GST/scrape tools, the four agents, and the
// enrichment graph together. It fails fast at startup, same as Mongo and the
// Gemini models above. searchTool/searchADKTool are built once in main and
// shared with the CompanyLookupService, rather than each constructing its
// own SerpApi client.
func buildEnrichmentGraph(cfg *config.Config, repo *services.MongoRepo, searchTool *tools.SearchTool, searchADKTool tool.Tool, flashLiteModel, flashModel model.LLM) (agent.Agent, error) {
	scrapeADKTool, err := scraper.NewScraper(cfg.Scraper).Tool()
	if err != nil {
		return nil, fmt.Errorf("scrape adk tool: %w", err)
	}

	gstADKTool, err := tools.NewGSTTool(searchTool, flashLiteModel).Tool()
	if err != nil {
		return nil, fmt.Errorf("gst adk tool: %w", err)
	}

	researchAgent, err := workflow.NewResearchAgent(flashLiteModel, searchADKTool, scrapeADKTool)
	if err != nil {
		return nil, fmt.Errorf("research agent: %w", err)
	}
	financialAgent, err := workflow.NewFinancialAgent(flashLiteModel, gstADKTool)
	if err != nil {
		return nil, fmt.Errorf("financial agent: %w", err)
	}
	reportAgent, err := workflow.NewReportAgent(flashModel)
	if err != nil {
		return nil, fmt.Errorf("report agent: %w", err)
	}
	recommendationAgent, err := workflow.NewRecommendationAgent(flashModel)
	if err != nil {
		return nil, fmt.Errorf("recommendation agent: %w", err)
	}

	return workflow.NewEnrichmentGraph(researchAgent, financialAgent, reportAgent, recommendationAgent, repo)
}
