package main

import (
	"database/sql"
	"time"
)

// usage_events keeps one row per batch and query for some weeks. Limits are checked on every
// write, so they read these monthly sums, which a trigger maintains in the same
// transaction as the event. The trigger lives in the catalog: an older binary
// opening it keeps the sums right.
func createUsageMonths(db *sql.DB) error {
	return inTx(db, func(tx *sql.Tx) error {
		var ready int
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name='usage_months_add'").Scan(&ready); err != nil || ready > 0 {
			return err
		}
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS usage_months(tenant_id TEXT NOT NULL, month TEXT NOT NULL, metric TEXT NOT NULL,
 quantity INTEGER NOT NULL, last_at INTEGER NOT NULL, PRIMARY KEY(tenant_id,month,metric)) WITHOUT ROWID;
DELETE FROM usage_months;
INSERT INTO usage_months(tenant_id,month,metric,quantity,last_at)
 SELECT tenant_id,strftime('%Y-%m',occurred_at/1000,'unixepoch'),metric,SUM(quantity),MAX(occurred_at) FROM usage_events GROUP BY 1,2,3;
CREATE TRIGGER usage_months_add AFTER INSERT ON usage_events BEGIN
 INSERT INTO usage_months(tenant_id,month,metric,quantity,last_at)
 VALUES(NEW.tenant_id,strftime('%Y-%m',NEW.occurred_at/1000,'unixepoch'),NEW.metric,NEW.quantity,NEW.occurred_at)
 ON CONFLICT(tenant_id,month,metric) DO UPDATE SET quantity=quantity+excluded.quantity, last_at=MAX(last_at,excluded.last_at);
END`)
		return err
	})
}

func usageMonth(now time.Time) string { return now.UTC().Format("2006-01") }

// monthUsage returns a tenant's totals for one month by metric.
func (s *store) monthUsage(tenant, month string) (map[string]int64, error) {
	rows, err := s.catalog.Query("SELECT metric,quantity FROM usage_months WHERE tenant_id=? AND month=?", tenant, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var metric string
		var quantity int64
		if err := rows.Scan(&metric, &quantity); err != nil {
			return nil, err
		}
		out[metric] = quantity
	}
	return out, rows.Err()
}

// countQuery charges one query to the tenant, or refuses it over the limit.
// The lock covers only the count, so queries of one tenant still run together.
func (s *store) countQuery(tenant, caller string) error {
	if tenant == "" {
		return nil
	}
	defer s.lockConfiguredQuota(tenant, true)()
	if err := s.checkQueryQuota(tenant); err != nil {
		return err
	}
	return s.recordUsage(tenant, "query_calls", 1, caller)
}
