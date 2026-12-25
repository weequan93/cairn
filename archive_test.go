package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

type testBucket struct {
	mu           sync.Mutex
	objects      map[string][]byte
	owner        string
	puts, gets   int
	payloadReads int
	failAt       int
	corrupt      bool
}

func bucketFixture() *testBucket { return &testBucket{objects: map[string][]byte{}} }

func (b *testBucket) put(_ context.Context, key string, r io.Reader, n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(data)) != n {
		return errors.New("incorrect upload length")
	}
	b.puts++
	b.objects[key] = data
	if b.failAt == b.puts {
		return errors.New("ack lost")
	}
	return nil
}
func (b *testBucket) get(_ context.Context, key string, start, n int64) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets++
	if strings.HasSuffix(key, packSuffix) {
		b.payloadReads++
	}
	data, ok := b.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	if start+n > int64(len(data)) {
		return nil, errors.New("incorrect range")
	}
	v := bytes.Clone(data[start : start+n])
	if b.corrupt {
		v[0] ^= 1
	}
	return io.NopCloser(bytes.NewReader(v)), nil
}
func (b *testBucket) size(_ context.Context, key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[key]
	if !ok {
		return 0, os.ErrNotExist
	}
	return int64(len(data)), nil
}
func (b *testBucket) remove(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
	return nil
}
func (b *testBucket) bind(_ context.Context, owner string, upgrade bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.owner != "" && owner != b.owner || b.objects[snapshotKey] != nil && !upgrade {
		return errArchiveInUse
	}
	b.owner = owner
	return nil
}
func (b *testBucket) listUnder(_ context.Context, under string, visit func(string, minio.ObjectInfo) error) error {
	b.mu.Lock()
	items := map[string]minio.ObjectInfo{}
	for key, data := range b.objects {
		if strings.HasPrefix(key, under) {
			items[key] = minio.ObjectInfo{Size: int64(len(data)), LastModified: time.Now()}
		}
	}
	b.mu.Unlock()
	for key, item := range items {
		if err := visit(key, item); err != nil {
			return err
		}
	}
	return nil
}
func (*testBucket) check(context.Context) error { return nil }

type probeBucket struct {
	*testBucket
	err    error
	checks int
}

func (b *probeBucket) check(context.Context) error {
	b.checks++
	return b.err
}

func TestStorageProbeErrors(t *testing.T) {
	b := &probeBucket{testBucket: bucketFixture()}
	dir := t.TempDir()
	s, err := openUsing(dir, archiveConfig{Type: "minio", Bucket: "logs"}, b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	_, c := adminApp(t, s)
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	viewer.call("POST", "storage/test", nil, 403)
	checkOK := func() {
		t.Helper()
		if c.request("POST", "storage/test", nil)["ok"] != true || !s.disk.remoteOK.Load() || len(b.objects) != 0 {
			t.Fatal("probe did not verify and remove the temporary object")
		}
	}
	checkFail := func(expected string) {
		t.Helper()
		raw := c.call("POST", "storage/test", nil, 503).Body.Bytes()
		var p problem
		if err := json.Unmarshal(raw, &p); err != nil || p.Code != expected || p.Hint == "" || bytes.Contains(raw, []byte("private-host")) {
			t.Fatalf("expected %s, got %s", expected, raw)
		}
		var detail string
		if err := s.catalog.QueryRow("SELECT detail FROM audit_log WHERE action='storage_test' ORDER BY rowid DESC LIMIT 1").Scan(&detail); err != nil || detail != "success=false code="+expected {
			t.Fatal("incorrect probe audit", detail, err)
		}
	}
	checkOK()
	s.root = dir + "/missing"
	checkFail("DISK")
	s.root = dir
	if b.checks != 1 || !s.disk.remoteOK.Load() {
		t.Fatal("local probe failure changed the remote status or attempted remote I/O")
	}
	for _, tt := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("private-host: %w", minio.ErrorResponse{Code: "AccessDenied"}), "ACCESS_DENIED"},
		{minio.ErrorResponse{Code: "NoSuchBucket"}, "NO_SUCH_BUCKET"},
		{fmt.Errorf("private-host: %w", &minio.ErrorResponse{Code: "RequestTimeTooSkewed"}), "CLOCK_SKEW"},
		{minio.ErrorResponse{Code: "NoSuchKey"}, "OBJECT_MISSING"},
		{errors.New("connection to private-host failed"), "NETWORK"},
	} {
		b.err = tt.err
		checkFail(tt.code)
		if s.disk.remoteOK.Load() {
			t.Fatalf("%s left remote marked as available", tt.code)
		}
	}
	b.err = nil
	b.corrupt = true
	checkFail("NETWORK")
	b.corrupt = false
	checkOK()
}

