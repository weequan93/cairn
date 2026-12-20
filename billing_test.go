package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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

func TestBillingCSVExportIsTenantScoped(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	if _, err := s.catalog.Exec(`INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES('bill-csv','tenant_default',unixepoch('now','start of month')*1000+1000,'ingest_events',2,'csv-test')`); err != nil {
		t.Fatal(err)
	}
	c.request("PUT", "billing/prices", billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 0.5})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/billing/export?month=2026-12", nil)
	req = req.WithContext(asPrincipal(req.Context(), principal{ID: "admin", Type: "owner", TenantID: "tenant_default"}))
	rec := httptest.NewRecorder()
	_, err := a.billingCSV(rec, req)
	if err != nil || !strings.Contains(rec.Body.String(), "tenant_default,2026-12,ingest_events,2,0.5,1") || strings.Contains(rec.Body.String(), "other") {
		t.Fatalf("unexpected CSV: err=%v body=%q", err, rec.Body.String())
	}
}

func TestBillingPriceChangesRemainVersioned(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	if _, err := s.catalog.Exec(`INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES('bill-version','tenant_default',unixepoch('now','start of month')*1000+1000,'ingest_events',4,'version-test')`); err != nil {
		t.Fatal(err)
	}
	c.request("PUT", "billing/prices", billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 0.25})
	time.Sleep(time.Millisecond)
	c.request("PUT", "billing/prices", billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 0.5})
	var versions int
	if err := s.catalog.QueryRow(`SELECT count(*) FROM billing_price_versions WHERE tenant_id='tenant_default' AND month='2026-12' AND metric='ingest_events'`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 2 {
		t.Fatalf("price versions=%d, want 2", versions)
	}
	out := c.request("GET", "billing?month=2026-12", nil)
	if out["total"] != float64(2) {
		t.Fatalf("billing did not use latest price: %#v", out)
	}
}
