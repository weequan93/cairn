package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type signupInstance struct {
	t *testing.T
	s *store
	f *fakeProvider
	a *application
	h http.Handler
}

func newSignupInstance(t *testing.T, mode string) *signupInstance {
	t.Helper()
	i := &signupInstance{t: t, s: testStore(t, t.TempDir()), f: newFakeProvider(t)}
	i.start(mode)
	return i
}

// start runs a fresh application over the same data, as a restart does.
func (i *signupInstance) start(mode string) {
	i.a = newApplication(i.s, appOptions{AdminPassword: "admin-test", OIDC: oidcConfig{
		Issuer: i.f.server.URL, Audience: "cairn", ClientID: "cairn", ClientSecret: "s",
		RedirectURL: "http://127.0.0.1/api/v1/login/oidc/callback", Signup: mode,
		Providers: []string{"Google", "COGNITO"}, LogoutURL: "https://id.example.test/logout",
	}})
	i.a.oidcTransport = i.f.server.Client().Transport
	i.h = i.a.routes()
}

// signIn returns the console as that account sees it, or where it was refused.
func (i *signupInstance) signIn(subject, email string) (*webClient, string) {
	i.t.Helper()
	i.f.email, i.f.verified = email, true
	landed, cookie := i.f.signIn(i.t, i.a, i.h, subject, "", "")
	if cookie == nil {
		return nil, landed
	}
	c := &webClient{t: i.t, h: i.h, cookie: cookie}
	c.csrf = c.request("GET", "session", nil)["csrf"].(string)
	return c, landed
}

// join invites an account into the owner's organisation and accepts as them.
func (i *signupInstance) join(owner *webClient, subject, email, role string) *webClient {
	i.t.Helper()
	token := owner.request("POST", "invitations", map[string]string{"email": email, "role": role})["token"]
	c, _ := i.signIn(subject, email)
	c.follow("POST", "invitations/accept", map[string]any{"token": token})
	return c
}

func TestMembersJoinOnlyByInvitation(t *testing.T) {
	i := newSignupInstance(t, "open")
	kim, _ := i.signIn("kim-sub", "kim@example.test")
	kim.follow("POST", "organizations", map[string]string{"name": "Acme"})
	lee, _ := i.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Lee"})
	if w := kim.call("PUT", "members/lee-sub", map[string]string{"subject": "lee-sub", "role": "viewer"}, 409); !strings.Contains(w.Body.String(), "INVITE_REQUIRED") {
		t.Fatal(w.Body.String())
	}
	var joined int
	if err := i.s.catalog.QueryRow("SELECT count(*) FROM tenant_memberships WHERE subject='lee-sub'").Scan(&joined); err != nil || joined != 1 {
		t.Fatal("added without consent", joined, err)
	}
	i.join(kim, "lee-sub", "lee@example.test", "viewer")
	kim.call("PUT", "members/lee-sub", map[string]string{"subject": "lee-sub", "role": "admin"}, 200)
}

// follow adopts the replacement session an organisation change hands out.
func (c *webClient) follow(method, path string, in any) map[string]any {
	c.t.Helper()
	w := c.call(method, path, in, 200)
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == sessionCookie {
			c.cookie = cookie
		}
	}
	out := c.request("GET", "session", nil)
	c.csrf = out["csrf"].(string)
	return out
}

func TestSignUpCreatesAnOrganisation(t *testing.T) {
	i := newSignupInstance(t, "open")
	c, landed := i.signIn("kim-sub", "Kim@Example.test")
	if c == nil {
		t.Fatal(landed)
	}
	session := c.request("GET", "session", nil)
	if session["role"] != "" || session["tenant_id"] != "" || session["email"] != "kim@example.test" || len(session["can"].([]any)) != 0 {
		t.Fatal("a new account must have no organisation", session)
	}
	// Nothing of the default organisation is reachable.
	for _, path := range []string{"overview", "services", "members", "keys"} {
		c.call("GET", path, nil, 403)
	}

	session = c.follow("POST", "organizations", map[string]string{"name": "Acme"})
	tenant := session["tenant_id"].(string)
	if session["role"] != "owner" || tenant == "tenant_default" {
		t.Fatal(session)
	}
	c.call("GET", "overview", nil, 200)
	q, err := i.s.quotaFor(tenant)
	if err != nil || q.BytesMonthly != plans[0].BytesMonthly || q.QueriesMonthly != plans[0].QueriesMonthly {
		t.Fatal("the free limits are missing", q, err)
	}

	// Another customer may use the same name without learning it was taken.
	other, _ := i.signIn("lee-sub", "lee@example.test")
	other.follow("POST", "organizations", map[string]string{"name": "Acme"})
	// And cannot reach the first one.
	other.call("POST", "organizations/"+tenant+"/session", nil, 403)

	for n := 1; n < maxOwnedOrganisations; n++ {
		c.follow("POST", "organizations", map[string]string{"name": "Acme " + string(rune('A'+n))})
	}
	c.call("POST", "organizations", map[string]string{"name": "One too many"}, 409)
	if session = c.follow("POST", "organizations/"+tenant+"/session", nil); session["tenant_id"] != tenant {
		t.Fatal("did not switch back", session)
	}
	if n := len(c.request("GET", "organizations", nil)["items"].([]any)); n != maxOwnedOrganisations {
		t.Fatal("organisations listed:", n)
	}
}

