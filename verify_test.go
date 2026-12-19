package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestArchiveProtectionAndIntegrity(t *testing.T) {
	ctx := t.Context()
	b := bucketFixture()
	s := openRemote(t, t.TempDir(), b)
	cfg := s.disk.config
	for i := range 2 {
		if other, err := openUsing(t.TempDir(), cfg, b); !errors.Is(err, errArchiveInUse) {
			if other != nil {
				other.close()
			}
			t.Fatal("unrelated catalog attached", err)
		}
		if i == 0 {
			if err := s.backupRemote(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	e := event{ID: "sample", Timestamp: time.Now().UTC(), Service: "api", Message: strings.Repeat("X", 5000), Attributes: "{}"}
	if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
		t.Fatal(err)
	}
	if report, err := s.verify(ctx); err != nil || report.Pending != 1 || report.Local != 2 {
		t.Fatal(report, err)
	}
	p := s.files[0]
	file := s.path(p.Path)
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	flip := append([]byte{}, original...)
	flip[4] ^= 1
	if err = persist(file, flip); err != nil {
		t.Fatal(err)
	}
	if _, err = s.verify(ctx); err == nil {
		t.Fatal("same-size corruption undetected")
	}
	if err = s.uploadPending(ctx, 0); err == nil || b.objects[p.parquet().key] != nil {
		t.Fatal("uploaded a corrupt object", err)
	}
	if err = persist(file, original); err != nil {
		t.Fatal(err)
	}
	if err = s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if report, err := s.verify(ctx); err != nil || report.Pending != 0 || report.Remote != 2 || report.Rows != 1 {
		t.Fatal(report, err)
	}
	b.corrupt = true
	if _, err = s.verify(ctx); err == nil {
		t.Fatal("verification used the local cache")
	}
}

func TestMissingLocalFile(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	if _, err := s.ingest(batch{events: crashSegment().Events}, ""); err != nil {
		t.Fatal(err)
	}
	file := s.path(s.files[0].Path)
	s.close()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if other, err := openStore(dir); err == nil {
		other.close()
		t.Fatal("started with missing committed data")
	}
}

func TestMaskedFilesShareOnePlan(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	rows := []event{
		{ID: "hidden", Service: "api", Message: "private", Timestamp: now, Attributes: "{}"},
		{ID: "ok", Service: "api", Message: "public", Timestamp: now, Attributes: "{}"},
	}
	if _, err := s.ingest(batch{events: rows}, ""); err != nil {
		t.Fatal(err)
	}
	sc, _ := s.snapshot(selection{})
	for i := range 1999 {
		sc.masks = append(sc.masks, mask{fmt.Sprint(i), []string{"hidden", "ok"}})
	}
	sc.masks = append(sc.masks, mask{sc.paths[0], []string{"hidden"}})
	src, args := sc.source()
	var count int
	var id string
	if err := s.reader.QueryRow(src+"SELECT count(*),min(log_id) FROM logs", args...).Scan(&count, &id); err != nil || count != 1 || id != "ok" {
		t.Fatal(count, id, err)
	}
}

func TestMixedLegacyAndPromotedUserID(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	for i := range 2 {
		e := event{ID: fmt.Sprint(i), Service: "api", Timestamp: now, Message: "hello", Attributes: fmt.Sprintf(`{"user_id":"a%d"}`, i)}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	sc, _ := s.snapshot(selection{})
	sc.files[0].Users = nil
	sc.files[0].RecordRefs = false
	old := s.path("segments", "old.parquet")
	if _, err := s.writer.Exec("COPY (SELECT * EXCLUDE(user_id,record_ref) FROM read_parquet(?, hive_partitioning=false)) TO "+quote(old)+" (FORMAT PARQUET, PARQUET_VERSION V1)", sc.paths[0]); err != nil {
		t.Fatal(err)
	}
	sc.paths[0] = old
	src, args := sc.source()
	var a, b string
	if err := s.reader.QueryRow(src+"SELECT min(user_id),max(user_id) FROM logs", args...).Scan(&a, &b); err != nil || a != "a0" || b != "a1" {
		t.Fatal(a, b, err)
	}
	for i := range 2 {
		var ref string
		if err := s.reader.QueryRow(src+"SELECT record_ref FROM logs WHERE log_id=?", append(args, fmt.Sprint(i))...).Scan(&ref); err != nil || ref != batchReference(sc.files[i].segmentID()) {
			t.Fatal(i, ref, err)
		}
	}
	sc.files = sc.files[:1]
	sc.paths = sc.paths[:1]
	sc.from = now.Add(-time.Second)
	sc.to = now.Add(time.Second)
	src, args = sc.source()
	if err := s.reader.QueryRow(src+"SELECT user_id,record_ref FROM logs", args...).Scan(&a, &b); err != nil || a != "a0" || b != batchReference(sc.files[0].segmentID()) {
		t.Fatal("legacy reference", a, b, err)
	}
}
