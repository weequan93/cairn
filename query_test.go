package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func runQuery(t *testing.T, s *store, in queryInput) result {
	t.Helper()
	out, issue := s.run(t.Context(), "test", in)
	if issue != nil {
		t.Fatal(in, issue)
	}
	return out.(result)
}

func TestQuery(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	now := time.Date(2026, 12, 14, 11, 30, 0, 0, time.UTC)
	q := queryInput{SQL: "select * from logs", Range: window{now.Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}}
	if res := runQuery(t, s, q); res.Count != 0 || len(res.Hints) == 0 {
		t.Fatal(res)
	}
	var lines strings.Builder
	for i := range 60 {
		fmt.Fprintf(&lines, `{"service":"api","lvl":"W","msg":"event %d","ts":"%s","traceId":"req","seq":%d}`+"\n", i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339), i)
	}
	b, err := ndjson([]byte(lines.String()), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ingest(b, "test"); err != nil {
		t.Fatal(err)
	}
	r := runQuery(t, s, q)
	if r.Count != 50 || !r.Truncated || r.Bytes == 0 {
		t.Fatal(r)
	}
	q.Dry = true
	if r = runQuery(t, s, q); r.Files != 1 || r.Count != 0 {
		t.Fatal(r)
	}
	q.Dry = false
	q.SQL = "SELECT service, count(*) AS n FROM logs WHERE level='WARN' GROUP BY 1 ORDER BY n DESC LIMIT 250;"
	r = runQuery(t, s, q)
	if r.Count != 1 || r.Rows[0][1] != int64(60) {
		t.Fatal(r)
	}
	q.Range.To = now.Add(3 * time.Second).Format(time.RFC3339)
	q.SQL = "select message from logs where service = 'api' and message like '%event%' order by timestamp desc"
	r = runQuery(t, s, q)
	if r.Count != 3 || r.Rows[0][0] != "event 2" {
		t.Fatal(r)
	}
	q.SQL = "select * from logs where service = 'api''s'"
	if r = runQuery(t, s, q); r.Count != 0 {
		t.Fatal(r)
	}
	q.SQL = "select * from logs"
	q.Limit = 2
	if r = runQuery(t, s, q); r.Count != 2 || !r.Truncated {
		t.Fatal(r)
	}
	if _, e := s.run(t.Context(), "test", queryInput{SQL: q.SQL}); e != badRange {
		t.Fatal(e)
	}
	if _, e := s.run(t.Context(), "test", queryInput{SQL: q.SQL, Range: window{q.Range.To, q.Range.From}}); e != badRange {
		t.Fatal(e)
	}
	s.files[0].Bytes = maxScan + 1
	if _, e := s.run(t.Context(), "test", q); e == nil || e.Code != "SCAN_BUDGET_EXCEEDED" {
		t.Fatal(e)
	}
	data, err := os.ReadFile(s.path("audit.ndjson"))
	if err != nil || !strings.Contains(string(data), "TIME_RANGE_REQUIRED") || !strings.Contains(string(data), "scanned_bytes") {
		t.Fatal(err, string(data))
	}
}

func TestGuardrails(t *testing.T) {
	for _, sql := range []string{
		"select * from logs; select * from logs", "COPY logs TO 'x'", "ATTACH 'x' AS y", "install httpfs",
		"select * from read_csv('x')", "select * from read_parquet('x')", "select * from logs union select * from logs",
		"select secret from logs", "select * from logs where message like '%x%'", "select * from logs order by read_blob('x')",
		"select * from logs where service = 'api' OR 1=1", "select * from logs -- comment", "select * from logs LIMIT 0",
		"select * from logs where service = (select 'x')", "select * from logs where service='a' and exists (select 1)",
		"select * from logs where log_id = 'x' AND message ILIKE '%ok%' ; COPY logs TO 'x'",
	} {
		if q, e := compileSQL(sql, 0); e == nil {
			t.Errorf("accepted %s as %+v", sql, q)
		}
	}
	s := testStore(t, t.TempDir())
	if _, err := s.reader.Exec("SELECT * FROM read_csv('go.mod')"); err == nil {
		t.Fatal("external access enabled")
	}
}

func TestSidecar(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	now := time.Now().UTC()
	msg := strings.Repeat("寻迹", 2000)
	raw, _ := json.Marshal(map[string]any{"log_id": "huge", "message": msg, "attributes": map[string]string{"body": msg}})
	b, err := ndjson(raw, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ingest(b, ""); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	w := &window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	res := runQuery(t, s, queryInput{SQL: "select * from logs", Range: *w})
	if res.Count != 1 || !res.Truncated {
		t.Fatal(res)
	}
	res = runQuery(t, s, queryInput{SQL: "select message as detail from logs", Range: *w})
	if !res.Truncated || len(res.Columns) != 1 || len(res.Rows[0]) != 1 {
		t.Fatal(res)
	}
	val := res.Rows[0][0].(string)
	if len(val) > 1024 || !utf8.ValidString(val) {
		t.Fatal(val)
	}
	out, issue := s.run(t.Context(), "test", payloadInput{ID: "huge"})
	if issue != nil {
		t.Fatal(issue)
	}
	fields := out.(map[string]string)
	if fields["message"] != msg || !strings.Contains(fields["attributes"], msg) {
		t.Fatal("missing payload")
	}
}

func TestConcurrentPublication(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	w := &window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	done := make(chan error, 3)
	for range 2 {
		go func() {
			for range 12 {
				out, issue := s.run(t.Context(), "test", queryInput{SQL: "SELECT count(*) FROM logs", Range: *w})
				if issue != nil {
					done <- fmt.Errorf("query failed: %+v", issue)
					return
				}
				if out.(result).Rows[0][0].(int64)%2 != 0 {
					done <- fmt.Errorf("partial publication: %v", out)
					return
				}
			}
			done <- nil
		}()
	}
	go func() {
		for range 4 {
			b := batch{events: []event{
				{Timestamp: now, Service: "api", Attributes: "{}"},
				{Timestamp: now, Service: "API", Attributes: "{}"},
			}}
			if _, err := s.ingest(b, ""); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 3 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	r := runQuery(t, s, queryInput{SQL: "SELECT service, count(*) FROM logs GROUP BY service", Range: *w})
	if r.Count != 2 || r.Rows[0][1] != int64(4) || r.Rows[1][1] != int64(4) {
		t.Fatal(r)
	}
}
