package main

import (
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

// Run with make archive-load. Deliberately use low-compression messages to
// reach the physical object target before either decoded-data limit.
func TestArchiveGroupLoad(t *testing.T) {
	if os.Getenv("CAIRN_TEST_ARCHIVE_LOAD") != "1" {
		t.Skip("run make archive-load to use the isolated resource limits")
	}
	cgroup := func(file string) string {
		t.Helper()
		data, err := os.ReadFile("/sys/fs/cgroup/" + file)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	cpu := strings.Fields(cgroup("cpu.max"))
	if len(cpu) != 2 || cpu[0] != cpu[1] || cgroup("memory.max") != "1073741824" {
		t.Fatal("expected a 1 CPU, 1 GiB cgroup")
	}
	peak := func() string { return cgroup("memory.peak") }
	dir := t.TempDir()
	s := testStore(t, dir)
	ctx := t.Context()
	rng := rand.New(rand.NewSource(42))
	var buf [2550]byte
	now := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	const batches, perBatch = 60, 1024
	const count = batches * perBatch
	start := time.Now()
	var target event
	for batchID := range batches {
		rows := make([]event, perBatch)
		for i := range rows {
			n := batchID*perBatch + i
			if _, err := rng.Read(buf[:]); err != nil {
				t.Fatal(err)
			}
			rows[i] = event{ID: fmt.Sprintf("archive-%05d", n), Service: "archive", Level: "INFO",
				Timestamp: now.Add(time.Duration(n) * time.Millisecond), Message: base64.RawURLEncoding.EncodeToString(buf[:]), Attributes: fmt.Sprintf(`{"user_id":"u%d"}`, n)}
			if n < 1500 {
				rows[i].Attributes = fmt.Sprintf(`{"user_id":"u%d","early_only":true,"cairn.source_id":"src-early"}`, n)
			}
			if n == 12345 {
				rows[i].Attributes = `{"user_id":"u12345","cairn.source_id":"src-target","parse_error":true,"cairn.parser_id":"parser-target","parse_reason":"format mismatch"}`
				target = rows[i]
			}
		}
		if _, err := s.ingest(batch{events: rows}, ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("ingested=%d elapsed=%v memory_peak=%s", count, time.Since(start), peak())
	start = time.Now()
	if done, err := s.compact(ctx, 4); err != nil || !done {
		t.Fatal("compaction", done, err)
	}
	var p part
	for _, f := range s.files {
		if len(f.Groups) > 0 {
			p = f
			break
		}
	}
	t.Logf("merged_rows=%d groups=%d raw_bytes=%d parquet_bytes=%d elapsed=%v memory_peak=%s", p.Rows, len(p.Groups), p.RawBytes, p.Bytes, time.Since(start), peak())
	if p.Bytes < targetArchiveBytes || p.Bytes > maxArchiveBytes || len(p.Groups) < 2 {
		t.Fatal("archive size target missed")
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := s.verify(ctx); err != nil || v.Rows != count {
		t.Fatal(v, err)
	}
	start = time.Now()
	q := queryInput{SQL: "SELECT log_id FROM logs WHERE log_id='" + target.ID + "'", Range: window{target.Timestamp.Format(time.RFC3339Nano), target.Timestamp.Add(time.Millisecond).Format(time.RFC3339Nano)}}
	r := runQuery(t, s, q)
	if r.Count != 1 || r.Rows[0][0] != target.ID || r.Bytes >= p.Bytes/2 {
		t.Fatal(r)
	}
	t.Logf("projected_bytes=%d elapsed=%v memory_peak=%s", r.Bytes, time.Since(start), peak())
	scoped := asPrincipal(ctx, principal{ID: "scope", Type: "human_read", Since: target.Timestamp.Add(time.Millisecond)})
	schema, issue := s.run(scoped, "test", schemaInput{})
	if issue != nil || strings.Contains(asText(schema), "early_only") || !strings.Contains(asText(schema), "user_id") || schema.(map[string]any)["time_range"].(window).From != target.Timestamp.Add(time.Millisecond).Format(time.RFC3339Nano) {
		t.Fatal("scoped archive schema", schema, issue)
	}
	a, c := adminApp(t, s)
	rule, err := compileRule(ruleSpec{Kind: "regex", Spec: "^(?<text>.*)$"})
	if err != nil {
		t.Fatal(err)
	}
	samples, err := a.recentSamples(ctx, "archive", "src-early", "", &rule)
	if err != nil || len(samples) != 200 || samples[0].ID != "archive-01499" {
		t.Fatal("source samples exceeded budget", len(samples), err)
	}
	failures, err := a.recentSamples(ctx, "archive", "", "parser-target", nil)
	if err != nil || len(failures) != 1 || failures[0].ID != target.ID {
		t.Fatal("parser samples", len(failures), err)
	}
	start = time.Now()
	restored, keys, err := s.inspectPart(ctx, p.Path, nil)
	if err != nil || len(keys) != min(recentLimit, p.Rows) || restored.Rows != p.Rows || restored.RawBytes != p.RawBytes || restored.SHA256 != p.SHA256 {
		t.Fatal("restore", err, len(keys), restored.Rows)
	}
	t.Logf("recovered_rows=%d elapsed=%v memory_peak=%s", restored.Rows, time.Since(start), peak())
	start = time.Now()
	filter := predicate{Field: "log_id", Value: target.ID, Op: "=", From: q.Range.From, To: q.Range.To}
	preview := c.request("POST", "deletions/estimate", filter)
	if preview["matched_rows"] != float64(1) {
		t.Fatal(preview)
	}
	c.request("POST", "deletions", map[string]any{"predicate": filter, "confirm": true, "estimate_token": preview["estimate_token"]})
	failures, err = a.recentSamples(ctx, "archive", "src-target", "", nil)
	if err != nil || len(failures) != 0 {
		t.Fatal("deleted sample surfaced", len(failures), err)
	}
	if err := s.rewriteHidden(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	if v, err := s.verify(ctx); err != nil || v.Rows != count-1 {
		t.Fatal(v, err)
	}
	if r := runQuery(t, s, q); r.Count != 0 {
		t.Fatal("removed ID returned on restart")
	}
	t.Logf("post_deletion_rows=%d elapsed=%v memory_peak=%s", count-1, time.Since(start), peak())
}
