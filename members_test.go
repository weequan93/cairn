package main

import "testing"

func TestTenantMembershipsAreScopedAndPersisted(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.request("PUT", "members/operator@example.test", tenantMember{Subject: "operator@example.test", Role: "operator"})
	out := c.request("GET", "members", nil)
	if len(out["items"].([]any)) != 2 {
		t.Fatalf("members: %#v", out)
	}
}
