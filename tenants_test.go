package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTenantCreationInitializesQuota(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.request("POST", "tenants", tenantRecord{ID: "tenant_two", Name: "Tenant Two", Status: "active"})
	out := c.request("GET", "tenants", nil)
	if len(out["items"].([]any)) != 2 {
		t.Fatalf("tenants: %#v", out)
	}
	var n int
	if err := s.catalog.QueryRow("SELECT count(*) FROM tenant_quotas WHERE tenant_id='tenant_two'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// The operator creates the organisation without joining it.
	if err := s.catalog.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id='tenant_two'").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestTenantStatusLifecycle(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.request("POST", "tenants", tenantRecord{ID: "tenant_lifecycle", Name: "Lifecycle", Status: "active"})
	updated := c.request("PUT", "tenants/tenant_lifecycle", map[string]string{"status": "suspended"})
	if updated["status"] != "suspended" {
		t.Fatal(updated)
	}
	var status string
	if err := s.catalog.QueryRow("SELECT status FROM tenants WHERE id='tenant_lifecycle'").Scan(&status); err != nil || status != "suspended" {
		t.Fatal(status, err)
	}
	updated = c.request("PUT", "tenants/tenant_lifecycle", map[string]string{"status": "active"})
	if updated["status"] != "active" {
		t.Fatal(updated)
	}
	var n int
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='tenant_status_update' AND object='tenant_lifecycle'").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestTenantAdminCannotManageOtherTenants(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_a','Tenant A','active',?),('tenant_b','Tenant B','active',?)", time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	sid := randomText(32)
	a.sessions[digest(sid)] = &session{role: "admin", tenant: "tenant_a", csrf: "csrf", issued: time.Now(), used: time.Now()}
	h := a.routes()
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/tenants", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out["items"].([]any)) != 1 {
		t.Fatalf("tenant scope: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest("PUT", "http://127.0.0.1/api/v1/tenants/tenant_b", strings.NewReader(`{"status":"suspended"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Cairn-CSRF", "csrf")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("cross-tenant update status: %d %s", w.Code, w.Body.String())
	}
}

func TestTenantScopedNamesAllowSameSourceName(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_same','Same','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	first := c.request("POST", "sources", sourceSpec{Name: "shared", Scenario: "server", Service: "api", Env: "prod"})
	if first["source"] == nil {
		t.Fatal(first)
	}
	actor := principal{ID: "tenant-owner", Type: "owner", TenantID: "tenant_same"}
	r := httptest.NewRequest("POST", "/api/v1/sources", strings.NewReader(`{"name":"shared","scenario":"server","service":"api","env":"prod"}`))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(asPrincipal(r.Context(), actor))
	w := httptest.NewRecorder()
	_, err := a.createSource(w, r)
	if err != nil {
		t.Fatalf("same name in another tenant rejected: %v", err)
	}
	var count int
	if err := s.catalog.QueryRow("SELECT count(*) FROM sources WHERE name='shared'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("source count=%d err=%v", count, err)
	}
}
