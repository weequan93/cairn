package main

import (
	"strings"
	"testing"
	"time"
)

func TestOperatorSeesOrganisationsButNoLogs(t *testing.T) {
	i := newPayingInstance(t)
	i.fill(i.owner, "zebra-secret-marker")
	admin := &webClient{t: t, h: i.h}
	admin.login("admin")

	items := admin.request("GET", "platform/organizations", nil)["items"].([]any)
	found := map[string]map[string]any{}
	for _, item := range items {
		o := item.(map[string]any)
		found[o["name"].(string)] = o
	}
	acme := found["Acme"]
	if acme == nil || found["Default"] == nil {
		t.Fatal("organisations are missing", found)
	}
	if acme["owners"] != "kim@example.test" || acme["plan"] != "Free" || acme["files"].(float64) < 1 || acme["stored_bytes"].(float64) == 0 || acme["month_events"].(float64) == 0 {
		t.Fatal(acme)
	}

	health := admin.request("GET", "platform/health", nil)
	if health["writer_lease_ok"] != true || health["accepted"].(float64) == 0 {
		t.Fatal(health)
	}

	admin.request("PUT", "tenants/"+acme["id"].(string), map[string]string{"status": "suspended"})
	now := time.Now().UTC()
	admin.request("POST", "logs/search", map[string]any{"from": now.Add(-time.Hour).Format(time.RFC3339), "to": now.Format(time.RFC3339)})
	for _, path := range []string{"platform/organizations", "platform/health", "platform/audit"} {
		if body := admin.call("GET", path, nil, 200).Body.String(); strings.Contains(body, "zebra-secret-marker") {
			t.Fatal(path, "exposes log content")
		}
	}
	audit := admin.call("GET", "platform/audit", nil, 200).Body.String()
	if own := admin.call("GET", "audit", nil, 200).Body.String(); !strings.Contains(own, "console_query") {
		t.Fatal("the search is not in the audit log of the operator's organisation", own)
	}
	if strings.Contains(audit, "console_query") {
		t.Fatal("the operator's searches bury what they did to customers", audit)
	}
	if !strings.Contains(audit, "tenant_status_update") || strings.Contains(audit, "kim-sub") {
		t.Fatal("the platform audit must hold the operator's actions only", audit)
	}
}

func TestStorageCostIsForTheOperatorOnly(t *testing.T) {
	i := newPayingInstance(t)
	i.fill(i.owner, "hello")
	admin := &webClient{t: t, h: i.h}
	admin.login("admin")
	admin.request("PUT", "storage/price", map[string]any{"price_per_gb": 0.023})
	for _, path := range []string{"overview", "usage"} {
		if body := admin.call("GET", path, nil, 200).Body.String(); !strings.Contains(body, `"price_per_gb":0.023`) || !strings.Contains(body, "estimated_monthly") {
			t.Error(path, "the operator lost the estimate:", body)
		}
		// Neither customers nor members of the operator's own organisation.
		for _, c := range []*webClient{i.owner, signIn(t, i.a, i.h, "tenant_default", "owner")} {
			if body := c.call("GET", path, nil, 200).Body.String(); strings.Contains(body, "price_per_gb") || strings.Contains(body, "estimated_monthly") {
				t.Error(path, "shows the storage cost:", body)
			}
		}
	}
	i.owner.call("GET", "storage", nil, 403)
	i.owner.call("PUT", "storage/price", map[string]any{"price_per_gb": 1}, 403)
}
