package main

import (
	"context"
	"sync"
	"time"
)

// Queries share a few slots (store.queries). With one tenant, a request that
// finds them taken is refused at once. With several, each tenant may hold one
// slot and briefly queues for it, so no tenant can lock the others out.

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

	q := &s.querySlots
	name := tenantOrDefault(tenant)
	q.mu.Lock()
	if q.entries == nil {
		q.entries = map[string]*tenantSlot{}
	}
	slot := q.entries[name]
	if slot == nil {
		slot = &tenantSlot{held: make(chan struct{}, 1)}
		q.entries[name] = slot
	}
	if slot.waiting >= maxQueryWaiters {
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

	timer := time.NewTimer(queryWait)
	defer timer.Stop()
	// Own slot first: a tenant queuing behind itself holds nothing shared.
	select {
	case slot.held <- struct{}{}:
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
	select {
	case s.queries <- struct{}{}:
		return func() { <-s.queries; <-slot.held }, true
	case <-timer.C:
	case <-ctx.Done():
	}
	<-slot.held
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
