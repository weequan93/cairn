package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Receiving a request takes as long as its sender likes, so it must not hold
// one of the few processing slots. Bodies are read first, within a memory
// allowance per organisation; only then does the request wait for a slot.
const (
	writeWait      = 3 * time.Second // longer than one long write keeps the writer
	tenantBodies   = 16 << 20
	allBodies      = 192 << 20
	smallBody      = 64 << 10
	firstRead      = 4 << 10
	maxWriteWaiter = 64
)

// bodyBudget bounds the memory of bodies being received. An organisation is
// held to what its requests announce. The memory all share is charged only for
// what has arrived, so announcing much and sending nothing takes nothing away.
type bodyBudget struct {
	mu        sync.Mutex
	total     int64 // arrived, all organisations
	announced map[string]int64
	arrived   map[string]int64
}

// bodyShare is the part of the budget that one request holds.
type bodyShare struct {
	budget          *bodyBudget
	tenant          string
	announced, size int64
}

func (b *bodyBudget) open(tenant string, announced int64) (*bodyShare, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.announced[tenant]+announced > tenantBodies {
		return nil, false
	}
	if b.announced == nil {
		b.announced, b.arrived = map[string]int64{}, map[string]int64{}
	}
	b.announced[tenant] += announced
	return &bodyShare{budget: b, tenant: tenant, announced: announced}, true
}

// grow makes the share size bytes. An organisation may hold an eighth of what is
// still free. The fuller it gets the less each may add, so filling the memory
// takes very many organisations that really send, not a few.
func (s *bodyShare) grow(size int64) bool {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	more := size - s.size
	if b.arrived[s.tenant]+more > (allBodies-b.total)/8 {
		return false
	}
	b.arrived[s.tenant] += more
	b.total += more
	s.size = size
	return true
}

func (s *bodyShare) close() {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total -= s.size
	b.arrived[s.tenant] -= s.size
	if b.announced[s.tenant] -= s.announced; b.announced[s.tenant] == 0 {
		delete(b.announced, s.tenant)
		delete(b.arrived, s.tenant)
	}
}

// read is io.ReadAll with a buffer that the share pays for as it grows. It
// reports false when there is no room for the rest.
func (s *bodyShare) read(r io.Reader) (raw []byte, err error, ok bool) {
	limit := int(s.announced) + 512 // reading the end needs a little space
	for size := firstRead; ; size *= 2 {
		if cap(raw) < limit && size > limit {
			size = limit
		}
		if !s.grow(int64(size)) {
			return nil, nil, false
		}
		raw = append(make([]byte, 0, size), raw...)
		for len(raw) < cap(raw) {
			n, err := r.Read(raw[len(raw):cap(raw)])
			raw = raw[:len(raw)+n]
			if err != nil {
				return raw, err, true
			}
		}
	}
}

// errorReader ends a body with the error that reading it met.
type errorReader struct{ err error }

func (e errorReader) Read([]byte) (int, error) { return 0, e.err }

func (a *application) receiveWrite(w http.ResponseWriter, r *http.Request) {
	busy := func() {
		a.stats.throttled.Add(1)
		w.Header().Set("Retry-After", "1")
		send(w, 429, problem{"BUSY", "Ingestion busy", "Retry shortly"})
	}
	tenant := tenantOrDefault(identity(r.Context()).TenantID)
	size := int64(maxBatch)
	if r.ContentLength >= 0 {
		size = min(max(r.ContentLength, smallBody), maxBatch)
	}
	share, ok := a.bodies.open(tenant, size)
	if !ok {
		busy()
		return
	}
	defer share.close()
	raw, err, ok := share.read(http.MaxBytesReader(w, r.Body, maxBatch))
	if !ok {
		busy()
		return
	}
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), errorReader{err}))

	// Reserve separate slots for ordinary small, uncompressed log
	// requests. Never infer the expanded size of a compressed body.
	small := r.ContentLength > 0 && r.ContentLength <= smallBody && r.Header.Get("Content-Encoding") == "" &&
		(r.URL.Path == "/ingest/ndjson" || r.URL.Path == "/ingest/text") && r.URL.Query().Get("history") != "true"
	done, ok := a.acquireWrite(r.Context(), tenant, small)
	if !ok {
		busy()
		return
	}
	done = sync.OnceFunc(done)
	defer done()
	a.receive(w, r.WithContext(context.WithValue(r.Context(), writeSlot{}, done)))
}

// writeSlot is where a request keeps the function that gives its slot back.
type writeSlot struct{}

