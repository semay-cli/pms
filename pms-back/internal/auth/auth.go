// Package auth implements the toggleable Keycloak (OIDC/JWT) layer.
//
// KEYCLOAK_ENABLED=true : Bearer tokens are validated against the realm JWKS
// (signature, expiry, issuer, optional audience) and realm/client roles are
// mapped onto the principal. Route guards enforce RBAC.
//
// KEYCLOAK_ENABLED=false: no validation; a dev principal holding every role is
// injected. X-Dev-User / X-Dev-Roles headers can override it to simulate RBAC.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/gofiber/fiber/v2"
	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	"pms/internal/config"
	"pms/internal/domain"
)

const localsKey = "principal"

type Auth struct {
	cfg config.KeycloakConfig
	kf  keyfunc.Keyfunc
}

func New(ctx context.Context, cfg config.KeycloakConfig) (*Auth, error) {
	a := &Auth{cfg: cfg}
	if !cfg.Enabled {
		zap.L().Warn("KEYCLOAK_ENABLED=false: authentication disabled, all requests run as the dev admin")
		return a, nil
	}
	kf, err := keyfunc.NewDefaultCtx(ctx, []string{cfg.JWKSURL()})
	if err != nil {
		return nil, fmt.Errorf("init JWKS from %s: %w", cfg.JWKSURL(), err)
	}
	a.kf = kf
	zap.L().Info("keycloak auth enabled", zap.String("issuer", cfg.Issuer()), zap.String("jwks", cfg.JWKSURL()))
	// keyfunc keeps retrying in the background, so an unreachable Keycloak
	// does not stop the server; say so loudly, it is the usual reason the UI
	// shows no login page and every API call gets 401.
	if err := probe(ctx, cfg.JWKSURL()); err != nil {
		zap.L().Warn("keycloak is NOT reachable: logins and token checks fail until it is (start it: docker compose --profile auth up -d keycloak)",
			zap.String("jwks", cfg.JWKSURL()), zap.Error(err))
	}
	return a, nil
}

func (a *Auth) Enabled() bool { return a.cfg.Enabled }

func probe(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d (does realm exist?)", res.StatusCode)
	}
	return nil
}

var DevPrincipal = domain.Principal{
	Subject: "dev-user", Username: "dev-admin", Name: "Local Developer", Email: "dev@localhost",
	Roles: []string{domain.RoleAdmin, domain.RoleApprover, domain.RoleOperator, domain.RoleAPIClient},
}

// Middleware authenticates every request it wraps.
func (a *Auth) Middleware() fiber.Handler {
	return func(c *fiber.Ctx) error {
		if !a.cfg.Enabled {
			p := DevPrincipal
			if u := c.Get("X-Dev-User"); u != "" {
				p.Username, p.Subject = u, u
			}
			if r := c.Get("X-Dev-Roles"); r != "" {
				p.Roles = splitTrim(r)
			}
			c.Locals(localsKey, &p)
			return c.Next()
		}
		h := c.Get(fiber.HeaderAuthorization)
		token, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || token == "" {
			return fiber.NewError(fiber.StatusUnauthorized, "missing bearer token")
		}
		p, err := a.parse(token)
		if err != nil {
			return fiber.NewError(fiber.StatusUnauthorized, "invalid token: "+err.Error())
		}
		c.Locals(localsKey, p)
		// The admin UI is for system administrators only. Integrating systems
		// work through the API with their own client (e.g. pms-api, client
		// credentials). /me stays open so the UI can explain the refusal.
		if a.cfg.ClientID != "" && p.Client == a.cfg.ClientID && !a.UIAllowed(p) && !strings.HasSuffix(c.Path(), "/me") {
			return fiber.NewError(fiber.StatusForbidden, fmt.Sprintf(
				"the %s UI is restricted to %s; integrate through the API with your own client", a.cfg.ClientID, strings.Join(a.cfg.UIRoles, " or ")))
		}
		return c.Next()
	}
}

func (a *Auth) parse(raw string) (*domain.Principal, error) {
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384", "PS256"}),
		jwt.WithIssuer(a.cfg.Issuer()),
		jwt.WithExpirationRequired(),
	}
	if a.cfg.Audience != "" {
		opts = append(opts, jwt.WithAudience(a.cfg.Audience))
	}
	claims := jwt.MapClaims{}
	tok, err := jwt.ParseWithClaims(raw, claims, a.kf.Keyfunc, opts...)
	if err != nil {
		return nil, err
	}
	if !tok.Valid {
		return nil, errors.New("token not valid")
	}
	p := &domain.Principal{
		Subject:  str(claims["sub"]),
		Username: str(claims["preferred_username"]),
		Email:    str(claims["email"]),
		Name:     str(claims["name"]),
	}
	p.Client = str(claims["azp"])
	if p.Username == "" {
		p.Username = p.Client // service account (client credentials)
	}
	roles := map[string]bool{}
	if ra, ok := claims["realm_access"].(map[string]any); ok {
		for _, r := range list(ra["roles"]) {
			roles[r] = true
		}
	}
	if res, ok := claims["resource_access"].(map[string]any); ok {
		for _, client := range res {
			if cm, ok := client.(map[string]any); ok {
				for _, r := range list(cm["roles"]) {
					roles[r] = true
				}
			}
		}
	}
	for r := range roles {
		p.Roles = append(p.Roles, r)
	}
	slices.Sort(p.Roles)
	return p, nil
}

// Principal returns the authenticated caller.
func Principal(c *fiber.Ctx) *domain.Principal {
	if p, ok := c.Locals(localsKey).(*domain.Principal); ok {
		return p
	}
	return nil
}

// Require allows the request when the principal holds any of roles
// (workflow_admin always passes).
func Require(roles ...string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		p := Principal(c)
		if p == nil {
			return fiber.NewError(fiber.StatusUnauthorized, "not authenticated")
		}
		if !p.HasRole(roles...) {
			return fiber.NewError(fiber.StatusForbidden, "requires one of roles: "+strings.Join(roles, ", "))
		}
		return c.Next()
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func list(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func splitTrim(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
