package main

import (
	"context"
	"testing"
	"time"
)

func TestSingleTenantKeepsBothQuerySlots(t *testing.T) {
	s := testStore(t, t.TempDir())
	ctx := context.Background()
	first, ok1 := s.acquireQuery(ctx, "tenant_default")
	second, ok2 := s.acquireQuery(ctx, "")
	if !ok1 || !ok2 {
		t.Fatal("a single tenant must keep both slots")
	}
	start := time.Now()
	if _, ok := s.acquireQuery(ctx, "tenant_default"); ok || time.Since(start) > queryWait/2 {
		t.Fatal("a single tenant must still be refused at once")
	}
	first()
	second()
}

func TestOneTenantCannotTakeEveryQuerySlot(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	ctx := context.Background()
	held, ok := s.acquireQuery(ctx, "tenant_default")
	if !ok {
		t.Fatal("first query refused")
	}

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, ok := s.acquireQuery(short, "tenant_default"); ok {
		t.Fatal("one tenant took a second slot")
	}
	other, ok := s.acquireQuery(ctx, otherTenant)
	if !ok {
		t.Fatal("the other tenant was locked out")
	}
	other()

	// A second query of the same tenant waits for the first instead of failing.
	got := make(chan bool)
	go func() {
		release, ok := s.acquireQuery(ctx, "tenant_default")
		if ok {
			release()
		}
		got <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	held()
	if !<-got {
		t.Fatal("a queued query was refused")
	}
}

// Waiting is bounded, so one tenant cannot pile up requests without limit.
func TestQueryQueueIsBounded(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	held, _ := s.acquireQuery(ctx, otherTenant)
	defer held()
	done := make(chan struct{}, maxQueryWaiters)
	for range maxQueryWaiters {
		go func() {
			s.acquireQuery(ctx, otherTenant)
			done <- struct{}{}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if _, ok := s.acquireQuery(ctx, otherTenant); ok || time.Since(start) > queryWait/2 {
		t.Fatal("the queue has no limit")
	}
	cancel()
	for range maxQueryWaiters {
		<-done
	}
}
