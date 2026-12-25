package main

import (
	"sync"
	"testing"
	"time"
)

func TestTenantQuotaBlocksIngest(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET events_monthly=1,bytes_monthly=0 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	a := newApplication(s, appOptions{WriteToken: "write", ReadToken: "read"})
	p, err := a.verify("write", "write", "test")
	if err != nil {
		t.Fatal(err)
	}
	b := batch{events: []event{{ID: "quota-1", Service: "api", Message: "one", Attributes: `{}`, Timestamp: time.Now().UTC()}}}
	if _, err = s.accept(b, p, "quota-1"); err != nil {
		t.Fatal(err)
	}
	b.events[0].ID = "quota-2"
	if _, err = s.accept(b, p, "quota-2"); err == nil || !isQuotaCode(err, "QUOTA_EVENTS") {
		t.Fatalf("expected quota error, got %v", err)
	}
}

func TestTenantQuotaBlocksQueries(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET queries_monthly=1 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	actor := principal{ID: "reader", Type: "human_read", TenantID: "tenant_default"}
	ctx := asPrincipal(t.Context(), actor)
	in := queryInput{SQL: "SELECT count(*) FROM logs", Range: window{time.Now().Add(-time.Hour).Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)}}
	if _, issue := s.run(ctx, "http", in); issue != nil {
		t.Fatal(issue)
	}
	if _, issue := s.run(ctx, "http", in); issue == nil || issue.Code != "QUOTA_QUERIES" {
		t.Fatalf("expected query quota error, got %v", issue)
	}
}

func TestTenantQuotaSoftLimitCreatesOneMonthlyAlert(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET events_monthly=10, events_soft_percent=80 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	if err := s.recordUsage("tenant_default", "ingest_events", 8, "soft-test"); err != nil {
		t.Fatal(err)
	}
	if err := s.checkQuota("tenant_default", 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.checkQuota("tenant_default", 0, 0); err != nil {
		t.Fatal(err)
	}
	var events, audits int
	if err := s.catalog.QueryRow("SELECT count(*) FROM alert_events WHERE rule_id='quota_tenant_default_events'").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='quota_soft_limit'").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if events != 1 || audits != 1 {
		t.Fatalf("expected one soft quota alert and audit, got events=%d audits=%d", events, audits)
	}
}

func TestTenantQuotaSoftAlertIsIdempotentAcrossConcurrentCallers(t *testing.T) {
	s := testStore(t, t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.recordQuotaSoftAlert("tenant_default", "events", 8, 10, "2026-12"); err != nil {
				t.Errorf("soft alert failed: %v", err)
			}
		}()
	}
	wg.Wait()
	var events, audits int
	if err := s.catalog.QueryRow("SELECT count(*) FROM alert_events WHERE id=?", "quota_alert_"+digest("tenant_default|events|2026-12")).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='quota_soft_limit' AND object='quota_tenant_default_events'").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if events != 1 || audits != 1 {
		t.Fatalf("concurrent soft alert duplicated: events=%d audits=%d", events, audits)
	}
}

func TestTenantQuotaSerializesConcurrentIngest(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET events_monthly=5,bytes_monthly=0 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	a := newApplication(s, appOptions{WriteToken: "write"})
	p, err := a.verify("write", "write", "quota-concurrent")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "quota-concurrent-" + string(rune('a'+i))
			_, callErr := s.accept(batch{events: []event{{ID: id, Service: "api", Message: "event", Attributes: `{}`, Timestamp: time.Now().UTC()}}}, p, id)
			if callErr == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if succeeded > 5 {
		t.Fatalf("concurrent quota admitted %d events", succeeded)
	}
	var used int64
	if err := s.catalog.QueryRow("SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id='tenant_default' AND metric='ingest_events'").Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used > 5 {
		t.Fatalf("usage exceeded quota: %d", used)
	}
}

func isQuotaCode(err error, code string) bool {
	e, ok := err.(*apiError)
	return ok && e.body.Code == code
}

func TestEveryScanIsAQuery(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "x")
	source := p.owner.request("POST", "sources", sourceSpec{Name: "s", Scenario: "server", Service: "api", Env: "prod"})["source"].(map[string]any)["id"].(string)
	parser := "parsers/" + p.owner.request("POST", "parsers", parserDraft{Name: "p", Service: "api", Rule: ruleSpec{Kind: "regex", Spec: `^(?P<word>\w+)$`}})["id"].(string)
	span := lastHour("x")
	again := reparseRequest{From: span.From, To: span.To, Version: 1}
	queries := func() float64 { return p.plan()["used"].(map[string]any)["queries"].(float64) }
	scans := []struct {
		method, path string
		in           any
	}{
		{"POST", parser + "/backtest", nil}, {"GET", parser + "/failures", nil}, {"GET", "sources/" + source + "/failures", nil},
		{"POST", parser + "/reparse", again}, {"POST", parser + "/reparse?format=ndjson", again}, {"POST", "deletions/estimate", span},
	}
	for _, scan := range scans {
		before := queries()
		p.owner.call(scan.method, scan.path, scan.in, 200)
		if got := queries() - before; got != 1 {
			t.Error(scan.path, "counted as", got)
		}
	}
	if err := p.s.recordUsage(p.tenant, "query_calls", plans[0].QueriesMonthly, "test"); err != nil {
		t.Fatal(err)
	}
	for _, scan := range scans[:5] {
		p.owner.call(scan.method, scan.path, scan.in, 429)
	}
	// One's own data can always be removed.
	token := p.owner.request("POST", "deletions/estimate", span)["estimate_token"]
	p.owner.call("POST", "deletions", map[string]any{"predicate": span, "estimate_token": token, "confirm": true}, 200)
}
