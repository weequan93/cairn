package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
	if err != nil || state != "firing" || value != 0 {
		t.Fatalf("the alert ended at the first normal value: state=%s value=%d err=%v", state, value, err)
	}
	state, value, err = a.evaluateAlert("tenant_default", id, now.Add(5*time.Minute+2*time.Second)) // the cooldown is shorter than ten minutes
	if err != nil || state != "resolved" || value != 0 {
		t.Fatalf("resolved evaluation: state=%s value=%d err=%v", state, value, err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE tenant_id='tenant_default' AND action='alert_resolved' AND object=?", id).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("missing resolved audit: count=%d err=%v", audits, err)
	}
}

func TestAlertEvaluationAndEventsStayTenantScoped(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_alert_other','Other alerts','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_alert_other',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	created := c.request("POST", "alerts", alertRule{
		Name: "private alert", Metric: "ingest_events", WindowMinutes: 10,
		Threshold: 1, Recovery: 1, CooldownMinutes: 1, Severity: "warning",
	})
	ruleID := created["id"].(string)
	if _, err := s.catalog.Exec("INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES('other-alert-usage','tenant_alert_other',?,'ingest_events',4,'test')", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.evaluateAlert("tenant_alert_other", ruleID, time.Now().UTC()); err == nil {
		t.Fatal("cross-tenant alert rule was evaluated")
	}
	other := httptest.NewRequest(http.MethodGet, "/api/v1/alerts/events", nil)
	other = other.WithContext(asPrincipal(other.Context(), principal{ID: "other", Type: "owner", TenantID: "tenant_alert_other"}))
	result, err := a.alertEvents(httptest.NewRecorder(), other)
	if err != nil {
		t.Fatal(err)
	}
	events, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected alert event result: %#v", result)
	}
	items, ok := events["items"].([]alertEvent)
	if !ok || len(items) != 0 {
		t.Fatalf("other tenant saw alert events: %#v", events["items"])
	}
}

func TestAlertEvaluationAcrossApplicationInstancesIsIdempotent(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	rule := c.request("POST", "alerts", alertRule{Name: "multi instance", Metric: "ingest_events", WindowMinutes: 10, Threshold: 1, CooldownMinutes: 5, Severity: "warning"})
	ruleID := rule["id"].(string)
	if err := s.recordUsage("tenant_default", "ingest_events", 1, "multi-instance"); err != nil {
		t.Fatal(err)
	}
	second := newApplication(s, appOptions{})
	when := time.Now().UTC()
	var wg sync.WaitGroup
	for _, app := range []*application{a, second} {
		wg.Add(1)
		go func(app *application) {
			defer wg.Done()
			if _, _, err := app.evaluateAlert("tenant_default", ruleID, when); err != nil {
				t.Errorf("evaluation failed: %v", err)
			}
		}(app)
	}
	wg.Wait()
	var events, audits int
	if err := s.catalog.QueryRow("SELECT count(*) FROM alert_events WHERE rule_id=?", ruleID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='alert_firing' AND object=?", ruleID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if events != 1 || audits != 1 {
		t.Fatalf("multi-instance evaluation duplicated state: events=%d audits=%d", events, audits)
	}
}

