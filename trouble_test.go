package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// troubledStore has an uploaded file of one organisation with a deletion
// pending, and newer files of another that wait for their upload.
func troubledStore(t *testing.T, dir string, b *testBucket) (*store, part) {
	t.Helper()
	s := openRemote(t, dir, b)
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES('other','other',1)"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := s.ingest(batch{events: []event{{ID: "erase", Service: "api", Message: "a", Attributes: "{}", Timestamp: now}, {ID: "keep", Service: "api", Message: "b", Attributes: "{}", Timestamp: now}}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.maintenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	return s, s.files[0]
}

func addOthers(t *testing.T, s *store, n int) {
	t.Helper()
	for i := range n {
		if _, err := s.ingest(batch{receipt: receipt{}, tenantID: "other", events: []event{{Service: fmt.Sprint("web", i), Message: "x", Attributes: "{}", Timestamp: time.Now().UTC()}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func waitingUploads(s *store) (n int) {
	for _, p := range s.files {
		if p.UploadedAt == 0 {
			n++
		}
	}
	return n
}

func (s *store) endPauses() {
	for _, t := range s.troubles {
		t.next = time.Time{}
	}
}

func TestMissingObjectDoesNotStopMaintenance(t *testing.T) {
	b := bucketFixture()
	s, broken := troubledStore(t, t.TempDir(), b)
	a, c := adminApp(t, s)
	p := predicate{Field: "log_id", Op: "=", Value: "erase", From: broken.Start.Add(-time.Minute).Format(time.RFC3339), To: broken.End.Add(time.Minute).Format(time.RFC3339)}
	impact := c.request("POST", "deletions/estimate", p)
	id := c.request("POST", "deletions", map[string]any{"predicate": p, "confirm": true, "estimate_token": impact["estimate_token"]})["id"].(string)
	key := broken.parquet().key
	object := b.objects[key]
	delete(b.objects, key)
	if err := os.Remove(s.path(broken.Path)); err != nil {
		t.Fatal(err)
	}
	addOthers(t, s, 6)
	s.disk.lastBackup.Store(0)
	if err := s.maintenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if n := waitingUploads(s); n != 0 {
		t.Fatal("uploads held up", n)
	}
	if s.disk.lastBackup.Load() == 0 {
		t.Fatal("no catalog backup")
	}
	health := func() platformStatus {
		out, err := a.platformHealth(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(platformStatus)
	}
	h := health()
	if h.TroubleCount != 1 || h.Troubles[0].Segment != broken.segmentID() || h.Troubles[0].Lost || h.FailingSince != nil {
		t.Fatalf("%+v", h)
	}
	first := s.troubles[broken.Path].next
	if err := s.maintenance(t.Context(), true); err != nil || !s.troubles[broken.Path].next.Equal(first) {
		t.Fatal("tried again too soon", err)
	}
	b.objects[key] = object
	s.endPauses()
	if err := s.maintenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if status := c.request("GET", "deletions/"+id, nil)["status"]; status != "completed" || health().TroubleCount != 0 {
		t.Fatal("did not recover", status)
	}
}

func TestLostLocalFileDoesNotStopUploads(t *testing.T) {
	for _, walKept := range []bool{true, false} {
		b := bucketFixture()
		s, _ := troubledStore(t, t.TempDir(), b)
		addOthers(t, s, 3)
		gone := s.files[1]
		if err := os.Remove(s.path(gone.Path)); err != nil {
			t.Fatal(err)
		}
		if !walKept {
			if err := os.Remove(s.path("pending", gone.segmentID()+".zst")); err != nil {
				t.Fatal(err)
			}
		}
		s.disk.lastBackup.Store(0)
		if err := s.maintenance(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		want := 1
		if walKept {
			want = 0
		}
		if n := waitingUploads(s); n != want || len(s.lostFiles()) != want || !s.disk.remoteOK.Load() {
			t.Fatal(walKept, n, s.lostFiles())
		}
		if s.disk.lastBackup.Load() == 0 {
			t.Fatal("no catalog backup")
		}
		files := len(s.files)
		s.close()
		dir := t.TempDir()
		if err := restoreCatalog(t.Context(), dir, b); err != nil {
			t.Fatal(err)
		}
		if s = openRemote(t, dir, b); len(s.files) != files-want {
			t.Fatal("restored", len(s.files), "of", files)
		}
	}
}

func TestDamagedFileLeavesOtherMerges(t *testing.T) {
	s := testStore(t, t.TempDir())
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	for i := range 10 {
		service := []string{"bad", "good"}[i/5]
		if _, err := s.ingest(batch{events: []event{{Service: service, Message: "x", Attributes: "{}", Timestamp: hour.Add(time.Duration(i) * time.Second)}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(s.path(s.files[0].Path), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.maintenance(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	// Everything but the damaged file has merged, that of its service too.
	if len(s.files) != 3 || len(s.troubles) != 1 {
		t.Fatal(len(s.files), s.troubles)
	}
	if err := s.compactOffline(t.Context()); err == nil {
		t.Fatal("the offline command hid the damage")
	}
}

func TestLargeFilesGetMoreTime(t *testing.T) {
	small, large := workTime(part{Rows: 10, RawBytes: 1000}), workTime(part{Rows: maxArchiveRows, RawBytes: maxArchiveRaw})
	if small < 45*time.Second || small > 46*time.Second || large < 10*time.Minute || large > 15*time.Minute {
		t.Fatal(small, large)
	}
	s := &store{}
	if s.yield(time.Now()) || !s.yield(time.Now().Add(-time.Minute)) {
		t.Fatal("round length")
	}
	s.waiting.Add(1)
	if !s.yield(time.Now()) {
		t.Fatal("kept a waiting change waiting")
	}
}

func TestFailingRoundsAreReported(t *testing.T) {
	s := &store{}
	s.finishedRound(errors.New("one"))
	since, _ := s.failingSince()
	s.finishedRound(errors.New("two"))
	if again, err := s.failingSince(); !again.Equal(since) || err.Error() != "two" {
		t.Fatal(again, err)
	}
	s.finishedRound(nil)
	if _, err := s.failingSince(); err != nil {
		t.Fatal(err)
	}
}

func TestLimitedOrganisationSharesCommits(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET events_monthly=20,bytes_monthly=1000000000 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	p := principal{ID: "w", Type: "write", TenantID: "tenant_default"}
	write := func(i int) error {
		_, err := s.accept(batch{size: 10, events: []event{{Service: "api", Message: fmt.Sprint(i), Attributes: "{}", Timestamp: time.Now().UTC()}}}, p, "")
		return err
	}
	// While the writer is busy, all of them wait in one group or the next.
	s.writeMu.Lock()
	errs := make([]error, 24)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = write(i) })
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if n, _ := s.unbilled.of("tenant_default"); n == 20 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.writeMu.Unlock()
	wg.Wait()
	stored := 0
	for _, err := range errs {
		if err == nil {
			stored++
		} else if !isQuotaCode(err, "RATE_LIMIT") && !isQuotaCode(err, "QUOTA_EVENTS") {
			t.Fatal(err)
		}
	}
	used, err := s.monthUsage("tenant_default", usageMonth(time.Now()))
	if err != nil || stored != 20 || used["ingest_events"] != 20 {
		t.Fatal("over or under the limit", stored, used, err)
	}
	if s.stats.groupedRequests.Load() == 0 {
		t.Fatal("each request was committed alone")
	}
	if n, m := s.unbilled.of("tenant_default"); n != 0 || m != 0 {
		t.Fatal("reservation left behind", n, m)
	}
	if err := write(99); err == nil || !strings.Contains(err.Error(), "quota") && !isQuotaCode(err, "QUOTA_EVENTS") {
		t.Fatal(err)
	}
}
