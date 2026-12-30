package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/auth"
	"pms/internal/logging"
)

// In-app sign-in for the admin console (UI_LOGIN=form).
//
//   POST /api/v1/auth/login    {username, password} -> {access_token, expires_in, principal}
//   POST /api/v1/auth/refresh  (session cookie)     -> same, with a rotated cookie
//   POST /api/v1/auth/logout   (session cookie)     -> 204, Keycloak session ended
//
// The access token is short-lived and kept in browser memory. The refresh
// token lives only in an HttpOnly, SameSite=Strict cookie scoped to
// /api/v1/auth, so scripts on the page cannot read it and other sites cannot
// make the browser send it.

const sessionCookie = "pms_session"

// Sign-in throttling. The counters are stored in Postgres (login_attempts),
// so the limits hold across all API instances behind a load balancer.
const (
	throttleWindow   = 5 * time.Minute
	maxUserFailures  = 5  // per username + IP
	maxIPFailures    = 50 // per IP, any usernames (high: behind a proxy all users share one IP)
	throttleLockTime = 5 * time.Minute
)

func (s *Server) formLoginEnabled() error {
	if !s.Auth.Enabled() {
		return fiber.NewError(fiber.StatusNotFound, "sign-in is disabled (KEYCLOAK_ENABLED=false)")
	}
	if s.Cfg.UILogin != "form" {
		return fiber.NewError(fiber.StatusNotFound, "in-app sign-in is off (UI_LOGIN="+s.Cfg.UILogin+")")
	}
	return nil
}

func (s *Server) setSession(c *fiber.Ctx, ts *auth.TokenSet) {
	maxAge := ts.RefreshExpiresIn
	if maxAge <= 0 {
		maxAge = 30 * 60
	}
	c.Cookie(&fiber.Cookie{
		Name: sessionCookie, Value: ts.RefreshToken, Path: "/api/v1/auth", MaxAge: maxAge,
		HTTPOnly: true, SameSite: fiber.CookieSameSiteStrictMode, Secure: s.Cfg.AuthCookieSecure || c.Protocol() == "https",
	})
}

func (s *Server) clearSession(c *fiber.Ctx) {
	c.Cookie(&fiber.Cookie{Name: sessionCookie, Value: "", Path: "/api/v1/auth", MaxAge: -1, Expires: time.Unix(0, 0),
		HTTPOnly: true, SameSite: fiber.CookieSameSiteStrictMode, Secure: s.Cfg.AuthCookieSecure || c.Protocol() == "https"})
}

func (s *Server) login(c *fiber.Ctx) error {
	if err := s.formLoginEnabled(); err != nil {
		return err
	}
	var b struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.BodyParser(&b); err != nil || strings.TrimSpace(b.Username) == "" || b.Password == "" {
		return bad("username and password are required")
	}
	user := strings.ToLower(strings.TrimSpace(b.Username))
	ipKey, userKey := "ip|"+c.IP(), "user|"+c.IP()+"|"+user
	log := logging.From(c.Context(), s.Log).With(zap.String("username", user), zap.String("ip", c.IP()))
	wait, err := s.Store.LoginBlockedFor(c.Context(), userKey, ipKey)
	if err != nil {
		log.Error("sign-in throttle lookup failed", zap.Error(err))
		return fiber.NewError(fiber.StatusServiceUnavailable, "sign-in is temporarily unavailable; try again shortly")
	}
	if wait > 0 {
		c.Set(fiber.HeaderRetryAfter, fmt.Sprint(int(wait.Seconds())+1))
		log.Warn("sign-in throttled")
		return fiber.NewError(fiber.StatusTooManyRequests, fmt.Sprintf("too many failed sign-in attempts; try again in %d minute(s)", int(wait.Minutes())+1))
	}
	ts, p, err := s.Auth.PasswordLogin(c.Context(), user, b.Password)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			for _, f := range []struct {
				key   string
				limit int
			}{{userKey, maxUserFailures}, {ipKey, maxIPFailures}} {
				if ferr := s.Store.LoginFailed(c.Context(), f.key, f.limit, throttleWindow, throttleLockTime); ferr != nil {
					log.Warn("recording failed sign-in", zap.Error(ferr))
				}
			}
			log.Info("sign-in failed", zap.String("reason", err.Error()))
			msg := "Invalid username or password"
			if d := strings.TrimPrefix(err.Error(), auth.ErrInvalidCredentials.Error()+": "); d != err.Error() && d != "" {
				msg = "Sign-in refused: " + d // e.g. "Account disabled", "Account is not fully set up"
			}
			return fiber.NewError(fiber.StatusUnauthorized, msg)
		case errors.Is(err, auth.ErrLoginUnavailable):
			log.Error("sign-in: keycloak unreachable", zap.Error(err))
			return fiber.NewError(fiber.StatusServiceUnavailable, "the login server (Keycloak) is not reachable; try again shortly")
		default:
			log.Error("sign-in error", zap.Error(err))
			return fiber.NewError(fiber.StatusBadGateway, "sign-in failed: "+err.Error())
		}
	}
	if !s.Auth.UIAllowed(p) {
		_ = s.Auth.Logout(c.Context(), ts.RefreshToken)
		_ = s.Store.LoginReset(c.Context(), userKey)
		log.Info("sign-in refused: not a console role", zap.Strings("roles", p.Roles))
		return fiber.NewError(fiber.StatusForbidden, fmt.Sprintf(
			"This console is for system administrators (%s). Orders are handled by integrating systems through the API.", strings.Join(s.Auth.UIRoles(), ", ")))
	}
	_ = s.Store.LoginReset(c.Context(), userKey)
	s.setSession(c, ts)
	log.Info("signed in", zap.String("sub", p.Subject))
	return c.JSON(fiber.Map{"access_token": ts.AccessToken, "expires_in": ts.ExpiresIn, "principal": p})
}

func (s *Server) refreshSession(c *fiber.Ctx) error {
	if err := s.formLoginEnabled(); err != nil {
		return err
	}
	rt := c.Cookies(sessionCookie)
	if rt == "" {
		return fiber.NewError(fiber.StatusUnauthorized, "not signed in")
	}
	ts, p, err := s.Auth.Refresh(c.Context(), rt)
	if err != nil {
		if errors.Is(err, auth.ErrLoginUnavailable) {
			return fiber.NewError(fiber.StatusServiceUnavailable, "the login server (Keycloak) is not reachable; try again shortly")
		}
		s.clearSession(c)
		return fiber.NewError(fiber.StatusUnauthorized, "session expired; sign in again")
	}
	if !s.Auth.UIAllowed(p) { // role removed since sign-in
		_ = s.Auth.Logout(c.Context(), ts.RefreshToken)
		s.clearSession(c)
		return fiber.NewError(fiber.StatusForbidden, "your account no longer has access to this console")
	}
	s.setSession(c, ts)
	return c.JSON(fiber.Map{"access_token": ts.AccessToken, "expires_in": ts.ExpiresIn, "principal": p})
}

func (s *Server) logout(c *fiber.Ctx) error {
	if rt := c.Cookies(sessionCookie); rt != "" && s.Auth.Enabled() {
		if err := s.Auth.Logout(c.Context(), rt); err != nil {
			logging.From(c.Context(), s.Log).Warn("keycloak logout failed", zap.Error(err))
		}
	}
	s.clearSession(c)
	return c.SendStatus(fiber.StatusNoContent)
}