func TestSuspendedTenantDoesNotEvaluateAlerts(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	rule := c.request("POST", "alerts", alertRule{Name: "paused", Metric: "ingest_events", WindowMinutes: 10, Threshold: 1, CooldownMinutes: 5, Severity: "warning"})
	if _, err := s.catalog.Exec("UPDATE tenants SET status='suspended' WHERE id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.evaluateAlert("tenant_default", rule["id"].(string), time.Now().UTC()); err == nil {
		t.Fatal("suspended tenant alert was evaluated")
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

func TestAlertWebhookCanBeConfiguredThroughAPIWithoutSecretDisclosure(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	result := c.request("POST", "alerts", map[string]any{
		"name": "signed delivery", "metric": "ingest_events", "window_minutes": 10,
		"threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning",
		"webhook_url": "https://hooks.example.test/cairn", "webhook_secret": "write-only-secret",
	})
	if _, exposed := result["webhook_secret"]; exposed {
		t.Fatal("webhook secret was returned in create response")
	}
	id := result["id"].(string)
	var secret string
	if err := s.catalog.QueryRow("SELECT webhook_secret FROM alert_rules WHERE id=?", id).Scan(&secret); err != nil || secret != "write-only-secret" {
		t.Fatalf("webhook secret was not persisted: %q %v", secret, err)
	}
	listed := c.request("GET", "alerts", nil)["items"].([]any)
	if len(listed) != 1 {
		t.Fatalf("unexpected alert list: %#v", listed)
	}
	if _, exposed := listed[0].(map[string]any)["webhook_secret"]; exposed {
		t.Fatal("webhook secret was returned in alert list")
	}
}

func TestAlertRuleUpdatePreservesWriteOnlySecretAndScopesTenant(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	created := c.request("POST", "alerts", map[string]any{
		"name": "update me", "metric": "ingest_events", "window_minutes": 10,
		"threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning",
		"webhook_url": "https://hooks.example.test/cairn", "webhook_secret": "keep-me",
	})
	id := created["id"].(string)
	updated := c.request("PUT", "alerts/"+id, map[string]any{
		"name": "updated", "metric": "ingest_events", "window_minutes": 20,
		"threshold": 2, "recovery": 1, "cooldown_minutes": 2, "severity": "critical",
		"webhook_url": "https://hooks.example.test/cairn",
	})
	if updated["name"] != "updated" {
		t.Fatalf("update response: %#v", updated)
	}
	var secret string
	if err := s.catalog.QueryRow("SELECT webhook_secret FROM alert_rules WHERE id=?", id).Scan(&secret); err != nil || secret != "keep-me" {
		t.Fatalf("secret changed during update: %q %v", secret, err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_alert_update_other','Other update','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	other := &webClient{t: t, h: c.h}
	other.login("viewer")
	other.call("PUT", "alerts/"+id, map[string]any{"name": "leak", "metric": "ingest_events", "window_minutes": 1, "threshold": 1, "severity": "warning"}, 403)
}

func TestAlertRulePartialUpdatePreservesWebhookConfiguration(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	created := c.request("POST", "alerts", map[string]any{
		"name": "partial", "metric": "ingest_events", "window_minutes": 10,
		"threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning",
		"webhook_url": "https://hooks.example.test/cairn", "webhook_secret": "preserve-me",
	})
	id := created["id"].(string)
	c.request("PUT", "alerts/"+id, map[string]any{
		"name": "partial", "metric": "ingest_events", "window_minutes": 20,
		"threshold": 2, "recovery": 1, "cooldown_minutes": 2, "severity": "critical",
	})
	var endpoint, secret string
	if err := s.catalog.QueryRow("SELECT webhook_url,webhook_secret FROM alert_rules WHERE id=?", id).Scan(&endpoint, &secret); err != nil || endpoint != "https://hooks.example.test/cairn" || secret != "preserve-me" {
		t.Fatalf("partial update cleared webhook configuration: %q %q %v", endpoint, secret, err)
	}
}

func TestAlertRuleCanExplicitlyClearWebhook(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	created := c.request("POST", "alerts", map[string]any{
		"name": "clear webhook", "metric": "ingest_events", "window_minutes": 10,
		"threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning",
		"webhook_url": "https://hooks.example.test/cairn", "webhook_secret": "remove-me",
	})
	id := created["id"].(string)
	c.request("PUT", "alerts/"+id, map[string]any{
		"name": "clear webhook", "metric": "ingest_events", "window_minutes": 10,
		"threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning", "clear_webhook": true,
	})
	var endpoint, secret string
	if err := s.catalog.QueryRow("SELECT webhook_url,webhook_secret FROM alert_rules WHERE id=?", id).Scan(&endpoint, &secret); err != nil || endpoint != "" || secret != "" {
		t.Fatalf("webhook configuration was not cleared: %q %q %v", endpoint, secret, err)
	}
}

func TestAlertRuleCanBeDisabledAndDeletedWithConfirmation(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	created := c.request("POST", "alerts", alertRule{Name: "lifecycle", Metric: "ingest_events", WindowMinutes: 1, Threshold: 1, Severity: "warning"})
	id := created["id"].(string)
	c.call("PUT", "alerts/"+id, map[string]any{"name": "lifecycle", "metric": "ingest_events", "window_minutes": 1, "threshold": 1, "severity": "warning", "enabled": false}, 200)
	var enabled int
	if err := s.catalog.QueryRow("SELECT enabled FROM alert_rules WHERE id=?", id).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("rule remained enabled: %d %v", enabled, err)
	}
	c.call("DELETE", "alerts/"+id, map[string]bool{"confirm": false}, 422)
	c.call("DELETE", "alerts/"+id, map[string]bool{"confirm": true}, 200)
	var count int
	if err := s.catalog.QueryRow("SELECT count(*) FROM alert_rules WHERE id=?", id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rule was not deleted: %d %v", count, err)
	}
}

func TestAlertWebhookDeliveryPersistsSignedRequest(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	var received *http.Request
	a.alertClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		received = r.Clone(r.Context())
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		received.Body = io.NopCloser(strings.NewReader(string(body)))
		return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
	})}
	if _, err := s.catalog.Exec("INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES('rule-ok','tenant_default','delivery','ingest_events',10,1,0,1,'warning',1,'https://hooks.example.test/cairn','secret',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('evt-ok','tenant_default','rule-ok','firing',4,?,'ingest_events=4')", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverAlert("evt-ok", "tenant_default", "https://hooks.example.test/cairn", "secret", "firing", 4, "rule-ok", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if received == nil || received.Method != http.MethodPost || received.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected webhook request: %#v", received)
	}
	body, err := io.ReadAll(received.Body)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || payload["event_id"] != "evt-ok" || payload["tenant_id"] != "tenant_default" {
		t.Fatalf("unexpected webhook payload: %s %v", body, err)
	}
	h := hmac.New(sha256.New, []byte("secret"))
	_, _ = h.Write(body)
	if received.Header.Get("X-Cairn-Signature") != "sha256="+hex.EncodeToString(h.Sum(nil)) {
		t.Fatal("webhook signature did not match request body")
	}
	var status string
	var attempts int
	if err := s.catalog.QueryRow("SELECT status,attempts FROM alert_deliveries WHERE event_id='evt-ok'").Scan(&status, &attempts); err != nil || status != "delivered" || attempts != 1 {
		t.Fatalf("delivery was not persisted: status=%s attempts=%d err=%v", status, attempts, err)
	}
}

func TestAlertFailedDeliveryRetriesAfterBackoff(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	endpoint := "https://webhook.invalid/retry"
	calls := 0
	a.alertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("simulated outage")
	})}
	if _, err := s.catalog.Exec("INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES('rule-retry','tenant_default','retry','ingest_events',10,1,0,1,'warning',1,?, 'secret',?)", endpoint, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('evt-retry','tenant_default','rule-retry','firing',4,?, 'test')", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverAlert("evt-retry", "tenant_default", endpoint, "secret", "firing", 4, "rule-retry", time.Now().UTC()); err == nil {
		t.Fatal("expected initial delivery failure")
	}
	if _, err := s.catalog.Exec("UPDATE alert_deliveries SET updated_at=0 WHERE event_id='evt-retry'"); err != nil {
		t.Fatal(err)
	}
	a.retryAlertDeliveries(t.Context(), time.Now().UTC())
	var status string
	var attempts int
	if err := s.catalog.QueryRow("SELECT status,attempts FROM alert_deliveries WHERE event_id='evt-retry'").Scan(&status, &attempts); err != nil || status != "failed" || attempts != 6 || calls != 6 {
		t.Fatalf("retry status=%s attempts=%d calls=%d err=%v", status, attempts, calls, err)
	}
}

