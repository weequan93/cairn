package main

import (
	"context"
	"sync"
	"time"
)

// Queries share a few slots (store.queries). With one tenant, a request that
// finds them taken is refused at once. With several, each tenant may hold one
// slot and briefly queues for it, so no tenant can lock the others out. Writes
// share theirs the same way (writes.go).

const (
	queryWait       = 2 * time.Second
	maxQueryWaiters = 8
)

type tenantSlot struct {
	held    chan struct{}
	waiting int
}

type tenantSlots struct {
	mu      sync.Mutex
	entries map[string]*tenantSlot
}

func (s *store) severalTenants() bool {
	var n int
	// If the catalog cannot say, apply the fair rule.
	err := s.catalog.QueryRow("SELECT count(*) FROM (SELECT 1 FROM tenants LIMIT 2)").Scan(&n)
	return err != nil || n > 1
}

// acquireQuery reserves a query slot. The caller runs release when done.
func (s *store) acquireQuery(ctx context.Context, tenant string) (release func(), ok bool) {
	if !s.severalTenants() {
		select {
		case s.queries <- struct{}{}:
			return func() { <-s.queries }, true
		default:
			return nil, false
		}
	}
	return s.querySlots.acquire(ctx, s.queries, tenant, 1, maxQueryWaiters, queryWait)
}

// acquire waits for one of the shared slots, of which the tenant may hold each
// at a time (0 for no such limit) while up to waiters of its requests queue.
func (q *tenantSlots) acquire(ctx context.Context, shared chan struct{}, tenant string, each, waiters int, wait time.Duration) (release func(), ok bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	free := func() {}
	if each > 0 {
		name := tenantOrDefault(tenant)
		q.mu.Lock()
		if q.entries == nil {
			q.entries = map[string]*tenantSlot{}
		}
		slot := q.entries[name]
		if slot == nil {
			slot = &tenantSlot{held: make(chan struct{}, each)}
			q.entries[name] = slot
		}
		if slot.waiting >= waiters {
			q.mu.Unlock()
			return nil, false
		}
		slot.waiting++
		q.mu.Unlock()
		defer func() {
			q.mu.Lock()
			slot.waiting--
			q.mu.Unlock()
		}()
		// Own slot first: a tenant queuing behind itself holds nothing shared.
		select {
		case slot.held <- struct{}{}:
		case <-timer.C:
			return nil, false
		case <-ctx.Done():
			return nil, false
		}
		free = func() { <-slot.held }
	}
	select {
	case shared <- struct{}{}:
		return func() { <-shared; free() }, true
	case <-timer.C:
	case <-ctx.Done():
	}
	free()
	return nil, false
}

// Each export keeps an hour of logs in a private file while it is sent, so only
// a few run at once, and one for each organisation.
const maxExports = 6

type exportSlots struct {
	mu      sync.Mutex
	running map[string]bool
	reading chan struct{}
}

func (e *exportSlots) begin(tenant string) (finish func(), err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[tenant] {
		return nil, failure(429, "EXPORT_RUNNING", "An export of this organisation is already running", "Wait for it to finish.")
	}
	if len(e.running) >= maxExports {
		return nil, failure(429, "EXPORT_BUSY", "Too many exports are running", "Retry in a few minutes.")
	}
	if e.running == nil {
		e.running = map[string]bool{}
	}
	e.running[tenant] = true
	return func() {
		e.mu.Lock()
		delete(e.running, tenant)
		e.mu.Unlock()
	}, nil
}
