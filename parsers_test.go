package main

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFormats(t *testing.T) {
	cases := []struct {
		spec            ruleSpec
		line, key, want string
	}{
		{ruleSpec{Kind: "nginx"}, `10.0.0.1 - - [14/Dec/2026:10:00:01 +0800] "GET /v1/cart HTTP/1.1" 200 512`, "path", "/v1/cart"},
		{ruleSpec{Kind: "json"}, `{"level":"info","msg":"ok"}`, "msg", "ok"},
		{ruleSpec{Kind: "jsonpath", Mapping: map[string]string{"user": "$.body.users[0].id"}}, `{"body":{"users":[{"id":123456789987654321}]}}`, "user", "123456789987654321"},
		{ruleSpec{Kind: "syslog"}, `<34>Oct 11 22:14:15 myhost su[123]: hello`, "app", "su"},
		{ruleSpec{Kind: "syslog"}, `<165>1 2026-12-14T10:00:00Z host app 12 ID47 - hello`, "level", "INFO"},
		{ruleSpec{Kind: "logfmt"}, `level=info msg="user login" foo=123`, "msg", "user login"},
		{ruleSpec{Kind: "log4j"}, `2026-12-14 10:00:01,123 [main] ERROR app.Logger - failed`, "level", "ERROR"},
		{ruleSpec{Kind: "regex", Spec: `^user=(?<id>\d+)$`}, `user=99`, "id", "99"},
		{ruleSpec{Kind: "grok", Spec: `^%{IP:client} %{WORD:method} %{INT:bytes:int}$`}, `10.0.0.1 POST 45`, "bytes", "45"},
	}
	for _, tc := range cases {
		rule, err := compileRule(tc.spec)
		if err != nil {
			t.Fatal(tc.spec, err)
		}
		fields, err := rule.parse(tc.line)
		if err != nil || fmt.Sprint(fields[tc.key]) != tc.want {
			t.Fatal(tc, fields, err)
		}
	}
	if _, err := compileRule(ruleSpec{Kind: "grok", Spec: "%{UNDEFINED:foo}"}); err == nil {
		t.Error("accepted unknown grok token")
	}
}

func TestParserLifecycle(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	src := c.request("POST", "sources", sourceSpec{Name: "nginx", Scenario: "server", Service: "web", Env: "prod"})
	token, id := src["token"].(string), src["source"].(map[string]any)["id"].(string)
	ingest := func(msg, logID string) {
		t.Helper()
		post(t, c.h, "/ingest/ndjson", token, "application/x-ndjson", "", "", []byte(fmt.Sprintf(`{"log_id":%q,"message":%q}`, logID, msg)), 200)
	}
	samples := sampleInput{Lines: []string{"level=error code=401", "level=warn code=403"}, Rule: ruleSpec{Kind: "logfmt"}}
	if d := c.request("POST", "parsers/detect", samples); d["kind"] != "logfmt" {
		t.Fatal(d)
	}
	if d := c.request("POST", "parsers/preview", samples); d["passed"] != float64(2) {
		t.Fatal(d)
	}
	draft := parserDraft{Name: "web lines", Source: id, Rule: samples.Rule}
	path := "parsers/" + c.request("POST", "parsers", draft)["id"].(string)
	c.call("POST", path+"/backtest", nil, 422)
	c.call("POST", path+"/activate", nil, 422)
	ingest(samples.Lines[0], "old")
	if d := c.request("POST", path+"/backtest", nil); d["can_activate"] != true {
		t.Fatal(d)
	}
	c.request("POST", path+"/activate", nil)
	ingest(samples.Lines[1], "new")
	entry := c.request("GET", "logs/new", nil)
	if entry["level"] != "WARN" || entry["message"] != samples.Lines[1] || !strings.Contains(entry["attributes"].(string), "403") {
		t.Fatal(entry)
	}
	if c.request("GET", "logs/old", nil)["level"] != "UNKNOWN" {
		t.Fatal("historical logs modified")
	}
	draft.Rule = ruleSpec{Kind: "regex", Spec: `level=(?<level>\w+) code=(?<status>\d+)`}
	c.request("PUT", path, draft)
	c.call("POST", path+"/activate", nil, 422)
	c.request("POST", path+"/backtest", nil)
	c.request("POST", path+"/activate", map[string]int{"version": 2})
	if d := c.request("POST", path+"/rollback", nil); d["active_version"] != float64(1) {
		t.Fatal(d)
	}
	ingest("unmatched line", "bad")
	if d := c.request("GET", "logs/bad", nil); !strings.Contains(d["attributes"].(string), "parse_error") || d["message"] != "unmatched line" {
		t.Fatal(d)
	}
	if stats := c.request("GET", "sources", nil)["items"].([]any)[0].(map[string]any); stats["failed24h"] != float64(1) {
		t.Fatal(stats)
	}
	c.request("POST", path+"/deactivate", nil)
	c.request("DELETE", path, map[string]bool{"confirm": true})
	c.call("GET", path, nil, 404)
}

func TestTenantScopedNamesAllowSameParserName(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_same_parser','Same Parser','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	first := c.request("POST", "parsers", parserDraft{Name: "shared-parser", Service: "api", Rule: ruleSpec{Kind: "json"}})
	if first["id"] == nil {
		t.Fatal(first)
	}
	r := httptest.NewRequest("POST", "/api/v1/parsers", strings.NewReader(`{"name":"shared-parser","service":"api","rule":{"kind":"json"}}`))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(asPrincipal(r.Context(), principal{ID: "tenant-owner", Type: "owner", TenantID: "tenant_same_parser"}))
	w := httptest.NewRecorder()
	_, err := a.saveParser(w, r)
	if err != nil {
		t.Fatalf("same parser name in another tenant rejected: %v", err)
	}
	var count int
	if err := s.catalog.QueryRow("SELECT count(*) FROM parsers WHERE name='shared-parser'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("parser count=%d err=%v", count, err)
	}
}

