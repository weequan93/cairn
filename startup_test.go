package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Simulate a kill after repairing a committed object, creating a snapshot
// and starting two different reads. Only Cairn's exact scratch names are
// disposable. In particular, a committed segment with the same ID survives.
func TestRestartScratchCleanup(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := s.ingest(batch{events: []event{{ID: "one", Timestamp: now, Service: "api", Level: "INFO", Message: "keep", Attributes: "{}"}}}, "once"); err != nil {
		t.Fatal(err)
	}
	file := s.files[0]
	segment := file.segmentID()
	dbpath := s.path("catalog.sqlite")
	checkPrivate := func(path string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("expected private file %s: %v, %v", path, info, err)
		}
	}
	checkPrivate(dbpath)
	s.close()
	if err := os.Chmod(dbpath, 0644); err != nil {
		t.Fatal(err)
	}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	snap := ".snapshot-" + randomText(12)
	stale := []string{
		s.path(snap), s.path(snap + "-journal"), s.path(".reparse-4543"),
		s.path("segments", ".download-5678"), s.path("segments", ".query-234.tmp"),
	}
	for _, path := range stale {
		write(path)
	}
	for _, dir := range []string{s.path(".stage-" + segment), s.path(".stage-" + newID("rewrite"))} {
		write(filepath.Join(dir, "part.parquet"))
		stale = append(stale, dir)
	}
	external := filepath.Join(t.TempDir(), "private")
	write(external)
	link := s.path("segments", ".download-99999")
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}
	unrelated := []string{s.path("segments", ".query-report.tmp"), s.path("segments", ".download-note"), s.path(".snapshot-manual"), s.path(".stage-unknown", "notes"), s.path(".reparse-hello")}
	for _, path := range unrelated {
		write(path)
	}
	recovered := testStore(t, dir)
	checkPrivate(dbpath)
	for _, path := range stale {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("left scratch file %s: %v", path, err)
		}
	}
	for _, path := range append(unrelated, link, external, s.path(file.Path)) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("removed %s: %v", path, err)
		}
	}
	w := window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	if result := runQuery(t, recovered, queryInput{SQL: "SELECT message FROM logs", Range: w}); result.Count != 1 || result.Rows[0][0] != "keep" {
		t.Fatal(result)
	}
	if err := recovered.catalogSnapshot(t.Context(), external, false, false); err == nil {
		t.Fatal("replaced an existing file")
	}
	if raw, err := os.ReadFile(external); err != nil || string(raw) != "placeholder" {
		t.Fatal("unexpected replacement", err)
	}
	copy := filepath.Join(t.TempDir(), "snapshot")
	if err := recovered.catalogSnapshot(t.Context(), copy, false, false); err != nil {
		t.Fatal(err)
	}
	checkPrivate(copy)
	if data, err := os.ReadFile(copy); err != nil || !strings.HasPrefix(string(data), "SQLite format 3") {
		t.Fatal("invalid snapshot", err)
	}
}
