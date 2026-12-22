// Package api exposes the Fiber HTTP API: the admin/UI API (workflows,
// versions, stage testing, connections, variables, approvals, logs) and the
// external order lifecycle API (initiate / retry / cancel / status).
package api

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/fiber/v2/middleware/requestid"

	"pms/internal/auth"
	"pms/internal/broker"
	"pms/internal/config"
	"pms/internal/domain"
	"pms/internal/engine"
	"pms/internal/store"
)

type Server struct {
	Cfg    config.Config
	Store  *store.Store
	Engine *engine.Engine
	Auth   *auth.Auth
	Broker broker.Broker
	// OpenAPI spec bytes served at /api/openapi.yaml
	OpenAPI []byte
}

func (s *Server) App() *fiber.App {
	app := fiber.New(fiber.Config{
		AppName:      "pms-workflow-engine",
		ErrorHandler: errorHandler,
		BodyLimit:    20 << 20,
		ReadTimeout:  60 * time.Second,
	})
	app.Use(recover.New())
	app.Use(requestid.New())
	app.Use(cors.New(cors.Config{
		AllowOrigins: s.Cfg.CORSOrigins,
		AllowHeaders: "Origin, Content-Type, Accept, Authorization, X-Dev-User, X-Dev-Roles, Idempotency-Key",
		AllowMethods: "GET,POST,PUT,PATCH,DELETE,OPTIONS",
	}))
	app.Use(func(c *fiber.Ctx) error {
		start := time.Now()
		err := c.Next()
		if !strings.HasPrefix(c.Path(), "/api/v1/health") {
			slog.Debug("http", "method", c.Method(), "path", c.Path(), "status", c.Response().StatusCode(), "dur", time.Since(start))
		}
		return err
	})

	// ---- public
	app.Get("/api/v1/health", s.health)
	app.Get("/api/v1/config", s.publicConfig)
	app.Get("/api/openapi.yaml", func(c *fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, "application/yaml")
		return c.Send(s.OpenAPI)
	})
	app.Get("/api/docs", swaggerUI)

	v1 := app.Group("/api/v1", s.Auth.Middleware())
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
	v1.Delete("/versions/:versionId", admin, s.deleteVersion)
	v1.Post("/versions/:versionId/validate", admin, s.validateVersion)
	v1.Post("/versions/:versionId/publish", admin, s.publishVersion)
	v1.Post("/versions/:versionId/archive", admin, s.archiveVersion)
	v1.Get("/versions/:versionId/export", admin, s.exportVersion)

	v1.Post("/stages/test", admin, s.testStage)

	// ---- external order lifecycle API
	v1.Post("/orders/initiate", orderAPI, s.initiateOrder)
	v1.Get("/orders", readers, s.listOrders)
	v1.Get("/orders/:orderId", readers, s.getOrder)
	v1.Post("/orders/:orderId/retry", orderAPI, s.retryOrder)
	v1.Post("/orders/:orderId/cancel", orderAPI, s.cancelOrder)
	v1.Post("/orders/:orderId/skip", ops, s.skipStage)
	v1.Post("/orders/:orderId/resume", ops, s.resumeOrder)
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
	v1.Get("/variables", admin, s.listVariables)
	v1.Post("/variables", admin, s.saveVariable)
	v1.Put("/variables/:id", admin, s.saveVariable)
	v1.Delete("/variables/:id", admin, s.deleteVariable)

	// ---- operations
	v1.Get("/admin/broker", admin, s.brokerStats)
	v1.Get("/admin/dlq", admin, s.peekDLQ)
	v1.Post("/admin/dlq/replay", admin, s.replayDLQ)
	v1.Post("/admin/seed", admin, s.seedDemo)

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
	}
	if code >= 500 {
		slog.Error("request failed", "path", c.Path(), "err", err)
	}
	return c.Status(code).JSON(fiber.Map{"error": err.Error(), "status": code})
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
