package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAttributeProjection(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Microsecond)
	w := window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	row := func(id, svc, padding string) event {
		return event{ID: id, Service: svc, Timestamp: now, Message: "start", Level: "WARN",
			Attributes: fmt.Sprintf(`{"clientID":9223372036854775807,"item":{"code":"nested"},"item.code":"literal","a/b~c":"slash","items":[{"status":503}],"account":{"password":"private-row-value"},"empty":null,"raw":"%s","error":"db failure"}`, padding)}
	}
	large := strings.Repeat("好", 2000)
	if _, err := s.ingest(batch{events: []event{row("a", "ok", "short"), row("b", "ok", large), row("c", "other", large)}}, ""); err != nil {
		t.Fatal(err)
	}
	sql := `SELECT log_id, attributes.clientID, attributes.item.code, json_extract_string(attributes, '/item/code') AS nested,
	    json_extract_string(attributes, '$.items[0].status') AS status, json_extract_string(attributes, '/a~1b~0c') AS slash,
	    attributes.missing, attributes.empty, attributes.raw AS raw, attributes.account.password AS label
	    FROM logs WHERE attributes.item.code='literal' AND attributes.items.0.status='503' AND service='ok' ORDER BY log_id`
	in := queryInput{SQL: sql, Range: w}
	res := runQuery(t, s, in)
	want := []string{"log_id", "attributes.clientID", "attributes.item.code", "nested", "status", "slash", "attributes.missing", "attributes.empty", "raw", "label"}
	if res.Count != 2 || !slices.Equal(res.Columns, want) || !slices.Equal(res.PayloadIDs, []string{"b"}) {
		t.Fatal(res.Count, res.Columns, res.PayloadIDs)
	}
	for i, r := range res.Rows {
		if len(r) != len(want) || r[1] != "9223372036854775807" || r[2] != "literal" || r[3] != "nested" ||
			r[4] != "503" || r[5] != "slash" || r[6] != nil || r[7] != nil || r[9] != "private-row-value" {
			t.Fatal(i, r)
		}
	}
	if raw := res.Rows[1][8].(string); len(raw) > 1024 || !utf8.ValidString(raw) || raw != preview(large, 1024) {
		t.Fatal("invalid bounded response")
	}
	// Get a field from a sidecar without using a dynamic WHERE clause or
	// explicitly selecting the ID. The reader still needs safe correlation.
	in.SQL = `SELECT attributes.error, attributes.account.password AS innocuous FROM logs ORDER BY log_id`
	view := runQuery(t, s, in)
	if len(view.Columns) != 2 || !slices.Equal(view.LogIDs, []string{"a", "b", "c"}) || view.Rows[2][0] != "db failure" {
		t.Fatal(view)
	}
	ctx := asPrincipal(t.Context(), principal{ID: "ai", Type: "ai_read", Services: []string{"ok"}})
	for range 2 {
		out, issue := s.run(ctx, "mcp", in)
		if issue != nil {
			t.Fatal(issue)
		}
		view = out.(result)
		if view.Count != 2 || !slices.Equal(view.Columns, []string{"attributes.error", "innocuous", "log_id"}) ||
			view.Rows[0][1] != "[redacted]" || view.Rows[1][1] != "[redacted]" || view.Rows[1][2] != "b" ||
			strings.Contains(asText(view), "private-row-value") || strings.Contains(asText(view), "blob_ref") {
			t.Fatal(view)
		}
	}
	in.Dry = true
	estimate := runQuery(t, s, in)
	if estimate.Bytes <= 0 || estimate.Count != 0 || estimate.Files != 2 {
		t.Fatal(estimate)
	}
}

func TestAttributeProjectionGuardrails(t *testing.T) {
	for _, query := range []string{
		"SELECT attributes. FROM logs", "SELECT attributes..id FROM logs", "SELECT attributes.'id' FROM logs",
		"SELECT attributes.id as log_id FROM logs", "SELECT attributes.id AS has_payload FROM logs",
		"SELECT attributes.id, count(*) FROM logs GROUP BY service", "SELECT attributes.name AS n FROM logs ORDER BY n",
		"SELECT attributes.name FROM logs ORDER BY 01", "SELECT attributes.name FROM logs ORDER BY 1 DESC",
		"SELECT attributes.name FROM logs ORDER BY 4", "SELECT message FROM logs ORDER BY 2",
		"SELECT attributes.id FROM logs UNION SELECT * FROM logs", "SELECT attributes.id FROM logs WHERE attributes.foo = 'x'; SELECT 1",
		"SELECT json_extract_string(attributes,'bad') FROM logs", "SELECT read_parquet.name FROM logs",
	} {
		if _, issue := compileSQL(query, 0); issue == nil {
			t.Fatalf("accepted %q", query)
		}
	}
}

func TestAttributeProjectionColdScope(t *testing.T) {
	b := bucketFixture()
	s := openRemote(t, t.TempDir(), b)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	var events []event
	for i := range 8 {
		svc := "ok"
		if i == 0 {
			svc = "excluded"
		}
		events = append(events, event{ID: fmt.Sprintf("event-%d", i), Service: svc, Timestamp: now.Add(time.Duration(i) * time.Second),
			Message: "data", Level: "INFO", Attributes: fmt.Sprintf(`{"key":"value-%d","nested":{"id":%d},"pad":"%s"}`, i, i, strings.Repeat("x", 8192))})
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.uploadPending(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.evictCold(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ctx = asPrincipal(ctx, principal{ID: "tech", Type: "ai_read", Services: []string{"ok"}, Since: now.Add(3 * time.Second)})
	query := queryInput{SQL: "SELECT attributes.key, attributes.nested.id AS label FROM logs ORDER BY timestamp LIMIT 1", Dry: true,
		Range: window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}}
	out, issue := s.run(ctx, "mcp", query)
	if issue != nil || out.(result).Files != 1 || b.gets != 0 {
		t.Fatal("dry run downloaded or included inaccessible objects", issue, out, b.gets)
	}
	query.Dry = false
	for range 2 {
		out, issue = s.run(ctx, "mcp", query)
		if issue != nil {
			t.Fatal(issue)
		}
		view := out.(result)
		if view.Count != 1 || !slices.Equal(view.Rows[0], []any{"value-3", "3", "event-3"}) || b.payloadReads != 1 {
			t.Fatal("expected one authorized row, one payload read", view, b.payloadReads)
		}
	}
}
