package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConcurrentSmallWrites(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := testStore(t, dir)
	h := s.handler("write", "read")
	const requests = maxSmallWriters
	var receipts [requests]receipt
	var pending sync.WaitGroup
	now := time.Now().UTC().Truncate(time.Second)
	start := make(chan struct{})
	for i := range requests {
		pending.Add(1)
		go func() {
			defer pending.Done()
			line := fmt.Sprintf(`{"service":"pay","timestamp":"%s","message":"msg %d"}`+"\nbad", now.Format(time.RFC3339), i)
			r := httptest.NewRequest("POST", "http://localhost/ingest/ndjson", strings.NewReader(line))
			r.Header.Set("Authorization", "Bearer write")
			r.Header.Set("Content-Type", "application/x-ndjson")
			r.Header.Set("Idempotency-Key", fmt.Sprint("batch-", i/2))
			w := httptest.NewRecorder()
			<-start
			h.ServeHTTP(w, r)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipts[i]) != nil {
				t.Errorf("write %d: %d %s", i, w.Code, w.Body)
			}
		}()
	}
	close(start)
	pending.Wait()
	for i := range requests / 2 {
		a, b := receipts[2*i], receipts[2*i+1]
		if a.Accepted+b.Accepted != 1 || a.Duplicates+b.Duplicates != 1 || a.Rejected != 1 || b.Rejected != 1 {
			t.Fatal("crossed receipts", i, a, b)
		}
	}
	t.Logf("accepted %d unique rows from %d requests, wrote %d Parquet files", requests/2, requests, len(s.files))
	if len(s.files) == 0 || len(s.files) >= requests/2 || s.stats.groupedRequests.Load() == 0 || s.stats.bufferedBytes.Load() != 0 || s.stats.duplicates.Load() != requests/2 {
		t.Fatal("requests not batched")
	}
	for _, f := range s.files {
		if err := s.eachEvent(ctx, f, false, func(e event) error {
			if idMillis(e.ID) == 0 || !f.received(idMillis(e.ID)) {
				return fmt.Errorf("generated ID outside of receipt window")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	s.close()
	s = testStore(t, dir)
	h = s.handler("write", "read")
	for i := range requests / 2 {
		response := post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", fmt.Sprint("batch-", i), []byte(`{"service":"pay","message":"retried"}`), 200)
		var receipt receipt
		if err := json.Unmarshal(response, &receipt); err != nil || receipt.Accepted != 0 || receipt.Duplicates != 1 {
			t.Fatal("lost idempotency key", err, receipt)
		}
	}
	if report, err := s.verify(ctx); err != nil || report.Rows != requests/2 {
		t.Fatal(report, err)
	}
}

func TestGroupCommitMirroredKeys(t *testing.T) {
	dir, mirror := t.TempDir(), filepath.Join(t.TempDir(), "wal")
	remote := bucketFixture()
	s := withMirror(t, dir, mirror, remote)
	now := time.Now().UTC().Truncate(time.Millisecond)
	makeRequest := func(k string, ids ...string) *writeRequest {
		item := &writeRequest{key: k}
		item.batch.sourceID = "web"
		for _, id := range ids {
			item.batch.events = append(item.batch.events, event{ID: id, Service: "api", Level: "ERROR", Timestamp: now, Message: "error", Attributes: "{}"})
		}
		return item
	}
	requests := []*writeRequest{makeRequest("a", "one", "two"), makeRequest("b", "two", "three"), makeRequest("a", "unexpected"), makeRequest("c", "three"), makeRequest("d", "")}
	if err := s.commitRequests(requests); err != nil {
		t.Fatal(err)
	}
	for i, accepted := range []int{2, 1, 0, 0, 1} {
		r := requests[i]
		if r.batch.Accepted != accepted || r.batch.Duplicates != len(r.batch.events)-accepted {
			t.Fatal(r.batch.receipt)
		}
	}
	if len(s.files) != 1 || s.files[0].Rows != 4 {
		t.Fatal(len(s.files))
	}
	raw, err := s.mirror.read(s.files[0].segmentID())
	if err != nil {
		t.Fatal(err)
	}
	seg, err := s.decodeWAL(raw, s.files[0].segmentID())
	if err != nil || len(seg.Keys) != 2 || seg.Key != "key:"+digest("a") || seg.Source != "web" {
		t.Fatal("mirrored request hashes", err)
	}
	if err = s.uploadPending(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	s.close()
	recovered := testStore(t, t.TempDir())
	if err = recovered.saveWAL(seg); err != nil {
		t.Fatal(err)
	}
	if err = recovered.recoverWAL(); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b", "d"} {
		if r, err := recovered.ingest(makeRequest(k, "different").batch, k); err != nil || r.Duplicates != 1 {
			t.Fatal(k, r, err)
		}
	}
	var rows int
	if err = recovered.catalog.QueryRow("SELECT SUM(accepted) FROM traffic WHERE source_id='web'").Scan(&rows); err != nil || rows != 4 {
		t.Fatal(err, rows)
	}
}
