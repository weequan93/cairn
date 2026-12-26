package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestScopedHumanAPIAndGateway(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	api := "/v1/query"
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"log_id":"visible","message":"reader@example.org %s","service":"pay"}
{"log_id":"hidden","message":"secret billing","service":"other"}
{"log_id":"early","message":"earlier","timestamp":"%s","service":"pay"}`, strings.Repeat("a", 8192), now.Add(-48*time.Hour).Format(time.RFC3339))
	post(t, c.h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(body), 200)
	spec := keySpec{Name: "On call", Type: "human_read", Services: []string{"pay"}, SinceDays: 1}
	key := c.request("POST", "keys", spec)["secret"].(string)
	if !strings.HasPrefix(key, "cairn_h_") {
		t.Fatal("prefix")
	}
	post(t, c.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte("{}"), 401)
	post(t, c.h, "/mcp", key, "application/json", "", "", []byte("{}"), 401)
	post(t, c.h, "/api/v1/logs/search", key, "application/json", "", "", []byte("{}"), 401)
	in := queryInput{SQL: "select message as detail from logs", Range: window{now.Add(-72 * time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}}
	query, _ := json.Marshal(in)
	raw := post(t, c.h, api, key, "application/json", "", "", query, 200)
	var response result
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	if response.Count != 1 || len(response.Columns) != 1 || response.Columns[0] != "detail" || !slices.Equal(response.LogIDs, []string{"visible"}) || !slices.Equal(response.PayloadIDs, response.LogIDs) || !strings.Contains(response.Rows[0][0].(string), "reader@example.org") {
		t.Fatal("projection, masking or scope mismatch", response.Columns, response.Count, response.LogIDs)
	}
	if rows := c.request("GET", "audit?type=human_query", nil)["items"].([]any); len(rows) != 1 {
		t.Fatal(rows)
	}
	spec.Type = "ai_read"
	ai := c.request("POST", "keys", spec)["secret"].(string)
	mcpCall := func(name string, args any) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		return string(post(t, c.h, "/mcp", ai, "application/json", "", "", raw, 200))
	}
	reply := mcpCall("query_logs", in)
	if strings.Contains(reply, "reader@example.org") || !strings.Contains(reply, `"columns":["detail","log_id"]`) || !strings.Contains(reply, `"payload_log_ids":["visible"]`) {
		t.Fatal("missing ID or failed redaction", preview(reply, 300))
	}
	reply = mcpCall("query_logs", map[string]any{"sql": 43, "password": "private-literal"})
	if !strings.Contains(reply, "INVALID_REQUEST") || strings.Contains(reply, "private-literal") {
		t.Fatal(reply)
	}
	reply = mcpCall("unknown", map[string]string{})
	if !strings.Contains(reply, "UNKNOWN_TOOL") {
		t.Fatal(reply)
	}
	post(t, c.h, api, ai, "application/json", "", "", []byte(`{"ignore":"private-literal"}`), 400)
	audit := c.request("GET", "audit?type=ai_query", nil)["items"].([]any)
	if len(audit) != 4 || strings.Contains(asText(audit), "private-literal") {
		t.Fatal("expected 4 sanitized audits", len(audit))
	}
	for _, statement := range []string{"select message as log_id from logs", "select trace_id as has_payload from logs"} {
		if _, issue := compileSQL(statement, 0); issue == nil {
			t.Fatal("ambiguous alias", statement)
		}
	}
	scored, err := s.run(asPrincipal(t.Context(), principal{ID: "check", Type: "ai_read", Services: []string{"pay"}}), "mcp", queryInput{SQL: "select * from logs where service='none'", Range: in.Range})
	if err != nil {
		t.Fatal(err)
	}
	hints := strings.Join(scored.(result).Hints, " ")
	if !strings.Contains(hints, "pay") || strings.Contains(hints, "other") || !strings.Contains(hints, "File timestamps") {
		t.Fatal(hints)
	}
}

func TestBackoffForPerMinuteKey(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	secret := c.request("POST", "keys", keySpec{Name: "low", Type: "write", Rate: 1})["secret"].(string)
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest("GET", "http://127.0.0.1/v1/ping", nil)
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		c.h.ServeHTTP(w, r)
		if i == 0 && w.Code != 200 || i > 0 && (w.Code != 429 || w.Header().Get("Retry-After") != "60") {
			t.Fatal(w.Code, w.Header())
		}
	}
	c.call("POST", "keys", json.RawMessage("null"), 400)
}

func TestAuditAndNestedRedaction(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	token := c.request("POST", "keys", keySpec{Name: "review", Type: "ai_read"})["secret"].(string)
	now := time.Now().UTC()
	query := queryInput{SQL: "SELECT count(*) FROM logs WHERE message = 'reader@example.net " + token + "'", Range: window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}}
	raw, _ := json.Marshal(query)
	post(t, c.h, "/v1/query", token, "application/json", "", "", raw, 200)
	content, err := os.ReadFile(s.path("audit.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	for _, log := range []string{string(content), asText(c.request("GET", "audit?type=ai_query", nil))} {
		if strings.Contains(log, token) || strings.Contains(log, "reader@example.net") || !strings.Contains(log, "SELECT count(*)") || strings.Count(log, "[redacted]") < 4 {
			t.Fatal("audit should preserve SQL, mask secrets in both representations")
		}
	}
	text := s.redact.mask(`  {"items":[{"refresh_token":"a-secret","phone_number":1234,"nested":13800138000}],"id":9223372036854775807} `)
	if strings.Contains(text, "a-secret") || strings.Contains(text, "1234") || strings.Contains(text, "13800138000") || !strings.Contains(text, "9223372036854775807") || !json.Valid([]byte(text)) {
		t.Fatal(text)
	}
}

func TestReceiptPruningAndClientIDs(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Microsecond)
	when := now.Add(-400 * 24 * time.Hour)
	if _, err := s.ingest(batch{events: []event{{Service: "api", Level: "INFO", Timestamp: when, Attributes: "{}", Message: "late arrival"}}}, ""); err != nil {
		t.Fatal(err)
	}
	files := s.files
	if len(files) != 1 || !files[0].IDTimePruning {
		t.Fatal("missing receipt bounds")
	}
	got := runQuery(t, s, queryInput{SQL: "select log_id from logs", Range: window{when.Add(-time.Minute).Format(time.RFC3339), when.Add(time.Minute).Format(time.RFC3339)}})
	id := got.Rows[0][0].(string)
	if idMillis(id) != files[0].ReceivedAt {
		t.Fatal("mismatched receipt")
	}
	forged := "1000000000000" + id[13:]
	// Force every Bloom probe positive to isolate the receipt-range check.
	s.files[0].Logs = bloom(bytes.Repeat([]byte{255}, 64))
	sc, issue := s.snapshot(selection{logID: forged})
	if issue != nil || len(sc.paths) != 0 {
		t.Fatal(issue, sc.paths)
	}
	if _, err := s.ingest(batch{events: []event{{ID: forged, Service: "api", Level: "INFO", Timestamp: when, Attributes: "{}", Message: "client ID"}}}, ""); err != nil {
		t.Fatal(err)
	}
	lookup := func() {
		t.Helper()
		for key, want := range map[string]string{id: "late arrival", forged: "client ID"} {
			out, err := s.run(t.Context(), "test", payloadInput{ID: key})
			if err != nil || out.(map[string]string)["message"] != want {
				t.Fatal(key, err, out)
			}
		}
	}
	lookup()
	if ok, err := s.compact(t.Context(), 2); err != nil || !ok {
		t.Fatal(err)
	}
	lookup()
}

func TestScopedSidecarSchemaAndAttributePaths(t *testing.T) {
	s := testStore(t, t.TempDir())
	first := time.Date(2026, 1, 10, 10, 30, 0, 0, time.UTC)
	now := first.Add(time.Minute)
	attrs := `{"user_id":9223372036854775807,"items":[{"sku":"selected"}],"note":"` + strings.Repeat("x", 4500) + `"}`
	events := []event{
		{Timestamp: first, ID: "earlier", Service: "a", Level: "ERROR", Message: "first", Attributes: `{"outside":true}`},
		{Timestamp: now, ID: "visible", Service: "a", Level: "WARN", Message: "last", Attributes: attrs},
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	ctx := asPrincipal(t.Context(), principal{ID: "review", Type: "ai_read", Since: now, Services: []string{"a"}})
	v, problem := s.run(ctx, "mcp", schemaInput{})
	if problem != nil {
		t.Fatal(problem)
	}
	result := v.(map[string]any)
	keys := result["attribute_keys"].([]string)
	if !slices.Contains(keys, "items") || !slices.Contains(keys, "user_id") || slices.Contains(keys, "outside") || slices.Contains(keys, "payload_in_sidecar") || strings.Contains(asText(result), "ERROR") {
		t.Fatal(result)
	}
	in := searchRequest{From: first.Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	for _, name := range []string{"items.0.sku", "items[0].sku"} {
		field := "attributes." + name
		in.Filters = []searchFilter{{field, "=", "selected"}}
		res, err := s.search(ctx, in)
		if err != nil || res.Total != 1 || res.Rows[0].ID != "visible" {
			t.Fatal(name, res.Total, err)
		}
		estimate, _, err := s.estimateRemoval(t.Context(), predicate{From: in.From, To: in.To, Field: field, Op: "=", Value: "selected"})
		if err != nil || estimate.Rows != 1 {
			t.Fatal(name, estimate, err)
		}
		data, issue := s.run(ctx, "mcp", payloadInput{ID: "visible", Field: field})
		if issue != nil || data.(map[string]string)["value"] != "selected" {
			t.Fatal(data, issue)
		}
	}
	in.Filters = []searchFilter{{"attributes.user_id", "=", "9223372036854775807"}}
	got, err := s.search(t.Context(), in)
	if err != nil || got.Total != 1 || got.Scanned > s.files[0].Bytes || !strings.Contains(got.SQL, "user_id = ") {
		t.Fatal(got.SQL, got.Total, got.Scanned, err)
	}
	// Unpromoted legacy files must consult the original attributes.
	s.files[0].Users = nil
	s.results.clear()
	old, err := s.search(t.Context(), in)
	if err != nil || old.Total != 1 || old.Scanned <= s.files[0].Bytes {
		t.Fatal(old.Total, old.Scanned, err)
	}
}

func TestStableLogDetailsAfterIDReuse(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	ts := "2026-02-01T12:00:00.123456Z"
	first, _ := time.Parse(time.RFC3339Nano, ts)
	for i, service := range []string{"old", "new", "old"} {
		when := first
		if i == 2 {
			when = when.Add(time.Microsecond)
		}
		s.forgetArrivals(t)
		row := event{ID: "same", Timestamp: when, Service: service, Message: fmt.Sprint(i) + strings.Repeat("a", 8192), Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{row}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, url := range []string{"logs/same", "logs/same/payload"} {
		old := c.request("GET", url+"?service=old&timestamp="+ts, nil)
		if old["message"].(string)[:1] != "0" {
			t.Fatal("old event replaced", url)
		}
		latest := c.request("GET", url, nil)
		if latest["message"].(string)[:1] != "2" {
			t.Fatal("latest event missing", url)
		}
		c.call("GET", url+"?timestamp=bad", nil, 422)
		c.call("GET", url+"?service=other&timestamp="+ts, nil, 404)
	}
}

func TestIdenticalTimeAndIDPagination(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	when := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	w := window{when.Format(time.RFC3339), when.Add(time.Minute).Format(time.RFC3339)}
	expect := map[string]string{}
	for i := 0; i < 4; i++ {
		id := "reused"
		if i == 2 {
			id = "unique"
		}
		s.forgetArrivals(t)
		e := event{ID: id, Timestamp: when, Service: "checkout", Level: "ERROR", Trace: "trace", Message: fmt.Sprint(i) + strings.Repeat("x", 6400), Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
		expect[batchReference(s.files[i].segmentID())] = e.Message
	}
	// A model may still be deciding which field to request while the
	// writer compacts an hour. Keep the original selectors across a rewrite
	// and a restart, including when the ID, service and time all match.
	reader := asPrincipal(t.Context(), principal{ID: "analyst", Type: "ai_read", Services: []string{"checkout"}})
	found, issue := s.run(reader, "mcp", traceInput{Trace: "trace"})
	if issue != nil {
		t.Fatal(issue)
	}
	preview := found.(result)
	selectors := make(map[string]payloadInput)
	for _, row := range preview.Rows {
		id := row[slices.Index(preview.Columns, "log_id")].(string)
		ref := row[slices.Index(preview.Columns, "record_ref")].(string)
		selectors[ref] = payloadInput{ID: id, Ref: ref, Field: "message"}
	}
	if len(selectors) != len(expect) {
		t.Fatal("trace lost distinct event references")
	}
	for pass := range 3 {
		for ref, input := range selectors {
			out, problem := s.run(reader, "mcp", input)
			if problem != nil {
				t.Fatal("could not resolve original selector", pass, ref, problem)
			}
			field := out.(map[string]string)
			if field["record_ref"] != ref || field["log_id"] != input.ID || field["service"] != "checkout" || field["message"] != expect[ref] {
				t.Fatal("wrong event returned to MCP", pass, ref)
			}
		}
		_, c := adminApp(t, s)
		in := searchRequest{From: w.From, To: w.To, Limit: 1, Services: []string{"checkout"}}
		seen := map[string]bool{}
		for i := range 4 {
			res, err := s.search(t.Context(), in)
			if err != nil || len(res.Rows) != 1 || res.Total != 4 {
				t.Fatal(pass, i, err, res.Total, len(res.Rows))
			}
			row := res.Rows[0]
			if seen[row.Ref] || expect[row.Ref] == "" || !strings.HasPrefix(expect[row.Ref], row.Message) {
				t.Fatal(i, row.Ref)
			}
			seen[row.Ref] = true
			if query := runQuery(t, s, queryInput{SQL: res.SQL, Range: w}); query.Count != 1 || query.Rows[0][7] != row.Ref {
				t.Fatal(i, query.Count, res.SQL)
			}
			query := "?record_ref=" + row.Ref + "&timestamp=" + w.From + "&service=checkout"
			body := c.request("GET", "logs/"+row.ID+"/payload"+query, nil)
			if body["message"] != expect[row.Ref] {
				t.Fatal("wrong large message", row.Ref)
			}
			item := c.request("GET", "logs/"+row.ID+query, nil)
			if item["message"] != row.Message || item["record_ref"] != row.Ref {
				t.Fatal("wrong row", row.Ref)
			}
			in.Cursor = res.Cursor
			if (i == 3) != (in.Cursor == "") {
				t.Fatal("bad continuation", i)
			}
		}
		c.call("GET", "logs/reused?record_ref=not-a-ref", nil, 422)
		c.call("GET", "logs/reused/payload?record_ref=000000000000000000000000", nil, 404)
		switch pass {
		case 0:
			if err := s.rewriteLarge(t.Context(), []part{s.files[0], s.files[2]}, 8000); err != nil {
				t.Fatal(err)
			}
			if err := s.collectRetired(t.Context()); err != nil {
				t.Fatal(err)
			}
		case 1:
			s.close()
			s = testStore(t, dir)
		}
	}
}

func TestSearchAuditAndPayloadMask(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, console := adminApp(t, s)
	const id = "reader@example.org"
	const secret = "private-value"
	now := time.Now().UTC().Truncate(time.Microsecond)
	evt := event{ID: id, Timestamp: now, Service: "orders", Message: "keyword-private", Level: "ERROR",
		Attributes: `{"account":{"password":"private-value"},"ref":"sample"}`}
	if _, err := s.ingest(batch{events: []event{evt}}, ""); err != nil {
		t.Fatal(err)
	}
	input := searchRequest{
		From: now.Add(-time.Minute).Format(time.RFC3339), To: now.Add(time.Minute).Format(time.RFC3339),
		Filters: []searchFilter{{"attributes.account.password", "=", secret}},
		Q:       "keyword-private",
	}
	for range 2 {
		res := console.request("POST", "logs/search", input)
		if res["total"] != float64(1) || !strings.Contains(res["sql"].(string), secret) {
			t.Fatal("audit redaction affected the operator's search", res)
		}
	}
	console.call("POST", "logs/search", searchRequest{From: "invalid", Q: secret}, 422)
	console.call("POST", "logs/search", map[string]string{"sql": secret}, 400)
	rows := console.request("GET", "audit?type=console_query&actor=admin", nil)["items"].([]any)
	if len(rows) != 4 {
		t.Fatal("expected all search attempts", rows)
	}
	for i, row := range rows {
		var data map[string]any
		if err := json.Unmarshal([]byte(row.(map[string]any)["detail"].(string)), &data); err != nil {
			t.Fatal(err)
		}
		if data["tool"] != "search_logs" || (data["status"] == "OK") != (i >= 2) {
			t.Fatal(data)
		}
		if i >= 2 && (data["cache_hit"] != (i == 2) || data["filter_count"] != float64(1) || !strings.Contains(data["sql"].(string), "[redacted]")) {
			t.Fatal(data)
		}
	}
	ctx := asPrincipal(t.Context(), principal{ID: "audit", Type: "ai_read"})
	for _, field := range []string{"", "attributes.account.password", "attributes.ref"} {
		raw, issue := s.run(ctx, "mcp", payloadInput{ID: id, Field: field})
		if issue != nil || strings.Contains(asText(raw), id) || strings.Contains(asText(raw), secret) {
			t.Fatal("payload disclosure", raw, issue)
		}
	}
	query := queryInput{Range: window{input.From, input.To}, SQL: "SELECT count(*) FROM logs WHERE json_extract_string(attributes, '/account/password')='private-value'"}
	if _, issue := s.run(ctx, "mcp", query); issue != maskedFilter {
		t.Fatal("an AI filtered by a password", issue)
	}
	for _, literal := range []string{"'quoted''private-value'", "'unterminated private-value", "'first line\nprivate-value'"} {
		if strings.Contains(s.redact.auditSQL("SELECT * FROM logs WHERE json_extract_string(attributes,'/password')="+literal, false), secret) {
			t.Fatal("leaked value from SQL literal")
		}
	}
	file, err := os.ReadFile(s.path("audit.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	for _, audit := range []string{string(file), asText(console.request("GET", "audit", nil))} {
		if strings.Contains(audit, secret) || strings.Contains(audit, id) || strings.Contains(audit, "keyword-private") || !strings.Contains(audit, "json_extract_string") {
			t.Fatal("unmasked audit or missing entry")
		}
	}
}

func TestMCPSparseAttributeHint(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	if _, err := s.ingest(batch{events: []event{
		{ID: "a", Timestamp: now, Level: "ERROR", Service: "frontend", Message: "request failed", Trace: "link", Attributes: "{}"},
		{ID: "b", Timestamp: now, Level: "WARN", Service: "storage", Message: "diagnostic", Trace: "link", Attributes: `{"reason":"read failure"}`},
	}}, ""); err != nil {
		t.Fatal(err)
	}
	ctx := asPrincipal(t.Context(), principal{ID: "agent", Type: "ai_read"})
	meta, p := s.run(ctx, "mcp", schemaInput{})
	if p != nil || !strings.Contains(asText(meta), "Attributes are sparse") {
		t.Fatal(meta, p)
	}
	w := window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	for _, test := range []struct {
		sql      string
		wantHint bool
		count    int
	}{
		{"SELECT trace_id FROM logs WHERE service='frontend' AND attributes.reason IS NOT NULL", true, 0},
		{"SELECT trace_id FROM logs WHERE service='frontend' AND json_extract_string(attributes, '/reason')='private'", true, 0},
		{"SELECT trace_id FROM logs WHERE service='storage' AND attributes.reason IS NOT NULL", false, 1},
		{"SELECT trace_id, attributes.reason FROM logs WHERE service='missing'", false, 0},
		{"SELECT trace_id FROM logs WHERE service='frontend' AND message LIKE '%missing%'", false, 0},
	} {
		out, p := s.run(ctx, "mcp", queryInput{SQL: test.sql, Range: w})
		if p != nil {
			t.Fatal(test.sql, p)
		}
		res := out.(result)
		hints := strings.Join(res.Hints, " ")
		if res.Count != test.count || strings.Contains(hints, "without attribute conditions") != test.wantHint ||
			strings.Contains(hints, "private") || strings.Contains(hints, "read failure") {
			t.Fatal(test.sql, res)
		}
	}
}

func TestMCPFieldSuggestions(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "assistant", Type: "ai_read", Services: []string{"allowed"}})
	now := time.Now().UTC()
	b := batch{events: []event{
		{Service: "allowed", Timestamp: now, ID: "target", Trace: "request", Level: "WARN", Message: "failed",
			Attributes: `{"error":"message-body","request":{"status":500,"method":"GET"},"token":"private","user@email.com":"x","padding":"` + strings.Repeat("x", 6000) + `"}`},
		{Service: "other", Timestamp: now, ID: "hidden", Trace: "request", Message: "fail", Attributes: `{"restricted_field":"value"}`},
	}}
	if _, err := s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	w := window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	for _, request := range []any{
		traceInput{Trace: "request"}, queryInput{SQL: "SELECT * FROM logs", Range: w},
		queryInput{SQL: "SELECT attributes AS data FROM logs", Range: w},
	} {
		out, issue := s.run(ctx, "mcp", request)
		if issue != nil {
			t.Fatal(issue)
		}
		res := out.(result)
		if res.Count != 1 || !res.Truncated || !slices.Equal(res.PayloadIDs, []string{"target"}) ||
			strings.Contains(asText(res), "payload_in_sidecar") || !strings.Contains(strings.Join(res.Hints, " "), "fetch_full_payload") {
			t.Fatal(res)
		}
	}
	for field, want := range map[string]string{"attributes.eror": "attributes.error", "attributes.request.statu": "attributes.request.status"} {
		_, issue := s.run(ctx, "mcp", payloadInput{ID: "target", Field: field})
		if issue == nil || issue.Code != "FIELD_NOT_FOUND" || !strings.Contains(issue.Hint, want) {
			t.Fatal(field, issue)
		}
		for _, forbidden := range []string{"message-body", "token", "private", "@", "restricted_field"} {
			if strings.Contains(issue.Hint, forbidden) {
				t.Fatal(issue)
			}
		}
	}
	if _, issue := s.run(ctx, "mcp", payloadInput{ID: "hidden", Field: "attributes.foo"}); issue == nil || issue.Code != "NOT_FOUND" || strings.Contains(issue.Hint, "restricted_field") {
		t.Fatal(issue)
	}
}

func TestMCPMixedFailureDetails(t *testing.T) {
	s := testStore(t, t.TempDir())
	start := time.Now().UTC().Add(-time.Minute)
	body := `{"error":"origin down","body":"` + strings.Repeat("page ", 1024) + `"}`
	var events []event
	for index, trace := range []string{"primary", "retry"} {
		a, b := start, start.Add(time.Second)
		if index == 1 {
			a, b = b, a
		}
		events = append(events,
			event{ID: trace + "-fetch", Trace: trace, Timestamp: a, Service: "origin", Level: "ERROR",
				Message: "fetch failed", Attributes: body},
			event{ID: trace + "-local", Trace: trace, Timestamp: b, Service: "cache", Level: "FATAL",
				Message: "cannot load", Attributes: `{"error":"corrupt cache"}`})
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	for _, trace := range []string{"primary", "retry"} {
		for _, user := range []principal{
			{ID: "both", Type: "ai_read"},
			{ID: "origin-only", Type: "ai_read", Services: []string{"origin"}},
			{ID: "cache-only", Type: "ai_read", Services: []string{"cache"}},
		} {
			out, issue := s.run(asPrincipal(t.Context(), user), "mcp", traceInput{Trace: trace})
			if issue != nil {
				t.Fatal(issue)
			}
			detail := out.(result)
			hints := strings.Join(detail.Hints, " ")
			if strings.Contains(hints, "Each failure") != (len(user.Services) == 0) {
				t.Errorf("wrong failure hint for %s: %v", user.ID, hints)
			}
			if strings.Contains(hints, "fetch_full_payload") != (user.ID != "cache-only") {
				t.Errorf("incorrect payload availability for %s: %v", user.ID, hints)
			}
			if strings.Contains(hints, "origin down") || strings.Contains(hints, "corrupt cache") {
				t.Errorf("untrusted event content in hint: %s", hints)
			}
			if user.ID == "both" && (detail.Count != 2 || !slices.Equal(detail.PayloadIDs, []string{trace + "-fetch"}) ||
				!strings.Contains(asText(detail), "corrupt cache") || strings.Contains(asText(detail), "origin down")) {
				t.Fatal(detail)
			}
		}
	}
}

func TestMCPMessagePayloadHint(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "agent", Type: "ai_read"})
	now := time.Now().UTC()
	large := strings.Repeat("line\n", 1600)
	attrs := `{"detail":"` + strings.Repeat("x", 6000) + `"}`
	b := batch{events: []event{
		{ID: "a", Trace: "inline", Service: "worker", Timestamp: now, Message: large[:1800], Attributes: "{}"},
		{ID: "b", Trace: "sidecar", Service: "worker", Timestamp: now, Message: large, Attributes: "{}"},
		{ID: "c", Trace: "attrs", Service: "worker", Timestamp: now, Message: "failure", Attributes: attrs},
		{ID: "d", Trace: "mixed", Service: "worker", Timestamp: now, Message: large, Attributes: "{}"},
		{ID: "e", Trace: "mixed", Service: "worker", Timestamp: now, Message: "see attributes", Attributes: attrs},
		{ID: "f", Trace: "both", Service: "worker", Timestamp: now, Message: large, Attributes: attrs},
		{ID: "g", Trace: "short-attrs", Service: "worker", Timestamp: now, Message: "short", Attributes: attrs[:1600] + `"}`},
	}}
	if _, err := s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"inline", "sidecar", "attrs", "mixed", "both", "short-attrs"} {
		out, err := s.run(ctx, "mcp", traceInput{Trace: id})
		if err != nil {
			t.Fatal(err)
		}
		hints := strings.Join(out.(result).Hints, " ")
		wantMessage := id == "inline" || id == "sidecar"
		var fields map[string]any
		if err := json.Unmarshal([]byte(asText(out)), &fields); err != nil {
			t.Fatal(err)
		}
		if flag, present := fields["message_only_preview"]; present != wantMessage || present && flag != true {
			t.Errorf("%s: message preview flag = %v, present = %t", id, flag, present)
		}
		if !strings.Contains(hints, "fetch_full_payload") || strings.Contains(hints, "field=message") != wantMessage ||
			strings.Contains(hints, "attributes.error") == wantMessage {
			t.Fatal(id, hints)
		}
	}
}

