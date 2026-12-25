package main

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"testing"
	"time"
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
	if got := arrivals(t, s, "tenant_default"); !slices.Equal(got, prints(t, keys)) {
		t.Fatal(got)
	}
	if r, err := s.ingest(batch{events: crashSegment().Events}, "a"); err != nil || r.Duplicates != 2 {
		t.Fatal("request key lost after migration", r, err)
	}
	for i := range recentLimit + 999 {
		keys = append(keys, "id:"+digest(fmt.Sprint(i)))
	}
	for start := 2; start < len(keys); start += 4051 {
		chunk := keys[start:min(start+4051, len(keys))]
		if err := inTx(s.catalog, func(tx *sql.Tx) error { return appendRecent(tx, "tenant_default", chunk) }); err != nil {
			t.Fatal(err)
		}
		s.register(manifest{Keys: chunk})
	}
	want := keys[len(keys)-recentLimit:]
	if !slices.Equal(arrivals(t, s, "tenant_default"), prints(t, want)) {
		t.Fatal("memory window")
	}
	s.close()
	s = testStore(t, dir)
	if got := arrivals(t, s, "tenant_default"); !slices.Equal(got, prints(t, want)) {
		t.Fatal("persistent window", len(got))
	}
	var bytes int
	if err := s.catalog.QueryRow("SELECT sum(length(fingerprints)) FROM recent_by_tenant").Scan(&bytes); err != nil || bytes != 16*recentLimit {
		t.Fatal(bytes, err)
	}
}

func prints(t *testing.T, keys []string) []fingerprint {
	t.Helper()
	out := make([]fingerprint, len(keys))
	for i, k := range keys {
		var err error
		if out[i], err = parseFingerprint(k); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func arrivals(t *testing.T, s *store, tenant string) []fingerprint {
	t.Helper()
	w, err := s.recentFor(tenant)
	if err != nil {
		t.Fatal(err)
	}
	return w.fifo
}

func hasArrived(t *testing.T, s *store, tenant, key string) bool {
	t.Helper()
	w, err := s.recentFor(tenant)
	if err != nil {
		t.Fatal(err)
	}
	found, err := s.arrived(w, key)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// forgetArrivals is what many later writes do to the window.
func (s *store) forgetArrivals(t *testing.T) {
	t.Helper()
	if _, err := s.catalog.Exec("DELETE FROM recent_by_tenant"); err != nil {
		t.Fatal(err)
	}
	s.recent = recentArrivals{}
}

func TestOneOrganisationsWritesKeepAnothersWindow(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES('other','other',1)"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mine := func() receipt {
		r, err := s.ingest(batch{events: []event{{ID: "mine", Service: "api", Message: "a", Attributes: "{}", Timestamp: now}}}, "")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	keyed := func() receipt {
		r, err := s.ingest(batch{events: []event{{Service: "api", Message: "b", Attributes: "{}", Timestamp: now}}}, "request")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	mine()
	keyed()
	var keys []string
	for i := range recentLimit + 10 {
		keys = append(keys, "id:"+digest(fmt.Sprint(i)))
	}
	if err := inTx(s.catalog, func(tx *sql.Tx) error { return appendRecent(tx, "other", keys) }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if r := mine(); r.Duplicates != 1 {
			t.Fatal("retry stored again", r)
		}
		if r := keyed(); r.Duplicates != 1 {
			t.Fatal("request stored again", r)
		}
		if n := len(arrivals(t, s, "other")); n != recentLimit {
			t.Fatal(n)
		}
		// The ID made for the second record takes no place.
		if n := len(arrivals(t, s, "tenant_default")); n != 2 {
			t.Fatal(n)
		}
		s.close()
		s = testStore(t, dir)
	}
}

func TestLeastUsedWindowsLeaveMemory(t *testing.T) {
	s := testStore(t, t.TempDir())
	full := &recentWindow{fifo: make([]fingerprint, recentInMemory)}
	s.recent.windows = map[string]*recentWindow{"quiet": full}
	if _, err := s.recentFor("tenant_default"); err != nil {
		t.Fatal(err)
	}
	if len(s.recent.windows) != 2 {
		t.Fatal("dropped too early")
	}
	full.fifo = append(full.fifo, fingerprint{})
	if _, err := s.recentFor("next"); err != nil {
		t.Fatal(err)
	}
	if s.recent.windows["quiet"] != nil || s.recent.windows["tenant_default"] == nil || s.recent.windows["next"] == nil {
		t.Fatal("kept the least recently used window")
	}
}

func TestSharedWindowOfEarlierVersionsRunsOut(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	raw, _ := hex.DecodeString(digest(dedupeScope("other") + "old"))
	if _, err := s.catalog.Exec("INSERT INTO recent(seq,fingerprints) VALUES(1,?)", append([]byte("i"), raw...)); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	if !hasArrived(t, s, "other", idFingerprint("other", "old")) {
		t.Fatal("lost by the upgrade")
	}
	s.rememberArrivals("tenant_default", make([]string, recentLimit))
	if hasArrived(t, s, "other", idFingerprint("other", "old")) {
		t.Fatal("kept for ever")
	}
	var left int
	if err := s.catalog.QueryRow("SELECT count(*) FROM recent").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}
