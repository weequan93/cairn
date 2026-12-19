package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestConsoleSQLRoundTrip(t *testing.T) {
	s := testStore(t, t.TempDir())
	ts := time.Date(2026, time.March, 4, 10, 30, 42, 123456000, time.UTC)
	var events []event
	for i := 0; i < 5; i++ {
		service := []string{"web", "api", "web", "api", "other"}[i]
		attrs := map[string]any{"user_id": "T42", "http": map[string]any{"list": []any{map[string]any{"status": 429}}}, "size": strings.Repeat("a", 3000*i)}
		if i == 1 {
			attrs["http.list[0].status"] = 429
			delete(attrs, "http")
		}
		msg := strings.Repeat("body", i*1024) + " 100%_? Couldn't write"
		events = append(events, event{ID: fmt.Sprintf("row%d", i), Timestamp: ts.Add(time.Duration(i/2) * time.Second), Service: service, Trace: fmt.Sprintf("trace%d", i%2), Level: "WARN", Message: msg, Attributes: asText(attrs)})
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	w := &window{ts.Format(time.RFC3339Nano), ts.Add(time.Minute).Format(time.RFC3339Nano)}
	in := searchRequest{From: w.From, To: w.To, Services: []string{"web", "api", "a'?"}, Levels: []string{"ERROR", "WARN"}, Q: "100%_? couldn't", Filters: []searchFilter{{"attributes.user_id", "=", "T42"}, {"attributes.http.list[0].status", "=", "429"}}, Limit: 2}
	for page := range 2 {
		search, err := s.search(t.Context(), in)
		if err != nil || search.Total != 4 || len(search.Rows) != 2 {
			t.Fatal(page, err, search.SQL, search.Total)
		}
		replay := runQuery(t, s, queryInput{SQL: search.SQL, Range: *w})
		if replay.Count != 2 {
			t.Fatal(page, search.SQL, replay.Count)
		}
		for i, row := range search.Rows {
			if replay.Rows[i][0] != row.ID {
				t.Fatal(page, i, search.SQL, row.ID, replay.Rows[i][0])
			}
		}
		in.Cursor = search.Cursor
		if page == 0 && in.Cursor == "" || page == 1 && in.Cursor != "" {
			t.Fatal("incorrect cursor")
		}
	}
	for _, query := range []string{
		"SELECT date_trunc('hour',timestamp) AS hour_start, count(distinct trace_id) AS traces FROM logs WHERE service IN ('api','web') AND user_id IS NOT NULL GROUP BY hour_start ORDER BY hour_start",
		"SELECT count(distinct trace_id) FROM logs WHERE json_extract_string(attributes,'$.http.list[0].status')='429' AND service IN ('web','api')",
		"SELECT count(distinct trace_id) FROM logs WHERE json_extract_string(attributes,'/http/list/0/status')='429'",
		"SELECT count(*) FROM logs WHERE service='web' AND message ILIKE '%COULDN''T%' AND level IN ('WARN','INFO')",
	} {
		got := runQuery(t, s, queryInput{SQL: query, Range: *w})
		if got.Count != 1 || got.Rows[0][len(got.Columns)-1] != int64(2) {
			t.Fatal(query, got)
		}
	}
}

func TestRejectUnknownSQLExpressions(t *testing.T) {
	for _, where := range []string{
		"service IN ()", "service IN ('a',0)", "service IN (SELECT service FROM logs)",
		"service IN ('') AND message ILIKE '%x%'", "contains(lower(message), lower('free text'))",
		"json_extract_string(message, '$.a')='v'", "json_extract_string(attributes, '$[*]')='v'",
		"json_extract_string(attributes, service)='v'", "coalesce(service, level) IS NULL", "service IS true",
		"(timestamp,service) < ('2026-05-01','s')", "service='foo' AND contains(lower(message), lower('a')) OR true",
	} {
		if _, p := compileSQL("SELECT log_id FROM logs WHERE "+where, 0); p == nil {
			t.Fatal(where)
		}
	}
	for _, expr := range []string{"date_trunc('bad',timestamp)", "date_trunc('minute',level)", "count(distinct *)", "max(distinct message)"} {
		if _, p := compileSQL("SELECT "+expr+" FROM logs", 0); p == nil {
			t.Fatal(expr)
		}
	}
}