func TestMCPPreviewedAttributeRows(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	attrs := func(size int) string {
		const pattern = `{"detail":""}`
		return `{"detail":"` + strings.Repeat("x", size-len(pattern)) + `"}`
	}
	var events []event
	for i, size := range []int{1024, 1025, 4096, 4097, 1025, 512} {
		e := event{ID: fmt.Sprint("event-", i), Timestamp: now.Add(time.Duration(i) * time.Second),
			Trace: "retry", Service: "worker", Message: "Delivery error", Level: "ERROR", Attributes: attrs(size)}
		if i == 1 {
			e.Service = "billing"
		}
		if i == 5 {
			e.Message = strings.Repeat("m", 1025)
		}
		events = append(events, e)
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scope []string
		want  string
	}{{nil, "[1,2,4]"}, {[]string{"worker"}, "[1,3]"}, {[]string{"billing"}, "[0]"}} {
		ctx := asPrincipal(t.Context(), principal{ID: "reader", Type: "ai_read", Services: tc.scope})
		for range 2 { // also check the scoped cache entry
			out, issue := s.run(ctx, "mcp", traceInput{Trace: "retry"})
			if issue != nil {
				t.Fatal(issue)
			}
			r := out.(result)
			var wire map[string]json.RawMessage
			if err := json.Unmarshal([]byte(asText(r)), &wire); err != nil {
				t.Fatal(err)
			}
			if string(wire["attribute_preview_rows"]) != tc.want || !r.Truncated || r.MessageOnlyPreview {
				t.Fatalf("scope %v: expected %s, got %s", tc.scope, tc.want, wire["attribute_preview_rows"])
			}
			for _, row := range r.Rows {
				id := row[slices.Index(r.Columns, "log_id")].(string)
				value := row[slices.Index(r.Columns, "attributes")]
				if id == "event-3" {
					if value != nil {
						t.Error("sidecar attributes must stay opaque")
					}
				} else if text, ok := value.(string); !ok || len(text) > 1024 {
					t.Errorf("unexpected preview for %s", id)
				}
			}
		}
	}
}