func TestSignUpNeedsAVerifiedEmail(t *testing.T) {
	i := newSignupInstance(t, "open")
	for _, verified := range []any{false, "false", nil} {
		i.f.email, i.f.verified = "kim@example.test", verified
		landed, cookie := i.f.signIn(t, i.a, i.h, "kim-sub", "", "")
		if cookie != nil || !strings.Contains(landed, "EMAIL_UNVERIFIED") {
			t.Error(verified, "signed in:", landed)
		}
	}
	// Some providers send the flag as a string.
	i.f.verified = "true"
	if _, cookie := i.f.signIn(t, i.a, i.h, "kim-sub", "", ""); cookie == nil {
		t.Error("a verified address was refused")
	}
}

func TestInvitationBindsTheAddress(t *testing.T) {
	i := newSignupInstance(t, "invite")
	admin := signIn(t, i.a, i.h, "tenant_default", "admin")
	admin.call("POST", "invitations", map[string]string{"email": "not an address", "role": "viewer"}, 422)
	admin.call("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "owner"}, 403)
	out := admin.request("POST", "invitations", map[string]string{"email": "Sam@Example.test", "role": "operator"})
	token := out["token"].(string)
	var stored int
	if err := i.s.catalog.QueryRow("SELECT count(*) FROM invitations WHERE token_hash=?", token).Scan(&stored); err != nil || stored != 0 {
		t.Fatal("the invitation secret is stored", stored, err)
	}

	thief, _ := i.signIn("eve-sub", "eve@example.test")
	thief.call("POST", "invitations/accept", map[string]string{"token": token}, 403)
	// Closed sign-up: no organisation of one's own either.
	thief.call("POST", "organizations", map[string]string{"name": "Eve"}, 403)

	sam, _ := i.signIn("sam-sub", "sam@example.test")
	session := sam.follow("POST", "invitations/accept", map[string]string{"token": token})
	if session["role"] != "operator" || session["tenant_id"] != "tenant_default" {
		t.Fatal(session)
	}
	sam.call("POST", "invitations/accept", map[string]string{"token": token}, 404)
	// The member list names people, not just identifiers.
	if !strings.Contains(admin.call("GET", "members", nil, 200).Body.String(), "sam@example.test") {
		t.Error("the member's address is not listed")
	}

	// A revoked invitation is dead.
	out = admin.request("POST", "invitations", map[string]string{"email": "lee@example.test", "role": "viewer"})
	id := out["invitation"].(map[string]any)["id"].(string)
	admin.call("DELETE", "invitations/"+id, map[string]bool{"confirm": true}, 200)
	lee, _ := i.signIn("lee-sub", "lee@example.test")
	lee.call("POST", "invitations/accept", map[string]string{"token": out["token"].(string)}, 404)
}

func TestSessionsSurviveARestart(t *testing.T) {
	i := newSignupInstance(t, "open")
	c, _ := i.signIn("kim-sub", "kim@example.test")
	tenant := c.follow("POST", "organizations", map[string]string{"name": "Acme"})["tenant_id"].(string)
	local := &webClient{t: t, h: i.h}
	local.login("admin")

	i.start("open")
	c.h, local.h = i.h, i.h
	if session := c.request("GET", "session", nil); session["tenant_id"] != tenant {
		t.Fatal(session)
	}
	local.call("GET", "session", nil, 401) // password accounts sign in again

	out := c.request("POST", "logout", map[string]any{})
	if out["redirect"] != "https://id.example.test/logout" {
		t.Error("the provider stays signed in", out)
	}
	i.start("open")
	c.h = i.h
	c.call("GET", "session", nil, 401)
}

func TestProviderButtons(t *testing.T) {
	i := newSignupInstance(t, "open")
	start := func(query string) (int, string) {
		w := httptest.NewRecorder()
		i.h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc"+query, nil))
		return w.Code, w.Body.String()
	}
	if code, body := start("?provider=Google"); code != 200 || !strings.Contains(body, "identity_provider=Google") {
		t.Error(code, body)
	}
	if code, _ := start("?provider=Unknown"); code != 422 {
		t.Error("an unlisted provider was accepted", code)
	}
}

func TestOneAccountCannotFillTheSessionTable(t *testing.T) {
	i := newSignupInstance(t, "open")
	first := signIn(t, i.a, i.h, "tenant_default", "viewer")
	for range maxSessionsPerAccount {
		signIn(t, i.a, i.h, "tenant_default", "viewer")
	}
	first.call("GET", "session", nil, 401) // the oldest gave way
	if n := len(i.a.sessions); n != maxSessionsPerAccount {
		t.Fatal("sessions held:", n)
	}
}
