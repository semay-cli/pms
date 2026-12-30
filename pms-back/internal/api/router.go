// Package api exposes the Fiber HTTP API: the admin/UI API (workflows,
// versions, stage testing, connections, variables, approvals, logs) and the
// external order lifecycle API (initiate / retry / cancel / status).
package api

import (
	"errors"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/fiber/v2/middleware/requestid"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"pms/internal/auth"
	"pms/internal/broker"
	"pms/internal/config"
	"pms/internal/domain"
	"pms/internal/engine"
	"pms/internal/executor"
	"pms/internal/logging"
	"pms/internal/store"
	"pms/internal/telemetry"
	"pms/internal/webhook"
)

type Server struct {
	Cfg    config.Config
	Store  *store.Store
	Engine *engine.Engine
	Auth   *auth.Auth
	Broker broker.Broker
	// OpenAPI spec bytes served at /api/openapi.yaml
	OpenAPI []byte
	Log     *zap.Logger
	// Telemetry feeds the Monitoring page (nil = disabled).
	Telemetry *telemetry.Recorder
	// Outbound is the REST/SOAP transport (breaker states for health/metrics).
	Outbound *executor.Outbound
	// Webhooks sends lifecycle events to subscribers.
	Webhooks *webhook.Dispatcher
}

func (s *Server) App() *fiber.App {
	if s.Log == nil {
		s.Log = zap.NewNop()
	}
	app := fiber.New(fiber.Config{
		AppName:               "pms-workflow-engine",
		DisableStartupMessage: true, // "http listening" is logged instead
		ErrorHandler:          errorHandler,
		BodyLimit:             max(s.Cfg.HTTP.BodyLimitMB, 1) << 20,
		ReadTimeout:           orDur(s.Cfg.HTTP.ReadTimeout, 60*time.Second),
		WriteTimeout:          orDur(s.Cfg.HTTP.WriteTimeout, 60*time.Second),
		IdleTimeout:           orDur(s.Cfg.HTTP.IdleTimeout, 120*time.Second),
	})
	app.Use(requestid.New()) // X-Request-ID: taken from the caller or generated, echoed back
	app.Use(s.requestLogger())
	app.Use(recover.New(recover.Config{EnableStackTrace: true, StackTraceHandler: func(c *fiber.Ctx, e any) {
		logging.From(c.Context(), s.Log).Error("panic in handler", zap.Any("panic", e), zap.Stack("stack"))
	}}))
	app.Use(cors.New(cors.Config{
		AllowOrigins:  s.Cfg.CORSOrigins,
		AllowHeaders:  "Origin, Content-Type, Accept, Authorization, X-Dev-User, X-Dev-Roles, Idempotency-Key, X-Channel, X-Request-ID",
		AllowMethods:  "GET,POST,PUT,PATCH,DELETE,OPTIONS",
		ExposeHeaders: "X-Request-ID, Idempotent-Replayed",
	}))

	// ---- public
	app.Get("/api/v1/health", s.health)
	app.Get("/api/v1/health/live", s.live)   // liveness: process answers
	app.Get("/api/v1/health/ready", s.ready) // readiness: DB + broker reachable, not draining
	if s.Cfg.MetricsEnabled && s.Telemetry != nil {
		app.Get("/metrics", s.metrics) // Prometheus; METRICS_TOKEN = Bearer token required
	}
	app.Get("/api/v1/config", s.publicConfig)
	// in-app sign-in (UI_LOGIN=form); public, the backend talks to Keycloak
	app.Post("/api/v1/auth/login", s.login)
	app.Post("/api/v1/auth/refresh", s.refreshSession)
	app.Post("/api/v1/auth/logout", s.logout)
	if s.Cfg.APIDocs { // API_DOCS_ENABLED; off by default when APP_ENV=production
		app.Get("/api/openapi.yaml", func(c *fiber.Ctx) error {
			c.Set(fiber.HeaderContentType, "application/yaml")
			return c.Send(s.OpenAPI)
		})
		app.Get("/api/docs", swaggerUI)
	}

	v1 := app.Group("/api/v1", s.Auth.Middleware(), s.audit(), s.idempotency())
	admin := auth.Require(domain.RoleAdmin)
	ops := auth.Require(domain.RoleOperator)
	readers := auth.Require(domain.RoleOperator, domain.RoleApprover, domain.RoleAPIClient)
	orderAPI := auth.Require(domain.RoleOperator, domain.RoleAPIClient)
	approvers := auth.Require(domain.RoleApprover)

	v1.Get("/me", s.me)
	v1.Get("/stage-types", s.stageTypes)
	v1.Get("/stats", readers, s.stats)

	// ---- workflow definitions
	v1.Get("/workflows", readers, s.listWorkflows)
	v1.Post("/workflows", admin, s.createWorkflow)
	v1.Post("/workflows/import", admin, s.importWorkflow)
	v1.Get("/workflows/:id", readers, s.getWorkflow)
	v1.Put("/workflows/:id", admin, s.updateWorkflow)
	v1.Delete("/workflows/:id", admin, s.deleteWorkflow)
	v1.Get("/workflows/:id/versions", readers, s.listVersions)
	v1.Post("/workflows/:id/versions", admin, s.createVersion)

	v1.Get("/versions/:versionId", readers, s.getVersion)
	v1.Put("/versions/:versionId", admin, s.saveVersion)
	v1.Put("/versions/:versionId/live", admin, s.saveLiveVersion)
	v1.Get("/versions/:versionId/revisions", admin, s.listVersionRevisions)
	v1.Get("/versions/:versionId/revisions/:revision", admin, s.getVersionRevision)
	v1.Delete("/versions/:versionId", admin, s.deleteVersion)
	v1.Post("/versions/:versionId/validate", admin, s.validateVersion)
	v1.Post("/versions/:versionId/publish", admin, s.publishVersion)
	v1.Post("/versions/:versionId/archive", admin, s.archiveVersion)
	v1.Post("/versions/:versionId/restore", admin, s.restoreVersion)
	v1.Get("/versions/:versionId/export", admin, s.exportVersion)

	v1.Post("/stages/test", admin, s.testStage)

	// ---- external order lifecycle API
	v1.Post("/orders/initiate", orderAPI, s.initiateGuard(), s.initiateOrder)
	v1.Get("/orders", readers, s.listOrders)
	v1.Get("/orders/:orderId", readers, s.getOrder)
	v1.Post("/orders/:orderId/retry", orderAPI, s.retryOrder)
	v1.Post("/orders/:orderId/cancel", orderAPI, s.cancelOrder)
	v1.Post("/orders/:orderId/skip", ops, s.skipStage)
	v1.Post("/orders/:orderId/resume", ops, s.resumeOrder)
	v1.Post("/orders/bulk", ops, s.bulkOrders) // retry/resume/skip/cancel many orders by ids or filter
	v1.Get("/orders/:orderId/executions", readers, s.orderExecutions)
	v1.Get("/orders/:orderId/events", readers, s.orderEvents)

	// ---- approvals
	v1.Get("/approvals", readers, s.listApprovals)
	v1.Get("/approvals/:id", readers, s.getApproval)
	v1.Post("/approvals/:id/decision", approvers, s.decideApproval)

	// ---- integration settings
	v1.Get("/connections", admin, s.listConnections)
	v1.Get("/connections/names", readers, s.connectionNames)
	v1.Post("/connections", admin, s.saveConnection)
	v1.Put("/connections/:id", admin, s.saveConnection)
	v1.Delete("/connections/:id", admin, s.deleteConnection)
	v1.Post("/connections/:id/test", admin, s.testConnection)
	v1.Get("/channels", readers, s.listChannels)
	v1.Get("/channels/:key", readers, s.getChannel)
	v1.Post("/channels", admin, s.saveChannel)
	v1.Put("/channels/:key", admin, s.saveChannel)
	v1.Delete("/channels/:key", admin, s.deleteChannel)
	v1.Get("/variables", admin, s.listVariables)
	v1.Post("/variables", admin, s.saveVariable)
	v1.Put("/variables/:id", admin, s.saveVariable)
	v1.Delete("/variables/:id", admin, s.deleteVariable)

	// ---- operations
	v1.Get("/admin/broker", admin, s.brokerStats)
	v1.Get("/admin/audit", admin, s.listAudit)
	v1.Get("/admin/webhooks", admin, s.listWebhooks)
	v1.Post("/admin/webhooks", admin, s.saveWebhook)
	v1.Put("/admin/webhooks/:id", admin, s.saveWebhook)
	v1.Delete("/admin/webhooks/:id", admin, s.deleteWebhook)
	v1.Get("/admin/webhooks/:id/deliveries", admin, s.webhookDeliveries)
	v1.Post("/admin/webhooks/:id/test", admin, s.testWebhook)
	v1.Post("/admin/webhook-deliveries/:deliveryId/redeliver", admin, s.redeliver)
	v1.Get("/admin/dlq", admin, s.peekDLQ)
	v1.Post("/admin/dlq/replay", admin, s.replayDLQ)
	v1.Post("/admin/seed", admin, s.seedDemo)

	// ---- monitoring (telemetry)
	v1.Get("/monitoring/overview", admin, s.monitoringOverview)
	v1.Get("/monitoring/logs", admin, s.monitoringLogs)
	v1.Get("/monitoring/settings", admin, s.monitoringSettings)
	v1.Put("/monitoring/settings", admin, s.saveMonitoringSettings)
	v1.Post("/monitoring/prune", admin, s.pruneMonitoring)

	s.mountUI(app) // last: SPA fallback for every non-API GET
	return app
}

