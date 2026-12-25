package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Two tenants, each with one unparsed event in a service of the same name.
func twoTenantStore(t *testing.T) (*store, time.Time) {
	t.Helper()
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	at := time.Now().UTC().Add(-time.Minute)
	for _, tenant := range []string{"tenant_default", otherTenant} {
		b := tenantBatch(tenant, "id-"+tenant, at)
		b.events[0].Attributes = `{"parse_error":true}`
		if _, err := s.ingest(b, ""); err != nil {
			t.Fatal(err)
		}
	}
	return s, at
}

// The console identifies a local account by name, so two tenants' administrators look alike.
func tenantAdmin(tenant string) context.Context {
	return asPrincipal(context.Background(), principal{ID: "admin", Type: "admin", TenantID: tenant})
}

func leaked(t *testing.T, value any) bool {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), "from tenant_default")
}

func TestSearchCacheIsPerTenant(t *testing.T) {
	s, at := twoTenantStore(t)
	in := searchRequest{From: at.Add(-time.Hour).Format(time.RFC3339), To: at.Add(time.Hour).Format(time.RFC3339)}
	first, err := s.search(tenantAdmin("tenant_default"), in)
	if err != nil || !leaked(t, first) {
		t.Fatal("setup", err)
	}
	second, err := s.search(tenantAdmin(otherTenant), in)
	if err != nil {
		t.Fatal(err)
	}
	if leaked(t, second) {
		t.Fatal("the second tenant was served the first tenant's cached search")
	}
}

func TestDeletionStaysInsideTenant(t *testing.T) {
	s, at := twoTenantStore(t)
	p := predicate{Field: "service", Op: "=", Value: "api", From: at.Add(-time.Hour).Format(time.RFC3339), To: at.Add(time.Hour).Format(time.RFC3339)}
	estimate, _, err := s.estimateRemoval(tenantAdmin(otherTenant), p)
	if err != nil {
		t.Fatal(err)
	}
	if estimate.Rows != 1 {
		t.Fatal("a tenant's deletion reaches other tenants' events:", estimate.Rows)
	}
}

func TestParserSamplesStayInsideTenant(t *testing.T) {
	s, _ := twoTenantStore(t)
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("INSERT OR IGNORE INTO tenant_quotas(tenant_id,updated_at) VALUES(?,1)", otherTenant); err != nil {
		t.Fatal(err)
	}
	samples, err := a.recentSamples(tenantAdmin(otherTenant), "api", "", "", nil)
	if err != nil || len(samples) != 1 || leaked(t, samples) {
		t.Fatal("parser samples include another tenant's events:", len(samples), err)
	}
}

// Removing or demoting a member must not leave their signed-in session working.
func TestMemberChangeEndsSession(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_default','sam','admin',0)"); err != nil {
		t.Fatal(err)
	}
	sid := randomText(32)
	a.sessions[digest(sid)] = &session{subject: "sam", role: "admin", tenant: "tenant_default", csrf: "csrf", issued: time.Now(), used: time.Now()}
	request := func() *http.Request {
		r := httptest.NewRequest("GET", "/api/v1/sources", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		return r
	}
	p, err := a.checkSession(request(), capMembers)
	if err != nil || p.ID != "sam" {
		t.Fatal("the audit actor should be the person, not the role:", p.ID, err)
	}
	r := httptest.NewRequest("PUT", "/api/v1/members/sam", strings.NewReader(`{"subject":"sam","role":"viewer"}`))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(asPrincipal(r.Context(), principal{ID: "admin", Type: "owner", TenantID: "tenant_default"}))
	r.SetPathValue("subject", "sam")
	if _, err := a.addMember(nil, r); err != nil {
		t.Fatal(err)
	}
	if _, err := a.checkSession(request(), capMembers); err == nil {
		t.Fatal("a demoted member kept administrator access")
	}
}
