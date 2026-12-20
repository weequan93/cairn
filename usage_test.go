package main

import (
	"testing"
	"time"
)

func TestDuplicateIngestDoesNotIncreaseUsageBytes(t *testing.T) {
	s := testStore(t, t.TempDir())
	e := event{ID: "usage-duplicate", Service: "api", Message: "payload", Attributes: `{"kind":"test"}`, Timestamp: time.Now().UTC()}
	p := principal{ID: "writer", Type: "write", TenantID: "tenant_default"}
	size := len(e.ID) + len(e.Service) + len(e.Message) + len(e.Attributes)
	first, err := s.accept(batch{events: []event{e}, size: size}, p, "same-request")
	if err != nil || first.Accepted != 1 {
		t.Fatalf("first ingest: %+v %v", first, err)
	}
	second, err := s.accept(batch{events: []event{e}, size: size}, p, "same-request")
	if err != nil || second.Duplicates != 1 || second.Accepted != 0 {
		t.Fatalf("duplicate ingest: %+v %v", second, err)
	}
	var quantity int64
	if err := s.catalog.QueryRow("SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id='tenant_default' AND metric='ingest_bytes'").Scan(&quantity); err != nil {
		t.Fatal(err)
	}
	want := int64(size)
	if quantity != want {
		t.Fatalf("usage bytes=%d, want %d", quantity, want)
	}
}

func TestUsageEventsRemainImmutableWhenRecordedTogether(t *testing.T) {
	s := testStore(t, t.TempDir())
	if err := s.recordUsage("tenant_default", "ingest_events", 2, "immutable-test"); err != nil {
		t.Fatal(err)
	}
	if err := s.recordUsage("tenant_default", "ingest_events", 3, "immutable-test"); err != nil {
		t.Fatal(err)
	}
	var rows, total int
	if err := s.catalog.QueryRow("SELECT count(*),COALESCE(sum(quantity),0) FROM usage_events WHERE tenant_id='tenant_default' AND metric='ingest_events' AND source='immutable-test'").Scan(&rows, &total); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || total != 5 {
		t.Fatalf("usage events were merged or lost: rows=%d total=%d", rows, total)
	}
}
