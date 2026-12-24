package main

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const oidcStateCookie = "cairn_oidc_state"

func (a *application) oidcHTTPClient() *http.Client {
	return &http.Client{Transport: a.oidcTransport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
	if err := a.visitors.check("login:"+visitor(r.RemoteAddr), 12); err != nil {
		return nil, err
	}
	// Which tenant to sign in to, when the provider does not say.
	hint := r.URL.Query().Get("tenant")
	if hint != "" && !validName(hint, 100) {
		return nil, invalid("Invalid tenant")
	}
	provider := r.URL.Query().Get("provider")
	if provider != "" && !slices.Contains(a.options.OIDC.Providers, provider) {
		return nil, invalid("Unknown sign-in provider")
	}
	d, err := a.oidcDiscovery()
	if err != nil {
		return nil, failure(503, "OIDC_UNAVAILABLE", "OIDC provider discovery failed", "Check the configured issuer and network access.")
	}
	nonce := randomText(24)
	stateValue := randomText(24)
	state := signOIDCState(a.confirmKey, stateValue, time.Now().UTC())
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: state + "|" + stateValue + "|" + nonce + "|" + base64.RawURLEncoding.EncodeToString([]byte(hint)), Path: "/api/v1/login/oidc", HttpOnly: true, Secure: a.options.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	target, err := buildOIDCAuthorizeURL(d.AuthorizationEndpoint, a.options.OIDC.ClientID, a.options.OIDC.RedirectURL, state, nonce)
	if err != nil {
		return nil, err
	}
	if provider != "" {
		target += "&identity_provider=" + url.QueryEscape(provider)
	}
	return map[string]string{"authorization_url": target}, nil
}

// providerRefusal names the two answers a user pool with the account linking
// trigger (deploy/cognito) gives on purpose. The description is matched, never
// shown: anyone can craft the link that carries it.
func providerRefusal(description string) error {
	switch {
	case strings.Contains(description, "Already found an entry for username"):
		return failure(409, "SSO_LINKED", "The sign-in method was added to your account", "Sign in once more.")
	case strings.Contains(description, "CAIRN_USE_PROVIDER"):
		return failure(409, "SSO_USE_PROVIDER", "This email already signs in with another method", "Use the method you signed up with.")
	}
	return failure(401, "OIDC_REFUSED", "The sign-in provider refused the request", "Restart the sign-in flow.")
}

func (a *application) oidcCallback(w http.ResponseWriter, r *http.Request) (any, error) {
	cookie, err := r.Cookie(oidcStateCookie)
	if err != nil {
		return nil, failure(400, "OIDC_STATE", "Missing OIDC state", "Restart the sign-in flow.")
	}
	parts := strings.Split(cookie.Value, "|")
	if len(parts) < 3 || len(parts) > 4 || !verifyOIDCState(a.confirmKey, parts[0], parts[1], time.Now().UTC()) {
		return nil, failure(400, "OIDC_STATE", "Invalid OIDC state", "Restart the sign-in flow.")
	}
	if r.URL.Query().Get("state") != parts[0] {
		return nil, failure(400, "OIDC_STATE", "OIDC state mismatch", "Restart the sign-in flow.")
	}
	if r.URL.Query().Get("error") != "" {
		return nil, providerRefusal(r.URL.Query().Get("error_description"))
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
	// "admin" and "viewer" are the local accounts, and hold memberships of
	// their own. A provider account of the same name must not inherit them.
	if claims.Subject == "admin" || claims.Subject == "viewer" {
		return nil, forbidden()
	}
	var hint []byte
	if len(parts) == 4 {
		hint, _ = base64.RawURLEncoding.DecodeString(parts[3])
	}
	email := claims.verifiedEmail()
	if a.signup() != "" && email == "" {
		return nil, failure(403, "EMAIL_UNVERIFIED", "A verified email is required", "Verify the address with the identity provider.")
	}
	if email != "" {
		if err := a.rememberAccount(claims.Subject, email); err != nil {
			return nil, err
		}
	}
	tenant, err := a.oidcTenant(claims.Subject, claims.Tenant, string(hint))
	if err != nil {
		return nil, err
	}
	// With sign-up on, an account with no organisation gets a session that can
	// only create or join one.
	var role string
	if tenant != "" || a.signup() == "" {
		if role, err = a.consoleRole(tenant, claims.Subject); err != nil {
			return nil, err
		}
	}
	p := principal{ID: claims.Subject, Type: role, TenantID: tenant, IP: ipOf(r.RemoteAddr), CSRF: randomText(32)}
	if err := a.recordTerms(p); err != nil {
		return nil, err
	}
	if err := a.openSession(w, r, randomText(32), p, time.Now()); err != nil {
		return nil, err
	}
	_ = logAction(a.catalog, p, "oidc_login", claims.Subject, "OIDC sign-in")
	return a.sessionInfo(p), nil
}

// oidcReturn ends the browser's round trip to the provider back in the console,
// which explains a refusal from its code.
func (a *application) oidcReturn(w http.ResponseWriter, r *http.Request) (any, error) {
	target := "/console/"
	err := a.visitors.check("login-return:"+visitor(r.RemoteAddr), 24)
	if err == nil {
		_, err = a.oidcCallback(w, r)
	}
	if err != nil {
		code := "FAILED"
		var known *apiError
		if errors.As(err, &known) {
			code = known.body.Code
		} else {
			slog.Warn("single sign-on failed", "error", err)
		}
		target += "?sso_error=" + url.QueryEscape(code)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
	return nil, nil
}

// oidcTenant picks the tenant to sign in to: the provider's claim, else the one
// the person named, else their only membership. Membership is checked after.
func (a *application) oidcTenant(subject, claim, hint string) (string, error) {
	if claim != "" {
		return claim, nil
	}
	if hint != "" {
		return hint, nil
	}
	rows, err := a.catalog.Query(`SELECT m.tenant_id,t.status='active' FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id AND t.status IN ('active','suspended')
 WHERE m.subject=? ORDER BY t.status='active' DESC,m.created_at DESC,m.tenant_id LIMIT 2`, subject)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	found := []string{}
	for rows.Next() {
		var id string
		var active bool
		if err := rows.Scan(&id, &active); err != nil {
			return "", err
		}
		// A suspended organisation is only entered when there is no other.
		if active || len(found) == 0 {
			found = append(found, id)
		}
	}
	switch {
	case len(found) == 0:
		return "", rows.Err()
	case len(found) == 1 || a.signup() != "":
		// The console can switch afterwards.
		return found[0], rows.Err()
	}
	return "", failure(409, "OIDC_TENANT", "Choose an organisation", "Enter the organisation ID and sign in again.")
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
