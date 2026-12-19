package main

import (
	"database/sql"
	"net/http"
	"regexp"
	"time"
)

var monthPattern = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

type billingPrice struct {
	Month     string    `json:"month"`
	Metric    string    `json:"metric"`
	UnitPrice float64   `json:"unit_price"`
	CreatedAt time.Time `json:"created_at"`
}

type billingLine struct {
	Metric    string  `json:"metric"`
	Quantity  int64   `json:"quantity"`
	UnitPrice float64 `json:"unit_price"`
	Amount    float64 `json:"amount"`
}

func (a *application) billing(_ http.ResponseWriter, r *http.Request) (any, error) {
	month := r.URL.Query().Get("month")
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	if !monthPattern.MatchString(month) {
		return nil, invalid("Use YYYY-MM for the billing month")
	}
	tenant := identity(r.Context()).TenantID
	rows, err := a.catalog.Query(`SELECT u.metric,SUM(u.quantity),COALESCE(p.unit_price,0)
FROM usage_events u LEFT JOIN billing_prices p ON p.tenant_id=u.tenant_id AND p.month=? AND p.metric=u.metric
WHERE u.tenant_id=? AND strftime('%Y-%m',u.occurred_at/1000,'unixepoch')=? GROUP BY u.metric,p.unit_price ORDER BY u.metric`, month, tenant, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lines := []billingLine{}
	var total float64
	for rows.Next() {
		var line billingLine
		if err := rows.Scan(&line.Metric, &line.Quantity, &line.UnitPrice); err != nil {
			return nil, err
		}
		line.Amount = float64(line.Quantity) * line.UnitPrice
		total += line.Amount
		lines = append(lines, line)
	}
	return map[string]any{"tenant_id": tenant, "month": month, "lines": lines, "total": total}, rows.Err()
}

func (a *application) updateBillingPrice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in billingPrice
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !monthPattern.MatchString(in.Month) || !validName(in.Metric, 100) || in.UnitPrice < 0 {
		return nil, invalid("Invalid billing price")
	}
	now := time.Now().UTC()
	tenant := identity(r.Context()).TenantID
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO billing_prices(tenant_id,month,metric,unit_price,created_at) VALUES(?,?,?,?,?) ON CONFLICT(tenant_id,month,metric) DO UPDATE SET unit_price=excluded.unit_price,created_at=excluded.created_at`, tenant, in.Month, in.Metric, in.UnitPrice, now.UnixMilli())
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "billing_price_update", tenant, in.Month+"/"+in.Metric)
	})
	in.CreatedAt = now
	return in, err
}
