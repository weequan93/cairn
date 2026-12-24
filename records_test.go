package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOldRecordsGo(t *testing.T) {
	p := newPayingInstance(t)
	p.s.auditDays = 365
	now := time.Now()
	ago := func(days int) int64 { return now.Add(-time.Duration(days) * day).UnixMilli() }
	count := func(query string) (n int) {
		t.Helper()
		if err := p.s.catalog.QueryRow("SELECT count(*) FROM " + query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := p.s.catalog.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	// More than one batch, oldest first as in real use.
	exec("DELETE FROM usage_events")
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<12000)
 INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) SELECT 'old'||i,?,?+i,'ingest_events',1,'t' FROM n`, p.tenant, ago(60))
	exec("INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES('new',?,?,'ingest_events',1,'t')", p.tenant, ago(8))
	exec("DELETE FROM audit_log")
	for i, action := range []string{"login", "ai_query", "account_deleted", "account_ban"} {
		exec("INSERT INTO audit_log(tenant_id,ts,actor,action,object,detail,source_ip) VALUES(?,?,'a',?,'o','','')", p.tenant, ago(400-i), action)
	}
	exec("INSERT INTO audit_log(tenant_id,ts,actor,action,object,detail,source_ip) VALUES(?,?,'a','login','o','','')", p.tenant, ago(300))
	addRule(t, p.s, p.tenant, "firing", "ingest_events", "", 0)
	addRule(t, p.s, p.tenant, "quiet", "ingest_events", "", 0)
	for i, e := range []struct {
		rule string
		days int
	}{{"firing", 300}, {"firing", 200}, {"quiet", 200}, {"quiet", 10}} {
		id := fmt.Sprint("e", i)
		exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,'firing',1,?,'')", id, p.tenant, e.rule, ago(e.days))
		exec("INSERT INTO alert_deliveries(event_id,tenant_id,updated_at) VALUES(?,?,0)", id, p.tenant)
	}
	exec("INSERT INTO stripe_events VALUES('evt_old','x',?),('evt_new','x',?)", ago(100), ago(10))
	months := count("usage_months")

	if err := p.s.pruneRecords(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{
		"usage_events":                     1,
		"usage_months":                     months, // what billing reads
		"audit_log":                        3,
		"audit_log WHERE action='login'":   1,
		"alert_events":                     2,
		"alert_events WHERE id='e1'":       1, // still firing
		"alert_deliveries":                 2,
		"stripe_events WHERE id='evt_old'": 0,
		"stripe_events WHERE id='evt_new'": 1,
	} {
		if got := count(query); got != want {
			t.Error(query, got, "instead of", want)
		}
	}
	p.s.auditDays = 0
	exec("UPDATE audit_log SET ts=1")
	if err := p.s.pruneRecords(t.Context(), now); err != nil || count("audit_log") != 3 {
		t.Error("records removed although all are kept", err)
	}
}

func TestAuditFileIsRotated(t *testing.T) {
	s := testStore(t, t.TempDir())
	s.auditDays = 365
	if err := os.Truncate(s.path("audit.ndjson"), auditFileBytes); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.pruneRecords(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	old, _ := filepath.Glob(s.path("audit-*.ndjson"))
	if info, err := os.Stat(s.path("audit.ndjson")); err != nil || info.Size() != 0 || len(old) != 1 {
		t.Fatal(info, old, err)
	}
	if err := s.auditInvalid(principal{ID: "k", TenantID: "tenant_default"}, "mcp", "run_sql", "error"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(s.path("audit.ndjson")); !strings.Contains(string(raw), "run_sql") {
		t.Error("the new file is not written to")
	}
	if err := os.Chtimes(old[0], now, now.Add(-366*day)); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneRecords(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old[0]); !os.IsNotExist(err) {
		t.Error("an expired file stays", err)
	}
}

func TestBannedAccountIsKeptOut(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	sam := p.join(p.owner, "sam-sub", "sam@example.test", "admin")
	token := sam.request("POST", "invitations", map[string]string{"email": "alt@example.test", "role": "admin"})["token"]
	ban := func(subject string, banned bool, status int) {
		t.Helper()
		admin.call("PUT", "platform/accounts", map[string]any{"subject": subject, "banned": banned, "reason": "abuse"}, status)
	}
	ban("nobody", true, 404)
	ban("admin", true, 409)
	ban("sam-sub", true, 200)

	sam.call("GET", "session", nil, 401)
	for _, subject := range []string{"sam-sub", "sam-other"} { // the same address counts
		if c, landed := p.signIn(subject, "sam@example.test"); c != nil || !strings.Contains(landed, "ACCOUNT_BANNED") {
			t.Error(subject, "signed in:", landed)
		}
	}
	if c, _ := p.signIn("sam-sub", "new@example.test"); c != nil {
		t.Error("a new address lifts the ban")
	}
	alt, _ := p.signIn("alt-sub", "alt@example.test")
	alt.call("POST", "invitations/accept", map[string]any{"token": token}, 404)
	p.owner.call("GET", "overview", nil, 200) // nobody else is affected

	found := admin.call("GET", "platform/accounts?q=NEW@", nil, 200).Body.String()
	if !strings.Contains(found, `"subject":"sam-sub"`) || !strings.Contains(found, `"banned_at"`) || !strings.Contains(found, `"organisations":"Acme"`) || strings.Contains(found, "kim") {
		t.Error(found)
	}
	if audit := admin.call("GET", "platform/audit", nil, 200).Body.String(); !strings.Contains(audit, "account_ban") {
		t.Error(audit)
	}
	p.owner.call("GET", "platform/accounts", nil, 403)

	// It survives a restart, and ends when lifted.
	p.start("open")
	if c, _ := p.signIn("sam-sub", "sam@example.test"); c != nil {
		t.Error("the ban did not survive a restart")
	}
	admin = &webClient{t: t, h: p.h}
	admin.login("admin")
	ban("sam-sub", false, 200)
	for _, subject := range []string{"sam-sub", "sam-other"} {
		if c, landed := p.signIn(subject, "sam@example.test"); c == nil {
			t.Error("still refused:", subject, landed)
		}
	}
}

func TestAuditNamesPeople(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	p.join(p.owner, "sam-sub", "sam@example.test", "viewer")
	p.owner.call("PUT", "members/sam-sub", map[string]string{"subject": "sam-sub", "role": "admin"}, 200)
	p.owner.request("POST", "keys", keySpec{Name: "robot", Type: "ai_read", Services: []string{}})

	// The address finds the records, although they hold the account's ID.
	body := p.owner.call("GET", "audit?actor=KIM@example&type=tenant_member", nil, 200).Body.String()
	if !strings.Contains(body, `"actor":"kim-sub"`) || !strings.Contains(body, `"actor_name":"kim@example.test"`) || !strings.Contains(body, `"object_name":"sam@example.test"`) {
		t.Error(body)
	}
	if body := p.owner.call("GET", "audit?type=key_create", nil, 200).Body.String(); !strings.Contains(body, `"object_name":"robot"`) {
		t.Error(body)
	}
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/audit?format=csv", nil)
	r.AddCookie(p.owner.cookie)
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	if lines := strings.Split(w.Body.String(), "\n"); !strings.HasSuffix(lines[0], "source_ip,actor_name,object_name") || !strings.Contains(w.Body.String(), "sam@example.test") {
		t.Error(lines[0])
	}
}
