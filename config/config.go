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

// Gemini holds Gemini API (Google AI Studio) connection settings.
type Gemini struct {
	APIKey string
	// ModelFlashLite is used by the research and GST-extraction agents:
	// high-volume, low-stakes calls that benefit most from Flash-Lite's
	// larger free-tier daily quota.
	ModelFlashLite string
	// ModelFlash is used by the report and recommendation agents, where
	// output quality matters more than request volume.
	ModelFlash     string
	RequestTimeout time.Duration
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

	// PasswordResetSecret is a separate HMAC pepper (never JWTRefreshSecret)
	// used to hash password-reset tokens — compromising one pepper must not
	// compromise the other.
	PasswordResetSecret   string
	PasswordResetTokenTTL time.Duration
}

// SMTP holds settings for the plain-SMTP mailer (e.g. Gmail with an app
// password, or any other SMTP relay) used to send password-reset emails.
type SMTP struct {
	Host     string
	Port     int
	Username string
	Password string
	// FromAddress is the raw envelope/header sender address. With Gmail
	// (and most providers), this must be the authenticated account itself
	// or a verified alias — Gmail rejects/rewrites a From address it
	// doesn't recognize as belonging to the authenticated user, so this
	// can't be an arbitrary made-up address.
	FromAddress string
	// FromName is the display name shown alongside FromAddress (e.g.
	// "TrueLead <you@gmail.com>") — this is how the email looks branded
	// without owning/verifying a real domain mailbox.
	FromName string
}

// Config is the aggregated application configuration.
type Config struct {
	Server  Server
	Mongo   Mongo
	Gemini  Gemini
	Files   Files
	SerpApi SerpApi
	Scraper Scraper
	Auth    Auth
	SMTP    SMTP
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
		Gemini: Gemini{
			APIKey: requireEnv("GEMINI_API_KEY"),
			// "-latest" aliases, not pinned version numbers: a pinned model
			// (e.g. gemini-2.5-flash) can 404 as "no longer available to
			// new users" on a freshly created API key even while still
			// listed in the API's ListModels — confirmed live against a
			// real key. The aliases always resolve to Google's current
			// recommended model instead.
			ModelFlashLite: getEnv("GEMINI_MODEL_FLASH_LITE", "gemini-flash-lite-latest"),
			ModelFlash:     getEnv("GEMINI_MODEL_FLASH", "gemini-flash-latest"),
			RequestTimeout: getEnvDuration("GEMINI_REQUEST_TIMEOUT", 60*time.Second),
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

			PasswordResetSecret:   requireEnv("PASSWORD_RESET_SECRET"),
			PasswordResetTokenTTL: getEnvDuration("PASSWORD_RESET_TOKEN_TTL", 30*time.Minute),
		},
		SMTP: SMTP{
			Host:        requireEnv("SMTP_HOST"),
			Port:        int(getEnvInt64("SMTP_PORT", 587)),
			Username:    requireEnv("SMTP_USERNAME"),
			Password:    requireEnv("SMTP_PASSWORD"),
			FromAddress: requireEnv("SMTP_FROM_ADDRESS"),
			FromName:    getEnv("SMTP_FROM_NAME", "TrueLead"),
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
