package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/auth"
	"pms/internal/logging"
	"pms/internal/store"
)

// staleProcessing: a "processing" record older than this belongs to a
// request that crashed; the key may be reused.
const staleProcessing = 2 * time.Minute

// idempotency implements the Idempotency-Key header for mutating endpoints
// (POST/PUT/PATCH/DELETE), scoped per caller:
//
//   - first request: claims the key, runs the handler and stores the response
//     (status, content type, body) for IDEMPOTENCY_TTL_HOURS
//   - same key + same request: the stored response is replayed with header
//     Idempotent-Replayed: true; the handler does not run again
//   - same key + different method/path/body: 422
//   - same key while the first request is still running: 409 + Retry-After
//   - server errors (5xx) and auth failures (401/403) are not stored, so the
//     client can retry with the same key
//
// POST /orders/initiate is handled by the engine instead: its key is stored
// on the order itself (durable, scoped per channel, see Engine.Initiate).
func (s *Server) idempotency() fiber.Handler {
	return func(c *fiber.Ctx) error {
		key := strings.TrimSpace(c.Get("Idempotency-Key"))
		switch c.Method() {
		case fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete:
		default:
			return c.Next()
		}
		if key == "" || strings.HasSuffix(c.Path(), "/orders/initiate") {
			return c.Next()
		}
		if len(key) > 255 {
			return bad("Idempotency-Key must be at most 255 characters")
		}
		scope := "anonymous"
		if p := auth.Principal(c); p != nil {
			scope = firstNonEmptyStr(p.Subject, p.Display())
		}
		sum := sha256.Sum256([]byte(c.Method() + "\n" + c.Path() + "\n" + string(c.Body())))
		rec := &store.IdempotencyRecord{Scope: scope, Key: key, Method: c.Method(), Path: c.Path(), Fingerprint: hex.EncodeToString(sum[:])}
		ctx := c.Context()
		log := logging.From(ctx, s.Log).With(zap.String("idempotency_key", key))

		existing, claimed, err := s.Store.ClaimIdempotencyKey(ctx, rec, s.Cfg.IdempotencyTTL, staleProcessing)
		if err != nil {
			return err
		}
		if !claimed {
			switch {
			case existing.Fingerprint != rec.Fingerprint:
				return fiber.NewError(fiber.StatusUnprocessableEntity, fmt.Sprintf(
					"Idempotency-Key %q was already used for a different request (%s %s); use a new key", key, existing.Method, existing.Path))
			case existing.State != "completed":
				c.Set(fiber.HeaderRetryAfter, "1")
				return fiber.NewError(fiber.StatusConflict, "a request with this Idempotency-Key is still being processed")
			}
			log.Debug("idempotent replay", zap.Int("stored_status", existing.StatusCode), zap.Time("first_seen", existing.CreatedAt))
			c.Set("Idempotent-Replayed", "true")
			if existing.ContentType != "" {
				c.Set(fiber.HeaderContentType, existing.ContentType)
			}
			return c.Status(existing.StatusCode).Send(existing.Body)
		}

		if err := c.Next(); err != nil {
			// render the error now so the stored response is what the client saw
			if herr := c.App().ErrorHandler(c, err); herr != nil {
				_ = s.Store.ReleaseIdempotencyKey(ctx, scope, key)
				return herr
			}
		}
		status := c.Response().StatusCode()
		if status >= 500 || status == fiber.StatusUnauthorized || status == fiber.StatusForbidden {
			if err := s.Store.ReleaseIdempotencyKey(ctx, scope, key); err != nil {
				log.Warn("could not release idempotency key", zap.Error(err))
			}
			return nil
		}
		body := append([]byte(nil), c.Response().Body()...)
		if err := s.Store.CompleteIdempotencyKey(ctx, scope, key, status, string(c.Response().Header.ContentType()), body); err != nil {
			log.Warn("could not store idempotent response", zap.Error(err))
		}
		return nil
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
