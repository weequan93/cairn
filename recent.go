package main

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
)

// Idempotency depends on the arrival order, never on the current physical
// segment. Every organisation has a window of its own, so that a busy one
// cannot make another's retries look new. Batch fixed-width fingerprints
// together: no per-record SQLite index, segment pointer or rewrite-time update
// is needed.
const (
	fingerprintSize = 16
	oldFingerprint  = 33 // in the table all organisations used to share
	// Windows in memory hold about this many fingerprints in all. The least
	// recently used ones are read again from the catalog when needed.
	recentInMemory = 20 * recentLimit
)

const recentSchema = `CREATE TABLE IF NOT EXISTS recent_by_tenant (
 tenant_id TEXT NOT NULL REFERENCES tenants(id), seq INTEGER NOT NULL,
 fingerprints BLOB NOT NULL CHECK (length(fingerprints)%16=0), PRIMARY KEY(tenant_id,seq))`

var errFingerprint = errors.New("invalid idempotency fingerprint")

// A fingerprint is its kind followed by the first 120 bits of the hash.
type fingerprint [fingerprintSize]byte

func parseFingerprint(k string) (fingerprint, error) {
	var out fingerprint
	kind, hash, ok := strings.Cut(k, ":")
	if !ok || (kind != "id" && kind != "key") || len(hash) != 64 {
		return out, errFingerprint
	}
	raw, err := hex.DecodeString(hash)
	if err != nil {
		return out, errFingerprint
	}
	out[0] = kind[0]
	copy(out[1:], raw)
	return out, nil
}

type recentWindow struct {
	count map[fingerprint]int
	fifo  []fingerprint
	used  uint64 // order of use among the windows in memory
}

func (w *recentWindow) add(f fingerprint) {
	w.count[f]++
	w.fifo = append(w.fifo, f)
	if len(w.fifo) > recentLimit {
		old := w.fifo[0]
		if w.count[old]--; w.count[old] == 0 {
			delete(w.count, old)
		}
		w.fifo = w.fifo[1:]
	}
}

// recentArrivals is used by the one writer only. The caller holds writeMu.
type recentArrivals struct {
	windows map[string]*recentWindow
	clock   uint64
	// What the shared table of earlier versions held. It cannot be told apart
	// by organisation, and serves all until as many arrivals have followed.
	shared map[fingerprint]struct{}
	since  int
}

