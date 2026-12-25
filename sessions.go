package main

import (
	"log/slog"
	"slices"
	"time"
)

// Single sign-on sessions are kept in the catalog, so a restart does not sign
// everyone out. Only digests of the session cookies are stored. The instance's
// password accounts stay in memory: changing their password and restarting must
// end their sessions.

// sessionWrite is how stale the stored idle time may be before it is rewritten.
const sessionWrite = time.Minute

func (a *application) saveSession(key string, s *session) {
	if s.platform || s.subject == "admin" || s.subject == "viewer" || s.subject == "" {
		return
	}
	_, err := a.catalog.Exec(`INSERT OR REPLACE INTO console_sessions(hash,subject,role,tenant_id,csrf,issued_at,used_at) VALUES(?,?,?,?,?,?,?)`,
		key, s.subject, s.role, s.tenant, s.csrf, s.issued.UnixMilli(), s.used.UnixMilli())
	if err != nil {
		slog.Warn("session not saved; it will not survive a restart", "error", err)
		return
	}
	s.saved = s.used
}

const (
	maxSessionsPerAccount = 10
	maxSessions           = 20000
)

// makeRoom ends one session when the table is full, so that nobody can lock the
// others out by signing in many times. The account that holds the most gives up
// the one it used least; an account signed in once is the last to lose it. The
// instance's own accounts keep theirs. The caller holds sessionMu.
func (a *application) makeRoom() bool {
	held := map[string]int{}
	for _, s := range a.sessions {
		held[s.subject]++
	}
	var worst string
	var last *session
	for key, s := range a.sessions {
		if localAccount(principal{ID: s.subject, PlatformAdmin: s.platform}) {
			continue
		}
		if last == nil || held[s.subject] > held[last.subject] || held[s.subject] == held[last.subject] && s.used.Before(last.used) {
			worst, last = key, s
		}
	}
	if last == nil {
		return false
	}
	a.dropSession(worst)
	return true
}

// trimSessions keeps an account's newest sessions. The caller holds sessionMu.
func (a *application) trimSessions(subject string, keep int) {
	var keys []string
	for key, s := range a.sessions {
		if s.subject == subject {
			keys = append(keys, key)
		}
	}
	if len(keys) <= keep {
		return
	}
	slices.SortFunc(keys, func(x, y string) int { return a.sessions[y].used.Compare(a.sessions[x].used) })
	for _, key := range keys[keep:] {
		a.dropSession(key)
	}
}

// dropSession removes a session everywhere. The caller holds sessionMu.
func (a *application) dropSession(key string) {
	delete(a.sessions, key)
	if _, err := a.catalog.Exec("DELETE FROM console_sessions WHERE hash=?", key); err != nil {
		slog.Error("stored session not removed", "error", err)
	}
}

func (a *application) loadSessions() error {
	now := time.Now()
	if _, err := a.catalog.Exec("DELETE FROM console_sessions WHERE used_at<=? OR issued_at<=?", now.Add(-idleLifetime).UnixMilli(), now.Add(-sessionLifetime).UnixMilli()); err != nil {
		return err
	}
	rows, err := a.catalog.Query("SELECT hash,subject,role,tenant_id,csrf,issued_at,used_at FROM console_sessions ORDER BY used_at DESC LIMIT ?", maxSessions)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var s session
		var issued, used int64
		if err := rows.Scan(&key, &s.subject, &s.role, &s.tenant, &s.csrf, &issued, &used); err != nil {
			return err
		}
		s.issued, s.used = time.UnixMilli(issued), time.UnixMilli(used)
		s.saved = s.used
		a.sessions[key] = &s
	}
	return rows.Err()
}
