package main

import (
	"database/sql"
	"encoding/csv"
	"math"
	"net/http"
	"regexp"
	"strconv"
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
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	lines, month, total, err := a.billingLines(r, tenant)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tenant_id": tenant, "month": month, "lines": lines, "total": total}, nil
}

func (a *application) billingLines(r *http.Request, tenant string) ([]billingLine, string, float64, error) {
	month := r.URL.Query().Get("month")
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	if !monthPattern.MatchString(month) {
		return nil, "", 0, invalid("Use YYYY-MM for the billing month")
	}
	rows, err := a.catalog.Query(`SELECT u.metric,SUM(u.quantity),COALESCE(p.unit_price,0)
FROM usage_events u LEFT JOIN billing_price_versions p ON p.id=(SELECT v.id FROM billing_price_versions v
 WHERE v.tenant_id=u.tenant_id AND v.month=? AND v.metric=u.metric ORDER BY v.created_at DESC,v.id DESC LIMIT 1)
WHERE u.tenant_id=? AND strftime('%Y-%m',u.occurred_at/1000,'unixepoch')=? GROUP BY u.metric,p.unit_price ORDER BY u.metric`, month, tenant, month)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()
	lines := []billingLine{}
	var total float64
	for rows.Next() {
		var line billingLine
		if err := rows.Scan(&line.Metric, &line.Quantity, &line.UnitPrice); err != nil {
			return nil, "", 0, err
		}
		line.Amount = float64(line.Quantity) * line.UnitPrice
		total += line.Amount
		lines = append(lines, line)
	}
	return lines, month, total, rows.Err()
}

func (a *application) billingCSV(w http.ResponseWriter, r *http.Request) (any, error) {
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	lines, month, total, err := a.billingLines(r, tenant)
	if err != nil {
		return nil, err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="cairn-billing-`+month+`.csv"`)
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"tenant_id", "month", "metric", "quantity", "unit_price", "amount"}); err != nil {
		return nil, err
	}
	for _, line := range lines {
		if err := writer.Write([]string{tenant, month, line.Metric, strconv.FormatInt(line.Quantity, 10), strconv.FormatFloat(line.UnitPrice, 'f', -1, 64), strconv.FormatFloat(line.Amount, 'f', -1, 64)}); err != nil {
			return nil, err
		}
	}
	if err := writer.Write([]string{tenant, month, "TOTAL", "", "", strconv.FormatFloat(total, 'f', -1, 64)}); err != nil {
		return nil, err
	}
	writer.Flush()
	return nil, writer.Error()
}

func (a *application) updateBillingPrice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in billingPrice
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !validBillingPrice(in) {
		return nil, invalid("Invalid billing price")
	}
	now := time.Now().UTC()
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		created := now.UnixMilli()
		if _, err := tx.Exec(`INSERT INTO billing_price_versions(tenant_id,month,metric,unit_price,created_at) VALUES(?,?,?,?,?)`, tenant, in.Month, in.Metric, in.UnitPrice, created); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO billing_prices(tenant_id,month,metric,unit_price,created_at) VALUES(?,?,?,?,?) ON CONFLICT(tenant_id,month,metric) DO UPDATE SET unit_price=excluded.unit_price,created_at=excluded.created_at`, tenant, in.Month, in.Metric, in.UnitPrice, created)
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "billing_price_update", tenant, in.Month+"/"+in.Metric)
	})
	in.CreatedAt = now
	return in, err
}

func validBillingPrice(in billingPrice) bool {
	return monthPattern.MatchString(in.Month) && validName(in.Metric, 100) && in.UnitPrice >= 0 && !math.IsNaN(in.UnitPrice) && !math.IsInf(in.UnitPrice, 0)
}
