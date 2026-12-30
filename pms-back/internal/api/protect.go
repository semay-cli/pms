package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/auth"
	"pms/internal/logging"
)

// ---- health

// Draining is set on SIGTERM: readiness turns 503 so load balancers stop
// routing here while in-flight requests finish.
var draining atomic.Bool

// SetDraining marks this process as shutting down.
func SetDraining() { draining.Store(true) }

// liveness: the process answers. Never checks dependencies (a DB outage must
// not make an orchestrator restart every instance).
func (s *Server) live(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"status": "ok"})
}

// readiness: may this instance receive traffic?
func (s *Server) ready(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
	defer cancel()
	out := fiber.Map{"time": time.Now().UTC()}
	ok := true
	if draining.Load() {
		ok = false
		out["draining"] = true
	}
	dbOK := s.Store.Pool.Ping(ctx) == nil
	out["database"] = dbOK
	ok = ok && dbOK
	if s.Broker != nil {
		st, err := s.Broker.Stats(ctx)
		connected := err == nil && st["connected"] != false
		out["broker"] = connected
		ok = ok && connected
	}
	if n, oldest, err := s.Store.OutboxStats(ctx); err == nil {
		ob := fiber.Map{"pending": n}
		if oldest != nil {
			ob["oldest_age_s"] = int(time.Since(*oldest).Seconds())
		}
		out["outbox"] = ob
	}
	if s.Outbound != nil {
		if open := s.Outbound.BreakerStates(); len(open) > 0 {
			out["breakers_open"] = open // informational: a broken partner is not a reason to stop routing here
		}
	}
	out["status"] = map[bool]string{true: "ok", false: "unavailable"}[ok]
	if !ok {
		return c.Status(fiber.StatusServiceUnavailable).JSON(out)
	}
	return c.JSON(out)
}

// ---- initiate protection: body size, backpressure, rate limit

func (s *Server) initiateGuard() fiber.Handler {
	limit := s.Cfg.HTTP.InitiateBodyLimitKB << 10
	return func(c *fiber.Ctx) error {
		if limit > 0 && len(c.Body()) > limit {
			return fiber.NewError(fiber.StatusRequestEntityTooLarge, fmt.Sprintf("payload too large (max %d KB, INITIATE_BODY_LIMIT_KB)", s.Cfg.HTTP.InitiateBodyLimitKB))
		}
		if max := s.Cfg.HTTP.MaxQueueDepth; max > 0 {
			if d := s.queueDepth(c.Context()); d > int64(max) {
				c.Set(fiber.HeaderRetryAfter, "5")
				logging.From(c.Context(), s.Log).Warn("initiate shed: work queue too deep", zap.Int64("depth", d), zap.Int("max", max))
				s.Telemetry.Inc("http_shed", "reason", "queue_depth")
				return fiber.NewError(fiber.StatusServiceUnavailable, "the engine is busy; retry shortly")
			}
		}
		if per := s.Cfg.HTTP.RateLimitInitiate; per > 0 {
			who := "anonymous"
			if p := auth.Principal(c); p != nil && p.Subject != "" {
				who = p.Subject
			}
			ch := strings.ToLower(strings.TrimSpace(c.Get("X-Channel")))
			key := "initiate|" + who + "|" + ch
			n, reset, err := s.Store.RateHit(c.Context(), key, time.Minute)
			if err != nil {
				// fail open: a limiter outage must not stop order intake
				logging.From(c.Context(), s.Log).Warn("rate limiter unavailable", zap.Error(err))
			} else {
				c.Set("X-RateLimit-Limit", fmt.Sprint(per))
				c.Set("X-RateLimit-Remaining", fmt.Sprint(max(per-n, 0)))
				if n > per {
					c.Set(fiber.HeaderRetryAfter, fmt.Sprint(int(time.Until(reset).Seconds())+1))
					s.Telemetry.Inc("http_shed", "reason", "rate_limit")
					return fiber.NewError(fiber.StatusTooManyRequests, fmt.Sprintf("rate limit exceeded: %d initiates per minute", per))
				}
			}
		}
		return c.Next()
	}
}

var depthCache struct {
	sync.Mutex
	at    time.Time
	depth int64
}

// queueDepth reads the work queue length, cached for 5s per instance.
func (s *Server) queueDepth(ctx context.Context) int64 {
	depthCache.Lock()
	defer depthCache.Unlock()
	if time.Since(depthCache.at) < 5*time.Second || s.Broker == nil {
		return depthCache.depth
	}
	depthCache.at = time.Now()
	st, err := s.Broker.Stats(ctx)
	if err != nil {
		return depthCache.depth
	}
	depthCache.depth = 0
	switch q := st["work_queue"].(type) {
	case map[string]any:
		depthCache.depth = toInt64(q["messages"])
	default:
		depthCache.depth = toInt64(q)
	}
	return depthCache.depth
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// metrics serves the Prometheus text format. With METRICS_TOKEN set the
// scraper must send "Authorization: Bearer <token>".
func (s *Server) metrics(c *fiber.Ctx) error {
	if tok := s.Cfg.MetricsToken; tok != "" {
		got := strings.TrimPrefix(c.Get(fiber.HeaderAuthorization), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			return fiber.NewError(fiber.StatusUnauthorized, "metrics token required")
		}
	}
	c.Set(fiber.HeaderContentType, "text/plain; version=0.0.4; charset=utf-8")
	var b bytes.Buffer
	s.Telemetry.WritePrometheus(&b)
	if n, oldest, err := s.Store.OutboxStats(c.Context()); err == nil {
		age := 0.0
		if oldest != nil {
			age = time.Since(*oldest).Seconds()
		}
		fmt.Fprintf(&b, "# TYPE pms_outbox_pending gauge\npms_outbox_pending %d\n# TYPE pms_outbox_oldest_seconds gauge\npms_outbox_oldest_seconds %g\n", n, age)
	}
	if st, err := s.Broker.Stats(c.Context()); err == nil {
		for _, q := range []string{"work", "dlq"} {
			if m, ok := st[q+"_queue"].(map[string]any); ok {
				fmt.Fprintf(&b, "# TYPE pms_queue_messages gauge\npms_queue_messages{queue=%q} %d\n", q, toInt64(m["messages"]))
			}
		}
	}
	if p, f, err := s.Store.WebhookStats(c.Context()); err == nil {
		fmt.Fprintf(&b, "# TYPE pms_webhook_pending gauge\npms_webhook_pending %d\n# TYPE pms_webhook_failed_24h gauge\npms_webhook_failed_24h %d\n", p, f)
	}
	if s.Outbound != nil {
		fmt.Fprintf(&b, "# TYPE pms_breakers_open gauge\npms_breakers_open %d\n", len(s.Outbound.BreakerStates()))
	}
	return c.Send(b.Bytes())
}

// OpsApp is the small HTTP server of APP_MODE=worker: health probes and
// /metrics only (workers take no API traffic).
func (s *Server) OpsApp() *fiber.App {
	if s.Log == nil {
		s.Log = zap.NewNop()
	}
	app := fiber.New(fiber.Config{DisableStartupMessage: true, ErrorHandler: errorHandler, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second})
	app.Get("/api/v1/health/live", s.live)
	app.Get("/api/v1/health/ready", s.ready)
	if s.Cfg.MetricsEnabled && s.Telemetry != nil {
		app.Get("/metrics", s.metrics)
	}
	return app
}
