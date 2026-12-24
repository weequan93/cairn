package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Records about what happened grow with traffic, so each kind has an age at
// which it goes. Monthly sums (usage_months) are what billing reads and stay.
const (
	usageDays      = 35 // alerts look back seven days at most
	eventDays      = 90 // alert events, payment events, finished invitations
	auditFileBytes = 100 << 20
	pruneBatch     = 5000
)

// lastingActions tell the operator what is still to do or was removed for good.
const lastingActions = "'organisation_purged','account_deleted','account_ban','account_unban'"

// pruneRecords removes old records in small steps, so that writes waiting for
// the catalog get their turn. What is left over goes in the next round.
func (s *store) pruneRecords(ctx context.Context, now time.Time) error {
	before := func(days int) int64 { return now.Add(-time.Duration(days) * day).UnixMilli() }
	type step struct {
		statement string
		args      []any
	}
	// Usage is stored in the order it happened, so the first rows are the oldest.
	steps := []step{
		{"DELETE FROM usage_events WHERE rowid IN (SELECT rowid FROM usage_events ORDER BY rowid LIMIT ?2) AND occurred_at<?1", []any{before(usageDays), pruneBatch}},
		{"DELETE FROM stripe_events WHERE received_at<?", []any{before(eventDays)}},
		{"DELETE FROM invitations WHERE expires_at<?", []any{before(eventDays)}},
		{"DELETE FROM alert_mails WHERE updated_at<?", []any{before(eventDays)}},
		// The newest event of a rule says whether it is firing.
		{`DELETE FROM alert_deliveries WHERE event_id IN (SELECT e.id FROM alert_events e WHERE e.occurred_at<?
 AND EXISTS (SELECT 1 FROM alert_events n WHERE n.tenant_id=e.tenant_id AND n.rule_id=e.rule_id AND n.occurred_at>e.occurred_at))`, []any{before(eventDays)}},
		{`DELETE FROM alert_events WHERE occurred_at<? AND id NOT IN (SELECT event_id FROM alert_deliveries)
 AND EXISTS (SELECT 1 FROM alert_events n WHERE n.tenant_id=alert_events.tenant_id AND n.rule_id=alert_events.rule_id AND n.occurred_at>alert_events.occurred_at)`, []any{before(eventDays)}},
	}
	if s.auditDays > 0 {
		steps = append(steps, step{"DELETE FROM audit_log WHERE id IN (SELECT id FROM audit_log WHERE ts<? AND action NOT IN (" + lastingActions + ") ORDER BY ts LIMIT ?)", []any{before(s.auditDays), pruneBatch}})
	}
	for _, step := range steps {
		for range 10 {
			result, err := s.catalog.ExecContext(ctx, step.statement, step.args...)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n < pruneBatch {
				break
			}
		}
	}
	return s.rotateAudit(now)
}

// rotateAudit starts a new audit.ndjson once it is large and removes the files
// that are past the age of audit records.
func (s *store) rotateAudit(now time.Time) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	info, err := s.audit.Stat()
	if err != nil {
		return err
	}
	if info.Size() >= auditFileBytes {
		if err := s.nextAudit(now); err != nil {
			return err
		}
	}
	if s.auditDays <= 0 {
		return nil
	}
	old, err := filepath.Glob(s.path("audit-*.ndjson"))
	if err != nil {
		return err
	}
	for _, name := range old {
		if info, err := os.Stat(name); err == nil && now.Sub(info.ModTime()) > time.Duration(s.auditDays)*day {
			if err := os.Remove(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeAudit takes one organisation's lines out of the audit files. The other
// lines, and the age of each file, stay as they are.
func (s *store) removeAudit(ctx context.Context, tenant string) error {
	// Lines written by earlier versions name only the key.
	keys := map[string]bool{}
	rows, err := s.catalog.QueryContext(ctx, "SELECT id FROM api_keys WHERE tenant_id=?", tenant)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		keys[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	theirs := func(line []byte) bool {
		if !bytes.Contains(line, []byte(tenant)) && bytes.Contains(line, []byte(`"tenant_id":"`)) {
			return false
		}
		var entry struct {
			Tenant string `json:"tenant_id"`
			Actor  string `json:"actor"`
		}
		if json.Unmarshal(line, &entry) != nil {
			return false
		}
		return entry.Tenant == tenant || entry.Tenant == "" && keys[entry.Actor]
	}
	// Reading takes long and queries wait for auditMu, so only the step that
	// sets the file in use aside holds it. The caller holds maintenanceMu, which
	// keeps rotateAudit away from the finished files.
	found, err := hasLine(s.path("audit.ndjson"), theirs)
	if err != nil {
		return err
	}
	if found {
		s.auditMu.Lock()
		err := s.nextAudit(time.Now())
		s.auditMu.Unlock()
		if err != nil {
			return err
		}
	}
	files, err := filepath.Glob(s.path("audit-*.ndjson"))
	if err != nil {
		return err
	}
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := withoutLines(name, theirs); err != nil {
			return err
		}
	}
	return nil
}

// nextAudit sets the audit file aside and starts a new one. The caller holds auditMu.
func (s *store) nextAudit(now time.Time) error {
	name := s.path("audit-" + now.UTC().Format("20060102T150405.000000") + ".ndjson")
	if _, err := os.Lstat(name); !os.IsNotExist(err) {
		return errors.Join(errors.New("audit file name in use"), err)
	}
	if err := os.Rename(s.path("audit.ndjson"), name); err != nil {
		return err
	}
	next, err := os.OpenFile(s.path("audit.ndjson"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	s.audit.Close()
	s.audit = next
	return nil
}

func eachLine(source io.Reader, use func(line []byte) error) error {
	r := bufio.NewReaderSize(source, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if err := use(line); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func hasLine(name string, match func([]byte) bool) (bool, error) {
	source, err := os.Open(name)
	if err != nil {
		return false, err
	}
	defer source.Close()
	err = eachLine(source, func(line []byte) error {
		if match(line) {
			return io.EOF // enough
		}
		return nil
	})
	if err == io.EOF {
		return true, nil
	}
	return false, err
}

// withoutLines replaces a file by one without the lines that drop selects. It
// reads the file first so that nothing is written when no line matches.
func withoutLines(name string, drop func([]byte) bool) error {
	if found, err := hasLine(name, drop); err != nil || !found {
		return err
	}
	source, err := os.Open(name)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	temporary := name + ".tmp"
	out, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(out, 1<<20)
	err = eachLine(source, func(line []byte) error {
		if drop(line) {
			return nil
		}
		_, err := w.Write(line)
		return err
	})
	if err = errors.Join(err, w.Flush(), out.Sync(), out.Close()); err == nil {
		err = errors.Join(os.Chtimes(temporary, info.ModTime(), info.ModTime()), os.Rename(temporary, name))
	}
	if err != nil {
		os.Remove(temporary)
	}
	return err
}
