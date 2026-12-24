package main

import (
	"context"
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
		if err := os.Rename(s.path("audit.ndjson"), s.path("audit-"+now.UTC().Format("20060102T150405.000")+".ndjson")); err != nil {
			return err
		}
		next, err := os.OpenFile(s.path("audit.ndjson"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		s.audit.Close()
		s.audit = next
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
