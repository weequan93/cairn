package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const otherTenant = "tenant_other"

func addOtherTenant(t *testing.T, s *store) {
	t.Helper()
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES(?,?,0)", otherTenant, "Other"); err != nil {
		t.Fatal(err)
	}
}

func tenantBatch(tenant, id string, at time.Time) batch {
	return batch{tenantID: tenant, size: 64, events: []event{{ID: id, Timestamp: at, Service: "api", Level: "INFO", Message: "from " + tenant, Attributes: "{}"}}}
}

func tenantFiles(s *store, tenant string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, f := range s.files {
		if tenantOrDefault(f.Tenant) == tenant {
			n++
		}
	}
	return n
}

// Two tenants writing the same service at the same moment must not share a segment.
func TestTenantsNeverShareAWriteBatch(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	at := time.Now().UTC()
	var wg sync.WaitGroup
	for i, tenant := range []string{"tenant_default", otherTenant} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.bufferedIngest(tenantBatch(tenant, []string{"a", "b"}[i], at), ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if tenantFiles(s, "tenant_default") != 1 || tenantFiles(s, otherTenant) != 1 {
		t.Fatal("events were stored under the wrong tenant", tenantFiles(s, "tenant_default"), tenantFiles(s, otherTenant))
	}
}

// A log ID or idempotency key used by one tenant says nothing about another.
func TestTenantsDoNotShareDeduplication(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	at := time.Now().UTC()
	for _, tenant := range []string{"tenant_default", otherTenant} {
		r, err := s.ingest(tenantBatch(tenant, "order-1", at), "request-1")
		if err != nil || r.Accepted != 1 {
			t.Fatal(tenant, "lost an event to another tenant's retry window", r, err)
		}
		r, err = s.ingest(tenantBatch(tenant, "order-1", at), "request-1")
		if err != nil || r.Duplicates != 1 {
			t.Fatal(tenant, "retry was not recognised", r, err)
		}
	}
}

func TestOverviewShowsOnlyOwnAudit(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	a := newApplication(s, appOptions{})
	if err := logAction(s.catalog, principal{ID: "owner-of-default", TenantID: "tenant_default"}, "key_create", "k1", "private"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v1/overview", nil)
	r = r.WithContext(asPrincipal(r.Context(), principal{ID: "admin", Type: "admin", TenantID: otherTenant}))
	out, err := a.overview(nil, r)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), "owner-of-default") {
		t.Fatal("another tenant's audit records are visible")
	}
}

// Shortening one tenant's retention must leave every other tenant's data alone.
func TestRetentionIsPerTenant(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	a := newApplication(s, appOptions{})
	old := time.Now().UTC().AddDate(0, 0, -10)
	for _, tenant := range []string{"tenant_default", otherTenant} {
		if _, err := s.ingest(tenantBatch(tenant, tenant, old), ""); err != nil {
			t.Fatal(err)
		}
	}
	put := func(body map[string]any) any {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest("PUT", "/api/v1/retention", strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(asPrincipal(r.Context(), principal{ID: "admin", Type: "admin", TenantID: otherTenant}))
		out, err := a.putRetention(nil, r)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	plan := put(map[string]any{"default_days": 1, "dry_run": true}).(expiration)
	if plan.Files != 1 {
		t.Fatal("the estimate covers other tenants", plan.Files)
	}
	put(map[string]any{"default_days": 1, "confirm": true, "estimate_token": plan.Token})
	if tenantFiles(s, otherTenant) != 0 || tenantFiles(s, "tenant_default") != 1 {
		t.Fatal("wrong data expired", tenantFiles(s, "tenant_default"), tenantFiles(s, otherTenant))
	}
	// The scheduled cleanup must respect the same boundary.
	if err := s.expire(time.Now()); err != nil {
		t.Fatal(err)
	}
	if tenantFiles(s, "tenant_default") != 1 {
		t.Fatal("scheduled expiry removed another tenant's data")
	}
}

// Limits and prices decide what a customer is billed, so tenants cannot set them.
func TestOnlyPlatformSetsLimits(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	a := newApplication(s, appOptions{})
	request := func(p principal, target string) *http.Request {
		r := httptest.NewRequest("PUT", "/api/v1/quota"+target, nil)
		return r.WithContext(asPrincipal(r.Context(), p))
	}
	admin := principal{Type: "admin", TenantID: otherTenant}
	if _, err := a.managedTenant(request(admin, "?tenant=tenant_default")); err == nil {
		t.Fatal("a tenant administrator addressed another tenant")
	}
	platform := principal{Type: "admin", TenantID: "tenant_default", PlatformAdmin: true}
	if got, err := a.managedTenant(request(platform, "?tenant="+otherTenant)); err != nil || got != otherTenant {
		t.Fatal(got, err)
	}
	if _, err := a.managedTenant(request(platform, "?tenant=missing")); err == nil {
		t.Fatal("accepted an unknown tenant")
	}
}

// An owner manages the tenant exactly as an administrator does.
func TestOwnerSeesWhatAdminSees(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if err := logAction(s.catalog, principal{ID: "someone", TenantID: "tenant_default"}, "key_create", "k1", "audited"); err != nil {
		t.Fatal(err)
	}
	for role, manages := range map[string]bool{"owner": true, "admin": true, "operator": false, "viewer": false} {
		r := httptest.NewRequest("GET", "/api/v1/overview", nil)
		r = r.WithContext(asPrincipal(r.Context(), principal{ID: role, Type: role, TenantID: "tenant_default"}))
		out, err := a.overview(nil, r)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := out.(map[string]any)["audit"]; ok != manages {
			t.Error(role, "audit visible:", ok)
		}
	}
}