func appendRecent(tx *sql.Tx, tenant string, keys []string) error {
	tenant = tenantOrDefault(tenant)
	if len(keys) > recentLimit {
		keys = keys[len(keys)-recentLimit:]
	}
	for chunk := range slices.Chunk(keys, 512) {
		packed := make([]byte, 0, len(chunk)*fingerprintSize)
		for _, k := range chunk {
			f, err := parseFingerprint(k)
			if err != nil {
				return err
			}
			packed = append(packed, f[:]...)
		}
		if _, err := tx.Exec("INSERT INTO recent_by_tenant(tenant_id,seq,fingerprints) SELECT ?1,coalesce(max(seq),0)+?2,?3 FROM recent_by_tenant WHERE tenant_id=?1", tenant, len(chunk), packed); err != nil {
			return err
		}
	}
	// Discard entire expired groups. At most one boundary group needs
	// trimming so a restart observes precisely the same window.
	var cutoff int64
	if err := tx.QueryRow("SELECT coalesce(max(seq),0)-? FROM recent_by_tenant WHERE tenant_id=?", recentLimit, tenant).Scan(&cutoff); err != nil || cutoff <= 0 {
		return err
	}
	if _, err := tx.Exec("DELETE FROM recent_by_tenant WHERE tenant_id=? AND seq<=?", tenant, cutoff); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE recent_by_tenant SET fingerprints=substr(fingerprints,-16*(seq-?1))
 WHERE tenant_id=?2 AND seq=(SELECT min(seq) FROM recent_by_tenant WHERE tenant_id=?2) AND length(fingerprints)>16*(seq-?1)`, cutoff, tenant)
	return err
}

// recentFor returns the window of an organisation, reading it if necessary.
func (s *store) recentFor(tenant string) (*recentWindow, error) {
	r := &s.recent
	tenant = tenantOrDefault(tenant)
	r.clock++
	if w := r.windows[tenant]; w != nil {
		w.used = r.clock
		return w, nil
	}
	rows, err := s.catalog.Query("SELECT fingerprints FROM recent_by_tenant WHERE tenant_id=? ORDER BY seq", tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	w := &recentWindow{count: map[fingerprint]int{}, used: r.clock}
	for rows.Next() {
		var packed []byte
		if err = rows.Scan(&packed); err != nil {
			return nil, err
		}
		if len(packed)%fingerprintSize != 0 {
			return nil, errFingerprint
		}
		for f := range slices.Chunk(packed, fingerprintSize) {
			w.add(fingerprint(f))
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if r.windows == nil {
		r.windows = map[string]*recentWindow{}
	}
	r.windows[tenant] = w
	total := 0
	for _, w := range r.windows {
		total += len(w.fifo)
	}
	for total > recentInMemory && len(r.windows) > 1 {
		oldest := ""
		for id, w := range r.windows {
			if oldest == "" || w.used < r.windows[oldest].used {
				oldest = id
			}
		}
		total -= len(r.windows[oldest].fifo)
		delete(r.windows, oldest)
	}
	return w, nil
}

// arrived tells whether a fingerprint is in the window.
func (s *store) arrived(w *recentWindow, k string) (bool, error) {
	f, err := parseFingerprint(k)
	if err != nil {
		return false, err
	}
	_, shared := s.recent.shared[f]
	return shared || w.count[f] != 0, nil
}

// rememberArrivals follows a commit that stored the same keys. A window that is
// not in memory is read from there when it is next needed.
func (s *store) rememberArrivals(tenant string, keys []string) {
	r := &s.recent
	if w := r.windows[tenantOrDefault(tenant)]; w != nil {
		for _, k := range keys {
			if f, err := parseFingerprint(k); err == nil {
				w.add(f)
			}
		}
	}
	if r.since += len(keys); r.shared != nil && r.since >= recentLimit {
		if _, err := s.catalog.Exec("DELETE FROM recent"); err == nil {
			r.shared = nil
		}
	}
}

func (s *store) loadRecent() error {
	if err := s.catalog.QueryRow("SELECT coalesce(sum(length(fingerprints)),0)/16 FROM recent_by_tenant").Scan(&s.recent.since); err != nil {
		return err
	}
	rows, err := s.catalog.Query("SELECT fingerprints FROM recent ORDER BY seq")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var packed []byte
		if err = rows.Scan(&packed); err != nil {
			return err
		}
		if len(packed)%oldFingerprint != 0 {
			return errFingerprint
		}
		if s.recent.shared == nil {
			s.recent.shared = map[fingerprint]struct{}{}
		}
		for f := range slices.Chunk(packed, oldFingerprint) {
			if f[0] != 'i' && f[0] != 'k' {
				return errFingerprint
			}
			s.recent.shared[fingerprint(f[:fingerprintSize])] = struct{}{}
		}
	}
	return rows.Err()
}

func upgradeRecent(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT fingerprint FROM recent ORDER BY seq")
	if err != nil {
		return err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err = rows.Scan(&k); err != nil {
			return err
		}
		keys = append(keys, k)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if _, err = tx.Exec("DROP TABLE recent"); err != nil {
		return err
	}
	if _, err = tx.Exec(catalogSchema); err != nil {
		return err
	}
	// These versions had a single organisation.
	return appendRecent(tx, "tenant_default", keys)
}

// dedupeScope separates tenants' retry windows. It is empty for the default
// tenant so that fingerprints recorded by single-project versions still match.
func dedupeScope(tenant string) string {
	if tenantOrDefault(tenant) == "tenant_default" {
		return ""
	}
	return tenant + "\x00"
}

func idFingerprint(tenant, id string) string { return "id:" + digest(dedupeScope(tenant)+id) }
