package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/gofiber/fiber/v2"
	"github.com/golang-jwt/jwt/v5"

	"pms/internal/config"
)

// testAuth builds an Auth that trusts a freshly generated RSA key, so real
// signed tokens go through the same parsing as Keycloak tokens.
func testAuth(t *testing.T, uiRoles ...string) (*Auth, func(claims jwt.MapClaims) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "kid": "test", "alg": "RS256", "use": "sig",
		"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
	}}})
	kf, err := keyfunc.NewJWKSetJSON(jwks)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.KeycloakConfig{Enabled: true, URL: "http://kc.test", Realm: "pms", ClientID: "pms-ui", UIRoles: uiRoles}
	sign := func(claims jwt.MapClaims) string {
		claims["iss"] = cfg.Issuer()
		claims["exp"] = time.Now().Add(time.Minute).Unix()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "test"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return &Auth{cfg: cfg, kf: kf}, sign
}

func status(t *testing.T, a *Auth, path, token string) int {
	t.Helper()
	app := fiber.New()
	app.Use(a.Middleware())
	app.Get("/*", func(c *fiber.Ctx) error { return c.SendStatus(200) })
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

func roles(r ...string) map[string]any { return map[string]any{"roles": r} }

func TestUIClientRestrictedToAllowedRoles(t *testing.T) {
	a, sign := testAuth(t, "workflow_admin")
	admin := sign(jwt.MapClaims{"sub": "1", "preferred_username": "wendy", "azp": "pms-ui", "realm_access": roles("workflow_admin")})
	operatorUI := sign(jwt.MapClaims{"sub": "2", "preferred_username": "olivia", "azp": "pms-ui", "realm_access": roles("operator")})
	system := sign(jwt.MapClaims{"sub": "3", "azp": "pms-api", "realm_access": roles("api_client")})

	cases := []struct {
		name, path, token string
		want              int
	}{
		{"admin in the UI", "/api/v1/orders", admin, 200},
		{"operator in the UI is refused", "/api/v1/orders", operatorUI, 403},
		{"operator may still load /me (to see why)", "/api/v1/me", operatorUI, 200},
		{"integrating system with its own client", "/api/v1/orders", system, 200},
		{"no token", "/api/v1/orders", "", 401},
	}
	for _, c := range cases {
		if got := status(t, a, c.path, c.token); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestUIAllowedRolesConfigurable(t *testing.T) {
	a, sign := testAuth(t, "workflow_admin", "approver")
	approverUI := sign(jwt.MapClaims{"sub": "4", "azp": "pms-ui", "realm_access": roles("approver")})
	if got := status(t, a, "/api/v1/approvals", approverUI); got != 200 {
		t.Fatalf("approver allowed by UI_ALLOWED_ROLES: got %d", got)
	}
	p, err := a.parse(approverUI)
	if err != nil || p.Client != "pms-ui" {
		t.Fatalf("client claim not mapped: %+v %v", p, err)
	}
}
