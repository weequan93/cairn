package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type webClient struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
	csrf   string
}

func adminApp(t *testing.T, s *store) (*application, *webClient) {
	t.Helper()
	a := newApplication(s, appOptions{AdminPassword: "admin-test", ViewerPassword: "viewer-test", ReadToken: "read", WriteToken: "write"})
	c := &webClient{t: t, h: a.routes()}
	c.login("admin")
	return a, c
}

func (c *webClient) call(method, path string, in any, status int) *httptest.ResponseRecorder {
	c.t.Helper()
	var raw []byte
	if in != nil {
		var err error
		if raw, err = json.Marshal(in); err != nil {
			c.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "http://127.0.0.1/api/v1/"+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	req.Header.Set("X-Cairn-CSRF", c.csrf)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, req)
	if w.Code != status {
		c.t.Fatalf("%s %s expected %d got %d: %s", method, path, status, w.Code, w.Body.String())
	}
	return w
}

func (c *webClient) request(method, path string, in any) map[string]any {
	c.t.Helper()
	w := c.call(method, path, in, 200)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		c.t.Fatal(path, err, w.Body.String())
	}
	return out
}
func (c *webClient) login(role string) {
	c.t.Helper()
	w := c.call("POST", "login", map[string]any{"username": role, "password": role + "-test"}, 200)
	c.cookie = w.Result().Cookies()[0]
	if !c.cookie.HttpOnly || c.cookie.SameSite != http.SameSiteLaxMode {
		c.t.Fatal("unexpected session cookie policy")
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		c.t.Fatal(err)
	}
	c.csrf = out["csrf"].(string)
}

