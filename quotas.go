package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

type tenantQuota struct {
	TenantID           string    `json:"tenant_id"`
	EventsMonthly      int64     `json:"events_monthly"`
	BytesMonthly       int64     `json:"bytes_monthly"`
	QueriesMonthly     int64     `json:"queries_monthly"`
	EventsSoftPercent  int64     `json:"events_soft_percent"`
	BytesSoftPercent   int64     `json:"bytes_soft_percent"`
	QueriesSoftPercent int64     `json:"queries_soft_percent"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func (s *store) quotaFor(tenant string) (tenantQuota, error) {
	var q tenantQuota
	var ms int64
	err := s.catalog.QueryRow(`SELECT tenant_id,events_monthly,bytes_monthly,queries_monthly,events_soft_percent,bytes_soft_percent,queries_soft_percent,updated_at FROM tenant_quotas WHERE tenant_id=?`, tenant).Scan(&q.TenantID, &q.EventsMonthly, &q.BytesMonthly, &q.QueriesMonthly, &q.EventsSoftPercent, &q.BytesSoftPercent, &q.QueriesSoftPercent, &ms)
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
	if q.QueriesMonthly > 0 && used >= q.QueriesMonthly*q.QueriesSoftPercent/100 {
		if err := s.recordQuotaSoftAlert(tenant, "queries", used, q.QueriesMonthly, month); err != nil {
			return err
		}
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
	if q.EventsMonthly > 0 && usedEvents+events >= q.EventsMonthly*q.EventsSoftPercent/100 {
		if err := s.recordQuotaSoftAlert(tenant, "events", usedEvents+events, q.EventsMonthly, month); err != nil {
			return err
		}
	}
	if q.BytesMonthly > 0 && usedBytes+bytes >= q.BytesMonthly*q.BytesSoftPercent/100 {
		if err := s.recordQuotaSoftAlert(tenant, "bytes", usedBytes+bytes, q.BytesMonthly, month); err != nil {
			return err
		}
	}
	if q.EventsMonthly > 0 && usedEvents+events > q.EventsMonthly {
		return failure(429, "QUOTA_EVENTS", "Monthly event quota exceeded", "Increase the tenant quota or retry next month.")
	}
	if q.BytesMonthly > 0 && usedBytes+bytes > q.BytesMonthly {
		return failure(429, "QUOTA_BYTES", "Monthly ingest byte quota exceeded", "Increase the tenant quota or retry next month.")
	}
	return nil
}

func (s *store) recordQuotaSoftAlert(tenant, metric string, used, limit int64, month string) error {
	ruleID := "quota_" + tenant + "_" + metric
	if _, err := s.catalog.Exec(`INSERT OR IGNORE INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, ruleID, tenant, "quota-"+metric, "quota_"+metric, 44640, 1, 0, 0, "warning", 0, time.Now().UnixMilli()); err != nil {
		return err
	}
	var count int
	if err := s.catalog.QueryRow(`SELECT count(*) FROM alert_events WHERE tenant_id=? AND rule_id=? AND state='firing' AND detail LIKE ?`, tenant, ruleID, "month="+month+"%").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		eventID := newID("quota_alert")
		detail := fmt.Sprintf("month=%s used=%d limit=%d percent=%d", month, used, limit, used*100/limit)
		if _, err := s.catalog.Exec(`INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,?,?,?,?)`, eventID, tenant, ruleID, "firing", used, time.Now().UnixMilli(), detail); err != nil {
			return err
		}
		if err := logAction(s.catalog, principal{ID: "system", TenantID: tenant}, "quota_soft_limit", ruleID, detail); err != nil {
			return err
		}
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
	if in.EventsSoftPercent == 0 {
		in.EventsSoftPercent = 80
	}
	if in.BytesSoftPercent == 0 {
		in.BytesSoftPercent = 80
	}
	if in.QueriesSoftPercent == 0 {
		in.QueriesSoftPercent = 80
	}
	if in.EventsSoftPercent < 1 || in.EventsSoftPercent > 99 || in.BytesSoftPercent < 1 || in.BytesSoftPercent > 99 || in.QueriesSoftPercent < 1 || in.QueriesSoftPercent > 99 {
		return nil, invalid("Soft quota percentages must be between 1 and 99")
	}
	tenant := identity(r.Context()).TenantID
	now := time.Now().UTC()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO tenant_quotas(tenant_id,events_monthly,bytes_monthly,queries_monthly,events_soft_percent,bytes_soft_percent,queries_soft_percent,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(tenant_id) DO UPDATE SET events_monthly=excluded.events_monthly,bytes_monthly=excluded.bytes_monthly,queries_monthly=excluded.queries_monthly,events_soft_percent=excluded.events_soft_percent,bytes_soft_percent=excluded.bytes_soft_percent,queries_soft_percent=excluded.queries_soft_percent,updated_at=excluded.updated_at`, tenant, in.EventsMonthly, in.BytesMonthly, in.QueriesMonthly, in.EventsSoftPercent, in.BytesSoftPercent, in.QueriesSoftPercent, now.UnixMilli())
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "tenant_quota_update", tenant, "quota updated")
	})
	in.TenantID, in.UpdatedAt = tenant, now
	return in, err
}
