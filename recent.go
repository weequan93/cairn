package main

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

// Idempotency depends on the arrival order, never on the current physical
// segment. Batch fixed-width hashes together. No per-record SQLite index,
// segment pointer or rewrite-time update is needed.
const fingerprintSize = 33

var errFingerprint = errors.New("invalid idempotency fingerprint")

func appendRecent(tx *sql.Tx, keys []string) error {
	if len(keys) > recentLimit {
		keys = keys[len(keys)-recentLimit:]
	}
	for len(keys) > 0 {
		n := min(len(keys), 512)
		packed := make([]byte, 0, n*fingerprintSize)
		for _, k := range keys[:n] {
			kind, hash, ok := strings.Cut(k, ":")
			if !ok || (kind != "id" && kind != "key") || len(hash) != 64 {
				return errFingerprint
			}
			packed = append(packed, kind[0])
			var err error
			if packed, err = hex.AppendDecode(packed, []byte(hash)); err != nil {
				return errFingerprint
			}
		}
		if _, err := tx.Exec("INSERT INTO recent(seq,fingerprints) SELECT coalesce(max(seq),0)+?,? FROM recent", n, packed); err != nil {
			return err
		}
		keys = keys[n:]
	}
	// Discard entire expired groups. At most one boundary group needs
	// trimming so a restart observes precisely the same window.
	var cutoff int64
	if err := tx.QueryRow("SELECT coalesce(max(seq),0)-? FROM recent", recentLimit).Scan(&cutoff); err != nil || cutoff <= 0 {
		return err
	}
	if _, err := tx.Exec("DELETE FROM recent WHERE seq<=?", cutoff); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE recent SET fingerprints=substr(fingerprints,-33*(seq-?))
        WHERE seq=(SELECT min(seq) FROM recent) AND length(fingerprints)>33*(seq-?)`, cutoff, cutoff)
	return err
}

func (s *store) rememberArrival(k string) {
	s.recent[k]++
	s.fifo = append(s.fifo, k)
	if len(s.fifo) > recentLimit {
		old := s.fifo[0]
		if s.recent[old] <= 1 {
			delete(s.recent, old)
		} else {
			s.recent[old]--
		}
		s.fifo[0] = ""
		s.fifo = s.fifo[1:]
	}
}

func (s *store) loadRecent() error {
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
		if len(packed)%fingerprintSize != 0 {
			return errFingerprint
		}
		for len(packed) > 0 {
			kind := "id:"
			switch packed[0] {
			case 'i':
			case 'k':
				kind = "key:"
			default:
				return errFingerprint
			}
			s.rememberArrival(kind + hex.EncodeToString(packed[1:fingerprintSize]))
			packed = packed[fingerprintSize:]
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
	return appendRecent(tx, keys)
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
