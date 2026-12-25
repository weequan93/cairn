package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// Receiving a request takes as long as its sender likes, so it must not hold
// one of the few processing slots. Bodies are read first, within a memory
// allowance per organisation; only then does the request wait for a slot.
const (
	writeWait      = time.Second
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
	defer done()
	a.receive(w, r)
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
