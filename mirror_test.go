package main

import (
	"bytes"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withMirror(t *testing.T, dir, replica string, b archive) *store {
	t.Helper()
	cfg := archiveConfig{Type: "minio", Bucket: "logs"}
	if b == nil {
		cfg = archiveConfig{}
	}
	s, err := openWithMirror(dir, cfg, b, replica)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func TestMirrorCrashAndDisasterRecovery(t *testing.T) {
	ctx := t.Context()
	b := bucketFixture()
	dir, mirror := t.TempDir(), filepath.Join(t.TempDir(), "wal")
	s := withMirror(t, dir, mirror, b)
	seg := crashSegment()
	seg.ID = "1760000000001-0123456789abcdef12345678"
	if err := s.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	if err := recoverMirror(ctx, configuration{WALMirror: mirror}, io.Discard); err == nil {
		t.Fatal("read a running writer's mirror")
	}
	if err := persist(s.path("wal.zst"), []byte("simulated torn disk write")); err != nil {
		t.Fatal(err)
	}
	s.close()
	if other, err := openUsing(dir, archiveConfig{Type: "minio", Bucket: "logs"}, b); err == nil {
		other.close()
		t.Fatal("lost mirror was silently ignored")
	}
	s = withMirror(t, dir, mirror, b)
	assertRecoveredPayload(t, s, seg.Events[0])
	if len(s.files) != 2 {
		t.Fatal(len(s.files))
	}
	local := s.path("pending", seg.ID+".zst")
	raw, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(local); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = withMirror(t, dir, mirror, b)
	if repaired, err := os.ReadFile(local); err != nil || !bytes.Equal(repaired, raw) {
		t.Fatal("missing pending copy", err)
	}
	if err = persist(local, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = withMirror(t, dir, mirror, b)
	if repaired, err := os.ReadFile(local); err != nil || !bytes.Equal(repaired, raw) {
		t.Fatal("bad pending copy", err)
	}
	_, client := adminApp(t, s)
	if info := client.request("GET", "storage", nil); info["wal_mirrored"] != true || info["wal_mirror_ready"] != true || strings.Contains(asText(info), mirror) {
		t.Fatal(info)
	}
	b.failAt = 1
	if err = s.uploadPending(ctx, 0); err == nil {
		t.Fatal("expected lost acknowledgement")
	}
	s.close()
	var list bytes.Buffer
	cfg := configuration{WALMirror: mirror}
	if err := recoverMirror(ctx, cfg, &list); err != nil || list.String() != seg.ID+mirrorSuffix+"\n" {
		t.Fatal(list.String(), err)
	}
	selection := filepath.Join(t.TempDir(), "selection")
	dest := t.TempDir()
	if err = persist(selection, list.Bytes()); err != nil {
		t.Fatal(err)
	}
	args := []string{"recover-wal", "-wal-mirror", mirror, "-files", selection, "-out", dest}
	if err = runCommand(ctx, args); err != nil {
		t.Fatal(err)
	}
	fresh := testStore(t, dest)
	assertRecoveredPayload(t, fresh, seg.Events[0])
	if v, err := fresh.verify(ctx); err != nil || v.Rows != int64(len(seg.Events)) {
		t.Fatal(v, err)
	}
	fresh.close()
	if err = runCommand(ctx, args); err == nil {
		t.Fatal("overlaid recovered store")
	}
	if other, err := openWithMirror(t.TempDir(), archiveConfig{}, nil, mirror); err == nil {
		other.close()
		t.Fatal("foreign mirror accepted")
	}
	s = withMirror(t, dir, mirror, b)
	if err = s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = s.mirror.read(seg.ID); !os.IsNotExist(err) {
		t.Fatal("mirror not cleaned", err)
	}
	s.close()
	other := openRemote(t, dir, b)
	assertRecoveredPayload(t, other, seg.Events[0])
}

func TestMirrorMountLossAndLocalCleanup(t *testing.T) {
	ctx := t.Context()
	dir, mirror := t.TempDir(), filepath.Join(t.TempDir(), "wal")
	s := withMirror(t, dir, mirror, nil)
	row := event{ID: "demo", Service: "demo", Message: "sample", Timestamp: time.Now().UTC().Truncate(time.Microsecond), Attributes: "{}"}
	if err := os.Rename(mirror, mirror+".offline"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mirror, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.writable(ctx); !errors.Is(err, errMirror) {
		t.Fatal(err)
	}
	h := s.handler("write", "read")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/readyz", nil))
	if w.Code != 503 {
		t.Fatal("readiness after mount loss", w.Code)
	}
	post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(`{"log_id":"demo","service":"demo","message":"sample"}`), 503)
	if len(s.files) != 0 {
		t.Fatal("acknowledged without mirror")
	}
	if err := os.Rename(mirror, mirror+".replacement"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(mirror+".offline", mirror); err != nil {
		t.Fatal(err)
	}
	if err := s.writable(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ingest(batch{events: []event{row}}, ""); err != nil || r.Duplicates != 1 || len(s.files) != 1 {
		t.Fatal("failed write retry", r, err)
	}
	if files, err := os.ReadDir(mirror); err != nil || len(files) != 1 || files[0].Name() != mirrorOwner {
		t.Fatal("local mirror retained after publication", files, err)
	}
	s.close()
	if x, err := openWithMirror(dir, archiveConfig{}, nil, mirror+".replacement"); err == nil {
		x.close()
		t.Fatal("new mount with no binding silently claimed")
	}
	if x, err := openWithMirror(dir, archiveConfig{}, nil, dir); err == nil {
		x.close()
		t.Fatal("nested mirror")
	}
	s = withMirror(t, dir, mirror, nil)
	if len(s.files) != 1 {
		t.Fatal(len(s.files))
	}
}

func TestMirrorCorruptOrStaleSegment(t *testing.T) {
	dir, mirror := t.TempDir(), filepath.Join(t.TempDir(), "wal")
	s := withMirror(t, dir, mirror, nil)
	seg := crashSegment()
	seg.ID = "1760000000002-0123456789abcdef12345678"
	if err := s.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.path("wal.zst")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(mirror, seg.ID+mirrorSuffix)
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bytesOnDisk[42] ^= 1
	if err = persist(path, bytesOnDisk); err != nil {
		t.Fatal(err)
	}
	s.close()
	if bad, err := openWithMirror(dir, archiveConfig{}, nil, mirror); err == nil {
		bad.close()
		t.Fatal("recovered a corrupt mirror")
	}
	list := filepath.Join(t.TempDir(), "list.txt")
	c := configuration{WALMirror: mirror, Selection: list}
	for _, file := range []string{seg.ID + mirrorSuffix, "../" + seg.ID + mirrorSuffix} {
		if err = persist(list, []byte(file+"\n")); err != nil {
			t.Fatal(err)
		}
		c.Output = t.TempDir()
		if err = recoverMirror(t.Context(), c, io.Discard); err == nil {
			t.Fatal("unverified recovery")
		}
		if x, err := openStore(c.Output); err == nil {
			x.close()
			t.Fatal("opened a partial store")
		}
	}
	bytesOnDisk[42] ^= 1
	if err = persist(path, bytesOnDisk); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(s.path(mirrorHead)); err != nil {
		t.Fatal(err)
	}
	s = withMirror(t, dir, mirror, nil)
	if len(s.files) != 0 {
		t.Fatal("stale WAL became live")
	}
}

func TestMirrorTempCleanupAndReplayAfterRetirement(t *testing.T) {
	dir, mirror := t.TempDir(), filepath.Join(t.TempDir(), "wal")
	alias := filepath.Join(t.TempDir(), "redirect")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(alias, "nested", "log")
	if bad, err := openWithMirror(dir, archiveConfig{}, nil, nested); err == nil {
		bad.close()
		t.Fatal("nested symlink accepted")
	}
	if _, err := os.Stat(filepath.Dir(nested)); !os.IsNotExist(err) {
		t.Fatal("created a directory under the primary", err)
	}
	s := withMirror(t, dir, mirror, nil)
	s.close()
	files := []string{filepath.Join(dir, "wal.tmp"), filepath.Join(dir, ".cairn-write-1245"), filepath.Join(mirror, ".cairn-write-1245")}
	other := filepath.Join(dir, ".cairn-write-user")
	for _, path := range append(files, other) {
		if err := persist(path, []byte("temporary")); err != nil {
			t.Fatal(err)
		}
	}
	s = withMirror(t, dir, mirror, nil)
	for _, path := range files {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("leftover WAL", path)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("unrelated file removed")
	}
	seg := crashSegment()
	seg.ID = "1760000000001-0123456789abcdef12345678"
	if err := s.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	m, err := s.prepare(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.install(seg.ID, m, nil); err != nil {
		t.Fatal(err)
	}
	// A failed post-commit cleanup leaves wal.zst present. Retention
	// should not unlink the last idempotency witness until it is gone.
	if err = s.install("", manifest{}, m.Files); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(mirror, mirror+".offline"); err != nil {
		t.Fatal(err)
	}
	if err = s.collectRetired(t.Context()); !errors.Is(err, errMirror) {
		t.Fatal("removed while WAL still outstanding", err)
	}
	if err = os.Rename(mirror+".offline", mirror); err != nil {
		t.Fatal(err)
	}
	if err = s.collectRetired(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(s.path("wal.zst")); !os.IsNotExist(err) {
		t.Fatal("left pending replay", err)
	}
	s.close()
	s = withMirror(t, dir, mirror, nil)
	if len(s.files) != 0 {
		t.Fatal("replayed expired data")
	}
}

func TestMirrorRepairExactPendingObjects(t *testing.T) {
	ctx := t.Context()
	dir, mirror, remote := t.TempDir(), filepath.Join(t.TempDir(), "wal"), bucketFixture()
	s := withMirror(t, dir, mirror, remote)
	events := crashSegment().Events
	events[0].Attributes = `{"user_id":"buyer-39","code":611}`
	if _, err := s.ingest(batch{events: events}, "accept-once"); err != nil {
		t.Fatal(err)
	}
	var target part
	for _, p := range s.files {
		if len(p.Blobs) != 0 {
			target = p
		}
	}
	if len(target.Blobs) != 1 {
		t.Fatal("missing test sidecar")
	}
	id := target.segmentID()
	blob := s.path(target.blob(target.Blobs[0]).rel)
	parquet := s.path(target.Path)
	localWAL := s.path("pending", id+".zst")
	buf, err := os.ReadFile(blob)
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	buf[6] ^= 1
	if err = persist(blob, buf); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{parquet, localWAL} {
		if err = os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	s = withMirror(t, dir, mirror, remote)
	if rep, err := s.verify(ctx); err != nil || rep.Rows != 2 || rep.Pending != 2 || rep.Local != 3 {
		t.Fatal(rep, err)
	}
	assertRecoveredPayload(t, s, events[0])
	if r, err := s.ingest(batch{events: events}, "accept-once"); err != nil || r.Duplicates != 2 {
		t.Fatal(r, err)
	}
	if err = s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.verify(ctx); err != nil || rep.Rows != 2 || rep.Pending != 0 || rep.Remote != 3 {
		t.Fatal(rep, err)
	}
}

func TestPendingRepairRefusesMismatchedWAL(t *testing.T) {
	dir, remote := t.TempDir(), bucketFixture()
	s := openRemote(t, dir, remote)
	events := crashSegment().Events
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	p := s.files[0]
	id := p.segmentID()
	if err := os.Remove(s.path(p.Path)); err != nil {
		t.Fatal(err)
	}
	for i := range events {
		events[i].Message = "altered message with same id"
	}
	if err := s.saveWAL(segment{ID: id, Events: events}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.path("wal.zst"), s.path("pending", id+".zst")); err != nil {
		t.Fatal(err)
	}
	s.close()
	if bad, err := openUsing(dir, s.disk.config, remote); err == nil {
		bad.close()
		t.Fatal("replaced partition from a different WAL")
	}
	if _, err := os.Stat(s.path(p.Path)); !os.IsNotExist(err) {
		t.Fatal("published mismatched file", err)
	}
}