// errorHandler maps domain errors to HTTP status codes with a JSON body.
func errorHandler(c *fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	var fe *fiber.Error
	switch {
	case errors.As(err, &fe):
		code = fe.Code
	case errors.Is(err, store.ErrNotFound):
		code = fiber.StatusNotFound
	case errors.Is(err, store.ErrConflict), errors.Is(err, engine.ErrState):
		code = fiber.StatusConflict
	case errors.Is(err, engine.ErrInvalid):
		code = fiber.StatusBadRequest
	case errors.Is(err, engine.ErrForbid):
		code = fiber.StatusForbidden
	case errors.Is(err, engine.ErrUnprocessable):
		code = fiber.StatusUnprocessableEntity
	}
	// picked up by the request logger
	c.Locals(localErr, err.Error())
	return c.Status(code).JSON(fiber.Map{"error": err.Error(), "status": code})
}

const localErr = "pms.error"

// requestLogger stores a request scoped logger (request_id, method, path) in
// the request context and writes one line per request when it finishes:
// status, latency, caller, channel, idempotency key and the error, if any.
func (s *Server) requestLogger() fiber.Handler {
	mode := s.Cfg.Log.HTTPRequests
	return func(c *fiber.Ctx) error {
		start := time.Now()
		rid, _ := c.Locals(requestid.ConfigDefault.ContextKey).(string)
		log := s.Log.With(zap.String("request_id", rid))
		c.Context().SetUserValue(logging.CtxKey, log)
		err := c.Next()
		if err != nil {
			// let the error handler render the response now so we log the real status
			if herr := c.App().ErrorHandler(c, err); herr != nil {
				_ = c.SendStatus(fiber.StatusInternalServerError)
			}
			err = nil
		}
		path := c.Path()
		if strings.HasPrefix(path, "/api/v1/health") || path == "/metrics" || c.Method() == fiber.MethodOptions {
			return nil
		}
		status := c.Response().StatusCode()
		s.Telemetry.Observe(telemetry.MetricHTTP, float64(time.Since(start).Microseconds())/1000,
			"method", c.Method(), "route", c.Route().Path, "status", telemetry.StatusClass(status))
		fields := []zap.Field{zap.String("method", c.Method()), zap.String("path", path), zap.String("route", c.Route().Path),
			zap.Int("status", status), zap.Duration("took_ms", time.Since(start)), zap.String("ip", c.IP())}
		if p := auth.Principal(c); p != nil {
			fields = append(fields, zap.String("actor", p.Display()))
		}
		for h, f := range map[string]string{"X-Channel": "channel", "Idempotency-Key": "idempotency_key"} {
			if v := c.Get(h); v != "" {
				fields = append(fields, zap.String(f, v))
			}
		}
		if string(c.Response().Header.Peek("Idempotent-Replayed")) == "true" {
			fields = append(fields, zap.Bool("idempotent_replay", true))
		}
		if e, ok := c.Locals(localErr).(string); ok {
			fields = append(fields, zap.String("error", e))
		}
		write := c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead
		level := zapcore.DebugLevel
		switch {
		case status >= 500:
			level = zapcore.ErrorLevel
		case mode == "none":
		case mode == "all", status >= 400 && mode != "none", write && mode == "writes":
			level = zapcore.InfoLevel
		}
		if ce := log.Check(level, "http request"); ce != nil {
			ce.Write(fields...)
		}
		return err
	}
}

func bad(msg string) error { return fiber.NewError(fiber.StatusBadRequest, msg) }

func actor(c *fiber.Ctx) string { return auth.Principal(c).Display() }

func swaggerUI(c *fiber.Ctx) error {
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
	return c.SendString(`<!doctype html><html><head><meta charset="utf-8"><title>PMS API</title>
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui.css"></head>
<body><div id="ui"></div><script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui-bundle.js"></script>
<script>SwaggerUIBundle({url:'/api/openapi.yaml',dom_id:'#ui',persistAuthorization:true});</script></body></html>`)
}

func orDur(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}