func TestLocalStorageProbe(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	_, c := adminApp(t, s)
	s.root = dir + "/missing"
	if raw := c.call("POST", "storage/test", nil, 503).Body.String(); !strings.Contains(raw, `"code":"DISK"`) || s.disk.remoteOK.Load() {
		t.Fatal("missing local disk was marked healthy", raw)
	}
	// Simulate a full disk also preventing the catalog from recording the check.
	if _, err := s.catalog.Exec(`CREATE TRIGGER prevent_probe_audit BEFORE INSERT ON audit_log
        WHEN NEW.action = 'storage_test' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if raw := c.call("POST", "storage/test", nil, 503).Body.String(); !strings.Contains(raw, `"code":"DISK"`) {
		t.Fatal("audit insert failure hid the storage diagnosis", raw)
	}
	s.root = dir
	c.call("POST", "storage/test", nil, 500)
	if _, err := s.catalog.Exec("DROP TRIGGER prevent_probe_audit"); err != nil {
		t.Fatal(err)
	}
	if c.request("POST", "storage/test", nil)["ok"] != true || !s.disk.remoteOK.Load() {
		t.Fatal("writable local disk did not recover")
	}
}

func openRemote(t *testing.T, dir string, b *testBucket) *store {
	t.Helper()
	s, err := openUsing(dir, archiveConfig{Type: "minio", Bucket: "logs"}, b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func TestUploadRecoveryAndColdRead(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	b := bucketFixture()
	b.failAt = 2
	s := openRemote(t, dir, b)
	now := time.Now().UTC().Truncate(time.Second)
	msg := strings.Repeat("long data", 1100)
	records := batch{events: []event{
		{ID: "big", Service: "api", Message: msg, Timestamp: now, Attributes: "{}"},
		{ID: "small", Service: "worker", Message: "other", Timestamp: now, Attributes: "{}"},
	}}
	if _, err := s.ingest(records, "request"); err != nil {
		t.Fatal(err)
	}
	if err := s.uploadPending(ctx, 100); err == nil {
		t.Fatal("expected lost acknowledgement")
	}
	if files, err := os.ReadDir(s.path("pending")); err != nil || len(files) != 1 {
		t.Fatal("WAL removed before ack", files, err)
	}
	s.close()
	if other, err := openStore(dir); err == nil {
		other.close()
		t.Fatal("missing archive configuration accepted")
	}
	s = openRemote(t, dir, b)
	if err := s.uploadPending(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(s.path("pending")); err != nil || len(files) != 0 {
		t.Fatal("pending WAL", files, err)
	}
	if len(b.objects) != 3 {
		t.Fatal("upload generated duplicate objects", len(b.objects))
	}
	if rec, err := s.ingest(records, "request"); err != nil || rec.Duplicates != 2 {
		t.Fatal(rec, err)
	}
	if err := s.evictCold(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	q := queryInput{SQL: "SELECT service, message FROM logs WHERE service='worker'", Range: window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}}
	b.corrupt = true
	if _, issue := s.run(ctx, "test", q); issue == nil {
		t.Fatal("corrupt data was served")
	}
	b.corrupt = false
	if r := runQuery(t, s, q); r.Count != 1 || r.Rows[0][1] != "other" {
		t.Fatal(r)
	}
	if b.gets != 2 {
		t.Fatalf("wanted two requests for only worker, got %d", b.gets)
	}
	runQuery(t, s, q)
	if b.gets != 2 {
		t.Fatal("did not reuse cache")
	}
	out, issue := s.run(ctx, "test", payloadInput{ID: "big"})
	if issue != nil || out.(map[string]string)["message"] != msg {
		t.Fatal("cold sidecar lookup failed", issue)
	}
}

func TestCatalogCommitBoundary(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	seg := segment{ID: "inflight", Events: []event{{ID: "evt", Timestamp: time.Now().UTC(), Service: "test", Message: "test", Attributes: "{}"}}}
	if err := s.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.prepare(seg); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 0 {
		t.Fatal("uncommitted data visible")
	}
	s.close()
	s = testStore(t, dir)
	if len(s.files) != 1 {
		t.Fatal("failed to replay rename without catalog commit")
	}
	var count int
	if err := s.catalog.QueryRow("select sum(accepted) from traffic").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestArchiveConfiguration(t *testing.T) {
	cfg := archiveConfig{Type: "r2", Bucket: "logs", Endpoint: "https://account.example.com", Prefix: "/cairn/"}
	b, err := newBucket(cfg, "access", "secret", "")
	if err != nil || b.config.Region != "auto" || b.key("object") != "cairn/object" {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"http://objects.example.org", "https://access:secret@example.org", "https://example.org/other-bucket"} {
		cfg.Endpoint = endpoint
		if _, err = newBucket(cfg, "access", "secret", ""); err == nil {
			t.Fatal("accepted", endpoint)
		}
	}
	for _, prefix := range []string{"../escape", "a/../../escape", ".", "a//b", "a/./b"} {
		cfg.Endpoint = "https://account.example.com"
		cfg.Prefix = prefix
		if _, err = newBucket(cfg, "access", "secret", ""); err == nil {
			t.Fatalf("accepted unsafe object prefix %q", prefix)
		}
	}
	cfg.Prefix = "tenant/logs"
	b, err = newBucket(cfg, "access", "secret", "")
	if err != nil || b.key("../escape") != "tenant/logs/escape" {
		t.Fatalf("unexpected normalized object key: %v %v", b, err)
	}
}

func TestBackupRestore(t *testing.T) {
	for _, remote := range []bool{false, true} {
		root := t.TempDir()
		target := t.TempDir()
		var b *testBucket
		var s *store
		if remote {
			b = bucketFixture()
			s = openRemote(t, root, b)
		} else {
			s = testStore(t, root)
		}
		ctx := t.Context()
		message := strings.Repeat("large", 1000)
		e := event{ID: "sample", Message: message, Timestamp: time.Now().UTC(), Service: "payments", Attributes: "{}"}
		if _, err := s.ingest(batch{events: []event{e}}, "batch"); err != nil {
			t.Fatal(err)
		}
		if remote {
			if err := s.backupRemote(ctx); !errors.Is(err, errUploadsPending) {
				t.Fatal(err)
			}
			if err := s.maintenance(ctx, true); err != nil {
				t.Fatal(err)
			}
			s.close()
			if err := restoreCatalog(ctx, target, b); err != nil {
				t.Fatal(err)
			}
			if err := restoreCatalog(ctx, target, b); err == nil {
				t.Fatal("overwrote existing directory")
			}
			s = openRemote(t, target, b)
			var owner string
			var epoch int64
			if err := s.catalog.QueryRow("SELECT owner,epoch FROM writer_leases WHERE id=1").Scan(&owner, &epoch); err != nil {
				t.Fatal(err)
			}
			if owner == "" || epoch < 1 {
				t.Fatalf("restored process did not acquire a fresh writer lease: owner=%q epoch=%d", owner, epoch)
			}
		} else {
			if err := s.backupLocal(ctx, target); err != nil {
				t.Fatal(err)
			}
			s.close()
			s = testStore(t, target)
		}
		out, issue := s.run(ctx, "test", payloadInput{ID: "sample"})
		if issue != nil || out.(map[string]string)["message"] != message {
			t.Fatal("restored data missing", issue)
		}
		if receipt, err := s.ingest(batch{events: []event{e}}, "batch"); err != nil || receipt.Duplicates != 1 {
			t.Fatal("lost deduplication on restore", receipt, err)
		}
	}
}

func TestMergeBeforeUpload(t *testing.T) {
	b := bucketFixture()
	s := openRemote(t, t.TempDir(), b)
	now := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for i := range 16 {
		if _, err := s.ingest(batch{events: []event{{Service: "burst", Message: "hello", Attributes: "{}", Timestamp: now.Add(time.Duration(i) * time.Second)}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	first, last := s.files[0].ReceivedAt, s.files[15].ReceivedAt
	b.failAt = 1
	if err := s.maintenance(t.Context(), false); err == nil {
		t.Fatal("expected a lost acknowledgement")
	}
	if len(s.files) != 16 {
		t.Fatal("unacknowledged replacement was published")
	}
	job, err := s.replacement()
	if err != nil || job.ID == "" {
		t.Fatal("missing upload intent", err)
	}
	if !errors.Is(s.backupRemote(t.Context()), errUploadsPending) {
		t.Fatal("snapshot included a pending merge")
	}
	if files, err := os.ReadDir(s.path("pending")); err != nil || len(files) != 16 {
		t.Fatal("WAL lost before replacement ack", len(files), err)
	}
	s.close()
	s = openRemote(t, s.root, b)
	if len(s.files) != 16 {
		t.Fatal("restart published the pending replacement")
	}
	if err := s.maintenance(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 1 || s.files[0].segmentID() != job.ID || s.files[0].UploadedAt == 0 || s.files[0].ReceivedAt != first || s.files[0].ReceivedTo != last {
		t.Fatal("missing receipt interval")
	}
	// The data file, the snapshot and its copies for the hour and the day.
	if len(b.objects) != 4 || b.puts != 5 {
		t.Fatal("expected one retry and one snapshot", len(b.objects), b.puts)
	}
	if files, err := os.ReadDir(s.path("pending")); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	restored := t.TempDir()
	if err := restoreCatalog(t.Context(), restored, b); err != nil {
		t.Fatal(err)
	}
	copy := openRemote(t, restored, b)
	if err := copy.maintenance(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	r := runQuery(t, copy, queryInput{SQL: "SELECT count(*) FROM logs", Range: window{now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}})
	if r.Rows[0][0] != int64(16) {
		t.Fatal(r)
	}
}