func TestMCPMissingGroupHint(t *testing.T) {
	for _, sql := range []string{
		"SELECT service, COUNT(*) AS count FROM logs WHERE level='ERROR'",
		"SELECT max(timestamp), service AS svc FROM logs ORDER BY 1 DESC LIMIT 5",
		"SELECT date_trunc('hour', timestamp), min(message) FROM logs",
	} {
		if _, issue := compileSQL(sql, 0); issue != missingGroup || !strings.Contains(issue.Hint, "GROUP BY") {
			t.Errorf("missing group hint for %s: %v", sql, issue)
		}
	}
	for _, sql := range []string{
		"SELECT service, COUNT(*) AS count FROM logs WHERE level='ERROR' GROUP BY service ORDER BY count DESC LIMIT 1",
		"SELECT count(*), min(timestamp), max(timestamp) FROM logs",
		"SELECT date_trunc('hour', timestamp) AS hr, min(message) FROM logs GROUP BY hr",
	} {
		if q, issue := compileSQL(sql, 0); issue != nil || !q.aggregate {
			t.Errorf("rejected valid aggregate %s: %v", sql, issue)
		}
	}
}

func TestMCPTruncatedTraceAndAggregateHints(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "agent", Type: "ai_read"})
	// Stored timestamps keep microseconds; a finer start would put e0 inside the window that ends at start.
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	b := batch{}
	for i := 0; i <= maxRows; i++ {
		svc, level := "scheduler", "INFO"
		if i == maxRows {
			svc, level = "processor", "ERROR"
		}
		b.events = append(b.events, event{ID: fmt.Sprintf("e%d", i), Timestamp: start.Add(time.Duration(i) * time.Millisecond),
			Trace: "long-job", Service: svc, Level: level, Message: "job", Attributes: "{}"})
	}
	if _, err := s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	w := window{start.Add(-time.Second).Format(time.RFC3339), start.Add(time.Minute).Format(time.RFC3339)}
	before := &window{start.Add(-2 * time.Second).Format(time.RFC3339Nano), start.Format(time.RFC3339Nano)}
	for _, test := range []struct {
		input       any
		count       int
		truncated   bool
		hint, avoid string
	}{
		{traceInput{Trace: "long-job"}, maxRows, true, "first and last 25", "fetch_full_payload"},
		{traceInput{Trace: "not-recorded"}, 0, false, "No events are visible", "scheduler"},
		{traceInput{Trace: "not-recorded"}, 0, false, "No events are visible", "without time_range"},
		{traceInput{Trace: "long-job", Range: before}, 0, false, "without time_range", "scheduler"},
		{traceInput{Trace: "not-recorded", Range: before}, 0, false, "without time_range", "scheduler"},
		{queryInput{Range: w, SQL: "SELECT service, count(*) AS n FROM logs GROUP BY service ORDER BY n DESC LIMIT 1"}, 1, true, "More groups", "fetch_full_payload"},
		{queryInput{Range: w, SQL: "SELECT trace_id,service FROM logs WHERE trace_id='long-job' AND level='ERROR'"}, 1, false, "get_trace_detail", "More rows"},
	} {
		out, err := s.run(ctx, "mcp", test.input)
		if err != nil {
			t.Fatal(test.input, err)
		}
		r := out.(result)
		hints := strings.Join(r.Hints, " ")
		if test.count == maxRows {
			if r.TraceOmitted != 1 || !strings.HasPrefix(asText(r.Rows[0][0]), "e0") || r.Rows[24][0] != "e24" ||
				r.Rows[25][0] != "e26" || r.Rows[49][0] != "e50" || len(r.Columns) != len(r.Rows[0]) || slices.Contains(r.Columns, "n") {
				t.Fatal("invalid trace boundaries", r)
			}
		}
		if r.Count != test.count || r.Truncated != test.truncated || !strings.Contains(hints, test.hint) || strings.Contains(hints, test.avoid) {
			t.Errorf("%v: %d rows, %t, %s", test.input, r.Count, r.Truncated, hints)
		}
	}
}

