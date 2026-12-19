package main

import "testing"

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
	if err := s.catalog.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id='tenant_two' AND subject='admin' AND role='owner'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
