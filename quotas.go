package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"sync"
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
	if err != nil {
		return q, err
	}
	sub, planned, err := loadSubscription(s.catalog, tenant)
	if planned {
		p := sub.effective(time.Now())
		q.EventsMonthly, q.BytesMonthly, q.QueriesMonthly = 0, p.BytesMonthly, p.QueriesMonthly
	}
	return q, err
}

func (s *store) checkQueryQuota(tenant string) error {
	q, err := s.quotaFor(tenant)
	if err != nil || q.QueriesMonthly == 0 {
		return err
	}
	month := usageMonth(time.Now())
	total, err := s.monthUsage(tenant, month)
	if err != nil {
		return err
	}
	used := total["query_calls"]
	if q.QueriesMonthly > 0 && used >= q.QueriesMonthly*q.QueriesSoftPercent/100 {
		if err := s.recordQuotaSoftAlert(tenant, "queries", used, q.QueriesMonthly, month); err != nil {
			return err
		}
	}
	if used >= q.QueriesMonthly {
		s.noteLimitReached(tenant, "queries", q.QueriesMonthly)
		return failure(429, "QUOTA_QUERIES", "Monthly query quota exceeded", "Increase the tenant quota or retry next month.")
	}
	return nil
}

func (s *store) checkQuota(tenant string, events, bytes int64) error {
	sub, planned, err := loadSubscription(s.catalog, tenant)
	if err != nil {
		return err
	}
	if planned && sub.writesPaused(time.Now()) {
		return failure(402, "PAYMENT_OVERDUE", "Writes are paused until payment succeeds", "Update the payment method on the plan page.")
	}
	q, err := s.quotaFor(tenant)
	if err != nil {
		return err
	}
	if q.EventsMonthly == 0 && q.BytesMonthly == 0 {
		return nil
	}
	month := usageMonth(time.Now())
	total, err := s.monthUsage(tenant, month)
	if err != nil {
		return err
	}
	usedEvents, usedBytes := total["ingest_events"], total["ingest_bytes"]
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
		s.noteLimitReached(tenant, "events", q.EventsMonthly)
		return failure(429, "QUOTA_EVENTS", "Monthly event quota exceeded", "Increase the tenant quota or retry next month.")
	}
	if q.BytesMonthly > 0 && usedBytes+bytes > q.BytesMonthly {
		s.noteLimitReached(tenant, "bytes", q.BytesMonthly)
		return failure(429, "QUOTA_BYTES", "Monthly ingest byte quota exceeded", "Increase the tenant quota or retry next month.")
	}
	return nil
}

// unbilled is what writes in progress may still add to the month, by
// organisation. It keeps requests that run together within the limit while
// each holds the quota lock only to check, not to write.
type unbilled struct {
	mu   sync.Mutex
	size map[string]*[2]int64 // events and bytes
}

func (u *unbilled) add(tenant string, events, bytes int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	sum := u.size[tenant]
	if sum == nil {
		if u.size == nil {
			u.size = map[string]*[2]int64{}
		}
		sum = new([2]int64)
		u.size[tenant] = sum
	}
	sum[0] += events
	sum[1] += bytes
	if *sum == [2]int64{} {
		delete(u.size, tenant)
	}
}

func (u *unbilled) of(tenant string) (events, bytes int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if sum := u.size[tenant]; sum != nil {
		return sum[0], sum[1]
	}
	return 0, 0
}

// reserveQuota admits a write. Call settle once its usage is recorded, or it
// has failed.
func (s *store) reserveQuota(tenant string, events, bytes int64) (settle func(), err error) {
	defer s.lockQuota(tenant)()
	// Read before the month's sums: a write that settles in between is then
	// counted twice for a moment, never missed.
	moreEvents, moreBytes := s.unbilled.of(tenant)
	if err := s.checkQuota(tenant, events, bytes); err != nil {
		return nil, err
	}
	if moreEvents > 0 || moreBytes > 0 {
		q, err := s.quotaFor(tenant)
		if err != nil {
			return nil, err
		}
		total, err := s.monthUsage(tenant, usageMonth(time.Now()))
		if err != nil {
			return nil, err
		}
		if q.EventsMonthly > 0 && total["ingest_events"]+moreEvents+events > q.EventsMonthly ||
			q.BytesMonthly > 0 && total["ingest_bytes"]+moreBytes+bytes > q.BytesMonthly {
			// The others may turn out to be duplicates. Whether this one still
			// fits is known when they are done.
			s.stats.throttled.Add(1)
			return nil, limited()
		}
	}
	s.unbilled.add(tenant, events, bytes)
	return func() { s.unbilled.add(tenant, -events, -bytes) }, nil
}

func (s *store) recordQuotaSoftAlert(tenant, metric string, used, limit int64, month string) error {
	ruleID := "quota_" + tenant + "_" + metric
	if _, err := s.catalog.Exec(`INSERT OR IGNORE INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, ruleID, tenant, "quota-"+metric, "quota_"+metric, 44640, 1, 0, 0, "warning", 0, time.Now().UnixMilli()); err != nil {
		return err
	}
	eventID := "quota_alert_" + digest(tenant+"|"+metric+"|"+month)
	detail := fmt.Sprintf("month=%s used=%d limit=%d percent=%d", month, used, limit, used*100/limit)
	result, err := s.catalog.Exec(`INSERT OR IGNORE INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,?,?,?,?)`, eventID, tenant, ruleID, "firing", used, time.Now().UnixMilli(), detail)
	if err != nil {
		return err
	}
	if inserted, _ := result.RowsAffected(); inserted == 1 {
		if err := logAction(s.catalog, principal{ID: "system", TenantID: tenant}, "quota_soft_limit", ruleID, detail); err != nil {
			return err
		}
	}
	return nil
}

func (a *application) tenantQuota(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	return a.quotaFor(tenant)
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
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	if _, planned, err := loadSubscription(a.catalog, tenant); err != nil {
		return nil, err
	} else if planned {
		return nil, failure(409, "PLAN_MANAGED", "This organisation's limits follow its plan", "Change the plan instead.")
	}
	now := time.Now().UTC()
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO tenant_quotas(tenant_id,events_monthly,bytes_monthly,queries_monthly,events_soft_percent,bytes_soft_percent,queries_soft_percent,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(tenant_id) DO UPDATE SET events_monthly=excluded.events_monthly,bytes_monthly=excluded.bytes_monthly,queries_monthly=excluded.queries_monthly,events_soft_percent=excluded.events_soft_percent,bytes_soft_percent=excluded.bytes_soft_percent,queries_soft_percent=excluded.queries_soft_percent,updated_at=excluded.updated_at`, tenant, in.EventsMonthly, in.BytesMonthly, in.QueriesMonthly, in.EventsSoftPercent, in.BytesSoftPercent, in.QueriesSoftPercent, now.UnixMilli())
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "tenant_quota_update", tenant, "quota updated")
	})
	in.TenantID, in.UpdatedAt = tenant, now
	return in, err
}