func TestMCPNestedAttributeSuggestions(t *testing.T) {
	s := testStore(t, t.TempDir())
	s.redact, _ = newRedactor([]string{"private_field"})
	issue := s.missingAttribute(`{"exception":{"message":"not-for-hints","type":"bad","api_key":"secret","private_field":"private","invalid character":"sample"},"session.token.preview":"x","password":{"raw":"private"},"x@y.invalid":"x"}`, "error")
	if issue.Code != "FIELD_NOT_FOUND" || !strings.Contains(issue.Hint, "field=attributes.exception.message") || strings.Contains(issue.Hint, "field=message") || !strings.Contains(issue.Hint, "attributes.exception.type") {
		t.Fatal(issue)
	}
	for _, key := range []string{"not-for-hints", "api_key", "private", "invalid", "token", "password", "secret", "@"} {
		if strings.Contains(issue.Hint, key) {
			t.Fatal(issue)
		}
	}
	if issue := s.missingAttribute(`{"other":"x","message":"plain"}`, "error"); strings.Contains(issue.Hint, "attributes.exception.message") {
		t.Fatal("suggested a diagnostic key missing from this record", issue)
	}
	if issue := s.missingAttribute("{}", "error"); !strings.Contains(issue.Hint, "field=message") {
		t.Fatal(issue)
	}
}

