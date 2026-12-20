package main

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T, dir string) *store {
	t.Helper()
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func TestReplay(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	if other, err := openStore(dir); err == nil {
		other.close()
		t.Fatal("second writer opened")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seg := segment{ID: "sample", Events: []event{
		{ID: "abc", Timestamp: now, Service: "../orders/x", Message: "ok", Attributes: "{}"},
		{ID: "def", Timestamp: now.Add(-2 * time.Hour), Service: "worker", Message: "slow", Attributes: "{}"},
	}}
	if err := s.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	s.close()
	for range 2 {
		s = testStore(t, dir)
		if len(s.files) != 2 {
			t.Fatalf("expected 2 partitions: %+v", s.files)
		}
		for _, p := range s.files {
			data, err := os.ReadFile(s.path(p.Path))
			if err != nil || !bytes.HasPrefix(data, []byte("PAR1")) {
				t.Fatalf("parquet %s: %v", p.Path, err)
			}
			var n int
			if err = s.reader.QueryRow("select count(*) from read_parquet(?,hive_partitioning=false)", s.path(p.Path)).Scan(&n); err != nil || n != 1 {
				t.Fatal(err, n)
			}
		}
		r, err := s.ingest(batch{events: seg.Events}, "")
		if err != nil || r.Duplicates != 2 {
			t.Fatal(err, r)
		}
		// Simulate an interruption between directory publication and WAL removal.
		if err = s.saveWAL(seg); err != nil {
			t.Fatal(err)
		}
		s.close()
	}
}

func TestWriterLeaseRejectsStaleEpoch(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE writer_leases SET epoch=epoch+1"); err != nil {
		t.Fatal(err)
	}
	_, err := s.ingest(batch{events: []event{{ID: "stale", Service: "api", Timestamp: time.Now().UTC(), Message: "blocked", Attributes: "{}"}}}, "")
	if err == nil || !strings.Contains(err.Error(), "writer lease lost") {
		t.Fatalf("expected stale writer rejection, got %v", err)
	}
}

func TestWriterLeaseHeartbeatKeepsCurrentEpoch(t *testing.T) {
	s := testStore(t, t.TempDir())
	var owner string
	var epoch int64
	if err := s.catalog.QueryRow("SELECT owner,epoch FROM writer_leases WHERE id=1").Scan(&owner, &epoch); err != nil {
		t.Fatal(err)
	}
	if owner != s.writerLease.Owner || epoch != s.writerLease.Epoch {
		t.Fatalf("lease mismatch: %s/%d", owner, epoch)
	}
	if err := s.assertWriterLease(); err != nil {
		t.Fatal(err)
	}
	if err := s.catalog.QueryRow("SELECT owner,epoch FROM writer_leases WHERE id=1").Scan(&owner, &epoch); err != nil {
		t.Fatal(err)
	}
	if owner != s.writerLease.Owner || epoch != s.writerLease.Epoch {
		t.Fatal("heartbeat changed lease identity")
	}
}

func TestSQLiteLeaseStoreFencesSupersededToken(t *testing.T) {
	s := testStore(t, t.TempDir())
	leases := sqliteLeaseStore{db: s.catalog}
	first := s.writerLease
	if _, err := leases.Acquire(); err == nil {
		t.Fatal("active lease takeover accepted")
	}
	if _, err := s.catalog.Exec("UPDATE writer_leases SET heartbeat_at=?", time.Now().Add(-leaseTTL-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	second, err := leases.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if second.Epoch <= first.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", second.Epoch, first.Epoch)
	}
	if err := leases.Heartbeat(first); err == nil {
		t.Fatal("superseded lease heartbeat accepted")
	}
	if err := leases.Heartbeat(second); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteLeaseStoreRejectsActiveOwnerAndAllowsExpiredOwner(t *testing.T) {
	s := testStore(t, t.TempDir())
	leases := sqliteLeaseStore{db: s.catalog}
	if _, err := leases.Acquire(); err == nil {
		t.Fatal("active lease takeover accepted")
	}
	if _, err := s.catalog.Exec("UPDATE writer_leases SET heartbeat_at=?", time.Now().Add(-leaseTTL-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := leases.Acquire(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterLeaseFailoverFencesOldWriterAndAllowsRecovery(t *testing.T) {
	s := testStore(t, t.TempDir())
	first := s.writerLease
	leases := sqliteLeaseStore{db: s.catalog}
	if _, err := leases.Acquire(); err == nil {
		t.Fatal("active writer was unexpectedly replaced")
	}
	if _, err := s.catalog.Exec("UPDATE writer_leases SET heartbeat_at=?", time.Now().Add(-leaseTTL-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	second, err := leases.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if err := leases.Heartbeat(first); err == nil {
		t.Fatal("old writer heartbeat was accepted after failover")
	}
	if err := leases.Heartbeat(second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ingest(batch{events: []event{{ID: "failover-ok", Service: "api", Timestamp: time.Now().UTC(), Message: "recovered", Attributes: "{}"}}}, ""); err == nil {
		t.Fatal("old store accepted a write after lease fencing")
	}
}

func TestSharedFileLeaseFencesAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared", "writer.lease")
	firstStore := fileLeaseStore{path: path}
	first, err := firstStore.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (fileLeaseStore{path: path}).Acquire(); err == nil {
		t.Fatal("active shared lease was replaced")
	}
	state, err := firstStore.read()
	if err != nil {
		t.Fatal(err)
	}
	state.Heartbeat = time.Now().Add(-leaseTTL - time.Second).UnixMilli()
	if err := firstStore.write(state); err != nil {
		t.Fatal(err)
	}
	second, err := firstStore.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if second.Epoch != first.Epoch+1 {
		t.Fatalf("unexpected epoch %d after %d", second.Epoch, first.Epoch)
	}
	if err := firstStore.Heartbeat(first); err == nil {
		t.Fatal("stale shared lease heartbeat accepted")
	}
	if err := firstStore.Heartbeat(second); err != nil {
		t.Fatal(err)
	}
	if err := firstStore.Release(second); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseKeepsLongOperationLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	store := fileLeaseStore{path: path}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- store.withLock(func() error {
			close(started)
			time.Sleep(leaseTTL/2 + time.Second)
			return nil
		})
	}()
	<-started
	if _, err := store.Acquire(); err == nil {
		t.Fatal("shared lock was stolen during a long operation")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseRejectsInvalidState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	store := fileLeaseStore{path: path}
	if err := os.WriteFile(path, []byte(`{"epoch":-1,"owner":"writer","heartbeat_at":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(); err == nil || !strings.Contains(err.Error(), "invalid shared writer lease state") {
		t.Fatalf("negative epoch was accepted: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"epoch":2,"owner":"","heartbeat_at":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(); err == nil || !strings.Contains(err.Error(), "invalid shared writer lease state") {
		t.Fatalf("orphan heartbeat was accepted: %v", err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"epoch":2,"owner":"writer","heartbeat_at":%d}`, time.Now().Add(leaseTTL*2).UnixMilli())), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(); err == nil || !strings.Contains(err.Error(), "heartbeat is too far in the future") {
		t.Fatalf("future heartbeat was accepted: %v", err)
	}
}

func TestSharedFileLeaseReleaseAllowsImmediateTakeover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	store := fileLeaseStore{path: path}
	first, err := store.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Release(first); err != nil {
		t.Fatal(err)
	}
	second, err := (fileLeaseStore{path: path}).Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if second.Epoch != first.Epoch+1 {
		t.Fatalf("release did not preserve epoch sequence: %d after %d", second.Epoch, first.Epoch)
	}
	if err := store.Release(second); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseRecoversStaleLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	lock := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(lock), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("orphaned"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-leaseTTL - time.Second)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	store := fileLeaseStore{path: path}
	token, err := store.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if token.Epoch != 1 {
		t.Fatalf("unexpected epoch after stale lock recovery: %d", token.Epoch)
	}
	if err := store.Release(token); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseConcurrentAcquireHasSingleWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	const candidates = 32
	tokens := make(chan leaseToken, candidates)
	errs := make(chan error, candidates)
	start := make(chan struct{})
	for i := 0; i < candidates; i++ {
		go func() {
			<-start
			token, err := (fileLeaseStore{path: path}).Acquire()
			if err != nil {
				errs <- err
				return
			}
			tokens <- token
		}()
	}
	close(start)
	var winner leaseToken
	winners := 0
	for i := 0; i < candidates; i++ {
		select {
		case token := <-tokens:
			winner = token
			winners++
		case <-errs:
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent lease acquisition had %d winners", winners)
	}
	store := fileLeaseStore{path: path}
	if err := store.Heartbeat(winner); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(winner); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseConcurrentStaleRecoveryHasSingleWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lease")
	store := fileLeaseStore{path: path}
	if err := store.write(fileLeaseState{Epoch: 41, Owner: "dead-writer", Heartbeat: time.Now().Add(-leaseTTL - time.Second).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	lock := path + ".lock"
	if err := os.WriteFile(lock, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, time.Now().Add(-leaseTTL-time.Second), time.Now().Add(-leaseTTL-time.Second)); err != nil {
		t.Fatal(err)
	}
	const candidates = 24
	start := make(chan struct{})
	tokens := make(chan leaseToken, candidates)
	errs := make(chan error, candidates)
	for i := 0; i < candidates; i++ {
		go func() {
			<-start
			token, err := store.Acquire()
			if err != nil {
				errs <- err
				return
			}
			tokens <- token
		}()
	}
	close(start)
	winners := 0
	var winner leaseToken
	for i := 0; i < candidates; i++ {
		select {
		case token := <-tokens:
			winner = token
			winners++
		case <-errs:
		}
	}
	if winners != 1 {
		t.Fatalf("stale recovery had %d winners", winners)
	}
	if err := store.Release(winner); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFileLeaseFencesIndependentWriterDirectories(t *testing.T) {
	root := t.TempDir()
	leasePath := filepath.Join(root, "shared", "writer.lease")
	first, err := openWithLease(filepath.Join(root, "node-a"), archiveConfig{}, nil, "", leasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	if _, err := openWithLease(filepath.Join(root, "node-b"), archiveConfig{}, nil, "", leasePath); err == nil {
		t.Fatal("second node acquired an active shared writer lease")
	}

	lease := fileLeaseStore{path: leasePath}
	state, err := lease.read()
	if err != nil {
		t.Fatal(err)
	}
	state.Heartbeat = time.Now().Add(-leaseTTL - time.Second).UnixMilli()
	if err := lease.write(state); err != nil {
		t.Fatal(err)
	}

	second, err := openWithLease(filepath.Join(root, "node-b"), archiveConfig{}, nil, "", leasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if second.writerLease.Epoch <= first.writerLease.Epoch {
		t.Fatalf("writer epoch did not advance: %d <= %d", second.writerLease.Epoch, first.writerLease.Epoch)
	}
	if _, err := first.ingest(batch{events: []event{{ID: "fenced-node", Service: "api", Timestamp: time.Now().UTC(), Message: "must reject", Attributes: "{}"}}}, ""); err == nil || !strings.Contains(err.Error(), "writer lease lost") {
		t.Fatalf("old node accepted a write after takeover: %v", err)
	}
	if _, err := second.ingest(batch{events: []event{{ID: "active-node", Service: "api", Timestamp: time.Now().UTC(), Message: "accepted", Attributes: "{}"}}}, ""); err != nil {
		t.Fatalf("new node rejected a write after takeover: %v", err)
	}
}

func TestReadinessRejectsLostWriterLease(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("UPDATE writer_leases SET epoch=epoch+1"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://127.0.0.1/readyz", nil)
	w := httptest.NewRecorder()
	a.readiness(w, r)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "WRITER_LEASE_LOST") {
		t.Fatalf("unexpected readiness: %d %s", w.Code, w.Body.String())
	}
}

// Sustained writes to the same hour once left every previous row group in
// memory. Exercise more than the 128 MB writer limit without relying on host RSS.
func TestWriterBoundedAcrossPartitions(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Hour)
	rows := make([]event, 2048)
	for i := range rows {
		id := fmt.Sprintf("id-%05d", i)
		rows[i] = event{ID: id, Service: "http", Timestamp: now.Add(time.Duration(len(rows)-1-i) * time.Microsecond), Level: "INFO",
			Message: strings.Repeat(digest(id), 24), Attributes: "{}"}
	}
	n := 44
	if testing.Short() {
		n = 2
	}
	for i := range n {
		f := s.path("segments", fmt.Sprintf("%02d.parquet", i))
		if err := s.copyGroup(f, rows, &part{}); err != nil {
			t.Fatalf("partition %d: %v", i, err)
		}
		var tables int
		if err := s.writer.QueryRow("SELECT count(*) FROM duckdb_tables() WHERE table_name='incoming'").Scan(&tables); err != nil || tables != 0 {
			t.Fatal("completed partition retained its staging table", tables, err)
		}
		var first, last string
		if err := s.reader.QueryRow("SELECT first(log_id),last(log_id) FROM read_parquet(?)", f).Scan(&first, &last); err != nil || first != "id-02047" || last != "id-00000" {
			t.Fatal("Parquet sort order", first, last, err)
		}
	}
}
