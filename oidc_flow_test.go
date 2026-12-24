package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A stand-in identity provider: discovery, keys and the code exchange.
type fakeProvider struct {
	server         *httptest.Server
	subject, claim string
	nonce          string
	email          string
	verified       any
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := generateOIDCTestKey()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeProvider{}
	enc := base64.RawURLEncoding.EncodeToString
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := f.server.URL
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			send(w, 200, oidcDiscovery{Issuer: base, AuthorizationEndpoint: base + "/authorize", TokenEndpoint: base + "/token", JWKSURI: base + "/keys"})
		case "/keys":
			e := binary.BigEndian.AppendUint32(nil, uint32(key.E))
			send(w, 200, map[string]any{"keys": []any{map[string]any{"kid": "k1", "kty": "RSA", "n": enc(key.N.Bytes()), "e": enc(e)}}})
		case "/token":
			header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
			claims, _ := json.Marshal(map[string]any{"iss": base, "sub": f.subject, "aud": "cairn", "nonce": f.nonce, "tenant_id": f.claim, "email": f.email, "email_verified": f.verified,
				"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()})
			body := enc(header) + "." + enc(claims)
			hash := sha256.Sum256([]byte(body))
			signature, _ := rsa.SignPKCS1v15(nil, key, crypto.SHA256, hash[:])
			send(w, 200, map[string]string{"id_token": body + "." + enc(signature)})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

// signIn walks the browser's side of the flow and returns where it lands.
func (f *fakeProvider) signIn(t *testing.T, a *application, h http.Handler, subject, claim, hint string) (string, *http.Cookie) {
	t.Helper()
	f.subject, f.claim = subject, claim
	call := func(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://127.0.0.1"+target, nil)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	start := call("/api/v1/login/oidc?tenant=" + url.QueryEscape(hint))
	var out map[string]string
	if err := json.Unmarshal(start.Body.Bytes(), &out); err != nil || start.Code != 200 {
		t.Fatal("start", start.Code, start.Body.String())
	}
	to, err := url.Parse(out["authorization_url"])
	if err != nil {
		t.Fatal(err)
	}
	f.nonce = to.Query().Get("nonce")
	done := call("/api/v1/login/oidc/callback?code=c&state="+url.QueryEscape(to.Query().Get("state")), start.Result().Cookies()...)
	if done.Code != http.StatusSeeOther {
		t.Fatal("the callback must send the browser back to the console:", done.Code, done.Body.String())
	}
	for _, c := range done.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return done.Header().Get("Location"), c
		}
	}
	return done.Header().Get("Location"), nil
}

func TestProviderRefusalIsExplained(t *testing.T) {
	s := testStore(t, t.TempDir())
	f := newFakeProvider(t)
	a := newApplication(s, appOptions{OIDC: oidcConfig{Issuer: f.server.URL, Audience: "cairn", ClientID: "cairn", ClientSecret: "s", RedirectURL: "http://127.0.0.1/api/v1/login/oidc/callback"}})
	a.oidcTransport = f.server.Client().Transport
	h := a.routes()
	for description, want := range map[string]string{
		"Already found an entry for username Google_123.":   "SSO_LINKED",
		"PreSignUp failed with error CAIRN_USE_PROVIDER.":   "SSO_USE_PROVIDER",
		"<script>anything the link's author wrote</script>": "OIDC_REFUSED",
	} {
		start := httptest.NewRecorder()
		h.ServeHTTP(start, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc", nil))
		var out map[string]string
		json.Unmarshal(start.Body.Bytes(), &out)
		to, err := url.Parse(out["authorization_url"])
		if err != nil || start.Code != 200 {
			t.Fatal("start", start.Code, err)
		}
		query := url.Values{"error": {"invalid_request"}, "error_description": {description}, "state": {to.Query().Get("state")}}
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc/callback?"+query.Encode(), nil)
		for _, c := range start.Result().Cookies() {
			r.AddCookie(c)
		}
		done := httptest.NewRecorder()
		h.ServeHTTP(done, r)
		if got := done.Header().Get("Location"); got != "/console/?sso_error="+want {
			t.Error(description, "landed on", got)
		}
	}
}

func TestSingleSignOn(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	f := newFakeProvider(t)
	a := newApplication(s, appOptions{OIDC: oidcConfig{Issuer: f.server.URL, Audience: "cairn", ClientID: "cairn", ClientSecret: "s", RedirectURL: "http://127.0.0.1/api/v1/login/oidc/callback"}})
	a.oidcTransport = f.server.Client().Transport
	h := a.routes()
	member := func(tenant, subject, role string) {
		if _, err := s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,?,?,0)", tenant, subject, role); err != nil {
			t.Fatal(err)
		}
	}
	member(otherTenant, "sam", "owner")
	member(otherTenant, "kim", "viewer")
	member("tenant_default", "kim", "admin")

	sessionTenant := func(c *http.Cookie) (string, string) {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/session", nil)
		r.AddCookie(c)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out struct {
			Role   string `json:"role"`
			Tenant string `json:"tenant_id"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		return out.Tenant, out.Role
	}
	for name, c := range map[string]struct{ subject, claim, hint, tenant, role string }{
		"only membership":  {"sam", "", "", otherTenant, "owner"},
		"chosen tenant":    {"kim", "", otherTenant, otherTenant, "viewer"},
		"provider decides": {"kim", "tenant_default", otherTenant, "tenant_default", "admin"},
	} {
		landed, cookie := f.signIn(t, a, h, c.subject, c.claim, c.hint)
		if landed != "/console/" || cookie == nil {
			t.Fatal(name, "did not sign in:", landed)
		}
		if tenant, role := sessionTenant(cookie); tenant != c.tenant || role != c.role {
			t.Error(name, "signed in as", tenant, role)
		}
	}
	for name, c := range map[string]struct{ subject, claim, hint, code string }{
		"stranger":            {"eve", "", "", "FORBIDDEN"},
		"someone else's":      {"sam", "", "tenant_default", "FORBIDDEN"},
		"two organisations":   {"kim", "", "", "OIDC_TENANT"},
		"local account names": {"admin", "", "", "FORBIDDEN"},
	} {
		landed, cookie := f.signIn(t, a, h, c.subject, c.claim, c.hint)
		if cookie != nil || !strings.HasPrefix(landed, "/console/?sso_error="+c.code) {
			t.Error(name, "->", landed, cookie != nil)
		}
	}
}

// A new tenant has no one who can sign in until the operator adds its first owner.
func TestPlatformAdministratorAddsFirstMember(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	a := newApplication(s, appOptions{})
	add := func(p principal) error {
		r := httptest.NewRequest("PUT", "/api/v1/members/sam?tenant="+otherTenant, strings.NewReader(`{"subject":"sam","role":"owner"}`))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(asPrincipal(r.Context(), p))
		r.SetPathValue("subject", "sam")
		_, err := a.addMember(nil, r)
		return err
	}
	if add(principal{ID: "x", Type: "owner", TenantID: "tenant_default"}) == nil {
		t.Fatal("a tenant owner added a member to another tenant")
	}
	if err := add(principal{ID: "admin", Type: "admin", TenantID: "tenant_default", PlatformAdmin: true}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.catalog.QueryRow("SELECT count(*) FROM tenant_memberships m JOIN audit_log a ON a.tenant_id=m.tenant_id AND a.action='tenant_member_update' WHERE m.tenant_id=? AND m.subject='sam'", otherTenant).Scan(&n); err != nil || n != 1 {
		t.Fatal("the member or the tenant's audit record is missing", n, err)
	}
}