func TestMCPDiagnosticHintWithWideAttributes(t *testing.T) {
	s := testStore(t, t.TempDir())
	attrs := map[string]any{}
	for i := range 32 {
		attrs[fmt.Sprintf("batch.part.%02d", i)] = "unrelated value"
	}
	for _, tc := range []struct {
		key   string
		value any
		miss  string
		want  string
	}{
		{"exception.message", "damaged file", "error", "exception.message"},
		{"exception", map[string]any{"message": "damaged file"}, "error", "exception.message"},
		{"error", map[string]any{"a": 1, "b": 2, "c": 3, "message": "damaged file"}, "exception", "error.message"},
		{"error", "damaged file", "exception.message", "error"},
		{"err", map[string]any{"type": "RangeError", "message": "damaged file"}, "exception.message", "err.message"},
		{"err.message", "damaged file", "error", "err.message"},
		{"err", "damaged file", "exception", "err"},
		{"exception.message", "damaged file", "err", "exception.message"},
	} {
		attrs[tc.key] = tc.value
		raw := asText(attrs)
		issue := s.missingAttribute(raw, tc.miss)
		want := "field=attributes." + tc.want + " for the structured error."
		if !strings.Contains(issue.Hint, want) || strings.Contains(issue.Hint, "damaged file") ||
			strings.Contains(issue.Hint, "unrelated value") || strings.Count(issue.Hint, "attributes.") > 9 {
			t.Errorf("missing %q, expected %q in %q", tc.miss, want, issue.Hint)
		}
		delete(attrs, tc.key)
	}
	// A literal dotted key wins over a nested key on field lookup. Empty,
	// hidden and structured values cannot supply an exception string.
	attrs["exception"] = map[string]any{"message": "shadowed text"}
	attrs["error.message"] = "use this diagnostic"
	for _, unusable := range []any{nil, "", "  ", "[redacted]", map[string]any{"detail": "not a string"}} {
		attrs["exception.message"] = unusable
		issue := s.missingAttribute(asText(attrs), "error")
		if !strings.Contains(issue.Hint, "field=attributes.error.message ") || strings.Contains(issue.Hint, "diagnostic") {
			t.Errorf("expected the readable alternate field for %v, got %q", unusable, issue.Hint)
		}
	}
	delete(attrs, "exception")
	delete(attrs, "error.message")
	if issue := s.missingAttribute(asText(attrs), "error"); strings.Contains(issue.Hint, "for the structured error") {
		t.Fatal("promoted an object as the error message", issue)
	}
	for _, key := range []string{"err", "error"} {
		fields := map[string]any{key: "summary", key + ".message": nil}
		if issue := s.missingAttribute(asText(fields), "exception.message"); strings.Contains(issue.Hint, "for the structured error") {
			t.Error("suggested a parent instead of respecting its literal message", issue)
		}
	}
	s.redact, _ = newRedactor([]string{"exception"})
	attrs["exception.message"] = "damaged file"
	out := map[string]string{}
	s.describePayloadField(out, attrs, "exception", "summary")
	if out["literal_message_field"] != "attributes.[redacted].message" {
		t.Fatal("masked field name was not respected", out)
	}
	if issue := s.missingAttribute(asText(attrs), "error"); strings.Contains(issue.Hint, "exception") {
		t.Fatal(issue)
	}
}

