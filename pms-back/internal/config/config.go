// Package config loads runtime configuration from environment variables
// (optionally from a .env file). Every setting has a sensible local default so
// the server starts with zero configuration.
package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	AppEnv   string
	HTTPAddr string
	// UIDir: built UI (pms-ui/dist) served as a single-page app by this server; empty = API only
	UIDir string
	// APIDocs serves the Swagger UI (/api/docs) and the spec (/api/openapi.yaml).
	// Default: on, except when APP_ENV=production.
	APIDocs bool
	// ShutdownTimeout bounds the graceful drain on SIGTERM: HTTP requests and
	// stages already executing get this long to finish.
	ShutdownTimeout time.Duration
	// StallGrace: a running execution whose message is redelivered is taken
	// over once it is older than the stage timeout plus this grace.
	StallGrace time.Duration
	// Mode selects which roles this process plays: "all" (API + worker),
	// "api" (HTTP only) or "worker" (queue consumer only).
	Mode string

	DatabaseURL   string
	DBSchema      string
	DBPoolMax     int // DB_POOL_MAX, per instance
	AutoMigrate   bool
	SeedDemo      bool
	MockLookupDSN string
	MockRESTURL   string
	MockSOAPURL   string

	Broker            string // "rabbitmq" | "memory"
	RabbitURL         string
	RabbitPrefix      string
	WorkerConcurrency int

	CORSOrigins string

	Keycloak KeycloakConfig

	// HTTP client defaults used by REST/SOAP executors.
	DefaultHTTPTimeout time.Duration
	// Allow executing SQL against the engine's own schema from DB stages.
	AllowInternalSQL bool

	Log LogConfig

	// Channels: where orders come from (web, mobile, partner, ...).
	// DefaultChannel is used when a caller sends neither "channel" nor
	// X-Channel; with ChannelRequired the request is rejected instead.
	DefaultChannel  string
	ChannelRequired bool
	// UILogin: "form" = the UI shows its own sign-in form and the backend
	// checks the credentials with Keycloak; "redirect" = Keycloak's login page.
	UILogin string
	// AuthCookieSecure marks the session cookie Secure (set true behind HTTPS).
	AuthCookieSecure bool

	// IdempotencyTTL is how long Idempotency-Key responses of operation
	// endpoints (retry, cancel, skip, decisions, ...) are replayable.
	IdempotencyTTL time.Duration

	Telemetry TelemetryConfig

	HTTP     HTTPConfig
	Ops      OpsConfig
	Outbound OutboundConfig
	// SecretsKey (base64, 32 bytes) encrypts secret variables and connection
	// DSNs at rest (AES-256-GCM). Empty = stored in plain text.
	SecretsKey string
	// DatabaseReadURL: optional read replica for list/search/stats queries.
	DatabaseReadURL string
	// DatabaseDirectURL bypasses a transaction-pooling proxy (PgBouncer) for
	// migrations and session advisory locks. Empty = DATABASE_URL.
	DatabaseDirectURL string
	// MetricsToken protects GET /metrics (Prometheus). Empty with
	// MetricsEnabled = open (put it on an internal network).
	MetricsEnabled bool
	MetricsToken   string
}

// HTTPConfig: server limits and backpressure.
type HTTPConfig struct {
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	BodyLimitMB  int
	// InitiateBodyLimitKB caps POST /orders/initiate bodies (payloads).
	InitiateBodyLimitKB int
	// RateLimitInitiate: initiates per minute per caller (subject) and
	// channel, enforced across instances. 0 = off.
	RateLimitInitiate int
	// MaxQueueDepth: initiate answers 503 while the work queue holds more
	// messages than this. 0 = off.
	MaxQueueDepth int
	// DrainDelay: on SIGTERM, /health/ready turns 503 this long before the
	// listener stops, so load balancers take the instance out first.
	DrainDelay time.Duration
}

// OpsConfig: background safety nets and data retention.
type OpsConfig struct {
	SweepEvery time.Duration
	StuckAfter time.Duration // flag active orders unchanged this long (0 = off)
	// OrderRetention deletes finished orders (and their executions, events,
	// approvals) older than this. 0 = keep forever.
	OrderRetention time.Duration
	// AuditRetention deletes audit log entries older than this (0 = keep).
	AuditRetention time.Duration
}

// OutboundConfig guards and shapes calls made by REST/SOAP stages.
type OutboundConfig struct {
	// BlockPrivate refuses loopback, private, link-local and metadata
	// addresses (SSRF guard). Default: on in production.
	BlockPrivate bool
	// AllowHosts: hosts or CIDRs allowed even when BlockPrivate is on.
	AllowHosts []string
	// MaxPerHost caps concurrent calls to one host per instance (0 = off).
	MaxPerHost int
	// Circuit breaker per host: open after BreakerFailures consecutive
	// failures, retry one call after BreakerCooldown. 0 failures = off.
	BreakerFailures int
	BreakerCooldown time.Duration
}

