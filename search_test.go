package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSearchConsole(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, admin := adminApp(t, s)
	c := &webClient{t: t, h: admin.h}
	c.login("viewer")
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	msg := strings.Repeat("文", 3000) + "Fatal Timeout"
	lines := fmt.Sprintf(`{"log_id":"a","service":"api","level":"error","message":"fatal timeout","trace_id":"tr","user":{"id":123},"ts":"%s"}
{"log_id":"b","service":"api","level":"error","message":"%s","trace_id":"tr","user.id":123,"ts":"%s"}
{"log_id":"c","service":"api","level":"info","message":"unrelated","trace_id":"tr","user.id":123,"ts":"%s"}
{"log_id":"d","service":"worker","level":"error","message":"something else","user.id":123,"ts":"%s"}`, now.Format(time.RFC3339), msg, now.Add(10*time.Second).Format(time.RFC3339), now.Add(15*time.Second).Format(time.RFC3339), now.Format(time.RFC3339))
	b, err := ndjson([]byte(lines), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	c.call("POST", "logs/search", map[string]string{"sql": "SELECT * FROM logs"}, 400)
	c.call("POST", "logs/search", searchRequest{}, 422)
	input := searchRequest{From: now.Format(time.RFC3339), To: now.Add(40 * time.Second).Format(time.RFC3339), Q: "TIMEOUT", Limit: 1, Filters: []searchFilter{{"level", "=", "ERROR"}, {"attributes.user.id", "=", "123"}}}
	search := func() searchResult {
		t.Helper()
		w := c.call("POST", "logs/search", input, 200)
		var res searchResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	result := search()
	if result.Total != 2 || len(result.Rows) != 1 || result.Cursor == "" || result.Files != 1 || result.Rows[0].ID != "b" || !result.Rows[0].Payload || len(result.Rows[0].Message) > 1024 {
		t.Fatalf("first page %#v", result)
	}
	if len(result.Histogram) != 40 || result.Histogram[0].Errors != 1 || result.Histogram[10].Errors != 1 {
		t.Fatal(result.Histogram)
	}
	input.Cursor = result.Cursor
	second := search()
	if second.Total != 2 || second.Cursor != "" || second.Rows[0].ID != "a" {
		t.Fatal(second)
	}
	input.Cursor = ""
	input.Filters = []searchFilter{{"service", "=", "api' OR 1=1 --"}}
	if res := search(); res.Total != 0 || !strings.Contains(res.SQL, "api'' OR") {
		t.Fatal(res)
	}
	input.Q = ""
	input.Filters = []searchFilter{{"trace_id", "=", "tr"}}
	if res := search(); res.Total != 3 || res.Files != 1 {
		t.Fatal(res)
	}
	input.Filters = nil
	input.Services = []string{"api", "worker' OR true --"}
	input.Levels = []string{"INFO", "ERROR"}
	if res := search(); res.Total != 3 || res.Files != 1 || !strings.Contains(res.SQL, "worker'' OR true --") {
		t.Fatal(res)
	}
	input.Services = []string{"api", "worker"}
	input.Levels = []string{"ERROR", "FATAL"}
	if res := search(); res.Total != 3 || res.Files != 2 || res.Histogram[0].Errors != 2 {
		t.Fatal(res)
	}
	input.Filters = []searchFilter{{"service", "=", "worker"}}
	if res := search(); res.Total != 1 || res.Files != 1 || res.Rows[0].ID != "d" {
		t.Fatal(res)
	}
	input.Levels = []string{"invalid"}
	c.call("POST", "logs/search", input, 422)
	if got := c.request("GET", "logs/b", nil); got["log_id"] != "b" || got["truncated"] != true {
		t.Fatal(got)
	}
	if got := c.request("GET", "logs/b/payload", nil); got["message"] != msg {
		t.Fatal("full data missing")
	}
	if got := c.request("GET", "traces/tr", nil); got["row_count"] != float64(3) {
		t.Fatal(got)
	}
	c.call("GET", "logs/nope", nil, 404)
}

func TestIndex(t *testing.T) {
	e := event{Trace: "trace-value", Message: "Unexpected timeout 这是中文"}
	p := part{}
	p.summarize([]event{e})
	for _, q := range []string{"", "e", "UNEXPECTED", "timeout", "这是", "中文", "timeout 这是中文"} {
		if !p.Trigrams.mayContain(q) {
			t.Fatalf("false negative on %s", q)
		}
	}
	if !p.Traces.mayHave(e.Trace) || p.Traces.mayHave("other") || p.Trigrams.mayContain("not in this log") {
		t.Fatal("file index")
	}
}

func TestAIGuardAndCache(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := asPrincipal(t.Context(), principal{ID: "robot", Type: "ai_read"})
	now := time.Now().UTC()
	var events []event
	for i := 0; i < 3; i++ {
		events = append(events, event{ID: fmt.Sprint(i), Service: "api", Timestamp: now, Message: fmt.Sprintf("failed order %d account customer@example.org token=hidden", i), Attributes: `{"api_key":"unsafe","email":"alice@example.org"}`})
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	in := queryInput{SQL: "SELECT log_id, message, attributes FROM logs", Range: window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}}
	for range 2 {
		data, p := s.run(ctx, "mcp", in)
		if p != nil {
			t.Fatal(p)
		}
		raw, _ := json.Marshal(data)
		if strings.Contains(string(raw), "example.org") || strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), "unsafe") {
			t.Fatal(string(raw))
		}
	}
	if s.stats.cacheHits.Load() != 1 {
		t.Fatal("cache miss")
	}
	in.Cluster = true
	data, p := s.run(ctx, "mcp", in)
	if p != nil || data.(result).Count != 1 || data.(result).Rows[0][1] != 3 {
		t.Fatal(data, p)
	}
	in.Cluster = false
	if _, err := s.ingest(batch{events: []event{{ID: "next", Service: "other", Timestamp: now, Message: "other", Attributes: "{}"}}}, ""); err != nil {
		t.Fatal(err)
	}
	if data, p = s.run(ctx, "mcp", in); p != nil || data.(result).Count != 4 {
		t.Fatal(data, p)
	}
	limited := asPrincipal(ctx, principal{ID: "another", Type: "ai_read", Services: []string{"other"}})
	if data, p = s.run(limited, "mcp", in); p != nil || data.(result).Count != 1 {
		t.Fatal(data, p)
	}
	data, p = s.run(ctx, "mcp", payloadInput{ID: "2"})
	if p != nil || strings.Contains(fmt.Sprint(data), "hidden") {
		t.Fatal(data, p)
	}
	for _, field := range []string{"attributes.api_key", "attributes.email"} {
		item, issue := s.run(ctx, "mcp", payloadInput{ID: "2", Field: field})
		if issue != nil || item.(map[string]string)["value"] != "[redacted]" {
			t.Fatal(field, item, issue)
		}
	}
	if _, p := s.run(limited, "mcp", payloadInput{ID: "2", Field: "attributes.email"}); p == nil || p.Code != "NOT_FOUND" {
		t.Fatal("attribute leaked scope")
	}
	if raw := runQuery(t, s, in); !strings.Contains(fmt.Sprint(raw), "hidden") {
		t.Fatal("AI response modified source")
	}
}