func TestMCPTracePreviewScopeAndBounds(t *testing.T) {
	s := testStore(t, t.TempDir())
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	b := batch{}
	for i := 0; i < 110; i++ {
		service := "frontend"
		if i%2 == 1 {
			service = "secret-worker"
		}
		b.events = append(b.events, event{ID: fmt.Sprintf("part-%03d", i), Trace: "boundary", Service: service,
			Level: "INFO", Timestamp: start.Add(time.Duration(i) * time.Millisecond), Message: "event", Attributes: "{}"})
	}
	if _, err := s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		services    []string
		until, rows int
		omitted     int64
		last        string
	}{
		{nil, 110, 50, 60, "part-109"},
		{[]string{"frontend"}, 110, 50, 5, "part-108"},
		{[]string{"frontend"}, 100, 50, 0, "part-098"},
		{[]string{"frontend"}, 97, 49, 0, "part-096"},
		{[]string{"frontend"}, 1, 1, 0, "part-000"},
		{[]string{"other"}, 110, 0, 0, ""},
	} {
		ctx := asPrincipal(t.Context(), principal{ID: "reader", Type: "ai_read", Services: test.services})
		input := traceInput{Trace: "boundary", Range: &window{start.Format(time.RFC3339Nano), start.Add(time.Duration(test.until) * time.Millisecond).Format(time.RFC3339Nano)}}
		for pass := 0; pass < 2; pass++ {
			out, err := s.run(ctx, "mcp", input)
			if err != nil {
				t.Fatal(test, err)
			}
			r := out.(result)
			if r.Count != test.rows || r.TraceOmitted != test.omitted || r.Truncated != (test.omitted > 0) {
				t.Fatalf("case %+v returned count=%d omitted=%d truncated=%t", test, r.Count, r.TraceOmitted, r.Truncated)
			}
			if restricted := len(test.services) > 0; r.ScopeLimited != restricted ||
				strings.Contains(strings.Join(r.Hints, " "), "limits trace visibility") != restricted {
				t.Fatal("scope hint must depend only on the principal", test, r.Hints)
			}
			if strings.Contains(strings.Join(r.Hints, " "), "one service") != (len(test.services) == 1) {
				t.Fatal("scope hint should describe the permission even if no rows are visible", test, r.Hints)
			}
			if r.Count > 0 && r.Rows[r.Count-1][0] != test.last {
				t.Fatal("wrong last row", test)
			}
			if len(test.services) > 0 && strings.Contains(asText(r), "secret-worker") {
				t.Fatal("hidden service in response")
			}
			for i, row := range r.Rows {
				if len(row) != len(r.Columns) || i > 0 && r.Rows[i-1][0].(string) >= row[0].(string) {
					t.Fatal("trace not in order")
				}
			}
		}
	}
	ctx := asPrincipal(t.Context(), principal{ID: "reader", Type: "ai_read", Since: start.Add(100 * time.Millisecond)})
	out, err := s.run(ctx, "mcp", traceInput{Trace: "boundary"})
	if err != nil || !out.(result).ScopeLimited || out.(result).Count != 10 || out.(result).TraceOmitted != 0 {
		t.Fatal("time-limited trace", out, err)
	}
}

