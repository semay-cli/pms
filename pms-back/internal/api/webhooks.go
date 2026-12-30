package api

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"pms/internal/store"
)

// webhookOut never returns the secret.
func webhookOut(w *store.Webhook) *store.Webhook {
	cp := *w
	cp.Secret = ""
	return &cp
}

func (s *Server) listWebhooks(c *fiber.Ctx) error {
	hooks, err := s.Store.ListWebhooks(c.Context(), false)
	if err != nil {
		return err
	}
	out := make([]*store.Webhook, len(hooks))
	for i := range hooks {
		out[i] = webhookOut(&hooks[i])
	}
	return c.JSON(out)
}

func (s *Server) saveWebhook(c *fiber.Ctx) error {
	var w store.Webhook
	if err := json.Unmarshal(c.Body(), &w); err != nil {
		return bad("invalid JSON body")
	}
	w.ID = c.Params("id")
	w.Name = strings.TrimSpace(w.Name)
	if w.Name == "" {
		return bad("name is required")
	}
	u, err := url.Parse(strings.TrimSpace(w.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return bad("url must be an absolute http(s) URL")
	}
	if u.Scheme == "http" && s.Cfg.Outbound.BlockPrivate {
		return bad("use https for webhooks in production")
	}
	w.URL = u.String()
	for i, e := range w.Events {
		w.Events[i] = strings.TrimSpace(e)
	}
	if w.ID == "" && len(w.Secret) < 16 {
		return bad("secret is required (at least 16 characters) so receivers can verify the signature")
	}
	if w.Secret != "" && len(w.Secret) < 16 {
		return bad("secret must be at least 16 characters")
	}
	out, err := s.Store.SaveWebhook(c.Context(), &w)
	if err != nil {
		return err
	}
	if s.Webhooks != nil {
		s.Webhooks.Invalidate()
	}
	return c.JSON(webhookOut(out))
}

func (s *Server) deleteWebhook(c *fiber.Ctx) error {
	if err := s.Store.DeleteWebhook(c.Context(), c.Params("id")); err != nil {
		return err
	}
	if s.Webhooks != nil {
		s.Webhooks.Invalidate()
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) webhookDeliveries(c *fiber.Ctx) error {
	out, err := s.Store.ListDeliveries(c.Context(), c.Params("id"), c.Query("status"), c.QueryInt("limit", 50))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (s *Server) redeliver(c *fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("deliveryId"), 10, 64)
	if err != nil {
		return bad("invalid delivery id")
	}
	if err := s.Store.Redeliver(c.Context(), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"status": "pending"})
}

// testWebhook sends a signed "webhook.test" event now and reports the answer.
func (s *Server) testWebhook(c *fiber.Ctx) error {
	if s.Webhooks == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "webhooks are not running in this process")
	}
	hook, err := s.Store.GetWebhook(c.Context(), c.Params("id"))
	if err != nil {
		return err
	}
	start := time.Now()
	code, err := s.Webhooks.Send(c.Context(), hook, store.Delivery{Event: "webhook.test", CreatedAt: time.Now(),
		Payload: json.RawMessage(`{"message":"test delivery from PMS"}`)})
	out := fiber.Map{"status_code": code, "took_ms": time.Since(start).Milliseconds(), "ok": err == nil && code >= 200 && code < 300}
	if err != nil {
		out["error"] = err.Error()
	}
	return c.JSON(out)
}
