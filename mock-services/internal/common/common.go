// Package common holds helpers shared by the mock services: env config,
// DB bootstrap (each mock owns its own schema), latency / error simulation
// and request logging.
package common

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func Env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func EnvFloat(k string, def float64) float64 {
	if v := os.Getenv(k); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// OpenDB connects with search_path pinned to schema and runs the bootstrap SQL.
func OpenDB(ctx context.Context, dsn, schema, bootstrap string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	var pool *pgxpool.Pool
	for i := 0; i < 30; i++ {
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				break
			}
			pool.Close()
		}
		slog.Warn("database not ready, retrying", "err", err)
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, schema)); err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, bootstrap); err != nil {
		return nil, fmt.Errorf("bootstrap %s: %w", schema, err)
	}
	return pool, nil
}

// Simulation lets every endpoint emulate slow or flaky dependencies, globally
// (MOCK_LATENCY_MS, MOCK_ERROR_RATE) or per request (?delay_ms=, ?fail_rate=,
// ?force_status=, or headers X-Mock-Delay-Ms / X-Mock-Fail-Rate / X-Mock-Status).
type Simulation struct {
	LatencyMS float64
	ErrorRate float64
}

// Apply sleeps / fails as configured. Returns true when it wrote a response.
func (s Simulation) Apply(w http.ResponseWriter, r *http.Request, failBody func(w http.ResponseWriter, status int)) bool {
	delay := s.LatencyMS
	if v := pick(r, "delay_ms", "X-Mock-Delay-Ms"); v != "" {
		delay, _ = strconv.ParseFloat(v, 64)
	}
	if delay > 0 {
		time.Sleep(time.Duration(delay) * time.Millisecond)
	}
	if v := pick(r, "force_status", "X-Mock-Status"); v != "" {
		if code, err := strconv.Atoi(v); err == nil && code >= 400 {
			failBody(w, code)
			return true
		}
	}
	rate := s.ErrorRate
	if v := pick(r, "fail_rate", "X-Mock-Fail-Rate"); v != "" {
		rate, _ = strconv.ParseFloat(v, 64)
	}
	if rate > 0 && rand.Float64() < rate {
		failBody(w, http.StatusServiceUnavailable)
		return true
	}
	return false
}

func pick(r *http.Request, q, h string) string {
	if v := r.URL.Query().Get(q); v != "" {
		return v
	}
	return r.Header.Get(h)
}

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Logging middleware.
func Log(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRec{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "dur", time.Since(start))
	})
}

type statusRec struct {
	http.ResponseWriter
	status int
}

func (s *statusRec) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func RandID(prefix string, n int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rand.IntN(len(alphabet))]
	}
	return prefix + string(b)
}