func TestMCPTracePreviewLargeMessages(t *testing.T) {
	// The expanded rows are larger than the reader's memory budget. Generate
	// them as a stream, with tied timestamps and reused client IDs, so the
	// test needs neither a large fixture nor an external process.
	s := testStore(t, t.TempDir())
	const source = `WITH logs AS (
		SELECT 'reused' AS log_id, TIMESTAMP '2026-01-01' AS timestamp, 'worker' AS service,
		       'INFO' AS level, 'large' AS trace_id, repeat('x', 3500) || i::VARCHAR AS message,
		       repeat('x', 1024) AS msg_preview, '{}' AS attributes, false AS has_payload,
		       NULL::VARCHAR AS user_id, lpad(i::VARCHAR, 6, '0') AS record_ref
		FROM range(65536) AS r(i)
	) `
	for _, extra := range []int{0, 8} {
		sql := source
		if extra > 0 {
			// Nearly every event is a failure. Neither endpoint contains
			// one, so both the heap and reference tie-breaker are exercised.
			sql = strings.Replace(source, "'INFO' AS level", "CASE WHEN i BETWEEN 25 AND 65510 THEN 'ERROR' ELSE 'INFO' END AS level", 1)
		}
		rows, err := s.reader.QueryContext(t.Context(), sql+"SELECT record_ref, message, n, promoted FROM ("+mcpTraceSQL+")",
			maxRows/2, maxRows-maxRows/2, "large", maxRows)
		if err != nil {
			t.Fatal(err)
		}
		i := 0
		for rows.Next() {
			var ref, message string
			var count int
			var promoted bool
			if err := rows.Scan(&ref, &message, &count, &promoted); err != nil {
				t.Fatal(err)
			}
			want := i
			side := (maxRows - extra) / 2
			middle := i >= side && i < side+extra
			if middle {
				// The latest eight failures just precede the original tail.
				want = 65536 - maxRows/2 - extra + i - side
			} else if i >= side {
				want += 65536 - maxRows
			}
			if promoted != middle || count != 65536 || ref != fmt.Sprintf("%06d", want) || message != strings.Repeat("x", 3500)+fmt.Sprint(want) {
				t.Fatal(extra, i, count, ref, want, promoted, len(message))
			}
			i++
		}
		if rows.Err() != nil || i != maxRows {
			t.Fatal(i, rows.Err())
		}
		rows.Close()
	}
}

func TestMCPTracePreviewBuriedFailures(t *testing.T) {
	s := testStore(t, t.TempDir())
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	b := batch{}
	for i := 0; i < 100; i++ {
		e := event{ID: fmt.Sprintf("step-%03d", i), Trace: "cleanup", Service: "public", Level: "INFO",
			Timestamp: start.Add(time.Duration(i) * time.Millisecond), Message: "progress", Attributes: "{}"}
		if (i >= 35 && i <= 45) || i == 92 {
			e.Level, e.Service = "ERROR", "internal"
			if i == 42 {
				e.Level = "FATAL"
			}
			if i == 44 {
				e.Message = strings.Repeat("large failure", 600)
			}
		}
		b.events = append(b.events, e)
	}
	if _, err := s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	lookup := func(services []string, span *window, count int, omitted int64, promoted bool) result {
		t.Helper()
		ctx := asPrincipal(t.Context(), principal{ID: "reader", Type: "ai_read", Services: services})
		out, issue := s.run(ctx, "mcp", traceInput{Trace: "cleanup", Range: span})
		if issue != nil {
			t.Fatal(issue)
		}
		r := out.(result)
		hints := strings.Join(r.Hints, " ")
		if r.Count != count || r.TraceOmitted != omitted || strings.Contains(hints, "recent failures") != promoted ||
			!slices.Equal(r.Columns, strings.Split(fields, ", ")) {
			t.Fatal("incorrect preview metadata", r.Count, r.TraceOmitted, r.Hints, r.Columns)
		}
		for i, row := range r.Rows {
			if len(row) != len(r.Columns) || (i > 0 && row[0].(string) <= r.Rows[i-1][0].(string)) {
				t.Fatalf("duplicated or misplaced event at %d", i)
			}
		}
		return r
	}
	for pass := 0; pass < 2; pass++ {
		full := lookup(nil, nil, maxRows, 50, true)
		var failed []string
		for _, row := range full.Rows {
			if row[3] == "ERROR" || row[3] == "FATAL" {
				failed = append(failed, row[0].(string))
			}
		}
		// The error already present at the end occupies one of the eight
		// failure slots and must appear only once.
		if full.Rows[0][0] != "step-000" || full.Rows[49][0] != "step-099" ||
			!slices.Equal(failed, []string{"step-039", "step-040", "step-041", "step-042", "step-043", "step-044", "step-045", "step-092"}) ||
			!slices.Equal(full.PayloadIDs, []string{"step-044"}) {
			t.Fatal("wrong events or payload metadata", failed, full.PayloadIDs)
		}
		visible := lookup([]string{"public"}, nil, maxRows, 38, false)
		if !visible.ScopeLimited || len(visible.PayloadIDs) != 0 || strings.Contains(asText(visible), "internal") ||
			!strings.Contains(strings.Join(visible.Hints, " "), "first and last 25") {
			t.Fatal("restricted preview exposed private failures", visible.Hints)
		}
		if got := lookup([]string{"internal"}, nil, 12, 0, false); !got.ScopeLimited || got.Rows[0][0] != "step-035" {
			t.Fatal("missing or repeated event in short failure-only trace")
		}
	}
	// At 51 events the only omitted row would be a failure. The preview
	// should retain it and still respect the exact bound and time range.
	span := &window{start.Add(20 * time.Millisecond).Format(time.RFC3339Nano), start.Add(71 * time.Millisecond).Format(time.RFC3339Nano)}
	sub := lookup(nil, span, 50, 1, true)
	if sub.Rows[0][0] != "step-020" || sub.Rows[49][0] != "step-070" || sub.Rows[25][0] != "step-045" {
		t.Fatal("time range not applied before choosing preview candidates")
	}
}

func TestMCPStructuredExceptionPayload(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "assistant", Type: "ai_read", Services: []string{"shop"}})
	attrs := `{"service":"spoof","record_ref":"spoof","exception":{"message":"missing order for user@example.org","type":"IntegrityError","token":"secret"},
		"exception.message":"literal field","errors":[{"message":"failed"}],"err":"fallback","err.message":null,
		"failed":true,"status":503,"unset":null,"label":"503",
		"error":"{\"message\":\"literal JSON text\"}","email":{"message":"masked"}}`
	e := event{Service: "shop", Timestamp: time.Now().UTC(), ID: "foreign-key", Trace: "request",
		Level: "ERROR", Message: "transfer rejected", Attributes: attrs}
	if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ caller, key, kind, value string }{
		{"mcp", "exception", "object", `{"message":"missing order for [redacted]","token":"[redacted]","type":"IntegrityError"}`},
		{"mcp", "exception.message", "", "literal field"},
		{"mcp", "error", "", `{"message":"literal JSON text"}`},
		{"mcp", "err", "", "fallback"},
		{"mcp", "err.message", "null", ""},
		{"mcp", "failed", "boolean", "true"},
		{"mcp", "status", "number", "503"},
		{"mcp", "unset", "null", ""},
		{"mcp", "label", "", "503"},
		{"mcp", "errors", "array", `[{"message":"failed"}]`},
		{"mcp", "errors[0]", "object", `{"message":"failed"}`},
		{"mcp", "email", "", "[redacted]"},
		{"mcp", "service", "", "spoof"},
		{"mcp", "record_ref", "", "spoof"},
		{"http", "errors", "", `[{"message":"failed"}]`},
		{"http", "failed", "", "true"},
		{"http", "status", "", "503"},
		{"http", "exception", "", `{"message":"missing order for [redacted]","token":"[redacted]","type":"IntegrityError"}`},
	} {
		field := "attributes." + tc.key
		data, issue := s.run(ctx, tc.caller, payloadInput{ID: e.ID, Field: field})
		if issue != nil {
			t.Fatal(tc.key, issue)
		}
		got := data.(map[string]string)
		kind, marked := got["value_type"]
		literal := ""
		if tc.caller == "mcp" && (tc.key == "exception" || tc.key == "err") {
			literal = field + ".message"
		}
		if got["literal_message_field"] != literal {
			t.Errorf("%s %s: wrong literal message field %q", tc.caller, field, got["literal_message_field"])
		}
		if tc.caller == "mcp" {
			if got["service"] != e.Service || !validRecordRef(got["record_ref"]) {
				t.Errorf("unidentified MCP field %s: %v", tc.key, got)
			}
		} else if got["service"] != "" || got["record_ref"] != "" {
			t.Errorf("HTTP field response changed: %v", got)
		}
		if got["log_id"] != e.ID || got["field"] != field || got["value"] != tc.value || kind != tc.kind || marked != (tc.kind != "") {
			t.Errorf("%s %s returned %v", tc.caller, tc.key, got)
		}
	}
}

