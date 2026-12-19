package main

import "testing"

func TestBillingReplaysTenantUsageWithVersionedPrice(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	if _, err := s.catalog.Exec(`INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES('bill-event','tenant_default',unixepoch('now','start of month')*1000+1000,'ingest_events',4,'billing-test')`); err != nil {
		t.Fatal(err)
	}
	c.request("PUT", "billing/prices", billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 0.25})
	out := c.request("GET", "billing?month=2026-12", nil)
	if out["total"] != float64(1) {
		t.Fatalf("unexpected bill: %#v", out)
	}
	lines := out["lines"].([]any)
	if len(lines) != 1 || lines[0].(map[string]any)["quantity"] != float64(4) {
		t.Fatalf("unexpected lines: %#v", out)
	}
}
