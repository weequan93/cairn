package main

import (
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const oidcStateCookie = "cairn_oidc_state"

func (a *application) oidcHTTPClient() *http.Client {
	return &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (a *application) oidcDiscovery() (oidcDiscovery, error) {
	if a.options.OIDC.Issuer == "" {
		return oidcDiscovery{}, errors.New("OIDC is not configured")
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(a.options.OIDC.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return oidcDiscovery{}, err
	}
	resp, err := a.oidcHTTPClient().Do(req)
	if err != nil {
		return oidcDiscovery{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return oidcDiscovery{}, errors.New("OIDC discovery failed")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return oidcDiscovery{}, err
	}
	return parseOIDCDiscovery(raw, a.options.OIDC.Issuer)
}

func (a *application) oidcStart(w http.ResponseWriter, r *http.Request) (any, error) {
	d, err := a.oidcDiscovery()
	if err != nil {
		return nil, failure(503, "OIDC_UNAVAILABLE", "OIDC provider discovery failed", "Check the configured issuer and network access.")
	}
	nonce := randomText(24)
	stateValue := randomText(24)
	state := signOIDCState(a.confirmKey, stateValue, time.Now().UTC())
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: state + "|" + stateValue + "|" + nonce, Path: "/api/v1/login/oidc", HttpOnly: true, Secure: a.options.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	url, err := buildOIDCAuthorizeURL(d.AuthorizationEndpoint, a.options.OIDC.ClientID, a.options.OIDC.RedirectURL, state, nonce)
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization_url": url}, nil
}

func (a *application) oidcCallback(w http.ResponseWriter, r *http.Request) (any, error) {
	cookie, err := r.Cookie(oidcStateCookie)
	if err != nil {
		return nil, failure(400, "OIDC_STATE", "Missing OIDC state", "Restart the sign-in flow.")
	}
	parts := strings.Split(cookie.Value, "|")
	if len(parts) != 3 || !verifyOIDCState(a.confirmKey, parts[0], parts[1], time.Now().UTC()) {
		return nil, failure(400, "OIDC_STATE", "Invalid OIDC state", "Restart the sign-in flow.")
	}
	if r.URL.Query().Get("state") != parts[0] {
		return nil, failure(400, "OIDC_STATE", "OIDC state mismatch", "Restart the sign-in flow.")
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		return nil, failure(400, "OIDC_CODE", "Missing authorization code", "Restart the sign-in flow.")
	}
	d, err := a.oidcDiscovery()
	if err != nil {
		return nil, failure(503, "OIDC_UNAVAILABLE", "OIDC provider discovery failed", "Check the configured issuer and network access.")
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {a.options.OIDC.ClientID}, "client_secret": {a.options.OIDC.ClientSecret}, "redirect_uri": {a.options.OIDC.RedirectURL}}
	req, err := http.NewRequest(http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.oidcHTTPClient().Do(req)
	if err != nil {
		return nil, failure(503, "OIDC_TOKEN", "OIDC token exchange failed", "Check provider connectivity.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, failure(401, "OIDC_TOKEN", "OIDC token exchange rejected", "Restart the sign-in flow.")
	}
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&tokens); err != nil || tokens.IDToken == "" {
		return nil, failure(401, "OIDC_TOKEN", "OIDC response did not include an id_token", "Restart the sign-in flow.")
	}
	keys, err := a.oidcKeys(d.JWKSURI)
	if err != nil {
		return nil, failure(503, "OIDC_KEYS", "OIDC signing keys unavailable", "Retry after the provider is reachable.")
	}
	claims, err := verifyOIDCIDToken(tokens.IDToken, oidcProvider{Issuer: a.options.OIDC.Issuer, Audience: a.options.OIDC.Audience, Keys: keys}, parts[2], time.Now().UTC())
	if err != nil {
		return nil, failure(401, "OIDC_TOKEN", "OIDC token validation failed", "Restart the sign-in flow.")
	}
	tenant := claims.Tenant
	if tenant == "" {
		tenant = "tenant_default"
	}
	role, err := a.oidcMembershipRole(tenant, claims.Subject)
	if err != nil {
		return nil, err
	}
	p := principal{ID: claims.Subject, Type: role, TenantID: tenant, IP: ipOf(r.RemoteAddr), CSRF: randomText(32)}
	sid := randomText(32)
	now := time.Now()
	a.sessionMu.Lock()
	a.sessions[digest(sid)] = &session{role: role, tenant: tenant, csrf: p.CSRF, issued: now, used: now}
	a.sessionMu.Unlock()
	http.SetCookie(w, a.cookie(r, sid, int(sessionLifetime.Seconds())))
	_ = logAction(a.catalog, p, "oidc_login", claims.Subject, "OIDC sign-in")
	return a.sessionInfo(p), nil
}

// oidcMembershipRole authorizes an OIDC subject only when its tenant is
// available and the subject has an explicit membership in that tenant.
func (a *application) oidcMembershipRole(tenant, subject string) (string, error) {
	if !validName(tenant, 100) || !validName(subject, 200) {
		return "", forbidden()
	}
	if err := a.requireActiveTenant(principal{TenantID: tenant}); err != nil {
		return "", err
	}
	var role string
	if err := a.catalog.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, subject).Scan(&role); err != nil {
		return "", forbidden()
	}
	if !validOIDCRole(role) {
		return "", forbidden()
	}
	return role, nil
}

func validOIDCRole(role string) bool {
	return role == "owner" || role == "admin" || role == "operator" || role == "viewer"
}

func (a *application) oidcKeys(endpoint string) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.oidcHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("JWKS failed")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, err
	}
	return parseOIDCJWKS(raw)
}
