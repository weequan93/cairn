package main

import (
	"database/sql"
	"sync"
	"time"
)

// Looking up a key uses the one connection to the catalog, which every
// organisation shares. These limits keep callers without a right to it, and
// those who ask far more than they may, from holding up the rest.
const (
	badKeysPerMinute = 60    // unknown keys from one network
	maxKeyRate       = 6000  // requests a minute with one key of a customer
	maxTenantRate    = 12000 // and with all keys of the organisation together
	badKeyMemory     = 10 * time.Minute
	keyPause         = time.Second // the shortest delay a refused caller is told
)

// keyGuard remembers the outcome of recent lookups by key hash.
type keyGuard struct {
	mu     sync.Mutex
	good   map[string]bool // has worked: never refused for the network it comes from
	bad    map[string]time.Time
	paused map[string]keyPaused
}

type keyPaused struct {
	until time.Time
	p     principal
	err   error
}

func bounded[V any](m *map[string]V, key string, value V) {
	if *m == nil {
		*m = map[string]V{}
	}
	if _, known := (*m)[key]; !known && len(*m) >= maxQuotas {
		for other := range *m { // starts at a random place
			delete(*m, other)
			break
		}
	}
	(*m)[key] = value
}

// loadGoodKeys keeps the keys in use working from the start, also while
// somebody on the same network tries wrong ones.
func (a *application) loadGoodKeys() error {
	return a.each(func(rows *sql.Rows) error {
		var hash string
		err := rows.Scan(&hash)
		bounded(&a.keyGuard.good, hash, true)
		return err
	}, "SELECT hash FROM api_keys WHERE revoked_at=0 AND last_used_at>? ORDER BY last_used_at DESC LIMIT ?", time.Now().Add(-7*day).UnixMilli(), maxQuotas)
}

// before answers without a lookup where the outcome is already known.
func (g *keyGuard) before(hash, held string, now time.Time) (known, unusable bool, pause *keyPaused) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until, ok := g.bad[hash]; ok {
		if now.Before(until) {
			return false, true, nil
		}
		delete(g.bad, hash)
	}
	if pause, ok := g.paused[held]; ok {
		if now.Before(pause.until) {
			return true, false, &pause
		}
		delete(g.paused, held)
	}
	return g.good[hash], false, nil
}

func (g *keyGuard) worked(hash string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.good[hash] {
		bounded(&g.good, hash, true)
	}
}

// failed is for keys that cannot come back: unknown, revoked or expired.
func (g *keyGuard) failed(hash string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.good, hash)
	bounded(&g.bad, hash, now.Add(badKeyMemory))
}

func (g *keyGuard) pause(held string, p principal, err error, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	bounded(&g.paused, held, keyPaused{now.Add(keyPause), p, err})
}

// spent reports whether the next check of this limit would be refused.
func (q *quotas) spent(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	current := q.entries[id]
	if current == nil || current.l.TokensAt(time.Now()) >= 1 {
		return nil
	}
	return &quotaError{limited(), 1}
}

// checkKeyRate applies the key's own limit and, for customers, the shared ones.
func (a *application) checkKeyRate(p principal) error {
	if ownTenant(p.TenantID) {
		return a.limiters.check("data:"+p.ID, p.Rate)
	}
	if err := a.limiters.check("data:"+p.ID, min(p.Rate, maxKeyRate)); err != nil {
		return err
	}
	return a.limiters.check("data-org:"+p.TenantID, maxTenantRate)
}

// rateLimit is the highest limit a key of this organisation can be given.
func rateLimit(tenant string) int {
	if ownTenant(tenant) {
		return 1000000
	}
	return maxKeyRate
}
