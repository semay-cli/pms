package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// fakeKeycloak answers the token endpoint like Keycloak does for the password
// and refresh_token grants, issuing tokens signed with the test key.
func fakeKeycloak(t *testing.T, a *Auth, sign func(jwt.MapClaims) string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/realms/pms/protocol/openid-connect/token") || r.Form.Get("client_id") != "pms-ui" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		user := ""
		switch r.Form.Get("grant_type") {
		case "password":
			switch r.Form.Get("username") + "/" + r.Form.Get("password") {
			case "wendy/right":
				user = "wendy"
			case "disabled/right":
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Account disabled"}`))
				return
			default:
				w.WriteHeader(401)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid user credentials"}`))
				return
			}
		case "refresh_token":
			if r.Form.Get("refresh_token") != "rt-wendy" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token is not active"}`))
				return
			}
			user = "wendy"
		}
		at := sign(jwt.MapClaims{"sub": "u-" + user, "preferred_username": user, "azp": "pms-ui", "realm_access": roles("workflow_admin")})
		_, _ = w.Write([]byte(`{"access_token":"` + at + `","expires_in":300,"refresh_token":"rt-` + user + `","refresh_expires_in":1800}`))
	}))
	t.Cleanup(srv.Close)
	a.cfg.URL = srv.URL
	a.cfg.PublicURL = "http://kc.test" // issuer stays the public URL, as with Keycloak's KC_HOSTNAME
	return srv
}

func TestPasswordLogin(t *testing.T) {
	a, sign := testAuth(t, "workflow_admin")
	fakeKeycloak(t, a, sign)
	ctx := context.Background()

	ts, p, err := a.PasswordLogin(ctx, "wendy", "right")
	if err != nil || p.Username != "wendy" || p.Client != "pms-ui" || ts.RefreshToken != "rt-wendy" || !a.UIAllowed(p) {
		t.Fatalf("good login: %+v %+v %v", ts, p, err)
	}
	if _, _, err := a.PasswordLogin(ctx, "wendy", "wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("bad password: want ErrInvalidCredentials, got %v", err)
	}
	if _, _, err := a.PasswordLogin(ctx, "disabled", "right"); !errors.Is(err, ErrInvalidCredentials) || !strings.Contains(err.Error(), "Account disabled") {
		t.Fatalf("disabled account: %v", err)
	}
	if _, p, err := a.Refresh(ctx, "rt-wendy"); err != nil || p.Username != "wendy" {
		t.Fatalf("refresh: %v", err)
	}
	if _, _, err := a.Refresh(ctx, "rt-stolen"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("bad refresh token: %v", err)
	}
	a.cfg.URL = "http://127.0.0.1:1" // nothing listens
	if _, _, err := a.PasswordLogin(ctx, "wendy", "right"); !errors.Is(err, ErrLoginUnavailable) {
		t.Fatalf("unreachable: want ErrLoginUnavailable, got %v", err)
	}
}
