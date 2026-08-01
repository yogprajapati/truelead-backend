// Package config loads application configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Server holds HTTP server settings.
type Server struct {
	Port            string
	ShutdownTimeout time.Duration
}

// Mongo holds MongoDB connection settings.
type Mongo struct {
	URI            string
	DBName         string
	ConnectTimeout time.Duration
}

// Azure holds Azure OpenAI connection settings.
type Azure struct {
	Endpoint        string
	APIKey          string
	APIVersion      string
	DeploymentMini  string // gpt-4o-mini, used by most agents
	DeploymentGPT4o string // gpt-4o, used for final report/email
	RequestTimeout  time.Duration
}

// Files holds file storage settings.
type Files struct {
	UploadsDir      string
	ReportsDir      string
	MaxUploadSizeMB int64
}

// SerpApi holds settings for the SerpApi search grounding provider used by
// the research and GST-lookup tools.
type SerpApi struct {
	APIKey   string
	CacheTTL time.Duration // how long cached search results stay valid
}

// Scraper holds settings for the Colly-based company website scraper.
type Scraper struct {
	RequestTimeout time.Duration
	UserAgent      string
	RequestDelay   time.Duration // politeness delay between requests to the same site
}

// Redis holds connection settings for the idempotency guard and the
// Asynq-backed enrichment task queue (see services/redis_client.go and
// workflow/task_queue.go) — both share one client.
type Redis struct {
	Addr     string
	Password string
	DB       int
	// TLSEnabled must be true for managed providers that only expose a
	// TLS-terminated endpoint (e.g. Upstash) — a plain-TCP connection
	// attempt against one of those fails outright, unlike a self-hosted/
	// local Redis where TLS is normally off.
	TLSEnabled bool
}

// Auth holds JWT signing/cookie settings for the authentication system.
type Auth struct {
	JWTAccessSecret  string
	JWTRefreshSecret string // HMAC pepper used to hash opaque refresh tokens
	AccessTTL        time.Duration
	RefreshTTL       time.Duration
	CookieDomain     string
	CookieSecure     bool
	FrontendOrigin   string
}

// Config is the aggregated application configuration.
type Config struct {
	Server  Server
	Mongo   Mongo
	Azure   Azure
	Files   Files
	SerpApi SerpApi
	Scraper Scraper
	Auth    Auth
	Redis   Redis

	// MaxConcurrentEnrichments bounds how many leads' enrichment graphs run
	// at once, so a large batch doesn't fire unbounded concurrent SerpApi
	// and LLM calls. Enforced via Asynq's Config.Concurrency (see
	// workflow/task_queue.go), not an in-process semaphore.
	MaxConcurrentEnrichments int
}

// Load reads configuration from environment variables (and a best-effort
// .env file, if present) and validates that all required values are set.
// It returns a single aggregated error listing every missing required
// variable, rather than failing on the first one.
func Load() (*Config, error) {
	_ = godotenv.Load() // .env is optional; ignore a missing file

	var missing []string
	requireEnv := func(key string) string {
		v := os.Getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}

	cfg := &Config{
		Server: Server{
			// PORT takes priority over SERVER_PORT: managed platforms like
			// Render assign this dynamically and expect the app to bind to
			// whatever value they inject, regardless of any other port
			// config — SERVER_PORT remains the explicit override for local
			// dev / self-hosting, where PORT is normally unset.
			Port:            getEnv("PORT", getEnv("SERVER_PORT", "8080")),
			ShutdownTimeout: getEnvDuration("SERVER_SHUTDOWN_TIMEOUT", 10*time.Second),
		},
		Mongo: Mongo{
			URI:            requireEnv("MONGO_URI"),
			DBName:         getEnv("MONGO_DB_NAME", "sales_agentic"),
			ConnectTimeout: getEnvDuration("MONGO_CONNECT_TIMEOUT", 10*time.Second),
		},
		Azure: Azure{
			Endpoint:        requireEnv("AZURE_OPENAI_ENDPOINT"),
			APIKey:          requireEnv("AZURE_OPENAI_API_KEY"),
			APIVersion:      getEnv("AZURE_OPENAI_API_VERSION", "2024-10-21"),
			DeploymentMini:  requireEnv("AZURE_OPENAI_DEPLOYMENT_MINI"),
			DeploymentGPT4o: requireEnv("AZURE_OPENAI_DEPLOYMENT_GPT4O"),
			RequestTimeout:  getEnvDuration("AZURE_OPENAI_REQUEST_TIMEOUT", 60*time.Second),
		},
		Files: Files{
			UploadsDir:      getEnv("UPLOADS_DIR", "uploads"),
			ReportsDir:      getEnv("REPORTS_DIR", "reports"),
			MaxUploadSizeMB: getEnvInt64("MAX_UPLOAD_SIZE_MB", 20),
		},
		SerpApi: SerpApi{
			APIKey:   requireEnv("SERPAPI_API_KEY"),
			CacheTTL: getEnvDuration("SERPAPI_CACHE_TTL", 720*time.Hour),
		},
		Scraper: Scraper{
			RequestTimeout: getEnvDuration("SCRAPER_REQUEST_TIMEOUT", 15*time.Second),
			UserAgent:      getEnv("SCRAPER_USER_AGENT", "sales-agentic-research-bot/1.0"),
			RequestDelay:   getEnvDuration("SCRAPER_REQUEST_DELAY", 1*time.Second),
		},
		Auth: Auth{
			JWTAccessSecret:  requireEnv("JWT_ACCESS_SECRET"),
			JWTRefreshSecret: requireEnv("JWT_REFRESH_SECRET"),
			AccessTTL:        getEnvDuration("JWT_ACCESS_TTL", 15*time.Minute),
			RefreshTTL:       getEnvDuration("JWT_REFRESH_TTL", 168*time.Hour),
			CookieDomain:     getEnv("COOKIE_DOMAIN", "localhost"),
			CookieSecure:     getEnvBool("COOKIE_SECURE", false),
			FrontendOrigin:   getEnv("FRONTEND_ORIGIN", "http://localhost:3000"),
		},
		Redis: Redis{
			Addr:       getEnv("REDIS_ADDR", "localhost:6379"),
			Password:   os.Getenv("REDIS_PASSWORD"),
			DB:         int(getEnvInt64("REDIS_DB", 0)),
			TLSEnabled: getEnvBool("REDIS_TLS_ENABLED", false),
		},
		MaxConcurrentEnrichments: int(getEnvInt64("MAX_CONCURRENT_ENRICHMENTS", 5)),
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

func getEnvInt64(key string, fallback int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}