func TestSQLSidecarAndFileIndex(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	w := &window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	for i := 0; i < 5; i++ {
		attrs := asText(map[string]any{"user_id": fmt.Sprint(i), "marker": strings.Repeat("a", 5000) + fmt.Sprint(i)})
		e := event{ID: fmt.Sprintf("id%d", i), Timestamp: now, Service: "payments", Trace: fmt.Sprintf("trace%d", i), Message: strings.Repeat("baseline ", 600) + fmt.Sprintf("操作 failed order %d", i), Attributes: attrs}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
		if len(s.files[i].Trigrams) > 256 {
			t.Fatal("oversized Bloom summary", len(s.files[i].Trigrams))
		}
	}
	// Validate arbitrary client IDs even after the hot dedup window expires.
	s.recent = map[string]int{}
	for _, cond := range []string{
		"service = 'payments' AND message ILIKE '%操作 F_ILED order 2'",
		"trace_id='trace2' AND attributes LIKE '%a2\"%'",
		"log_id='id2' AND message LIKE '%failed%'",
		"user_id = '2' AND message != 'baseline'",
	} {
		q := queryInput{SQL: "SELECT log_id, user_id FROM logs WHERE " + cond, Range: *w}
		r := runQuery(t, s, q)
		if r.Count != 1 || r.Rows[0][0] != "id2" || r.Rows[0][1] != "2" || r.Files != 1 {
			t.Fatalf("%s: %+v", cond, r)
		}
	}
	v, _, err := s.estimateRemoval(t.Context(), predicate{Field: "attributes.user_id", Op: "=", Value: "2", From: w.From, To: w.To})
	if err != nil || v.Files != 1 || v.Rows != 1 || v.Scanned != s.files[2].totalBytes() || !v.Indexed {
		t.Fatal(v, err)
	}
}

func FuzzFoldIndex(f *testing.F) {
	f.Add("hello café 寻迹", uint8(3), uint8(12))
	f.Add("é错误\nlong sentence with numbers 123", uint8(0), uint8(24))
	f.Fuzz(func(t *testing.T, s string, start, span uint8) {
		if len(s) == 0 || len(s) > 65536 {
			return
		}
		s = strings.ToLower(s)
		i := int(start) % len(s)
		q := s[i:min(len(s), i+int(span))]
		if !utf8.ValidString(q) {
			return
		}
		var p part
		p.summarize([]event{{ID: "one", Message: s}})
		if !p.Trigrams.mayContain(q) {
			t.Fatalf("false negative %q in %q", q, s)
		}
	})
}
