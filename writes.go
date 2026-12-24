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
	maxWriteWaiter = 64
)

type bodyBudget struct {
	mu    sync.Mutex
	total int64
	used  map[string]int64
}

// take reserves room for a body of up to size bytes.
func (b *bodyBudget) take(tenant string, size int64) (release func(), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used[tenant]+size > tenantBodies || b.total+size > allBodies {
		return nil, false
	}
	if b.used == nil {
		b.used = map[string]int64{}
	}
	b.used[tenant] += size
	b.total += size
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.total -= size
		if b.used[tenant] -= size; b.used[tenant] == 0 {
			delete(b.used, tenant)
		}
	}, true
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
	release, ok := a.bodies.take(tenant, size)
	if !ok {
		busy()
		return
	}
	defer release()
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBatch))
	if err == nil {
		err = io.EOF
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
