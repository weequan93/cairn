package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestContentDeletionRecovery(t *testing.T) {
	dir := t.TempDir()
	b := bucketFixture()
	s := openRemote(t, dir, b)
	ctx := t.Context()
	_, c := adminApp(t, s)
	now := time.Now().UTC().Truncate(time.Second)
	msg := strings.Repeat("secret ", 1000)
	blob := strings.Repeat("x", 6000)
	rows := batch{events: []event{
		{ID: "delete", Timestamp: now, Trace: "trace", Service: "api", Level: "ERROR", Message: msg, Attributes: `{"user":{"id":42},"body":"` + blob + `"}`},
		{ID: "retain", Timestamp: now, Trace: "trace", Service: "api", Level: "INFO", Message: "retained", Attributes: `{"user":{"id":43}}`},
	}}
	if _, err := s.ingest(rows, "original"); err != nil {
		t.Fatal(err)
	}
	if err := s.uploadPending(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.evictCold(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	parquet := s.files[0]
	w := window{now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}
	p := predicate{Field: "attributes.user.id", Value: "42", Op: "=", From: w.From, To: w.To}
	q := queryInput{SQL: "select * from logs", Range: w}
	if res := runQuery(t, s, q); res.Count != 2 {
		t.Fatal(res)
	}
	preview := c.request("POST", "deletions/estimate", p)
	if preview["matched_rows"] != float64(1) {
		t.Fatal(preview)
	}
	change := map[string]any{"predicate": p, "confirm": true, "estimate_token": "wrong"}
	c.call("POST", "deletions", change, 409)
	change["estimate_token"] = preview["estimate_token"]
	job := c.request("POST", "deletions", change)
	id := job["id"].(string)
	if job["status"] != "hidden" {
		t.Fatal(job)
	}
	check := func() {
		t.Helper()
		if res := runQuery(t, s, q); res.Count != 1 || res.Rows[0][0] != "retain" {
			t.Fatal("row still visible", res)
		}
		if _, issue := s.run(ctx, "test", payloadInput{ID: "delete"}); issue == nil || issue.Code != "NOT_FOUND" {
			t.Fatal("payload still visible", issue)
		}
		if data, issue := s.run(ctx, "test", traceInput{Trace: "trace"}); issue != nil || data.(result).Count != 1 {
			t.Fatal(data, issue)
		}
		if data, issue := s.run(ctx, "test", schemaInput{}); issue != nil || strings.Contains(fmt.Sprint(data), "ERROR") {
			t.Fatal(data, issue)
		}
	}
	check()
	s.close()
	s = openRemote(t, dir, b)
	_, c = adminApp(t, s)
	check()
	if err := s.rewriteHidden(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	if c.request("GET", "deletions/"+id, nil)["status"] != "rewriting" {
		t.Fatal("completed before replacement upload")
	}
	s.close()
	s = openRemote(t, dir, b)
	_, c = adminApp(t, s)
	if err := s.uploadPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	if c.request("GET", "deletions/"+id, nil)["status"] != "completed" {
		t.Fatal("job not completed")
	}
	for _, obj := range parquet.objects() {
		if _, ok := b.objects[obj.key]; ok {
			t.Fatal("obsolete object retained", obj.key)
		}
		if _, err := os.Stat(s.path(obj.rel)); !os.IsNotExist(err) {
			t.Fatal("obsolete file retained", obj.rel)
		}
	}
	if len(b.objects) != 1 {
		t.Fatal("unexpected remaining objects", len(b.objects))
	}
	check()
	if receipt, err := s.ingest(rows, "original"); err != nil || receipt.Duplicates != 2 {
		t.Fatal("replay after deletion", receipt, err)
	}
}

func TestCompactionSnapshotAndLookup(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	s := testStore(t, dir)
	start := time.Now().UTC().Truncate(time.Hour)
	msg := strings.Repeat("hello", 1024)
	for i := range 5 {
		e := event{ID: fmt.Sprint(i), Message: msg, Attributes: "{}", Service: "orders", Timestamp: start.Add(time.Duration(i) * time.Second)}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.pins.RLock()
	before, _ := s.snapshot(selection{})
	ok, err := s.compact(ctx, 4)
	if err != nil || !ok || len(s.files) != 1 {
		t.Fatal(ok, err, len(s.files))
	}
	done := make(chan error, 1)
	go func() { done <- s.collectRetired(ctx) }()
	src, args := before.source()
	var count int
	if err = s.reader.QueryRow(src+"select count(*) from logs", args...).Scan(&count); err != nil || count != 5 {
		t.Fatal("original read interrupted", err, count)
	}
	s.pins.RUnlock()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	for _, path := range before.paths {
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal(path)
		}
	}
	s.close()
	s = testStore(t, dir)
	if len(s.files) != 1 || s.files[0].Rows != 5 {
		t.Fatal("invalid restart state")
	}
	if out, p := s.run(ctx, "test", payloadInput{ID: "2"}); p != nil || out.(map[string]string)["message"] != msg {
		t.Fatal("moved payload", p)
	}
	if err = s.catalog.QueryRow("select sum(accepted) from traffic").Scan(&count); err != nil || count != 5 {
		t.Fatal("double counting", err, count)
	}
}

func TestRetentionPreview(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	_, c := adminApp(t, s)
	now := time.Now().UTC()
	var rows []event
	for _, service := range []string{"long", "short"} {
		for _, days := range []int{3, 0} {
			rows = append(rows, event{Timestamp: now.AddDate(0, 0, -days), Service: service, Attributes: "{}"})
		}
	}
	if _, err := s.ingest(batch{events: rows}, ""); err != nil {
		t.Fatal(err)
	}
	c.request("POST", "storage/test", nil)
	c.request("PUT", "storage/price", map[string]any{"price_per_gb": 0.023})
	status := c.request("GET", "storage", nil)
	if status["type"] != "local" || status["disk_bytes"].(float64) <= 0 {
		t.Fatal(status)
	}
	volume := status["volume"].(map[string]any)
	if volume["total_bytes"].(float64) <= 0 || volume["available_bytes"].(float64) > volume["total_bytes"].(float64) || volume["used_bytes"].(float64) > volume["total_bytes"].(float64) {
		t.Fatal(volume)
	}
	original := append([]part(nil), s.files...)
	input := map[string]any{"default_days": 1, "overrides": map[string]int{"long": 30}}
	preview := c.request("PUT", "retention?dry_run=true", input)
	if preview["partitions"] != float64(1) || len(s.files) != 4 {
		t.Fatal(preview)
	}
	c.call("PUT", "retention", input, 409)
	input["confirm"] = true
	input["estimate_token"] = preview["estimate_token"]
	c.request("PUT", "retention", input)
	if len(s.files) != 3 {
		t.Fatal("incorrect visible partitions")
	}
	if err := s.expire(now.AddDate(0, 0, 5)); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 2 {
		t.Fatal("automatic expiry")
	}
	if err := s.collectRetired(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c.request("GET", "retention", nil))
	if !strings.Contains(string(raw), `"long":30`) {
		t.Fatal(string(raw))
	}
	s.close()
	reopened := testStore(t, dir)
	for _, p := range original {
		_, err := os.Stat(reopened.path(p.Path))
		if p.Service == "short" && !os.IsNotExist(err) {
			t.Fatalf("expired file still on disk: %s (%v)", p.Path, err)
		}
		if p.Service == "long" && err != nil {
			t.Fatal(err)
		}
	}
	report, err := reopened.verify(t.Context())
	if err != nil || report.Rows != 2 || report.Files != 2 {
		t.Fatal(report, err)
	}
	for _, p := range reopened.files {
		if p.Service != "long" {
			t.Fatal("expired partition reappeared", p.Service)
		}
	}
}

func TestOfflineCompactionDrainsAllRetiredFiles(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	ts := time.Now().UTC().Truncate(time.Hour)
	const partitions = 44
	var originals []part
	for i := range 3 {
		var rows []event
		for j := range partitions {
			rows = append(rows, event{ID: fmt.Sprintf("%d-%d", i, j), Service: fmt.Sprint("app", j),
				Timestamp: ts, Level: "INFO", Message: "example", Attributes: "{}"})
		}
		for some := range slices.Chunk(rows, maxPartitions) {
			if _, err := s.ingest(batch{events: some}, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	originals = append(originals, s.files...)
	if err := s.compactOffline(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, f := range originals {
		if _, err := os.Stat(s.path(f.Path)); !os.IsNotExist(err) {
			t.Fatalf("still retained %s: %v", f.Path, err)
		}
	}
	for _, table := range []string{"files", "segments"} {
		var count int
		if err := s.catalog.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != partitions {
			t.Fatal(table, count, err)
		}
	}
	s.close()
	s = testStore(t, dir)
	report, err := s.verify(t.Context())
	if err != nil || report.Rows != partitions*3 || report.Files != partitions {
		t.Fatal(report, err)
	}
}

func TestMergePassesReusedClientID(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Hour)
	for i, id := range []string{"dup", "dup", "next", "last"} {
		s.forgetArrivals(t)
		row := event{Timestamp: now.Add(time.Duration(i) * time.Second), ID: id, Service: "orders", Message: fmt.Sprint(i) + strings.Repeat("m", 6000), Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{row}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.compactOffline(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 2 {
		t.Fatal("colliding IDs blocked other merges", len(s.files))
	}
	r := runQuery(t, s, queryInput{SQL: "SELECT count(*) FROM logs", Range: window{now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}})
	if r.Rows[0][0] != int64(4) {
		t.Fatal("lost data", r)
	}
	for i := range 2 {
		body, issue := s.run(t.Context(), "test", payloadInput{ID: "dup", Timestamp: now.Add(time.Duration(i) * time.Second).Format(time.RFC3339)})
		if issue != nil || !strings.HasPrefix(body.(map[string]string)["message"], fmt.Sprint(i)) {
			t.Fatal(i, issue)
		}
	}
}

func TestMergeContinuesAfterFullCollidingGroup(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Hour)
	for i := range 68 {
		id := "same"
		if i >= 64 {
			id = fmt.Sprint(i)
		}
		s.forgetArrivals(t)
		e := event{Timestamp: now.Add(time.Duration(i) * time.Second), Service: "orders", Message: fmt.Sprint(i), ID: id, Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.compact(t.Context(), 4); err != nil || !ok || len(s.files) != 65 {
		t.Fatal("later files not merged", len(s.files), err)
	}
	if v, err := s.verify(t.Context()); err != nil || v.Rows != 68 {
		t.Fatal(v, err)
	}
}
