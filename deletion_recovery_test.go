package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Fail the snapshot before a PUT, then lose a successful DELETE response.
// The old catalog must stay usable until its replacement has been published.
type cleanupFault struct {
	archive
	failSnapshot bool
	loseAck      bool
	removed      string
}

var errSnapshotOffline = errors.New("snapshot offline")
var errDeleteAck = errors.New("delete response lost")

func (a *cleanupFault) put(ctx context.Context, key string, r io.Reader, n int64) error {
	if a.failSnapshot && key == snapshotKey {
		return errSnapshotOffline
	}
	return a.archive.put(ctx, key, r, n)
}

func (a *cleanupFault) remove(ctx context.Context, key string) error {
	if err := a.archive.remove(ctx, key); err != nil {
		return err
	}
	a.removed = key
	if a.loseAck {
		a.loseAck = false
		return errDeleteAck
	}
	return nil
}

func TestDeletionDuringArchiveInterruption(t *testing.T) {
	exerciseRemoteDeletion(t, archiveConfig{Type: "minio", Bucket: "test"}, bucketFixture())
}

func TestDeletionIsTenantScoped(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_other','Other','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, tenant string }{{"del_default", "tenant_default"}, {"del_other", "tenant_other"}} {
		if _, err := s.catalog.Exec("INSERT INTO deletions(id,tenant_id,predicate,status,created_by,created_at,hidden_at,matched_files,matched_bytes,matched_rows) VALUES(?,?,?,'completed','test',?,?,?,?,?)", item.id, item.tenant, `{}`, time.Now().UnixMilli(), time.Now().UnixMilli(), 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	out := c.request("GET", "deletions", nil)
	if len(out["items"].([]any)) != 1 {
		t.Fatal(out)
	}
	var tenant string
	if err := s.catalog.QueryRow("SELECT tenant_id FROM deletions WHERE id='del_default'").Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if tenant != "tenant_default" {
		t.Fatalf("deletion tenant: %s", tenant)
	}
}

func exerciseRemoteDeletion(t *testing.T, cfg archiveConfig, bucket archive) {
	t.Helper()
	ctx := t.Context()
	fault := &cleanupFault{archive: bucket}
	open := func(dir string) *store {
		t.Helper()
		s, err := openUsing(dir, cfg, fault)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	dir := t.TempDir()
	s := open(dir)
	now := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	large := strings.Repeat("payload", 1800)
	b := batch{events: []event{
		{ID: "erase", Timestamp: now, Service: "checkout", Trace: "job", Message: "private " + large, Attributes: `{"user_id":"u-47"}`},
		{ID: "keep", Timestamp: now.Add(time.Second), Service: "checkout", Trace: "job", Message: "durable " + large, Attributes: `{"user_id":"u-48"}`},
	}}
	if _, err := s.ingest(b, "order"); err != nil {
		t.Fatal(err)
	}
	if err := s.maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	old := s.files[0]
	if old.UploadedAt == 0 || len(old.Blobs) == 0 {
		t.Fatal("expected archived sidecars")
	}
	w := &window{From: now.Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	query := queryInput{SQL: "SELECT log_id FROM logs ORDER BY timestamp", Range: *w}
	if res := runQuery(t, s, query); res.Count != 2 {
		t.Fatal(res)
	}
	if _, issue := s.run(ctx, "test", payloadInput{ID: "erase"}); issue != nil {
		t.Fatal(issue)
	}
	_, c := adminApp(t, s)
	p := predicate{Field: "attributes.user_id", Op: "=", Value: "u-47", From: w.From, To: w.To}
	preview := c.request("POST", "deletions/estimate", p)
	job := c.request("POST", "deletions", map[string]any{"predicate": p, "estimate_token": preview["estimate_token"], "confirm": true})
	id := job["id"].(string)
	check := func(s *store) {
		t.Helper()
		if res := runQuery(t, s, query); res.Count != 1 || res.Rows[0][0] != "keep" {
			t.Fatal("stale result", res)
		}
		if _, issue := s.run(ctx, "test", payloadInput{ID: "erase"}); issue == nil || issue.Code != "NOT_FOUND" {
			t.Fatal("stale payload", issue)
		}
		body, issue := s.run(ctx, "test", payloadInput{ID: "keep"})
		if issue != nil || body.(map[string]string)["message"] != "durable "+large {
			t.Fatal("retained payload unavailable", issue)
		}
	}
	check(s)
	fault.failSnapshot = true
	if err := s.maintenance(ctx, false); !errors.Is(err, errSnapshotOffline) {
		t.Fatal(err)
	}
	if fault.removed != "" {
		t.Fatal("cleanup before catalog durability", fault.removed)
	}
	for _, obj := range old.objects() {
		if n, err := bucket.size(ctx, obj.key); err != nil || n != obj.size {
			t.Fatal("old object unavailable", err)
		}
	}
	check(s)
	s.close()
	s = open(dir)
	check(s)
	fault.failSnapshot = false
	fault.loseAck = true
	if err := s.maintenance(ctx, false); !errors.Is(err, errDeleteAck) {
		t.Fatal(err)
	}
	if _, err := bucket.size(ctx, fault.removed); !objectMissing(err) {
		t.Fatal("expected completed object removal", err)
	}
	_, c = adminApp(t, s)
	if c.request("GET", "deletions/"+id, nil)["status"] != "rewriting" {
		t.Fatal("premature completion")
	}
	check(s)
	s.close()
	// Simulate losing the original host partway through physical cleanup.
	for i := range 2 {
		dest := t.TempDir()
		if err := restoreCatalog(ctx, dest, bucket); err != nil {
			t.Fatal(err)
		}
		s = open(dest)
		check(s)
		_, c = adminApp(t, s)
		if i > 0 && c.request("GET", "deletions/"+id, nil)["status"] != "completed" {
			t.Fatal("lost completion record")
		}
		if err := s.maintenance(ctx, false); err != nil {
			t.Fatal(err)
		}
		if c.request("GET", "deletions/"+id, nil)["status"] != "completed" {
			t.Fatal("cleanup did not resume")
		}
		for _, obj := range old.objects() {
			if _, err := bucket.size(ctx, obj.key); !objectMissing(err) {
				t.Fatal("retired object left in archive", obj.key, err)
			}
			if _, err := os.Stat(s.path(obj.rel)); !os.IsNotExist(err) {
				t.Fatal("retired object in recovered cache", err)
			}
		}
		if info, err := s.verify(ctx); err != nil || info.Rows != 1 {
			t.Fatal("recovered archive failed verification", info, err)
		}
		if receipt, err := s.ingest(b, "order"); err != nil || receipt.Duplicates != 2 {
			t.Fatal("replay after restore", receipt, err)
		}
		check(s)
		if err := s.backupRemote(ctx); err != nil {
			t.Fatal(err)
		}
		s.close()
	}
}

type arrivalDuringScan struct {
	archive
	insert func()
}

func (b *arrivalDuringScan) get(ctx context.Context, key string, offset, n int64) (io.ReadCloser, error) {
	if write := b.insert; write != nil {
		b.insert = nil
		write()
	}
	return b.archive.get(ctx, key, offset, n)
}

func TestDeleteConfirmRacingArrival(t *testing.T) {
	bucket := &arrivalDuringScan{archive: bucketFixture()}
	s, err := openUsing(t.TempDir(), archiveConfig{Type: "minio", Bucket: "logs"}, bucket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	_, c := adminApp(t, s)
	now := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	insert := func(id string) {
		t.Helper()
		if _, err := s.ingest(batch{events: []event{{ID: id, Timestamp: now, Service: "seller", Message: "secret", Attributes: `{"user_id":"remove"}`}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	insert("a")
	if err := s.uploadPending(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	p := predicate{Field: "attributes.user_id", Op: "=", Value: "remove", From: now.Add(-time.Minute).Format(time.RFC3339), To: now.Add(time.Minute).Format(time.RFC3339)}
	preview := c.request("POST", "deletions/estimate", p)
	// Trigger a deterministic late write during the second, cold scan.
	if err := s.evictCold(time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	bucket.insert = func() { insert("b") }
	req := map[string]any{"predicate": p, "estimate_token": preview["estimate_token"], "confirm": true}
	c.call("POST", "deletions", req, 409)
	if bucket.insert != nil || len(s.hidden) != 0 {
		t.Fatal("stale confirmation committed")
	}
	preview = c.request("POST", "deletions/estimate", p)
	if preview["matched_rows"] != float64(2) {
		t.Fatal(preview)
	}
	req["estimate_token"] = preview["estimate_token"]
	c.request("POST", "deletions", req)
	for _, id := range []string{"a", "b"} {
		c.call("GET", "logs/"+id, nil, 404)
	}
}

func TestDeleteWhileMergedUploadPending(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	b := bucketFixture()
	s := openRemote(t, dir, b)
	now := time.Now().UTC().Truncate(time.Hour)
	for _, id := range []string{"kept", "erase"} {
		e := event{Timestamp: now, ID: id, Level: "INFO", Service: "account", Message: strings.Repeat(id, 2200), Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	b.failAt = b.puts + 2 // The new pack and parquet both exist but the PUT response was lost.
	if ok, err := s.compact(ctx, 2); err == nil || ok || len(s.files) != 2 {
		t.Fatal("published before acknowledgement", ok, err)
	}
	job, err := s.replacement()
	if err != nil || job.ID == "" {
		t.Fatal("missing job", err)
	}
	for _, obj := range job.Output.Files[0].objects() {
		if _, err = b.size(ctx, obj.key); err != nil {
			t.Fatal(err)
		}
	}
	s.close()
	s = openRemote(t, dir, b)
	_, c := adminApp(t, s)
	p := predicate{Field: "log_id", Op: "=", Value: "erase", From: now.Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	impact := c.request("POST", "deletions/estimate", p)
	c.request("POST", "deletions", map[string]any{"predicate": p, "confirm": true, "estimate_token": impact["estimate_token"]})
	if err = s.maintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	for _, obj := range job.Output.Files[0].objects() {
		if _, err = b.size(ctx, obj.key); !objectMissing(err) {
			t.Fatal("abandoned data in bucket", obj.key, err)
		}
		if _, err = os.Stat(s.path(obj.rel)); !os.IsNotExist(err) {
			t.Fatal("abandoned data on disk", obj.rel, err)
		}
	}
	if _, issue := s.run(ctx, "test", payloadInput{ID: "erase"}); issue == nil || issue.Code != "NOT_FOUND" {
		t.Fatal("resurrected masked row", issue)
	}
	if report, err := s.verify(ctx); err != nil || report.Rows != 1 {
		t.Fatal(report, err)
	}
}
