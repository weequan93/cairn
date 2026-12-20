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

func TestMembershipRemovalProtectsLastOwner(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.call("DELETE", "members/admin", map[string]bool{"confirm": false}, 422)
	c.call("DELETE", "members/admin", map[string]bool{"confirm": true}, 409)
	c.request("PUT", "members/second-owner", tenantMember{Subject: "second-owner", Role: "owner"})
	c.call("DELETE", "members/second-owner", map[string]bool{"confirm": true}, 200)
	c.call("DELETE", "members/admin", map[string]bool{"confirm": true}, 409)
}

func TestMembershipRoleChangeProtectsLastOwner(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	c.call("PUT", "members/admin", tenantMember{Subject: "admin", Role: "viewer"}, 409)
}
