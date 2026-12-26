package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// signIn opens a console session for a member, as single sign-on would.
func signIn(t *testing.T, a *application, h http.Handler, tenant, role string) *webClient {
	t.Helper()
	w := httptest.NewRecorder()
	p := principal{ID: role + "@example.test", Type: role, TenantID: tenant, CSRF: randomText(32)}
	if err := a.openSession(w, httptest.NewRequest("GET", "/", nil), randomText(32), p, time.Now()); err != nil {
		t.Fatal(err)
	}
	return &webClient{t: t, h: h, cookie: w.Result().Cookies()[0], csrf: p.CSRF}
}

func (c *webClient) status(method, path string) int {
	req := httptest.NewRequest(method, "http://127.0.0.1/api/v1/"+path, bytes.NewReader([]byte("{}")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Cairn-CSRF", c.csrf)
	req.AddCookie(c.cookie)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, req)
	return w.Code
}

// The lowest role that may call each console endpoint, as docs/17 sets it out.
// "platform" endpoints are closed to every organisation role.
var endpointRoles = map[string]string{
	"GET session": "viewer", "GET overview": "viewer", "GET services": "viewer",
	"POST assist/filters": "viewer",
	"PUT organization":    "owner",
	"GET organizations":   "viewer", "POST organizations": "viewer",
	"POST organizations/{id}/session": "viewer", "POST organizations/{id}/restore": "viewer", "POST invitations/accept": "viewer", "POST invitations/{id}/decline": "viewer",
	"POST organizations/{id}/leave": "viewer", "DELETE account": "viewer",
	"GET organization/export": "owner", "POST organization/close": "owner",
	"GET plan": "operator", "GET notices": "operator", "POST billing/checkout": "owner", "POST billing/portal": "owner",
	"GET invitations": "admin", "POST invitations": "admin", "DELETE invitations/{id}": "admin", "POST logs/search": "viewer", "GET logs/{id}": "viewer",
	"GET logs/{id}/payload": "viewer", "GET traces/{id}": "viewer", "POST logout": "viewer",

	"POST assist/parser": "operator", "GET usage": "operator", "GET quota": "operator",
	"GET alerts": "operator", "POST alerts": "operator", "PUT alerts/{id}": "operator",
	"DELETE alerts/{id}": "operator", "GET alerts/events": "operator", "POST alerts/{id}/evaluate": "operator", "POST alerts/{id}/test": "operator",
	"POST parsers/detect": "operator", "POST parsers/preview": "operator", "GET parsers": "operator",
	"GET parsers/{id}": "operator", "GET parsers/{id}/failures": "operator", "POST parsers": "operator",
	"PUT parsers/{id}": "operator", "DELETE parsers/{id}": "operator", "POST parsers/{id}/backtest": "operator",
	"POST parsers/{id}/reparse": "operator", "POST parsers/{id}/{action}": "operator",
	"GET sources": "operator", "POST sources": "operator", "PUT sources/{id}/timezone": "operator",
	"POST sources/{id}/reissue": "operator", "DELETE sources/{id}": "operator",
	"GET sources/{id}/first-log": "operator", "GET sources/{id}/failures": "operator",
	"GET keys": "operator", "POST keys": "operator", "POST keys/{id}/rotate": "operator",
	"POST keys/{id}/revoke": "operator", "PUT keys/{id}/limit": "operator", "GET keys/{id}/usage": "operator",

	"GET audit": "admin", "POST deletions/estimate": "admin", "POST deletions": "admin",
	"GET deletions": "admin", "GET deletions/{id}": "admin", "GET retention": "admin", "PUT retention": "admin",
	"GET members": "admin", "PUT members/{subject}": "admin", "DELETE members/{subject}": "admin",
	"GET tenants": "admin",

	"PUT quota": "platform", "GET billing": "platform", "GET billing/export": "platform",
	"PUT billing/prices": "platform", "GET storage": "platform", "POST storage/test": "platform",
	"PUT storage/price": "platform", "POST tenants": "platform", "PUT tenants/{id}": "platform",
	"GET platform/organizations": "platform", "GET platform/health": "platform", "GET platform/audit": "platform",
	"POST platform/organizations/{id}/owner": "platform", "GET platform/accounts": "platform", "PUT platform/accounts": "platform",
	"GET platform/announcements": "platform", "POST platform/announcements": "platform", "DELETE platform/announcements/{id}": "platform",
	"GET announcements": "viewer", "POST terms": "viewer", "POST logs/download": "operator",
	"GET account/sessions": "viewer", "DELETE account/sessions": "viewer", "DELETE account/sessions/{id}": "viewer",
}

// Every role tries every endpoint, so an endpoint cannot be added without
// saying who may call it.
func TestEveryEndpointAgainstEveryRole(t *testing.T) {
	source, err := os.ReadFile("control.go")
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for _, m := range regexp.MustCompile(`a\.api\(mux, "(\w+) /api/v1/([^"]*)"`).FindAllStringSubmatch(string(source), -1) {
		if name := m[1] + " " + m[2]; !strings.HasPrefix(m[2], "login") {
			registered[name] = true
			if endpointRoles[name] == "" {
				t.Error("no role stated for", name)
			}
		}
	}
	for name := range endpointRoles {
		if !registered[name] {
			t.Error("not registered:", name)
		}
	}

	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	h := a.routes()
	rank := map[string]int{"viewer": 1, "operator": 2, "admin": 3, "owner": 4, "platform": 5}
	for _, role := range []string{"viewer", "operator", "admin", "owner"} {
		for name, needed := range endpointRoles {
			method, path, _ := strings.Cut(name, " ")
			path = strings.NewReplacer("{id}", "x", "{subject}", "x", "{action}", "activate").Replace(path)
			// A fresh session each time: logout and the rate limit end one.
			got := signIn(t, a, h, "tenant_default", role).status(method, path)
			allowed := rank[role] >= rank[needed]
			if strings.Contains(name, "organizations") && method == "POST" || strings.HasPrefix(name, "POST invitations/") {
				continue // any account may try; sign-up and membership decide
			}
			if allowed && (got == 401 || got == 403) || !allowed && got != 403 {
				t.Errorf("%s %s: status %d, allowed %v", role, name, got, allowed)
			}
		}
	}
}

func TestQueryKeysNeedAdministrator(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	h := a.routes()
	operator := signIn(t, a, h, "tenant_default", "operator")
	admin := signIn(t, a, h, "tenant_default", "admin")

	operator.call("POST", "keys", keySpec{Name: "collector", Type: "write"}, 200)
	for _, kind := range []string{"ai_read", "human_read"} {
		operator.call("POST", "keys", keySpec{Name: kind, Type: kind}, 403)
	}
	issued := admin.request("POST", "keys", keySpec{Name: "assistant", Type: "ai_read"})["key"].(map[string]any)
	id := issued["id"].(string)

	for _, item := range operator.request("GET", "keys", nil)["items"].([]any) {
		if kind := item.(map[string]any)["type"]; kind != "write" {
			t.Error("operator sees a key of type", kind)
		}
	}
	if n := len(admin.request("GET", "keys", nil)["items"].([]any)); n != 2 {
		t.Error("administrator sees", n, "keys")
	}
	operator.call("POST", "keys/"+id+"/rotate", map[string]any{"confirm": true}, 403)
	operator.call("PUT", "keys/"+id+"/limit", map[string]any{"previous": 60, "rate_limit": 5}, 403)
	operator.call("GET", "keys/"+id+"/usage", nil, 403)
	operator.call("POST", "keys/"+id+"/revoke", map[string]any{"confirm": true}, 403)
	if k, err := a.keyBy("id", id); err != nil || k.Status != "active" || k.Rate != 60 {
		t.Fatal("a refused request changed the key", k.Status, k.Rate, err)
	}
	admin.call("POST", "keys/"+id+"/revoke", map[string]any{"confirm": true}, 200)
}

func TestOnlyOwnersManageOwners(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	h := a.routes()
	owner := signIn(t, a, h, "tenant_default", "owner")
	admin := signIn(t, a, h, "tenant_default", "admin")
	owner.call("PUT", "members/boss", tenantMember{Subject: "boss", Role: "owner"}, 200)

	admin.call("PUT", "members/sam", tenantMember{Subject: "sam", Role: "admin"}, 200)
	admin.call("PUT", "members/sam", tenantMember{Subject: "sam", Role: "owner"}, 403)
	admin.call("PUT", "members/boss", tenantMember{Subject: "boss", Role: "viewer"}, 403)
	admin.call("DELETE", "members/boss", map[string]bool{"confirm": true}, 403)
	owner.call("PUT", "members/sam", tenantMember{Subject: "sam", Role: "owner"}, 200)
	owner.call("DELETE", "members/boss", map[string]bool{"confirm": true}, 200)
}

// Over another organisation the operator may read the member list and name a
// first owner, nothing else.
func TestPlatformAdministratorNamesOnlyTheFirstOwner(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.call("POST", "tenants", tenantRecord{ID: "acme", Name: "Acme", Status: "active"}, 200)

	var listed struct{ Items []tenantMember }
	if err := json.Unmarshal(c.call("GET", "members?tenant=acme", nil, 200).Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Items) != 0 {
		t.Fatal("a new organisation already has members", listed.Items)
	}
	c.call("PUT", "members/kim?tenant=acme", tenantMember{Subject: "kim", Role: "admin"}, 403)
	c.call("PUT", "members/kim?tenant=acme", tenantMember{Subject: "kim", Role: "owner"}, 200)
	c.call("PUT", "members/lee?tenant=acme", tenantMember{Subject: "lee", Role: "owner"}, 403)
	c.call("PUT", "members/kim?tenant=acme", tenantMember{Subject: "kim", Role: "viewer"}, 403)
	c.call("DELETE", "members/kim?tenant=acme", map[string]bool{"confirm": true}, 403)
}
