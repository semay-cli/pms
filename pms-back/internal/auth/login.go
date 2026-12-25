package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pms/internal/domain"
)

// In-app login: the UI posts username/password to the backend, which
// exchanges them with Keycloak (password grant on the UI client). The browser
// never talks to Keycloak and never sees its login page.

var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrLoginUnavailable   = errors.New("login server unreachable")
	ErrNotAllowed         = errors.New("not allowed to use this console")
)

// TokenSet is what Keycloak returns for a login or refresh.
type TokenSet struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresIn int    `json:"refresh_expires_in"`
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

func (a *Auth) realmURL() string {
	return strings.TrimRight(a.cfg.URL, "/") + "/realms/" + a.cfg.Realm + "/protocol/openid-connect"
}

// UIAllowed reports whether a principal may use the admin console.
func (a *Auth) UIAllowed(p *domain.Principal) bool { return p.HasRole(a.cfg.UIRoles...) }

// UIRoles returns the roles that may use the console.
func (a *Auth) UIRoles() []string { return a.cfg.UIRoles }

// PasswordLogin checks credentials with Keycloak and returns the tokens and
// the verified principal.
func (a *Auth) PasswordLogin(ctx context.Context, username, password string) (*TokenSet, *domain.Principal, error) {
	return a.grant(ctx, url.Values{"grant_type": {"password"}, "username": {username}, "password": {password}, "scope": {"openid"}})
}

// Refresh exchanges a refresh token for new tokens (Keycloak rotates it).
func (a *Auth) Refresh(ctx context.Context, refreshToken string) (*TokenSet, *domain.Principal, error) {
	return a.grant(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
}

// Logout ends the Keycloak session behind a refresh token (best effort).
func (a *Auth) Logout(ctx context.Context, refreshToken string) error {
	form := url.Values{"client_id": {a.cfg.ClientID}, "refresh_token": {refreshToken}}
	res, err := a.post(ctx, a.realmURL()+"/logout", form)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("keycloak logout: HTTP %d", res.StatusCode)
	}
	return nil
}

func (a *Auth) grant(ctx context.Context, form url.Values) (*TokenSet, *domain.Principal, error) {
	if !a.cfg.Enabled {
		return nil, nil, errors.New("authentication is disabled (KEYCLOAK_ENABLED=false)")
	}
	form.Set("client_id", a.cfg.ClientID)
	res, err := a.post(ctx, a.realmURL()+"/token", form)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrLoginUnavailable, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var kerr struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &kerr)
		switch {
		case kerr.Error == "invalid_grant" && strings.Contains(strings.ToLower(kerr.Description), "invalid user credentials"):
			return nil, nil, ErrInvalidCredentials
		case kerr.Error == "invalid_grant":
			// disabled account, required action pending, expired refresh token...
			return nil, nil, fmt.Errorf("%w: %s", ErrInvalidCredentials, kerr.Description)
		case res.StatusCode >= 500:
			return nil, nil, fmt.Errorf("%w: HTTP %d", ErrLoginUnavailable, res.StatusCode)
		default:
			return nil, nil, fmt.Errorf("login refused by keycloak: %s %s", kerr.Error, kerr.Description)
		}
	}
	var ts TokenSet
	if err := json.Unmarshal(body, &ts); err != nil || ts.AccessToken == "" {
		return nil, nil, fmt.Errorf("%w: unexpected token response", ErrLoginUnavailable)
	}
	p, err := a.parse(ts.AccessToken)
	if err != nil {
		return nil, nil, fmt.Errorf("token from keycloak failed verification: %w", err)
	}
	return &ts, p, nil
}

func (a *Auth) post(ctx context.Context, u string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return httpClient.Do(req)
}
