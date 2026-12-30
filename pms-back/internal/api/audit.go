package api

import (
	"errors"
	"strings"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/auth"
	"pms/internal/logging"
	"pms/internal/store"
)

// audit records every mutating API call (configuration changes, order
// operations, decisions) with the caller, route, target ids and resulting
// status. Bodies are never stored (they may hold secrets). Order initiates
// are skipped: they are high volume and recorded on the order itself.
func (s *Server) audit() fiber.Handler {
	return func(c *fiber.Ctx) error {
		m := c.Method()
		if m == fiber.MethodGet || m == fiber.MethodHead || m == fiber.MethodOptions {
			return c.Next()
		}
		err := c.Next()
		route := strings.Clone(c.Route().Path)
		if strings.HasSuffix(route, "/orders/initiate") {
			return err
		}
		status := c.Response().StatusCode()
		var fe *fiber.Error
		if errors.As(err, &fe) {
			status = fe.Code
		} else if err != nil {
			status = fiber.StatusInternalServerError
		}
		e := &store.AuditEntry{Method: strings.Clone(m), Route: route, Path: strings.Clone(c.Path()), Status: status,
			RequestID: strings.Clone(c.GetRespHeader(fiber.HeaderXRequestID)), IP: strings.Clone(c.IP())}
		if p := auth.Principal(c); p != nil {
			e.Actor, e.Roles = p.Display(), p.Roles
		}
		if params := c.AllParams(); len(params) > 0 {
			e.Target = make(map[string]string, len(params))
			for k, v := range params {
				e.Target[strings.Clone(k)] = strings.Clone(v)
			}
		}
		if aerr := s.Store.AddAudit(c.Context(), e); aerr != nil {
			logging.From(c.Context(), s.Log).Warn("audit write failed", zap.Error(aerr))
		}
		return err
	}
}

func (s *Server) listAudit(c *fiber.Ctx) error {
	out, err := s.Store.ListAudit(c.Context(), store.AuditFilter{Actor: c.Query("actor"), Search: c.Query("q"),
		Before: int64(c.QueryInt("before", 0)), Limit: c.QueryInt("limit", 100)})
	if err != nil {
		return err
	}
	return c.JSON(out)
}
