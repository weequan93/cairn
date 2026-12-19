package main

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
)

func TestRecentMigrationAndExactBoundary(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	if _, err := s.catalog.Exec(`DROP TABLE recent;
       CREATE TABLE recent(seq INTEGER PRIMARY KEY, fingerprint TEXT UNIQUE NOT NULL, segment TEXT NOT NULL);
       PRAGMA user_version=3`); err != nil {
		t.Fatal(err)
	}
	keys := []string{"key:" + digest("a"), "id:" + digest("b")}
	for _, k := range keys {
		if _, err := s.catalog.Exec("INSERT INTO recent(fingerprint,segment) VALUES(?,'obsolete')", k); err != nil {
			t.Fatal(err)
		}
	}
	s.close()
	s = testStore(t, dir)
	if !slices.Equal(s.fifo, keys) {
		t.Fatal(s.fifo)
	}
	if r, err := s.ingest(batch{events: crashSegment().Events}, "a"); err != nil || r.Duplicates != 2 {
		t.Fatal("request key lost after migration", r, err)
	}
	for i := range recentLimit + 999 {
		keys = append(keys, "id:"+digest(fmt.Sprint(i)))
	}
	for start := 2; start < len(keys); start += 4051 {
		chunk := keys[start:min(start+4051, len(keys))]
		if err := inTx(s.catalog, func(tx *sql.Tx) error { return appendRecent(tx, chunk) }); err != nil {
			t.Fatal(err)
		}
		s.register(manifest{Keys: chunk})
	}
	want := keys[len(keys)-recentLimit:]
	if !slices.Equal(s.fifo, want) {
		t.Fatal("memory window")
	}
	s.close()
	s = testStore(t, dir)
	if !slices.Equal(s.fifo, want) || len(s.recent) != recentLimit {
		t.Fatal("persistent window", len(s.recent))
	}
	var bytes int
	if err := s.catalog.QueryRow("SELECT sum(length(fingerprints)) FROM recent").Scan(&bytes); err != nil || bytes != 33*recentLimit {
		t.Fatal(bytes, err)
	}
}
