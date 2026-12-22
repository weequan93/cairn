package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBillingPriceRejectsNonFiniteValues(t *testing.T) {
	for _, price := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if validBillingPrice(billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: price}) {
			t.Fatalf("accepted non-finite price: %v", price)
		}
	}
	if !validBillingPrice(billingPrice{Month: "2026-12", Metric: "ingest_events", UnitPrice: 0.25}) {
		t.Fatal("rejected valid price")
	}
}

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

func TestBillingPriceAndUsageRemainTenantScoped(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	now := time.Now().UTC().UnixMilli()
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_bill_other','Other billing','active',?)", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_bill_other',?)", now); err != nil {
		t.Fatal(err)
	}
	month := time.Now().UTC().Format("2006-01")
	for _, row := range []struct {
		id, tenant string
		quantity   int
	}{
		{"bill-default-other-scope", "tenant_default", 2},
		{"bill-other-scope", "tenant_bill_other", 7},
	} {
		if _, err := s.catalog.Exec("INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES(?,?,?,?,?,?)", row.id, row.tenant, now, "ingest_events", row.quantity, "scope-test"); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		tenant string
		price  float64
	}{
		{"tenant_default", 0.5},
		{"tenant_bill_other", 2},
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/billing/prices", strings.NewReader(`{"month":"`+month+`","metric":"ingest_events","unit_price":1}`))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(asPrincipal(req.Context(), principal{ID: row.tenant + "-admin", Type: "owner", TenantID: row.tenant}))
		if _, err := a.updateBillingPrice(httptest.NewRecorder(), req); err != nil {
			t.Fatal(err)
		}
		if _, err := s.catalog.Exec("UPDATE billing_price_versions SET unit_price=? WHERE tenant_id=? AND month=? AND metric=?", row.price, row.tenant, month, "ingest_events"); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct {
		tenant string
		total  float64
	}{
		{"tenant_default", 1},
		{"tenant_bill_other", 14},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/billing?month="+month, nil)
		req = req.WithContext(asPrincipal(req.Context(), principal{ID: want.tenant + "-admin", Type: "owner", TenantID: want.tenant}))
		_, _, total, err := a.billingLines(req, want.tenant)
		if err != nil || total != want.total {
			t.Fatalf("tenant %s billing leaked or lost data: total=%v want=%v err=%v", want.tenant, total, want.total, err)
		}
	}
}