// TelemetryConfig drives the Monitoring page's data collection.
type TelemetryConfig struct {
	Enabled bool
	// Store: postgres | victoria. Empty = victoria when VictoriaMetricsURL
	// is set, otherwise postgres.
	Store              string
	VictoriaMetricsURL string
	VictoriaLogsURL    string // empty in victoria mode = logs stay in Postgres
	Retention          time.Duration
	FlushInterval      time.Duration
	LogLevel           string // lowest captured level (info|warn|error)
	LogMaxRows         int    // Postgres row cap for captured logs (0 = none)
	Instance           string // label of this process (default host:mode)
}

// LogConfig mirrors logging.Config (kept here so config has no zap import).
type LogConfig struct {
	Level      string
	Outputs    []string
	Format     string
	File       string
	FileFormat string
	MaxSizeMB  int
	MaxBackups int
	MaxAgeDays int
	Compress   bool
	// HTTPRequests selects which API requests get an info line:
	// all | writes (POST/PUT/PATCH/DELETE + every 4xx/5xx) | errors | none.
	// The rest are logged at debug level.
	HTTPRequests string
}

type KeycloakConfig struct {
	Enabled      bool
	URL          string // internal base URL used to fetch JWKS (e.g. http://keycloak:8080)
	PublicURL    string // public base URL that appears in the token "iss" claim
	Realm        string
	ClientID     string // frontend (public) client id
	ClientSecret string
	Audience     string // optional "aud" to enforce
	// UIRoles: tokens issued to the UI client (ClientID) need one of these
	// roles; everyone else may only call the API with their own client.
	UIRoles []string
}

func (k KeycloakConfig) Issuer() string {
	base := k.PublicURL
	if base == "" {
		base = k.URL
	}
	return strings.TrimRight(base, "/") + "/realms/" + k.Realm
}

func (k KeycloakConfig) JWKSURL() string {
	return strings.TrimRight(k.URL, "/") + "/realms/" + k.Realm + "/protocol/openid-connect/certs"
}

