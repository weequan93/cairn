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
