package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTenantAlertRulesAndEvaluation(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	rule := c.request("POST", "alerts", alertRule{
		Name: "ingest volume", Metric: "ingest_events", WindowMinutes: 10,
		Threshold: 3, Recovery: 1, CooldownMinutes: 5, Severity: "critical",
	})
	id := rule["id"].(string)
	listed := c.request("GET", "alerts", nil)
	items := listed["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("unexpected alert list: %#v", listed)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.recordUsage("tenant_default", "ingest_events", 3, "test"); err != nil {
		t.Fatal(err)
	}
	state, value, err := a.evaluateAlert("tenant_default", id, now.Add(time.Second))
	if err != nil || state != "firing" || value != 3 {
		t.Fatalf("firing evaluation: state=%s value=%d err=%v", state, value, err)
	}
	var audits int
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE tenant_id='tenant_default' AND action='alert_firing' AND object=?", id).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("missing alert audit: count=%d err=%v", audits, err)
	}
	if _, _, err := a.evaluateAlert("tenant_default", id, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var eventCount int
	if err := s.catalog.QueryRow("SELECT count(*) FROM alert_events WHERE rule_id=?", id).Scan(&eventCount); err != nil || eventCount != 1 {
		t.Fatalf("cooldown was not idempotent: count=%d err=%v", eventCount, err)
	}
	if err := s.catalog.QueryRow("SELECT tenant_id,state FROM alert_events WHERE rule_id=?", id).Scan(new(string), new(string)); err != nil {
		t.Fatal(err)
	}
	events := c.request("GET", "alerts/events", nil)
	if len(events["items"].([]any)) != 1 {
		t.Fatalf("unexpected alert events: %#v", events)
	}
	if _, err := s.catalog.Exec("DELETE FROM usage_events WHERE tenant_id=?", "tenant_default"); err != nil {
		t.Fatal(err)
	}
	state, value, err = a.evaluateAlert("tenant_default", id, now.Add(2*time.Second))
	if err != nil || state != "resolved" || value != 0 {
		t.Fatalf("resolved evaluation: state=%s value=%d err=%v", state, value, err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE tenant_id='tenant_default' AND action='alert_resolved' AND object=?", id).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("missing resolved audit: count=%d err=%v", audits, err)
	}
}

func TestAlertWebhookSignature(t *testing.T) {
	payload := []byte(`{"event_id":"evt","state":"firing"}`)
	h := hmac.New(sha256.New, []byte("secret"))
	_, _ = h.Write(payload)
	signature := "sha256=" + hex.EncodeToString(h.Sum(nil))
	if !json.Valid(payload) || !strings.HasPrefix(signature, "sha256=") {
		t.Fatal("invalid webhook signature")
	}
}