// Load reads .env (if present) then the process environment.
func Load() Config {
	_ = godotenv.Load()
	_ = godotenv.Load("../.env")

	appEnv := get("APP_ENV", "development")
	return Config{
		AppEnv:          appEnv,
		APIDocs:         getBool("API_DOCS_ENABLED", !isProduction(appEnv)),
		ShutdownTimeout: getDuration("SHUTDOWN_TIMEOUT", 30*time.Second),
		StallGrace:      getDuration("STALL_GRACE", 30*time.Second),
		HTTPAddr:        get("HTTP_ADDR", ":8080"),
		UIDir:           get("UI_DIR", ""),
		Mode:            get("APP_MODE", "all"),

		DatabaseURL:   get("DATABASE_URL", "host=localhost user=bushu password=default@123 dbname=pms port=5432 sslmode=disable"),
		DBSchema:      get("DB_SCHEMA", "pms"),
		DBPoolMax:     getInt("DB_POOL_MAX", 20),
		AutoMigrate:   getBool("AUTO_MIGRATE", true),
		SeedDemo:      getBool("SEED_DEMO", false),
		MockLookupDSN: get("MOCK_LOOKUP_DSN", ""),
		MockRESTURL:   get("MOCK_REST_URL", "http://localhost:9001"),
		MockSOAPURL:   get("MOCK_SOAP_URL", "http://localhost:9002"),

		Broker:            get("BROKER", "rabbitmq"),
		RabbitURL:         get("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"),
		RabbitPrefix:      get("RABBITMQ_PREFIX", "pms"),
		WorkerConcurrency: getInt("WORKER_CONCURRENCY", 8),

		CORSOrigins: get("CORS_ORIGINS", "http://localhost:5173,http://localhost:3000"),

		Keycloak: KeycloakConfig{
			Enabled:      getBool("KEYCLOAK_ENABLED", false),
			URL:          get("KEYCLOAK_URL", "http://localhost:8180"),
			PublicURL:    get("KEYCLOAK_PUBLIC_URL", ""),
			Realm:        get("KEYCLOAK_REALM", "pms"),
			ClientID:     get("KEYCLOAK_CLIENT_ID", "pms-ui"),
			ClientSecret: get("KEYCLOAK_CLIENT_SECRET", ""),
			Audience:     get("KEYCLOAK_AUDIENCE", ""),
			UIRoles:      splitList(get("UI_ALLOWED_ROLES", "workflow_admin")),
		},

		DefaultHTTPTimeout: time.Duration(getInt("DEFAULT_HTTP_TIMEOUT_MS", 30000)) * time.Millisecond,
		AllowInternalSQL:   getBool("ALLOW_INTERNAL_SQL", false),

		Log: LogConfig{
			Level:        get("LOG_LEVEL", "info"),
			Outputs:      splitList(get("LOG_OUTPUT", "stdout")),
			Format:       get("LOG_FORMAT", "console"),
			File:         get("LOG_FILE", "logs/pms-server.log"),
			FileFormat:   get("LOG_FILE_FORMAT", "json"),
			MaxSizeMB:    getInt("LOG_FILE_MAX_SIZE_MB", 100),
			MaxBackups:   getInt("LOG_FILE_MAX_BACKUPS", 5),
			MaxAgeDays:   getInt("LOG_FILE_MAX_AGE_DAYS", 14),
			Compress:     getBool("LOG_FILE_COMPRESS", false),
			HTTPRequests: strings.ToLower(get("LOG_HTTP_REQUESTS", "writes")),
		},

		DefaultChannel:   strings.ToLower(get("DEFAULT_CHANNEL", "api")),
		ChannelRequired:  getBool("CHANNEL_REQUIRED", false),
		UILogin:          strings.ToLower(get("UI_LOGIN", "form")),
		AuthCookieSecure: getBool("AUTH_COOKIE_SECURE", false),
		IdempotencyTTL:   time.Duration(getInt("IDEMPOTENCY_TTL_HOURS", 24)) * time.Hour,

		Telemetry: TelemetryConfig{
			Enabled:            getBool("TELEMETRY_ENABLED", true),
			Store:              strings.ToLower(get("TELEMETRY_STORE", "")),
			VictoriaMetricsURL: get("VICTORIA_METRICS_URL", ""),
			VictoriaLogsURL:    get("VICTORIA_LOGS_URL", ""),
			Retention:          getDuration("TELEMETRY_RETENTION", 48*time.Hour),
			FlushInterval:      getDuration("TELEMETRY_FLUSH_INTERVAL", 15*time.Second),
			LogLevel:           strings.ToLower(get("TELEMETRY_LOG_LEVEL", "info")),
			LogMaxRows:         getInt("TELEMETRY_LOG_MAX_ROWS", 500000),
			Instance:           get("TELEMETRY_INSTANCE", ""),
		},

		HTTP: HTTPConfig{
			ReadTimeout:         getDuration("HTTP_READ_TIMEOUT", 60*time.Second),
			WriteTimeout:        getDuration("HTTP_WRITE_TIMEOUT", 60*time.Second),
			IdleTimeout:         getDuration("HTTP_IDLE_TIMEOUT", 120*time.Second),
			BodyLimitMB:         getInt("HTTP_BODY_LIMIT_MB", 20),
			InitiateBodyLimitKB: getInt("INITIATE_BODY_LIMIT_KB", 1024),
			RateLimitInitiate:   getInt("RATE_LIMIT_INITIATE_PER_MIN", 0),
			MaxQueueDepth:       getInt("MAX_QUEUE_DEPTH", 0),
			DrainDelay:          getDuration("READINESS_DRAIN_DELAY", 5*time.Second),
		},
		Ops: OpsConfig{
			SweepEvery:     getDuration("SWEEP_INTERVAL", time.Minute),
			StuckAfter:     getDuration("STUCK_AFTER", 15*time.Minute),
			OrderRetention: getDuration("ORDER_RETENTION", 0),
			AuditRetention: getDuration("AUDIT_RETENTION", 365*24*time.Hour),
		},
		Outbound: OutboundConfig{
			BlockPrivate:    getBool("OUTBOUND_BLOCK_PRIVATE", isProduction(appEnv)),
			AllowHosts:      splitList(get("OUTBOUND_ALLOW_HOSTS", "")),
			MaxPerHost:      getInt("OUTBOUND_MAX_PER_HOST", 32),
			BreakerFailures: getInt("BREAKER_FAILURES", 5),
			BreakerCooldown: getDuration("BREAKER_COOLDOWN", 30*time.Second),
		},
		SecretsKey:        get("SECRETS_KEY", ""),
		DatabaseReadURL:   get("DATABASE_READ_URL", ""),
		DatabaseDirectURL: get("DATABASE_DIRECT_URL", ""),
		MetricsEnabled:    getBool("METRICS_ENABLED", true),
		MetricsToken:      get("METRICS_TOKEN", ""),
	}
}

// getDuration accepts Go durations ("48h", "90m") and whole days ("2d").
func getDuration(k string, def time.Duration) time.Duration {
	v := strings.TrimSpace(get(k, ""))
	if v == "" {
		return def
	}
	if d, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return def
}

func get(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		out = append(out, strings.ToLower(p))
	}
	return out
}

func getBool(k string, def bool) bool {
	v, ok := os.LookupEnv(k)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func getInt(k string, def int) int {
	v, ok := os.LookupEnv(k)
	if !ok || v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return i
}

// isProduction reports whether APP_ENV names a production deployment.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}
