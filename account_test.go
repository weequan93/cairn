package main

import (
	"strings"
	"testing"
)

func TestMemberLeavesAnOrganisation(t *testing.T) {
	i := newSignupInstance(t, "open")
	kim, _ := i.signIn("kim-sub", "kim@example.test")
	tenant := kim.follow("POST", "organizations", map[string]string{"name": "Acme"})["tenant_id"].(string)
	leave := "organizations/" + tenant + "/leave"
	yes := map[string]bool{"confirm": true}
	if w := kim.call("POST", leave, yes, 409); !strings.Contains(w.Body.String(), "LAST_OWNER") {
		t.Fatal(w.Body.String())
	}

	token := kim.request("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "viewer"})["token"]
	sam, _ := i.signIn("sam-sub", "sam@example.test")
	sam.follow("POST", "invitations/accept", map[string]any{"token": token})
	elsewhere, _ := i.signIn("sam-sub", "sam@example.test")
	sam.call("GET", "overview", nil, 200)
	sam.call("POST", leave, map[string]bool{"confirm": false}, 422)
	if s := sam.follow("POST", leave, yes); s["role"] != "" || s["tenant_id"] != "" {
		t.Fatal("still inside", s)
	}
	sam.call("GET", "overview", nil, 403)
	elsewhere.call("GET", "overview", nil, 401)
	sam.call("POST", leave, yes, 404)
	sam.call("POST", "organizations/tenant_default/leave", yes, 404)

	// Leaving another organisation keeps the current session.
	second := kim.follow("POST", "organizations", map[string]string{"name": "Second"})["tenant_id"].(string)
	i.s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,'lee-sub','owner',0)", tenant)
	kim.call("POST", leave, yes, 200)
	if s := kim.request("GET", "session", nil); s["tenant_id"] != second {
		t.Fatal(s)
	}

	admin := &webClient{t: t, h: i.h}
	admin.login("admin")
	admin.call("POST", "organizations/tenant_default/leave", yes, 403)
	admin.call("DELETE", "account", map[string]string{"confirm": "admin"}, 403)
}

func TestAccountDeletionRemovesThePerson(t *testing.T) {
	i := newSignupInstance(t, "open")
	kim, _ := i.signIn("kim-sub", "kim@example.test")
	tenant := kim.follow("POST", "organizations", map[string]string{"name": "Acme"})["tenant_id"].(string)
	other, _ := i.signIn("kim-sub", "kim@example.test")
	mine := map[string]string{"confirm": " Kim@example.test"}
	kim.call("DELETE", "account", map[string]string{"confirm": "lee@example.test"}, 422)
	if w := kim.call("DELETE", "account", mine, 409); !strings.Contains(w.Body.String(), "LAST_OWNER") {
		t.Fatal(w.Body.String())
	}
	kim.call("GET", "overview", nil, 200) // a refusal changes nothing

	// Lee invites Kim elsewhere, and takes over Acme.
	lee, _ := i.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Lee"})
	lee.request("POST", "invitations", map[string]string{"email": "kim@example.test", "role": "viewer"})
	i.join(kim, "lee-sub", "lee@example.test", "viewer")
	kim.request("PUT", "members/lee-sub", map[string]string{"subject": "lee-sub", "role": "owner"})

	w := kim.call("DELETE", "account", mine, 200)
	if !strings.Contains(w.Body.String(), "id.example.test/logout") || w.Result().Cookies()[0].MaxAge >= 0 {
		t.Error("the browser stays signed in", w.Body.String(), w.Result().Cookies())
	}
	kim.call("GET", "session", nil, 401)
	other.call("GET", "session", nil, 401)
	for table, where := range map[string]string{"users": "subject='kim-sub'", "tenant_memberships": "subject='kim-sub'",
		"console_sessions": "subject='kim-sub'", "invitations": "email='kim@example.test'"} {
		var left int
		if err := i.s.catalog.QueryRow("SELECT count(*) FROM " + table + " WHERE " + where).Scan(&left); err != nil || left != 0 {
			t.Error(table, "still holds", left, err)
		}
	}
	lee.follow("POST", "organizations/"+tenant+"/session", nil)
	if body := lee.call("GET", "audit", nil, 200).Body.String(); !strings.Contains(body, "Account deleted") {
		t.Error("the organisation is not told", body)
	}
	admin := &webClient{t: t, h: i.h}
	admin.login("admin")
	if body := admin.call("GET", "platform/audit", nil, 200).Body.String(); !strings.Contains(body, "account_deleted") || strings.Contains(body, "kim@example.test") {
		t.Error("the operator is not told", body)
	}

	// Signing in again starts afresh.
	again, _ := i.signIn("kim-sub", "kim@example.test")
	if s := again.request("GET", "session", nil); s["tenant_id"] != "" {
		t.Fatal(s)
	}

	// An organisation already closing does not hold its owner back.
	solo, _ := i.signIn("solo-sub", "solo@example.test")
	solo.follow("POST", "organizations", map[string]string{"name": "Solo"})
	solo.follow("POST", "organization/close", map[string]string{"confirm": "Solo"})
	solo.call("DELETE", "account", map[string]string{"confirm": "solo@example.test"}, 200)
}
