package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Force many small row groups to exercise all of the physical layout
// transitions without needing a full-sized archive on the normal test path.
func TestGroupedArchiveRoundTrip(t *testing.T) {
	exerciseGroupedArchive(t, archiveConfig{Type: "minio", Bucket: "logs"}, bucketFixture())
}

type countedArchive struct {
	archive
	gets atomic.Int64
}

func (a *countedArchive) get(ctx context.Context, key string, start, n int64) (io.ReadCloser, error) {
	a.gets.Add(1)
	return a.archive.get(ctx, key, start, n)
}

func exerciseGroupedArchive(t *testing.T, cfg archiveConfig, remote archive) {
	dir := t.TempDir()
	b := &countedArchive{archive: remote}
	reopen := func() *store {
		t.Helper()
		s, err := openUsing(dir, cfg, b)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	s := reopen()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	const count = 1200
	var target event
	for j := range 3 {
		var events []event
		for i := range count / 3 {
			n := i*3 + j
			id := fmt.Sprintf("e-%04d", n)
			hash := digest(id)
			row := event{ID: id, Service: "orders", Level: "INFO", Trace: hash[:32], Timestamp: now.Add(time.Duration(n) * time.Second), Message: "parsed " + hash + digest(hash), Attributes: fmt.Sprintf(`{"user_id":"u%d","items":[{"key":"%s"}]}`, n, digest(hash+"more"))}
			if n%71 == 0 {
				row.Message += strings.Repeat("large-"+hash, 90)
			}
			if n == 710 {
				row.Attributes = fmt.Sprintf(`{"user_id":"u710","items":[{"key":"find me"}],"body":"%s"}`, strings.Repeat("xyz", 2000))
				row.Message += " one-point-only"
				target = row
			}
			events = append(events, row)
		}
		if _, err := s.ingest(batch{events: events}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.rewriteLarge(ctx, slices.Clone(s.files), 32<<10); err != nil {
		t.Fatal(err)
	}
	if err := s.finishReplacement(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 1 || len(s.files[0].Groups) < 4 || s.files[0].Rows != count {
		t.Fatal("archive not installed", len(s.files))
	}
	p := s.files[0]
	restored, keys, err := s.inspectPart(ctx, p.Path, nil)
	if err != nil || len(keys) != count || !slices.EqualFunc(restored.Groups, p.Groups, func(a, b groupSummary) bool {
		return a.Rows == b.Rows && a.RawBytes == b.RawBytes && a.PayloadBytes == b.PayloadBytes && a.Start.Equal(b.Start) && a.End.Equal(b.End) && slices.Equal(a.Users, b.Users) && slices.Equal(a.Logs, b.Logs)
	}) {
		t.Fatal("lost group statistics in recovery", len(keys), len(restored.Groups), err)
	}
	w := &window{now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}
	var rows, ids, unsorted int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*),count(distinct log_id),count_if(prev>timestamp) FROM (SELECT *,lag(timestamp) OVER () AS prev FROM read_parquet(?,hive_partitioning=false))`, s.path(p.Path)).Scan(&rows, &ids, &unsorted); err != nil || rows != count || ids != count || unsorted != 0 {
		t.Fatal("raw parquet", rows, ids, unsorted, err)
	}
	verifyPoint := func() {
		t.Helper()
		out, issue := s.run(ctx, "test", payloadInput{ID: target.ID})
		if issue != nil {
			t.Fatal(issue)
		}
		if body := out.(map[string]string); body["message"] != target.Message || body["attributes"] != target.Attributes {
			t.Fatal("sidecar mismatch")
		}
		for _, condition := range []string{"user_id='u710'", "trace_id='" + target.Trace + "'", "message LIKE '%one-point-only%'", "json_extract_string(attributes, '$.items[0].key')='find me'"} {
			r := runQuery(t, s, queryInput{SQL: "SELECT log_id FROM logs WHERE service='orders' AND " + condition, Range: *w})
			if r.Count != 1 || r.Rows[0][0] != target.ID {
				t.Fatal("predicate", condition, r)
			}
		}
	}
	verifyPoint()
	n := 0
	if err := s.walkEvents(ctx, p, true, true, func(e event) error {
		n++
		if e.ID != fmt.Sprintf("e-%04d", count-n) {
			return fmt.Errorf("invalid order at %d: %s", n, e.ID)
		}
		return nil
	}); err != nil || n != count {
		t.Fatal("reverse", n, err)
	}
	if err := s.evictCold(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(p.Path)); !os.IsNotExist(err) {
		t.Fatal("expected a cold file", err)
	}
	s.results.clear()
	point := &window{target.Timestamp.Format(time.RFC3339), target.Timestamp.Add(time.Second).Format(time.RFC3339)}
	before := s.disk.downloaded.Load()
	previousRequests := b.gets.Load()
	result := runQuery(t, s, queryInput{SQL: "SELECT * FROM logs WHERE log_id='" + target.ID + "'", Range: *point})
	used := s.disk.downloaded.Load() - before
	if result.Count != 1 || result.Rows[0][0] != target.ID || used == 0 || int64(used) >= p.Bytes || result.Bytes >= p.Bytes {
		t.Fatal("range pruning", used, result.Bytes, p.Bytes, result.Count)
	}
	requests := b.gets.Load() - previousRequests
	t.Logf("selected %d of %d bytes in %d groups with %d requests", used, p.Bytes, len(p.Groups), requests)
	if requests > 5 {
		t.Fatal("adjacent cold blocks were not combined", requests)
	}
	s.close()
	s = reopen()
	verifyPoint()
	_, c := adminApp(t, s)
	filter := predicate{Field: "log_id", Value: target.ID, Op: "=", From: w.From, To: w.To}
	preview := c.request("POST", "deletions/estimate", filter)
	if preview["matched_rows"] != float64(1) {
		t.Fatal(preview)
	}
	job := c.request("POST", "deletions", map[string]any{"predicate": filter, "confirm": true, "estimate_token": preview["estimate_token"]})
	if job["status"] != "hidden" {
		t.Fatal(job)
	}
	checkHidden := func() {
		t.Helper()
		if _, issue := s.run(ctx, "test", payloadInput{ID: target.ID}); issue == nil || issue.Code != "NOT_FOUND" {
			t.Fatal("deleted data visible", issue)
		}
		if r := runQuery(t, s, queryInput{SQL: "select count(*) from logs", Range: *w}); r.Rows[0][0] != int64(count-1) {
			t.Fatal(r)
		}
	}
	checkHidden()
	if err := s.rewriteHidden(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = reopen()
	checkHidden()
	if _, err := b.size(ctx, p.parquet().key); !objectMissing(err) {
		t.Fatal("retired archive remains", err)
	}
	if report, err := s.verify(ctx); err != nil || report.Rows != count-1 {
		t.Fatal(report, err)
	}
}

func TestLargeMergeClosedHour(t *testing.T) {
	s := testStore(t, t.TempDir())
	start := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for i := range 5 {
		var rows []event
		for j := range 1000 {
			id := fmt.Sprintf("%d-%d", i, j)
			rows = append(rows, event{ID: id, Timestamp: start.Add(time.Duration(i*1000+j) * time.Millisecond), Message: strings.Repeat("log-", 930), Level: "WARN", Service: "closed", Attributes: "{}"})
		}
		if _, err := s.ingest(batch{events: rows}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if done, err := s.compact(t.Context(), 4); err != nil || !done {
		t.Fatal(done, err)
	}
	if len(s.files) != 1 || len(s.files[0].Groups) != 3 || s.files[0].Rows != 5000 || s.files[0].RawBytes <= maxRewriteBytes {
		t.Fatal("large merge did not combine the closed hour")
	}
	if report, err := s.verify(t.Context()); err != nil || report.Rows != 5000 {
		t.Fatal(report, err)
	}
	restored, keys, err := s.inspectPart(t.Context(), s.files[0].Path, nil)
	if err != nil || len(keys) != 5000 || restored.RawBytes != s.files[0].RawBytes || len(restored.Groups) != 3 {
		t.Fatal("recovery larger than 16 MiB", len(keys), err)
	}
}

func TestGroupedArchiveReusedIDs(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	// Force the first input through the multi-group rewrite path. The
	// same ID appears in two later files, with other IDs still compatible.
	ids := [][]string{{"first", "dup", "third"}, {"next", "dup"}, {"next", "unique"}, {"dup", "side"}, {"last"}}
	for i, set := range ids {
		s.recent = map[string]int{}
		var events []event
		for j, id := range set {
			events = append(events, event{ID: id, Service: "orders", Level: "WARN", Timestamp: now.Add(time.Duration(i*10+j) * time.Second), Message: strings.Repeat(fmt.Sprint(i), 6000), Attributes: "{}"})
		}
		if _, err := s.ingest(batch{events: events}, ""); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := s.rewriteLarge(ctx, slices.Clone(s.files), 7000); err != nil {
				t.Fatal(err)
			}
		}
	}
	if merged, err := s.compactLarge(ctx, 4); err != nil || !merged {
		t.Fatal(merged, err)
	}
	if len(s.files) != 3 {
		t.Fatalf("want 3 compatible groups, got %d", len(s.files))
	}
	if err := s.compactOffline(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.verify(ctx); err != nil || rep.Rows != 10 || rep.Files != 3 {
		t.Fatal(rep, err)
	}
	for _, pos := range []int{1, 11, 30} {
		data, issue := s.run(ctx, "test", payloadInput{ID: "dup", Timestamp: now.Add(time.Duration(pos) * time.Second).Format(time.RFC3339), Service: "orders"})
		if issue != nil || data.(map[string]string)["message"] != strings.Repeat(fmt.Sprint(pos/10), 6000) {
			t.Fatal(pos, issue)
		}
	}
}