func TestMCPReusedPayloadReferences(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "assistant", Type: "ai_read"})
	when := time.Now().UTC().Truncate(time.Second)
	for i, service := range []string{"settlement", "settlement", "audit"} {
		s.forgetArrivals(t)
		row := event{ID: "client-job", Trace: "payout", Service: service, Level: "ERROR",
			Timestamp: when, Message: "retry", Attributes: fmt.Sprintf(`{"error":"failure-%d","padding":"%s"}`, i, strings.Repeat("p", 5200))}
		if i == 2 {
			row.Timestamp = when.Add(time.Second)
		}
		if _, err := s.ingest(batch{events: []event{row}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	lookup := payloadInput{ID: "client-job", Field: "attributes.error"}
	for _, req := range []payloadInput{lookup, {ID: lookup.ID, Service: "settlement", Timestamp: when.Format(time.RFC3339Nano)}} {
		out, issue := s.run(ctx, "mcp", req)
		if out != nil || issue == nil || issue.Code != "AMBIGUOUS_LOG_ID" || !strings.Contains(issue.Hint, "record_ref") || strings.Contains(asText(issue), "failure-") {
			t.Fatal(out, issue)
		}
	}
	// The non-MCP lookup keeps its documented latest-event behavior.
	got, issue := s.run(ctx, "http", lookup)
	if issue != nil || got.(map[string]string)["value"] != "failure-2" {
		t.Fatal(got, issue)
	}
	data, issue := s.run(ctx, "mcp", traceInput{Trace: "payout"})
	if issue != nil {
		t.Fatal(issue)
	}
	preview := data.(result)
	hints := strings.Join(preview.Hints, " ")
	if !strings.Contains(hints, "record_ref") || len(preview.PayloadIDs) != 3 {
		t.Fatal(preview)
	}
	if strings.Contains(hints, "earliest to latest") || !strings.Contains(hints, "same timestamp") {
		t.Fatalf("tied events must not suggest chronological order: %s", hints)
	}
	values := map[string]bool{}
	for _, row := range preview.Rows {
		ref := row[slices.Index(preview.Columns, "record_ref")].(string)
		req := lookup
		req.Ref = ref
		part, problem := s.run(ctx, "mcp", req)
		if problem != nil {
			t.Fatal(problem)
		}
		field := part.(map[string]string)
		if field["service"] != row[slices.Index(preview.Columns, "service")] || field["record_ref"] != ref {
			t.Errorf("wrong identity for a reused ID: %v", field)
		}
		for _, name := range []string{"", "message", "attributes"} {
			req.Field = name
			full, problem := s.run(ctx, "mcp", req)
			if problem != nil {
				t.Fatal(problem)
			}
			got := full.(map[string]string)
			if got["service"] != field["service"] || got["record_ref"] != ref || got["log_id"] != lookup.ID {
				t.Errorf("wrong payload identity in %q: %q, %q", name, got["service"], got["record_ref"])
			}
		}
		values[field["value"]] = true
	}
	if !values["failure-0"] || !values["failure-1"] || !values["failure-2"] {
		t.Fatal(values)
	}
	// Matching outside the caller's service must not reveal an ambiguity.
	scoped := asPrincipal(t.Context(), principal{ID: "reader", Type: "ai_read", Services: []string{"audit"}})
	visible, issue := s.run(scoped, "mcp", traceInput{Trace: "payout"})
	if issue != nil || visible.(result).Count != 1 || strings.Contains(strings.Join(visible.(result).Hints, " "), "same timestamp") {
		t.Fatal("timestamp hint must be limited to visible rows", visible, issue)
	}
	got, issue = s.run(scoped, "mcp", lookup)
	if issue != nil || got.(map[string]string)["value"] != "failure-2" {
		t.Fatal(got, issue)
	}
	lookup.Ref = preview.Rows[0][slices.Index(preview.Columns, "record_ref")].(string)
	if data, issue := s.run(scoped, "mcp", lookup); data != nil || issue == nil || issue.Code != "NOT_FOUND" {
		t.Fatal(data, issue)
	}
}

func TestMCPReusedIDWithOneSidecar(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "assistant", Type: "ai_read"})
	when := time.Now().UTC().Truncate(time.Second)
	for i, attrs := range []string{`{"error":"retry available"}`, `{"error":"retries exhausted","padding":"` + strings.Repeat("x", 5200) + `"}`} {
		// Simulate the two sides of a retry outside the deduplication window.
		s.forgetArrivals(t)
		ev := event{ID: "shared-retry", Trace: "invoice", Service: "billing", Level: "ERROR",
			Timestamp: when.Add(time.Duration(i) * time.Second), Message: "submission failed", Attributes: attrs}
		if _, err := s.ingest(batch{events: []event{ev}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	out, issue := s.run(ctx, "mcp", traceInput{Trace: "invoice"})
	if issue != nil {
		t.Fatal(issue)
	}
	preview := out.(result)
	if preview.Count != 2 || !slices.Equal(preview.PayloadIDs, []string{"shared-retry"}) {
		t.Fatal(preview)
	}
	if hints := strings.Join(preview.Hints, " "); !strings.Contains(hints, "record_ref") || !strings.Contains(hints, "earliest to latest") {
		t.Fatal("one sidecar still needs a reference when an inline event shares the ID")
	}
	request := payloadInput{ID: "shared-retry", Field: "attributes.error"}
	if got, problem := s.run(ctx, "mcp", request); got != nil || problem == nil || problem.Code != "AMBIGUOUS_LOG_ID" {
		t.Fatal(got, problem)
	}
	for i, want := range []string{"retry available", "retries exhausted"} {
		request.Ref = preview.Rows[i][slices.Index(preview.Columns, "record_ref")].(string)
		got, problem := s.run(ctx, "mcp", request)
		if problem != nil || got.(map[string]string)["value"] != want {
			t.Fatal(got, problem)
		}
	}
}
