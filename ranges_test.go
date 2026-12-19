package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func rangeDataset(t *testing.T, s *store) *window {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	var rows []event
	for i := range 2400 {
		id := fmt.Sprintf("log-%04d", i)
		label := digest(id)
		rows = append(rows, event{ID: id, Service: "range", Level: []string{"INFO", "WARN"}[i%2], Trace: label[:32], Timestamp: now.Add(time.Duration(i) * time.Second),
			Message: "GET /objects/" + label + "/" + digest(label), Attributes: asText(map[string]any{"user_id": fmt.Sprint(i), "value": digest(id + "xx")})})
	}
	if _, err := s.ingest(batch{events: rows}, "range-request"); err != nil {
		t.Fatal(err)
	}
	return &window{now.Add(5 * time.Second).Format(time.RFC3339), now.Add(1855 * time.Second).Format(time.RFC3339)}
}

func TestVerifiedRangeCache(t *testing.T) {
	b := bucketFixture()
	s := openRemote(t, t.TempDir(), b)
	ctx := t.Context()
	w := rangeDataset(t, s)
	p := s.files[0]
	if len(p.Blocks) == 0 {
		t.Fatalf("no column chunks in %d bytes", p.Bytes)
	}
	cases := []string{
		"SELECT count(*) FROM logs",
		"SELECT level,count(*) AS n FROM logs GROUP BY 1 ORDER BY n,level",
		"SELECT user_id,trace_id FROM logs WHERE level='WARN' ORDER BY timestamp LIMIT 8",
		"SELECT log_id,attributes FROM logs WHERE user_id='521'",
		"SELECT log_id, message FROM logs WHERE service='range' AND message ILIKE '%get /objects/%' ORDER BY timestamp",
		"SELECT * FROM logs WHERE log_id='log-0011'",
	}
	var results []result
	for _, query := range cases {
		results = append(results, runQuery(t, s, queryInput{SQL: query, Range: *w}))
	}
	if results[0].Rows[0][0] != int64(1850) {
		t.Fatal(results[0])
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.evictCold(time.Now()); err != nil {
		t.Fatal(err)
	}
	s.results.clear()
	b.corrupt = true
	if _, issue := s.run(ctx, "test", queryInput{SQL: cases[0], Range: *w}); issue == nil {
		t.Fatal("accepted a corrupted block")
	}
	b.corrupt = false
	for i, query := range cases {
		actual := runQuery(t, s, queryInput{SQL: query, Range: *w})
		if !reflect.DeepEqual(actual, results[i]) {
			t.Fatalf("different cold result for %s: %+v, want %+v", query, actual, results[i])
		}
		if i == 0 {
			received := s.disk.downloaded.Load()
			if received == 0 || received >= uint64(p.Bytes/2) || received != uint64(actual.Bytes) {
				t.Fatal("projection failure", received, p.Bytes, actual.Bytes)
			}
			t.Logf("count fetched %d of %d compressed bytes", received, p.Bytes)
			if _, err := os.Stat(s.path(p.Path)); !os.IsNotExist(err) {
				t.Fatal("partial cached as complete Parquet")
			}
			s.results.clear()
			runQuery(t, s, queryInput{SQL: query, Range: *w})
			if s.disk.downloaded.Load() != received {
				t.Fatal("missed warm block cache")
			}
			block := p.block(0)
			file := s.path(block.rel)
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			data[0] ^= 1
			if err = persist(file, data); err != nil {
				t.Fatal(err)
			}
			s.results.clear()
			if got := runQuery(t, s, queryInput{SQL: query, Range: *w}); !reflect.DeepEqual(actual, got) {
				t.Fatal("could not recover bad cache block")
			}
			if s.disk.downloaded.Load() != received+uint64(block.size) {
				t.Fatal("expected only the corrupt block to be reloaded")
			}
		}
	}
	if matches, err := filepath.Glob(s.path("segments", ".query-*.tmp")); err != nil || len(matches) > 0 {
		t.Fatal(matches, err)
	}
	if err := s.evictCold(time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, o := range p.localObjects() {
		if _, err := os.Stat(s.path(o.rel)); !os.IsNotExist(err) {
			t.Fatal("eviction missed", o.rel)
		}
	}
	s.hidden[p.Path] = []string{"log-0011"}
	s.results.clear()
	count := runQuery(t, s, queryInput{SQL: cases[0], Range: *w})
	if count.Rows[0][0] != int64(1849) {
		t.Fatal("mask did not survive sparse mapping", count)
	}
	entry, err := s.search(ctx, searchRequest{From: w.From, To: w.To, Q: "get /objects/", Filters: []searchFilter{{"attributes.user_id", "=", "11"}}})
	if err != nil || entry.Total != 0 {
		t.Fatal(err, entry)
	}
}
