package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Crash only the disposable test subprocess. A file-backed object fixture
// survives the kill and captures partial writes and lost acknowledgements.
type crashBucket struct {
	archive
	root, point string
}

func (b crashBucket) bind(context.Context, string, bool) error { return nil }

func (b crashBucket) stop(at string) {
	if at == b.point {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			panic(err)
		}
		select {}
	}
}

func (b crashBucket) put(_ context.Context, key string, r io.Reader, n int64) error {
	path := filepath.Join(b.root, key)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = io.CopyN(f, r, n/2); err != nil {
		return err
	}
	b.stop("upload-in-progress")
	if _, err = io.CopyN(f, r, n-n/2); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if strings.HasSuffix(key, ".parquet") {
		b.stop("after-put-before-registration")
	}
	return nil
}

func (b crashBucket) get(_ context.Context, key string, offset, n int64) (io.ReadCloser, error) {
	f, err := os.Open(filepath.Join(b.root, key))
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, offset, n), f}, nil
}

func crashSegment() segment {
	now := time.Date(2026, 1, 3, 5, 0, 0, 0, time.UTC)
	return segment{ID: "replay-1", Key: "key:" + digest("same-batch"), ReceivedAt: now.UnixMilli(), Events: []event{
		{ID: "long", Service: "api", Level: "ERROR", Message: strings.Repeat("Stack frame\n", 500), Timestamp: now, Attributes: "{}"},
		{ID: "short", Service: "db", Level: "WARN", Message: "locked", Timestamp: now, Attributes: "{}"},
	}}
}

func TestCrashBoundary(t *testing.T) {
	cfg := archiveConfig{Type: "minio", Bucket: "crash"}
	seg := crashSegment()
	seg.ID = "1760000000000-0123456789abcdef12345678"
	seg.Keys = []string{"key:" + digest("second-batch")}
	if point := os.Getenv("CAIRN_TEST_CRASH_POINT"); point != "" {
		root := os.Getenv("CAIRN_TEST_CRASH_DIR")
		if root == "" {
			t.Fatal("missing disposable directory")
		}
		remote := crashBucket{root: filepath.Join(root, "objects"), point: point}
		s, err := openWithMirror(filepath.Join(root, "data"), cfg, remote, filepath.Join(root, "mirror"))
		if err != nil {
			t.Fatal(err)
		}
		if err = s.saveWAL(seg); err != nil {
			t.Fatal(err)
		}
		remote.stop("after-wal")
		m, err := s.prepare(seg)
		if err != nil {
			t.Fatal(err)
		}
		remote.stop("before-catalog")
		if err = s.install(seg.ID, m, nil); err != nil {
			t.Fatal(err)
		}
		remote.stop("after-catalog")
		if err = s.publish(seg); err != nil {
			t.Fatal(err)
		}
		remote.stop("after-ack")
		if err = s.uploadPending(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		remote.stop("one-partition-registered")
		t.Fatalf("did not reach %s", point)
	}
	for _, point := range []string{"after-wal", "before-catalog", "after-catalog", "after-ack", "upload-in-progress", "after-put-before-registration", "one-partition-registered"} {
		t.Run(point, func(t *testing.T) {
			root := t.TempDir()
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashBoundary$")
			child.Env = append(os.Environ(), "CAIRN_TEST_CRASH_POINT="+point, "CAIRN_TEST_CRASH_DIR="+root)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("did not crash at %s: %v %s", point, err, output)
			}
			remote := crashBucket{root: filepath.Join(root, "objects")}
			s, err := openWithMirror(filepath.Join(root, "data"), cfg, remote, filepath.Join(root, "mirror"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			for _, key := range []string{"same-batch", "second-batch"} {
				retry := seg.Events[0]
				retry.ID = ""
				if r, err := s.ingest(batch{events: []event{retry}}, key); err != nil || r.Duplicates != 1 {
					t.Fatal("request fingerprint missing after crash", key, r, err)
				}
			}
			if r, err := s.ingest(batch{events: seg.Events}, ""); err != nil || r.Duplicates != 2 {
				t.Fatal("row fingerprints missing after crash", r, err)
			}
			if err = s.uploadPending(t.Context(), 0); err != nil {
				t.Fatal(err)
			}
			if err = s.evictCold(time.Now().Add(365 * 24 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			for _, e := range seg.Events {
				data, issue := s.run(t.Context(), "test", payloadInput{ID: e.ID})
				if issue != nil || data.(map[string]string)["message"] != e.Message {
					t.Fatal(e.ID, issue)
				}
			}
			var n int
			if err = s.catalog.QueryRow("SELECT sum(accepted) FROM traffic").Scan(&n); err != nil || n != 2 || len(s.files) != 2 {
				t.Fatal(n, err, len(s.files))
			}
			if rest, err := os.ReadDir(s.path("pending")); err != nil || len(rest) > 0 {
				t.Fatal("WAL still pending", err)
			}
			if rest, err := os.ReadDir(s.mirror.dir); err != nil || len(rest) != 1 || rest[0].Name() != mirrorOwner {
				t.Fatal("mirrored WAL still pending", err)
			}
		})
	}
}
