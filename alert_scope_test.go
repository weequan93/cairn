package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSlowMailDoesNotDelayTheWebhook(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	dialled, release := make(chan struct{}, 8), make(chan struct{})
	p.a.options.Mail = mailConfig{Host: "127.0.0.1", Port: 1, From: "a@b.test", dial: func(string) (net.Conn, error) {
		dialled <- struct{}{}
		<-release
		return nil, net.ErrClosed
	}}
	called := make(chan struct{}, 8)
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called <- struct{}{}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	for _, id := range []string{"r1", "r2"} {
		addRule(t, p.s, p.tenant, id, "ingest_events", "https://hooks.example.test/x", 0)
	}
	if _, err := p.s.catalog.Exec("UPDATE alert_rules SET email=1"); err != nil {
		t.Fatal(err)
	}
	if err := p.s.recordUsage(p.tenant, "ingest_events", 100, "t"); err != nil {
		t.Fatal(err)
	}
	var work sync.WaitGroup
	defer func() { close(release); work.Wait() }()
	p.a.alertRound(t.Context(), time.Now(), &work)
	for name, signal := range map[string]chan struct{}{"mail": dialled, "first webhook": called, "second webhook": called} {
		select {
		case <-signal:
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting for the", name)
		}
	}
}

func TestWebhookSurvivesAStoppedProcess(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	calls := 0
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	addRule(t, p.s, p.tenant, "r", "ingest_events", "https://hooks.example.test/x", 0)
	if err := p.s.recordUsage(p.tenant, "ingest_events", 100, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// The event is recorded, then the process ends before the call.
	if _, _, event, err := p.a.recordAlert(p.tenant, "r", now); err != nil || event == "" {
		t.Fatal(event, err)
	}
	p.a.retryAlertDeliveries(t.Context(), now.Add(30*time.Second))
	if calls != 0 {
		t.Fatal("taken from an evaluation that may still be running")
	}
	for range 2 {
		p.a.retryAlertDeliveries(t.Context(), now.Add(2*time.Minute))
	}
	if calls != 1 {
		t.Fatal("calls:", calls)
	}
}

func TestAlertMailRetriesOnlyTheMissingRecipient(t *testing.T) {
	server := newFakeMailServer(t)
	p := newPayingInstance(t)
	p.subscribe("team")
	p.join(p.owner, "ann", "ann@example.test", "admin")
	p.a.options.Mail = server.config()
	server.mu.Lock()
	server.rejectOnly = "kim@"
	server.mu.Unlock()
	addRule(t, p.s, p.tenant, "r", "ingest_events", "", 0)
	if _, err := p.s.catalog.Exec("UPDATE alert_rules SET email=1"); err != nil {
		t.Fatal(err)
	}
	if err := p.s.recordUsage(p.tenant, "ingest_events", 100, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := p.a.evaluateAlert(p.tenant, "r", now); err != nil {
		t.Fatal(err)
	}
	status := func() any {
		return p.owner.request("GET", "alerts/events", nil)["items"].([]any)[0].(map[string]any)["mail_status"]
	}
	send := func(at time.Time) {
		t.Helper()
		if err := p.a.sendAlertMails(t.Context(), p.tenant, at); err != nil {
			t.Fatal(err)
		}
	}
	send(now)
	if got := server.received(t); len(got) != 1 || !strings.HasPrefix(got[0], "<ann@") || status() != "partial" {
		t.Fatal(status(), got)
	}
	server.mu.Lock()
	server.rejectOnly = ""
	server.mu.Unlock()
	p.subscribe("free")
	send(now.Add(5 * time.Minute))
	if len(server.received(t)) != 1 {
		t.Fatal("mailed on a plan without alerts")
	}
	p.subscribe("team")
	send(now.Add(5 * time.Minute))
	if got := server.received(t); len(got) != 2 || !strings.HasPrefix(got[1], "<kim@") || status() != "sent" {
		t.Fatal(status(), got)
	}
}

func TestAlertWhenLogsStop(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	rule := map[string]any{"name": "Silent", "metric": "ingest_events", "condition": "below", "threshold": 1, "window_minutes": 15, "cooldown_minutes": 60, "severity": "critical"}
	id := p.owner.request("POST", "alerts", rule)["id"].(string)
	p.fill(p.owner, "alive")
	now := time.Now()
	for _, step := range []struct {
		after time.Duration
		want  string
	}{{0, "starting"}, {11 * time.Minute, "ok"}, {20 * time.Minute, "firing"}} {
		if state, _, err := p.a.evaluateAlert(p.tenant, id, now.Add(step.after)); err != nil || state != step.want {
			t.Fatal(step.after, state, err)
		}
	}
	p.fill(p.owner, "back")
	if state, _, err := p.a.evaluateAlert(p.tenant, id, now.Add(11*time.Minute)); err != nil || state != "firing" || alertStates(t, p.s, id) != "firing" {
		t.Fatal(state, err, alertStates(t, p.s, id))
	}
	p.fill(p.owner, "still there")
	// Within the window of both, and calm for long enough.
	if _, err := p.s.catalog.Exec("UPDATE alert_rules SET quiet_since=? WHERE id=?", now.UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	if state, _, err := p.a.evaluateAlert(p.tenant, id, now.Add(11*time.Minute)); err != nil || state != "ok" || alertStates(t, p.s, id) != "ok firing" {
		t.Fatal(state, err, alertStates(t, p.s, id))
	}
	// A client that does not know the condition keeps it.
	delete(rule, "condition")
	if got := p.owner.request("PUT", "alerts/"+id, rule); got["condition"] != "below" {
		t.Fatal(got)
	}
}

func TestAlertForServiceAndKeyword(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	key := p.owner.request("POST", "keys", keySpec{Name: "w", Type: "write"})["secret"].(string)
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"pay","level":"error","message":"card timeout"}
{"service":"pay","level":"error","message":"card declined"}
{"service":"pay","level":"info","message":"timeout budget 5s"}
{"service":"shop","level":"error","message":"cart timeout"}`), 200)
	// The same words in another organisation never count.
	other, _ := p.signIn("lee-sub", "lee@example.test")
	other.follow("POST", "organizations", map[string]string{"name": "Other"})
	foreign := other.request("POST", "keys", keySpec{Name: "w", Type: "write"})["secret"].(string)
	post(t, p.h, "/ingest/ndjson", foreign, "application/x-ndjson", "", "", []byte(`{"service":"pay","level":"error","message":"timeout"}`), 200)

	queries := p.plan()["used"].(map[string]any)["queries"]
	at := time.Now().Add(time.Second)
	rule := map[string]any{"metric": "error_logs", "threshold": 1, "window_minutes": 5, "cooldown_minutes": 60, "severity": "warning"}
	for name, c := range map[string]struct {
		metric, service, query string
		want                   int64
	}{"service": {"error_logs", "pay", "", 2}, "keyword": {"error_logs", "", "timeout", 2}, "both": {"error_logs", "pay", "timeout", 1},
		"all levels": {"ingest_events", "pay", "timeout", 2}, "absent": {"ingest_events", "nothing", "", 0}} {
		rule["name"], rule["metric"], rule["service"], rule["query"] = name, c.metric, c.service, c.query
		id := p.owner.request("POST", "alerts", rule)["id"].(string)
		if _, value, err := p.a.evaluateAlert(p.tenant, id, at); err != nil || value != c.want {
			t.Error(name, value, err)
		}
	}
	if now := p.plan()["used"].(map[string]any)["queries"]; now != queries {
		t.Error("alert checks were charged as queries:", queries, now)
	}

	rule["name"] = "refused"
	for field, bad := range map[string]any{"metric": "query_calls", "window_minutes": 1441, "service": "a\nb", "condition": "near"} {
		before := rule[field]
		rule[field] = bad
		rule["query"] = "x"
		p.owner.call("POST", "alerts", rule, 422)
		if before == nil {
			delete(rule, field)
		} else {
			rule[field] = before
		}
	}
	for i := 5; i < maxScopedRules; i++ {
		rule["name"] = strings.Repeat("n", i)
		p.owner.request("POST", "alerts", rule)
	}
	rule["name"] = "one too many"
	p.owner.call("POST", "alerts", rule, 409)
	rule["service"], rule["query"] = "", ""
	p.owner.call("POST", "alerts", rule, 200)
}

func TestFailedAlertCheckIsShown(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	addRule(t, p.s, p.tenant, "r", "ingest_events", "", 0)
	p.fill(p.owner, "one")
	// The search itself refuses a text this long.
	if _, err := p.s.catalog.Exec("UPDATE alert_rules SET service='api',query=?", strings.Repeat("x", 513)); err != nil {
		t.Fatal(err)
	}
	shown := func() any {
		return p.owner.request("GET", "alerts", nil)["items"].([]any)[0].(map[string]any)["last_error"]
	}
	if _, _, err := p.a.evaluateAlert(p.tenant, "r", time.Now()); err == nil || shown() == nil {
		t.Fatal(err, shown())
	}
	if _, err := p.s.catalog.Exec("UPDATE alert_rules SET query=''"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.a.evaluateAlert(p.tenant, "r", time.Now()); err != nil || shown() != nil {
		t.Fatal(err, shown())
	}
}

func TestSupportContact(t *testing.T) {
	for in, want := range map[string]string{"": "", "Help@example.test": "mailto:help@example.test", "mailto:a@b.test": "mailto:a@b.test", "https://example.test/help": "https://example.test/help"} {
		t.Setenv("CAIRN_SUPPORT_CONTACT", in)
		if c, err := parseConfig("serve", nil); err != nil || c.Contact != want {
			t.Error(in, c.Contact, err)
		}
	}
	for _, bad := range []string{"javascript:alert(1)", "/help", "nobody", "a@b.test?bcc=c@d.test", "https://u:p@example.test"} {
		t.Setenv("CAIRN_SUPPORT_CONTACT", bad)
		if _, err := parseConfig("serve", nil); err == nil {
			t.Error("accepted", bad)
		}
	}
	p := newPayingInstance(t)
	p.a.options.Contact = "mailto:help@example.test"
	for _, path := range []string{"login/options", "session"} {
		if got := p.owner.request("GET", path, nil)["contact"]; got != "mailto:help@example.test" {
			t.Error(path, got)
		}
	}
}