func TestActiveRulesAreTenantScoped(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_other','Other','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO parsers(id,tenant_id,name,service,source_id,current_version,active_version,updated_at) VALUES('par_other','tenant_other','other','web','',1,1,?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO parser_versions(parser_id,tenant_id,version,spec,created_at) VALUES('par_other','tenant_other',1,?,?)", `{"kind":"logfmt"}`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	rules, err := s.activeRules("", "tenant_default")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rules["web"]; ok {
		t.Fatal("other tenant parser leaked into active rules")
	}
}

func TestParserVersionKeepsTenant(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_other','Other','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO parsers(id,tenant_id,name,service,source_id,current_version,active_version,updated_at) VALUES('par_other','tenant_other','other','web','',1,0,?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO parser_versions(parser_id,tenant_id,version,spec,created_at) VALUES('par_other','tenant_other',1,?,?)", `{"kind":"logfmt"}`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := s.catalog.QueryRow("SELECT tenant_id FROM parser_versions WHERE parser_id='par_other'").Scan(&tenant); err != nil || tenant != "tenant_other" {
		t.Fatal(tenant, err)
	}
}

func TestParserTimeZones(t *testing.T) {
	now := time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ zone, input, utc string }{
		{"Asia/Singapore", "2027-01-01 01:00:00.123", "2026-12-31T17:00:00.123Z"},
		{"Asia/Singapore", "Dec 31 23:59:59", "2026-12-31T15:59:59Z"},
		{"Asia/Singapore", "2026-12-31T23:00:00-01:00", "2027-01-01T00:00:00Z"},
		{"America/New_York", "2026-07-01 12:15:10", "2026-07-01T16:15:10Z"},
		{"America/New_York", "2026-01-01 12:15:10", "2026-01-01T17:15:10Z"},
	} {
		r, err := compileRule(ruleSpec{Kind: "syslog", Timezone: tc.zone})
		if err != nil {
			t.Fatal(err)
		}
		if actual := r.parsedTime(tc.input, now).UTC().Format(time.RFC3339Nano); actual != tc.utc {
			t.Errorf("%s %s: got %s, want %s", tc.zone, tc.input, actual, tc.utc)
		}
	}
}

func TestLatestBacktestAndMaskedExamples(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	created := c.request("POST", "sources", sourceSpec{Name: "proxy", Scenario: "http", Service: "edge", Env: "test"})
	tok, src := created["token"].(string), created["source"].(map[string]any)["id"].(string)
	draft := parserDraft{Name: "http status", Source: src, Rule: ruleSpec{Kind: "logfmt"}}
	id := c.request("POST", "parsers", draft)["id"].(string)
	path := "parsers/" + id
	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	write := func(start, end int, malformed bool) {
		t.Helper()
		var b strings.Builder
		for i := start; i < end; i++ {
			message := "status=200"
			if malformed {
				message = "invalid-" + fmt.Sprint(i)
			}
			fmt.Fprintf(&b, `{"log_id":"item-%d","timestamp":"%s","message":"%s"}`+"\n", i, base.Add(time.Duration(i)*time.Second).Format(time.RFC3339), message)
		}
		post(t, c.h, "/ingest/ndjson", tok, "application/x-ndjson", "", "", []byte(b.String()), 200)
	}
	write(0, 200, false)
	write(200, 215, true)
	// A compacted file is physically sorted oldest first. Ensure the
	// backtest cannot authorize a stale rule based only on its first rows.
	if ok, err := s.compact(t.Context(), 2); err != nil || !ok {
		t.Fatal(err)
	}
	if got := c.request("POST", path+"/backtest", nil); got["tested"] != float64(200) || got["passed"] != float64(185) || got["can_activate"] != false {
		t.Fatal(got)
	}
	c.call("POST", path+"/activate", nil, 422)
	write(215, 411, false)
	if got := c.request("POST", path+"/backtest", nil); got["passed"] != float64(196) || got["can_activate"] != true {
		t.Fatal(got)
	}
	c.request("POST", path+"/activate", nil)
	write(411, 412, true)
	write(412, 415, false)
	write(411, 412, true) // idempotent replay
	checkCounts := func() {
		t.Helper()
		item := c.request("GET", path, nil)["parser"].(map[string]any)
		if item["per24h"] != float64(4) || item["failed24h"] != float64(1) || item["parse_fail"] != 0.25 {
			t.Fatal(item)
		}
	}
	checkCounts()
	endpoints := []string{path + "/failures", "sources/" + src + "/failures"}
	for _, endpoint := range endpoints {
		rows := c.request("GET", endpoint, nil)["items"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["raw"] != "invalid-411" {
			t.Fatal(rows)
		}
	}
	p := predicate{Field: "log_id", Op: "=", Value: "item-411", From: base.Format(time.RFC3339), To: base.Add(time.Hour).Format(time.RFC3339)}
	estimate := c.request("POST", "deletions/estimate", p)
	c.request("POST", "deletions", map[string]any{"confirm": true, "predicate": p, "estimate_token": estimate["estimate_token"]})
	for _, endpoint := range endpoints {
		if rows := c.request("GET", endpoint, nil)["items"].([]any); len(rows) != 0 {
			t.Fatal("deleted example visible", rows)
		}
	}
	if err := s.rewriteHidden(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	checkCounts()
}