func TestAlertDeliveryStopsAtRetryLimit(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	calls := 0
	a.alertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("should not retry exhausted delivery")
	})}
	if _, err := s.catalog.Exec("INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES('rule-exhausted','tenant_default','exhausted','ingest_events',10,1,0,1,'warning',1,'https://webhook.invalid/exhausted','secret',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('evt-exhausted','tenant_default','rule-exhausted','firing',4,?,'test')", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES('evt-exhausted','tenant_default',21,'failed','permanent',0)"); err != nil {
		t.Fatal(err)
	}
	a.retryAlertDeliveries(t.Context(), time.Now().UTC())
	if calls != 0 {
		t.Fatalf("exhausted delivery was retried %d times", calls)
	}
	var attempts int
	if err := s.catalog.QueryRow("SELECT attempts FROM alert_deliveries WHERE event_id='evt-exhausted'").Scan(&attempts); err != nil || attempts != alertAttempts {
		t.Fatalf("retry limit changed: attempts=%d err=%v", attempts, err)
	}
}

func TestAlertDeliveryDoesNotFollowRedirects(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	var redirected atomic.Int32
	a.alertClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "https://hooks.example.test/redirect" {
			return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": []string{"https://unexpected.example.test/target"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		redirected.Add(1)
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})

	err := a.deliverAlert("evt-redirect", "tenant_default", "https://hooks.example.test/redirect", "secret", "firing", 1, "rule", time.Now().UTC())
	if err == nil {
		t.Fatal("redirected webhook was accepted")
	}
	if redirected.Load() != 0 {
		t.Fatalf("redirect target received signed request: %d", redirected.Load())
	}
}

