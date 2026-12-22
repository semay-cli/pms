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
}

type KeycloakConfig struct {
	Enabled      bool
	URL          string // internal base URL used to fetch JWKS (e.g. http://keycloak:8080)
	PublicURL    string // public base URL that appears in the token "iss" claim
	Realm        string
	ClientID     string // frontend (public) client id
	ClientSecret string
	Audience     string // optional "aud" to enforce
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

	return Config{
		AppEnv:   get("APP_ENV", "development"),
		HTTPAddr: get("HTTP_ADDR", ":8080"),
		Mode:     get("APP_MODE", "all"),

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
		},

		DefaultHTTPTimeout: time.Duration(getInt("DEFAULT_HTTP_TIMEOUT_MS", 30000)) * time.Millisecond,
		AllowInternalSQL:   getBool("ALLOW_INTERNAL_SQL", false),
	}
}

func get(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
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
