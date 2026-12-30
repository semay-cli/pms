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
