package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type packRangeCounter struct {
	archive
	puts, gets int
	received   int64
}

func (c *packRangeCounter) put(ctx context.Context, key string, r io.Reader, n int64) error {
	if strings.HasSuffix(key, packSuffix) {
		c.puts++
	}
	return c.archive.put(ctx, key, r, n)
}

func (c *packRangeCounter) get(ctx context.Context, key string, start, n int64) (io.ReadCloser, error) {
	if strings.HasSuffix(key, packSuffix) {
		c.gets++
		c.received += n
	}
	return c.archive.get(ctx, key, start, n)
}

func TestPackedPayloads(t *testing.T) {
	exercisePackedPayloads(t, archiveConfig{Type: "minio", Bucket: "test"}, bucketFixture())
}

func exercisePackedPayloads(t *testing.T, cfg archiveConfig, bucket archive) {
	t.Helper()
	ctx := t.Context()
	remote := &packRangeCounter{archive: bucket}
	s, err := openUsing(t.TempDir(), cfg, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	now := time.Date(2026, 10, 10, 10, 10, 0, 0, time.UTC)
	const total = 256
	events := make([]event, total)
	for i := range events {
		id := fmt.Sprintf("sample-%03d", i)
		var message strings.Builder
		for j := range 100 {
			message.WriteString(digest(fmt.Sprintf("%d-%d", i, j)))
		}
		msg := message.String() + "\n下单 " + id
		attrs := asText(map[string]any{"user_id": id, "text": "两个字符 <b>", "count": i, "nested": map[string]any{"arr": []string{"a", "b"}}})
		events[i] = event{ID: id, Timestamp: now.Add(time.Duration(i) * time.Second), Level: "INFO", Service: "orders", Trace: "jobs", Message: msg, Attributes: attrs}
	}
	if r, err := s.ingest(batch{events: events}, "large"); err != nil || r.Accepted != total {
		t.Fatal(r, err)
	}
	p := s.files[0]
	if len(p.Blobs) != 1 || !strings.HasSuffix(p.Blobs[0].Name, packSuffix) {
		t.Fatal("expected one NDJSON object")
	}
	blob := p.blob(p.Blobs[0])
	whole, err := os.ReadFile(s.path(blob.rel))
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.decoder.DecodeAll(whole, nil)
	if err != nil || bytes.Count(data, []byte("\n")) != total {
		t.Fatal("not a concatenated NDJSON stream", err)
	}
	for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var body payloadRecord
		if err := json.Unmarshal(line, &body); err != nil || body.ID != events[i].ID || body.Message != events[i].Message || string(body.Attributes) != events[i].Attributes {
			t.Fatalf("invalid frame %d: %v", i, err)
		}
	}
	target := events[143]
	var ref string
	if err := s.reader.QueryRow("SELECT blob_ref FROM read_parquet(?,hive_partitioning=false) WHERE log_id=?", s.path(p.Path), target.ID).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	frame, err := parseFrame(ref)
	if err != nil || frame.start == 0 || frame.size >= blob.size/100 {
		t.Fatal(frame, err)
	}
	for _, bad := range []string{frame.path, frame.path + "#-1:12:" + frame.hash, frame.path + "#0:9223372036854775807:" + frame.hash,
		frame.path + "#0:1:bad", frame.path + "#12:0:" + frame.hash, "../" + ref, ref + "junk"} {
		if _, err := s.fullBody(ctx, s.files, bad, target.ID); err == nil {
			t.Fatal("invalid reference accepted")
		}
	}
	if _, err := s.fullBody(ctx, s.files, ref, events[144].ID); err == nil {
		t.Fatal("wrong row returned")
	}
	if _, err := s.fullBody(ctx, nil, ref, target.ID); err == nil {
		t.Fatal("outside snapshot")
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if remote.puts != 1 {
		t.Fatal("one PUT per partition expected", remote.puts)
	}
	if err := s.evictCold(time.Now().Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		out, issue := s.run(ctx, "test", payloadInput{ID: target.ID})
		if issue != nil || out.(map[string]string)["message"] != target.Message || out.(map[string]string)["attributes"] != target.Attributes {
			t.Fatal("incorrect cold payload", issue)
		}
	}
	check()
	if remote.gets != 1 || remote.received != frame.size {
		t.Fatal("unexpected cold range requests", remote.gets, remote.received)
	}
	t.Logf("%d large messages, %d sidecar PUT, one Range GET of %d / %d bytes", total, remote.puts, frame.size, blob.size)
	w := &window{From: now.Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	q := queryInput{SQL: "SELECT log_id FROM logs WHERE service='orders' AND message LIKE '%下单 sample-143'", Range: *w}
	if r := runQuery(t, s, q); r.Count != 1 || r.Rows[0][0] != target.ID {
		t.Fatal("match beyond preview", r)
	}
	if remote.gets != 2 || remote.received != frame.size+blob.size {
		t.Fatal("expected one shared read for a full search", remote.gets, remote.received)
	}
	check()
	if remote.gets != 2 {
		t.Fatal("cached pack ignored")
	}
	// Same length, wrong bytes. The original object can repair a damaged cache.
	whole[frame.start+1] ^= 0xff
	if err := persist(s.path(blob.rel), whole); err != nil {
		t.Fatal(err)
	}
	check()
	if remote.gets != 3 {
		t.Fatal("corruption was not detected")
	}
	if got, err := checksum(s.path(blob.rel)); err != nil || got != blob.hash {
		t.Fatal("cache was not repaired", err)
	}
}

func TestLegacyPayloadUpgrade(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	s := testStore(t, dir)
	now := time.Date(2026, 10, 10, 10, 10, 0, 0, time.UTC)
	old := event{ID: "original", Service: "api", Timestamp: now, Message: strings.Repeat("legacy", 1100), Attributes: `{"user_id":"legacy"}`}
	rel := filepath.Join("segments", "batch", partition(old), "batch-0123456789abcdef.parquet")
	if err := os.MkdirAll(filepath.Dir(s.path(rel)), 0700); err != nil {
		t.Fatal(err)
	}
	ref := "batch/" + digest(old.ID) + ".json.zst"
	raw := []byte(asText(map[string]string{"message": old.Message, "attributes": old.Attributes}))
	if err := persist(s.path("segments", ref), s.encoder.EncodeAll(raw, nil)); err != nil {
		t.Fatal(err)
	}
	_, err := s.writer.Exec(`COPY (SELECT 'original' AS log_id, TIMESTAMP '2026-10-10 10:10:00' AS "timestamp", 'api' AS service,
        'INFO' AS "level", '' AS trace_id, 'legacy' AS message, 'legacy' AS msg_preview, '{}' AS attributes, true AS has_payload, ` + quote(ref) + ` AS blob_ref)
        TO ` + quote(s.path(rel)) + " (FORMAT PARQUET, COMPRESSION ZSTD)")
	if err != nil {
		t.Fatal(err)
	}
	p, keys, err := s.inspectPart(ctx, rel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.install("batch", manifest{Files: []part{p}, Keys: keys}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("PRAGMA user_version=4"); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	var version int
	if err := s.catalog.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
		t.Fatal("catalog migration", err, version)
	}
	for _, table := range []string{"segments", "files", "traffic", "parser_traffic", "sources", "api_keys", "key_usage", "parsers", "parser_versions", "deletions", "deletion_files", "audit_log"} {
		var missing int
		if err := s.catalog.QueryRow("SELECT count(*) FROM " + table + " WHERE tenant_id IS NULL OR tenant_id != 'tenant_default'").Scan(&missing); err != nil {
			t.Fatal("tenant migration", table, err)
		}
		if missing != 0 {
			t.Fatal("tenant migration left rows outside default tenant", table, missing)
		}
	}
	assertRecoveredPayload(t, s, old)
	added := old
	added.ID = "new"
	if _, err := s.ingest(batch{events: []event{added}}, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.compact(ctx, 2); err != nil || !ok {
		t.Fatal(err)
	}
	if err := s.collectRetired(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path("segments", ref)); !os.IsNotExist(err) {
		t.Fatal("legacy object remained", err)
	}
	assertRecoveredPayload(t, s, old)
	assertRecoveredPayload(t, s, added)
	if len(s.files) != 1 || len(s.files[0].Blobs) != 1 || !strings.HasSuffix(s.files[0].Blobs[0].Name, packSuffix) {
		t.Fatal("compaction failed to migrate")
	}
}

func TestTenantUsageEvents(t *testing.T) {
	s := testStore(t, t.TempDir())
	defer s.close()
	p := principal{ID: "writer", Type: "write", TenantID: "tenant_default"}
	if _, err := s.accept(batch{events: []event{{ID: "usage-1", Service: "api", Level: "INFO", Message: "ok", Attributes: `{}`, Timestamp: time.Now().UTC()}}}, p, "usage-key"); err != nil {
		t.Fatal(err)
	}
	var events, bytes int64
	if err := s.catalog.QueryRow("SELECT COALESCE(SUM(quantity) FILTER (WHERE metric='ingest_events'),0), COALESCE(SUM(quantity) FILTER (WHERE metric='ingest_bytes'),0) FROM usage_events WHERE tenant_id='tenant_default'").Scan(&events, &bytes); err != nil {
		t.Fatal(err)
	}
	if events != 1 || bytes <= 0 {
		t.Fatalf("usage events = %d, bytes = %d", events, bytes)
	}
}