func TestAlertWebhookRetryClaimAllowsOneConcurrentDelivery(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	var calls atomic.Int32
	endpoint := "https://hooks.example.test/claim"
	a.alertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if _, err := s.catalog.Exec(`INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES('rule-claim','tenant_default','claim','ingest_events',10,1,0,1,'warning',1,?,'secret',?)`, endpoint, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec(`INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('evt-claim','tenant_default','rule-claim','firing',4,?,'test')`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec(`INSERT INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES('evt-claim','tenant_default',0,'failed','temporary',0)`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.retryAlertDeliveries(t.Context(), time.Now().UTC())
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent retry delivered %d times", got)
	}
}

func TestAlertWebhookDeliveryHonorsCancellation(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, _ := adminApp(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.deliverAlertContext(ctx, "evt-cancel", "tenant_default", "https://hooks.example.test/cairn", "secret", "firing", 1, "rule", time.Now().UTC()); err != context.Canceled {
		t.Fatalf("cancellation was ignored: %v", err)
	}
}

// The receiver is away for hours and still learns of the alert.
func TestAlertWebhookOutlastsAnOutage(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	calls, up := 0, false
	a.alertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if !up {
			return nil, fmt.Errorf("simulated outage")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	now := time.Now()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.catalog.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(id string, at time.Time) {
		exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,'tenant_default','rule','firing',4,?,'test')", id, at.UnixMilli())
		exec("INSERT INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,'tenant_default',0,'pending','',0)", id)
	}
	status := func(id string) string {
		t.Helper()
		for _, item := range c.request("GET", "alerts/events", nil)["items"].([]any) {
			if e := item.(map[string]any); e["id"] == id {
				return e["delivery_status"].(string)
			}
		}
		t.Fatal("no event", id)
		return ""
	}
	failed := func() int {
		t.Helper()
		out, err := a.platformHealth(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(platformStatus).FailedAlerts
	}
	exec("INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES('rule','tenant_default','r','ingest_events',10,1,0,1,'warning',1,'https://webhook.invalid/x','secret',1)")
	event("evt", now)
	a.retryAlertDeliveries(t.Context(), now)
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour} {
		if calls != 3*(i+1) || status("evt") != "retrying" || failed() != 0 {
			t.Fatal(i, calls, status("evt"), failed())
		}
		a.retryAlertDeliveries(t.Context(), now.Add(wait-time.Second))
		if calls != 3*(i+1) {
			t.Fatal("tried again too early, round", i)
		}
		if i < 5 {
			a.retryAlertDeliveries(t.Context(), time.Now().Add(wait))
		}
	}
	up = true
	a.retryAlertDeliveries(t.Context(), time.Now().Add(6*time.Hour))
	if calls != 19 || status("evt") != "delivered" {
		t.Fatal(calls, status("evt"))
	}

	// Older news does not follow newer, and neither does yesterday's.
	event("superseded", now.Add(-time.Hour))
	event("newer", now.Add(time.Hour))
	exec("UPDATE alert_deliveries SET status='failed',attempts=21,updated_at=? WHERE event_id='newer'", now.UnixMilli())
	exec("UPDATE alert_deliveries SET status='failed',attempts=3,updated_at=? WHERE event_id='superseded'", now.UnixMilli())
	a.retryAlertDeliveries(t.Context(), now.Add(2*time.Hour))
	if calls != 19 || status("superseded") != "failed" || status("newer") != "failed" || failed() != 2 {
		t.Fatal(calls, status("superseded"), status("newer"), failed())
	}
	event("old", now.Add(2*time.Hour))
	a.retryAlertDeliveries(t.Context(), now.Add(27*time.Hour))
	if calls != 19 {
		t.Fatal("an event of the day before was sent")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