func TestSessionAndKeys(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	a, c := adminApp(t, s)
	stranger := &webClient{t: t, h: c.h}
	stranger.call("GET", "keys", nil, 401)
	stranger.call("POST", "login", map[string]any{"username": "admin", "password": "read"}, 401)
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	viewer.call("GET", "keys", nil, 403)
	viewer.call("POST", "keys", nil, 403)
	saved := c.csrf
	c.csrf = "x"
	c.call("POST", "keys", nil, 403)
	c.csrf = saved
	k := c.request("POST", "keys", keySpec{Name: "service key", Type: "write", Services: []string{"api"}})
	secret := k["secret"].(string)
	id := k["key"].(map[string]any)["id"].(string)
	if !strings.HasPrefix(secret, "cairn_w_") {
		t.Fatal("key prefix")
	}
	raw := c.call("GET", "keys", nil, 200).Body.String()
	if strings.Contains(raw, secret) || strings.Contains(raw, digest(secret)) {
		t.Fatal("key disclosure")
	}
	post(t, c.h, "/ingest/ndjson", secret, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"yes"}
{"service":"other","message":"no"}`), 403)
	if len(s.files) != 0 {
		t.Fatal("unauthorized partial batch")
	}
	post(t, c.h, "/ingest/ndjson", secret, "application/x-ndjson", "", "", []byte(`{"message":"auto bound"}`), 200)
	if s.files[0].Service != "api" {
		t.Fatal("unbound")
	}
	usage := c.request("GET", "keys/"+id+"/usage", nil)
	if len(usage["sources"].([]any)) != 1 {
		t.Fatal(usage)
	}
	rotated := c.request("POST", "keys/"+id+"/rotate", map[string]any{"grace_hours": 0, "confirm": true})
	next := rotated["secret"].(string)
	newID := rotated["key"].(map[string]any)["id"].(string)
	if _, err := a.verify(secret, "write", "test"); err == nil {
		t.Fatal("rotated key accepted")
	}
	if _, err := a.verify(next, "write", "test"); err != nil {
		t.Fatal(err)
	}
	c.request("POST", "logout", map[string]any{})
	c.call("GET", "session", nil, 401)
	s.close()
	s = testStore(t, dir)
	a, c = adminApp(t, s)
	if _, err := a.verify(next, "write", "test"); err != nil {
		t.Fatal(err)
	}
	c.call("POST", "keys/"+newID+"/revoke", map[string]bool{"confirm": false}, 422)
	c.request("POST", "keys/"+newID+"/revoke", map[string]bool{"confirm": true})
	if _, err := a.verify(next, "write", "test"); err == nil {
		t.Fatal("revoked key accepted")
	}
	a.sessions[digest(c.cookie.Value)].used = time.Now().Add(-idleLifetime)
	c.call("GET", "session", nil, 401)
}

func TestViewerCannotMutateTenantControlPlane(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, admin := adminApp(t, s)
	viewer := &webClient{t: t, h: a.routes()}
	viewer.login("viewer")
	viewer.call("PUT", "quota", tenantQuota{EventsMonthly: 100}, 403)
	viewer.call("PUT", "billing/prices", billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 1}, 403)
	viewer.call("POST", "alerts", alertRule{Name: "viewer", Metric: "ingest_events", WindowMinutes: 1, Threshold: 1, Severity: "warning"}, 403)
	viewer.call("POST", "tenants", tenantRecord{ID: "viewer-tenant", Name: "Viewer tenant", Status: "active"}, 403)
	if out := admin.request("GET", "quota", nil); out["tenant_id"] != "tenant_default" {
		t.Fatalf("admin quota scope changed: %#v", out)
	}
}

func TestOwnerSessionHasAdminAccess(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_custom','Custom','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	sid := randomText(32)
	a.sessions[digest(sid)] = &session{role: "owner", tenant: "tenant_custom", csrf: "csrf", issued: time.Now(), used: time.Now()}
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/usage", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	p, err := a.checkSession(r, capMembers)
	if err != nil || p.Type != "owner" || p.TenantID != "tenant_custom" {
		t.Fatalf("owner rejected: %#v %v", p, err)
	}
}

func TestSuspendedTenantBlocksSessionAndToken(t *testing.T) {

	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	c.request("POST", "tenants", tenantRecord{ID: "tenant_paused", Name: "Paused", Status: "active"})
	if _, err := s.catalog.Exec("UPDATE tenants SET status='suspended' WHERE id='tenant_paused'"); err != nil {
		t.Fatal(err)
	}
	if err := a.requireActiveTenant(principal{TenantID: "tenant_paused"}); err == nil || !strings.Contains(err.Error(), "TENANT_SUSPENDED") {
		t.Fatalf("expected suspended tenant error, got %v", err)
	}
	var secret string
	if err := inTx(s.catalog, func(tx *sql.Tx) error {
		_, value, err := issueKey(tx, keySpec{Name: "paused", Type: "write", TenantID: "tenant_paused"}, "", "")
		secret = value
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.verify(secret, "write", "test"); err == nil || !strings.Contains(err.Error(), "TENANT_SUSPENDED") {
		t.Fatalf("expected suspended token error, got %v", err)
	}
	sid := randomText(32)
	a.sessions[digest(sid)] = &session{role: "owner", tenant: "tenant_paused", csrf: "csrf", issued: time.Now(), used: time.Now()}
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/session", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	if _, err := a.checkSession(r, capRead); err == nil || !strings.Contains(err.Error(), "TENANT_SUSPENDED") {
		t.Fatalf("expected suspended session error, got %v", err)
	}
}

func TestPlatformAdminCanRecoverSuspendedDefaultTenant(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	if _, err := s.catalog.Exec("UPDATE tenants SET status='suspended' WHERE id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	// The platform administrator retains the lifecycle recovery path.
	updated := c.request("PUT", "tenants/tenant_default", map[string]string{"status": "active"})
	if updated["status"] != "active" {
		t.Fatal(updated)
	}
	if err := a.requireActiveTenant(principal{TenantID: "tenant_default", PlatformAdmin: true}); err != nil {
		t.Fatal(err)
	}
}

func TestScopeEveryReader(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	now := time.Now().UTC()
	old := now.Add(-30 * time.Minute).Format(time.RFC3339)
	raw := fmt.Sprintf(`{"log_id":"allowed","trace_id":"trace","service":"api","message":"visible"}
{"log_id":"earlier","trace_id":"trace","service":"api","timestamp":"%s","message":"secret earlier"}
{"log_id":"elsewhere","trace_id":"trace","service":"billing","message":"secret other"}`, old)
	post(t, c.h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(raw), 200)
	since := now.Add(-time.Minute)
	k := c.request("POST", "keys", keySpec{Name: "limited", Type: "ai_read", Services: []string{"api"}, Since: &since})
	key := k["secret"].(string)
	w := window{now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}
	query := queryInput{SQL: "select * from logs", Range: w}
	body, _ := json.Marshal(query)
	data := string(post(t, c.h, "/v1/query", key, "application/json", "", "", body, 200))
	if !strings.Contains(data, "visible") || strings.Contains(data, "secret") {
		t.Fatal(data)
	}
	for _, test := range []struct {
		name, want string
		args       any
	}{
		{"get_log_schema", "api", schemaInput{}}, {"query_logs", "visible", query},
		{"get_trace_detail", "visible", traceInput{Trace: "trace"}},
		{"fetch_full_payload", "NOT_FOUND", payloadInput{ID: "earlier"}},
		{"fetch_full_payload", "NOT_FOUND", payloadInput{ID: "elsewhere"}},
		{"fetch_full_payload", "visible", payloadInput{ID: "allowed"}},
	} {
		rpc, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": test.name, "arguments": test.args}})
		data = string(post(t, c.h, "/mcp", key, "application/json", "", "", rpc, 200))
		if !strings.Contains(data, test.want) || strings.Contains(data, "secret") || strings.Contains(data, "billing") {
			t.Fatal(test.name, data)
		}
	}
	var count int
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE actor=? AND action='ai_query'", k["key"].(map[string]any)["id"]).Scan(&count); err != nil || count != 7 {
		t.Fatal(err, count)
	}
	limitedKey := c.request("POST", "keys", keySpec{Name: "low rate", Type: "ai_read", Rate: 1})["secret"].(string)
	post(t, c.h, "/v1/query", limitedKey, "application/json", "", "", body, 200)
	post(t, c.h, "/v1/query", limitedKey, "application/json", "", "", body, 429)
}

func TestSourceToOverview(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	spec := sourceSpec{Name: "Backend", Scenario: "http", Service: "orders", Env: "prod"}
	src := c.request("POST", "sources", spec)
	c.call("POST", "sources", spec, 409)
	id := src["source"].(map[string]any)["id"].(string)
	token := src["token"].(string)
	first := "sources/" + id + "/first-log"
	if c.request("GET", first, nil)["received"] != false {
		t.Fatal("phantom first log")
	}
	post(t, c.h, "/ingest/ndjson?source_id=wrong", token, "application/x-ndjson", "", "", []byte(`{"message":"wrong source"}`), 403)
	post(t, c.h, "/ingest/ndjson?source_id="+id, token, "application/x-ndjson", "", "", []byte(`{"message":"first","level":"ERROR"}`), 200)
	if data := c.request("GET", first, nil); data["received"] != true || data["sample"].(map[string]any)["message"] != "first" || data["sample"].(map[string]any)["timestamp"] == "" {
		t.Fatal(data)
	}
	if data := c.request("GET", "overview", nil); data["errors24h"] != float64(1) || data["online"] != float64(1) {
		t.Fatal(data)
	}
	if data := c.request("GET", "usage", nil); data["files"] != float64(1) || len(data["trend"].([]any)) != 30 {
		t.Fatal(data)
	}
	if data := c.request("GET", "sources", nil); len(data["items"].([]any)) != 1 {
		t.Fatal(data)
	}
	if data := c.request("GET", "services", nil); len(data["services"].([]any)) != 1 {
		t.Fatal(data)
	}
	if data := c.request("GET", "audit?actor=admin&type=key", nil); len(data["items"].([]any)) != 1 {
		t.Fatal(data)
	}
	if raw := c.call("GET", "audit?format=csv", nil, 200).Body.String(); !strings.Contains(raw, "source_create") || strings.Contains(raw, token) {
		t.Fatal("unexpected audit CSV")
	}
	c.request("DELETE", "sources/"+id, map[string]any{"confirm": true})
	post(t, c.h, "/ingest/ndjson", token, "application/x-ndjson", "", "", []byte(`{"message":"second"}`), 401)
	if len(s.files) != 1 {
		t.Fatal("source removal altered data")
	}
}

func TestKeyRateEdit(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	result := c.request("POST", "keys", keySpec{Name: "collector", Type: "write", Rate: 2})
	id := result["key"].(map[string]any)["id"].(string)
	secret := result["secret"].(string)
	path := "keys/" + id + "/limit"
	edit := func(old, next int) map[string]int {
		return map[string]int{"previous": old, "rate_limit": next}
	}
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	viewer.call("PUT", path, edit(2, 1), 403)
	c.call("PUT", path, edit(0, 1), 422)
	c.call("PUT", path, edit(2, 0), 422)
	c.call("PUT", path, edit(2, 1000001), 422)
	write := func(status int) {
		t.Helper()
		post(t, c.h, "/ingest/ndjson", secret, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"limit test"}`), status)
	}
	write(200)
	if c.request("PUT", path, edit(2, 1))["rate_limit"] != float64(1) {
		t.Fatal("new limit missing from response")
	}
	if body := c.call("PUT", path, edit(2, 4), 409).Body.String(); !strings.Contains(body, "KEY_CHANGED") {
		t.Fatal(body)
	}
	write(200)
	write(429)
	replacement := c.request("POST", "keys/"+id+"/rotate", map[string]any{"grace_hours": 24, "confirm": true})["key"].(map[string]any)
	if replacement["rate_limit"] != float64(1) {
		t.Fatal("rotation dropped edited limit")
	}
	c.call("PUT", path, edit(1, 4), 409)
	newPath := "keys/" + replacement["id"].(string)
	c.request("POST", newPath+"/revoke", map[string]bool{"confirm": true})
	c.call("PUT", newPath+"/limit", edit(1, 4), 409)

	browser := c.request("POST", "keys", keySpec{Name: "web", Type: "write", Rate: 60, Services: []string{"web"}, Origins: []string{"https://example.com"}})
	browserPath := "keys/" + browser["key"].(map[string]any)["id"].(string) + "/limit"
	c.call("PUT", browserPath, edit(60, 121), 422)
	c.call("PUT", browserPath, edit(60, 120), 200)
	var count int
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='key_limit'").Scan(&count); err != nil || count != 2 {
		t.Fatal("unexpected number of limit changes", count, err)
	}
}
