package main

import (
	"database/sql"
	"net/http"
	"time"
)

type tenantQuota struct {
	TenantID       string    `json:"tenant_id"`
	EventsMonthly  int64     `json:"events_monthly"`
	BytesMonthly   int64     `json:"bytes_monthly"`
	QueriesMonthly int64     `json:"queries_monthly"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (s *store) quotaFor(tenant string) (tenantQuota, error) {
	var q tenantQuota
	var ms int64
	err := s.catalog.QueryRow(`SELECT tenant_id,events_monthly,bytes_monthly,queries_monthly,updated_at FROM tenant_quotas WHERE tenant_id=?`, tenant).Scan(&q.TenantID, &q.EventsMonthly, &q.BytesMonthly, &q.QueriesMonthly, &ms)
	q.UpdatedAt = time.UnixMilli(ms).UTC()
	return q, err
}

func (s *store) checkQueryQuota(tenant string) error {
	q, err := s.quotaFor(tenant)
	if err != nil || q.QueriesMonthly == 0 {
		return err
	}
	month := time.Now().UTC().Format("2006-01")
	var used int64
	if err := s.catalog.QueryRow(`SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id=? AND metric='query_calls' AND strftime('%Y-%m',occurred_at/1000,'unixepoch')=?`, tenant, month).Scan(&used); err != nil {
		return err
	}
	if used >= q.QueriesMonthly {
		return failure(429, "QUOTA_QUERIES", "Monthly query quota exceeded", "Increase the tenant quota or retry next month.")
	}
	return nil
}

func (s *store) checkQuota(tenant string, events, bytes int64) error {
	q, err := s.quotaFor(tenant)
	if err != nil {
		return err
	}
	month := time.Now().UTC().Format("2006-01")
	var usedEvents, usedBytes int64
	err = s.catalog.QueryRow(`SELECT COALESCE(SUM(CASE WHEN metric='ingest_events' THEN quantity ELSE 0 END),0), COALESCE(SUM(CASE WHEN metric='ingest_bytes' THEN quantity ELSE 0 END),0) FROM usage_events WHERE tenant_id=? AND strftime('%Y-%m',occurred_at/1000,'unixepoch')=?`, tenant, month).Scan(&usedEvents, &usedBytes)
	if err != nil {
		return err
	}
	if q.EventsMonthly > 0 && usedEvents+events > q.EventsMonthly {
		return failure(429, "QUOTA_EVENTS", "Monthly event quota exceeded", "Increase the tenant quota or retry next month.")
	}
	if q.BytesMonthly > 0 && usedBytes+bytes > q.BytesMonthly {
		return failure(429, "QUOTA_BYTES", "Monthly ingest byte quota exceeded", "Increase the tenant quota or retry next month.")
	}
	return nil
}

func (a *application) tenantQuota(_ http.ResponseWriter, r *http.Request) (any, error) {
	return a.quotaFor(identity(r.Context()).TenantID)
}

func (a *application) updateTenantQuota(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in tenantQuota
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.EventsMonthly < 0 || in.BytesMonthly < 0 || in.QueriesMonthly < 0 {
		return nil, invalid("Quota values cannot be negative")
	}
	tenant := identity(r.Context()).TenantID
	now := time.Now().UTC()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO tenant_quotas(tenant_id,events_monthly,bytes_monthly,queries_monthly,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(tenant_id) DO UPDATE SET events_monthly=excluded.events_monthly,bytes_monthly=excluded.bytes_monthly,queries_monthly=excluded.queries_monthly,updated_at=excluded.updated_at`, tenant, in.EventsMonthly, in.BytesMonthly, in.QueriesMonthly, now.UnixMilli())
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "tenant_quota_update", tenant, "quota updated")
	})
	in.TenantID, in.UpdatedAt = tenant, now
	return in, err
}