// Batches that take long are stored apart from the others: old logs, those with
// very many logs, and those for many services and hours, because each of these
// is a file. They give their processing slot back and take turns for each
// commit, first come first served among organisations. So a large import holds
// up neither the ordinary writes nor the imports of others for long.
const (
	wideBatch = 16 // services and hours
	// An import with more could not be finished in time, and its sender can split
	// it. A collector may drop what is refused, so it gets more: repeating the
	// request continues it.
	widestImport = 1000
	widestBatch  = 4000
	turnWait     = 10 * time.Second
	// The answer must be sent before the server closes the connection.
	longWriteTime  = 25 * time.Second
	longWriteBytes = 128 << 20
)

type longWrites struct {
	turn  chan struct{}
	turns tenantSlots
	mu    sync.Mutex
	total int64
	held  map[string]int64 // by organisation
}

// enter admits a batch of that size if there is memory for it. Each
// organisation may hold a third of what is free. turn waits until the
// next part may be stored. A resumable batch is given up when that takes too
// long or its sender has gone.
func (l *longWrites) enter(ctx context.Context, tenant string, size int64, resumable bool) (turn func(part int) (func(), error), done func(), ok bool) {
	tenant = tenantOrDefault(tenant)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[tenant]+size > (longWriteBytes-l.total)/3 {
		return nil, nil, false
	}
	if l.held == nil {
		l.held = map[string]int64{}
	}
	l.held[tenant] += size
	l.total += size
	started := time.Now()
	turn = func(part int) (func(), error) {
		waiting, wait := ctx, turnWait
		if part > 0 && !resumable {
			waiting, wait = context.WithoutCancel(ctx), time.Hour
		} else if part > 0 && time.Since(started) > longWriteTime {
			return nil, limited()
		}
		release, ok := l.turns.acquire(waiting, l.turn, tenant, 1, maxWriteWaiter, wait)
		if !ok {
			return nil, limited()
		}
		return release, nil
	}
	return turn, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total -= size
		if l.held[tenant] -= size; l.held[tenant] == 0 {
			delete(l.held, tenant)
		}
	}, true
}

// spread is the number of files a batch becomes, at least.
func (b batch) spread() int {
	parts := map[string]bool{}
	for _, e := range b.events {
		parts[partition(e)] = true
	}
	return len(parts)
}

// untimed reports whether logs have only the time of their arrival.
func (b batch) untimed() bool {
	return slices.ContainsFunc(b.events, func(e event) bool { return strings.Contains(e.Attributes, `"timestamp_fallback":true`) })
}

// Every service gets files of its own each hour, so their number is limited.
// Names above that are usually a mistake, such as a request ID. Their logs are
// kept under one name, with the original in service_raw.
const (
	maxServices   = 500
	otherServices = "other"
	servicesFresh = 10 * time.Minute
)

type knownServices struct {
	mu      sync.Mutex
	tenants map[string]*serviceSet
}

type serviceSet struct {
	read  time.Time
	names map[string]bool
	full  bool
}

// admitService reports whether an organisation may store logs under a name. It
// may use those it has, and new ones up to the limit. first is true for the
// first refusal in a while.
func (s *store) admitService(tenant, name string) (ok, first bool) {
	tenant = tenantOrDefault(tenant)
	k := &s.services
	k.mu.Lock()
	defer k.mu.Unlock()
	set := k.tenants[tenant]
	if set == nil || time.Since(set.read) > servicesFresh {
		set = &serviceSet{read: time.Now(), names: map[string]bool{otherServices: true}}
		s.mu.RLock()
		for _, f := range s.files {
			if tenantOrDefault(f.Tenant) == tenant {
				set.names[f.Service] = true
			}
		}
		s.mu.RUnlock()
		if k.tenants == nil {
			k.tenants = map[string]*serviceSet{}
		}
		k.tenants[tenant] = set
	}
	if set.names[name] {
		return true, false
	}
	if len(set.names) > maxServices {
		first = !set.full
		set.full = true
		return false, first
	}
	set.names[name] = true
	return true, false
}

// acquireWrite reserves a processing slot. With several organisations each may
// hold half of them, so none can lock the others out.
func (a *application) acquireWrite(ctx context.Context, tenant string, small bool) (release func(), ok bool) {
	shared, turns := a.writing, &a.writeTurns
	if small {
		shared, turns = a.smallWrites, &a.smallTurns
	}
	each := 0
	if a.severalTenants() {
		each = cap(shared) / 2
	}
	return turns.acquire(ctx, shared, tenant, each, maxWriteWaiter, writeWait)
}
