package main

import (
	"context"
	"errors"
	"io"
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
// some run at once, and one for each organisation and account. A download lasts
// as long as its receiver likes: when every place is taken, the slowest one that
// had a minute and stayed below slowExport gives way.
const (
	maxExports  = 24
	fewExports  = 6 // while the disk is short of space
	exportSpace = 10 << 30
	exportChunk = 256 << 10
	chunkTime   = 30 * time.Second
	slowExport  = 256 << 10 // bytes per second
)

type exportSlots struct {
	mu      sync.Mutex
	running map[string]*export // by organisation
	reading chan struct{}
}

type export struct {
	slots           *exportSlots
	tenant, account string
	deadline        func(time.Time) error // for writing to the receiver
	// Time spent sending. Reading the logs is not the receiver's fault.
	sent    int64
	spent   time.Duration
	sending time.Time
	cut     bool
}

var errExportCut = errors.New("the download was too slow while others were waiting")

func (e *exportSlots) begin(tenant, account string, places int, deadline func(time.Time) error) (*export, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[tenant] != nil {
		return nil, failure(429, "EXPORT_RUNNING", "An export of this organisation is already running", "Wait for it to finish.")
	}
	var slowest *export
	lowest := float64(slowExport)
	now := time.Now()
	for _, x := range e.running {
		if x.account == account {
			return nil, failure(429, "EXPORT_ACCOUNT", "You are already exporting another organisation", "Wait for it to finish.")
		}
		spent := x.spent
		if !x.sending.IsZero() {
			spent += now.Sub(x.sending)
		}
		if speed := float64(x.sent) / spent.Seconds(); spent > time.Minute && speed < lowest {
			slowest, lowest = x, speed
		}
	}
	if len(e.running) >= places {
		if slowest == nil {
			return nil, failure(429, "EXPORT_BUSY", "Too many exports are running", "Retry in a few minutes.")
		}
		slowest.cut = true
		slowest.deadline(now) // ends a write that is waiting for the receiver
		delete(e.running, slowest.tenant)
	}
	if e.running == nil {
		e.running = map[string]*export{}
	}
	x := &export{slots: e, tenant: tenant, account: account, deadline: deadline}
	e.running[tenant] = x
	return x, nil
}

func (x *export) finish() {
	x.slots.mu.Lock()
	defer x.slots.mu.Unlock()
	if x.slots.running[x.tenant] == x {
		delete(x.slots.running, x.tenant)
	}
}

// send writes one piece. Each has its own deadline, so a long export only needs
// a receiver that keeps up, however large it is.
func (x *export) send(w io.Writer, piece []byte) error {
	x.slots.mu.Lock()
	if x.cut {
		x.slots.mu.Unlock()
		return errExportCut
	}
	x.sending = time.Now()
	x.deadline(x.sending.Add(chunkTime))
	x.slots.mu.Unlock()
	n, err := w.Write(piece)
	x.slots.mu.Lock()
	defer x.slots.mu.Unlock()
	x.sent += int64(n)
	x.spent += time.Since(x.sending)
	x.sending = time.Time{}
	if x.cut {
		return errExportCut
	}
	return err
}
