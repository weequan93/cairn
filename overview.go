package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

type point struct {
	Start      time.Time `json:"start"`
	Rows       int64     `json:"rows"`
	Errors     int64     `json:"errors"`
	Raw        int64     `json:"raw_bytes"`
	Compressed int64     `json:"compressed_bytes"`
}

func (s *store) trend(tenant string, n, minutes int) ([]point, error) {
	// A moving 24 h or 30 d window ending with the current minute.
	first := time.Now().UTC().Truncate(time.Minute).Add(time.Minute - time.Duration(n*minutes)*time.Minute)
	series := make([]point, n)
	for i := range series {
		series[i].Start = first.Add(time.Duration(i*minutes) * time.Minute)
	}
	start := first.Unix() / 60
	rows, err := s.catalog.Query(`SELECT (minute-?)/? AS bucket,sum(accepted),sum(errors),sum(raw_bytes),sum(compressed_bytes)
	 FROM traffic WHERE tenant_id=? AND minute>=? AND minute<? GROUP BY bucket`, start, minutes, tenant, start, start+int64(n*minutes))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var p point
		if err = rows.Scan(&i, &p.Rows, &p.Errors, &p.Raw, &p.Compressed); err != nil {
			return nil, err
		}
		p.Start = series[i].Start
		series[i] = p
	}
	return series, rows.Err()
}

type usage struct {
	Rows       int64 `json:"rows"`
	Files      int   `json:"files"`
	Raw        int64 `json:"raw_bytes"`
	Compressed int64 `json:"compressed_bytes"`
	// The operator's own cost, set for the platform administrator only.
	Price    *float64       `json:"price_per_gb,omitempty"`
	Estimate *float64       `json:"estimated_monthly,omitempty"`
	Trend    []point        `json:"trend,omitempty"`
	Billing  []monthMetrics `json:"billing,omitempty"`
}

type monthMetrics struct {
	Month   string           `json:"month"`
	Metrics map[string]int64 `json:"metrics"`
}

func (s *store) usageSummary() (usage, error) {
	return s.usageSummaryTenant("tenant_default")
}

func (s *store) usageSummaryTenant(tenant string) (usage, error) {
	out := usage{}
	rows, err := s.catalog.Query("SELECT metadata FROM files WHERE tenant_id=? AND retired_at=0", tenant)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return out, err
		}
		var p part
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return out, err
		}
		out.Files++
		out.Rows += int64(p.Rows - len(s.hidden[p.Path]))
		out.Raw += p.RawBytes
		out.Compressed += p.totalBytes()
	}
	return out, rows.Err()
}

// usageFor is what p may see of its organisation's storage. What storage costs
// the operator is not a customer's business: they pay for a plan.
func (s *store) usageFor(p principal) (usage, error) {
	out, err := s.usageSummaryTenant(p.TenantID)
	if err != nil || !p.PlatformAdmin {
		return out, err
	}
	var price float64
	if err := s.setting("price", &price); err != nil {
		return out, err
	}
	estimate := float64(out.Compressed) / 1e9 * price
	out.Price, out.Estimate = &price, &estimate
	return out, nil
}

func (a *application) usageInfo(_ http.ResponseWriter, r *http.Request) (any, error) {
	out, err := a.usageFor(identity(r.Context()))
	if err != nil {
		return nil, err
	}
	out.Trend, err = a.trend(identity(r.Context()).TenantID, 30, 1440)
	if err != nil {
		return nil, err
	}
	rows, err := a.catalog.Query("SELECT month,metric,quantity FROM usage_months WHERE tenant_id=? ORDER BY month DESC,metric", identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	months := map[string]*monthMetrics{}
	var order []string
	for rows.Next() {
		var month, metric string
		var quantity int64
		if err := rows.Scan(&month, &metric, &quantity); err != nil {
			return nil, err
		}
		m := months[month]
		if m == nil {
			m = &monthMetrics{Month: month, Metrics: map[string]int64{}}
			months[month] = m
			order = append(order, month)
		}
		m.Metrics[metric] = quantity
	}
	for _, month := range order {
		out.Billing = append(out.Billing, *months[month])
	}
	return out, rows.Err()
}

func (a *application) overview(_ http.ResponseWriter, r *http.Request) (any, error) {
	series, err := a.trend(identity(r.Context()).TenantID, 24, 60)
	if err != nil {
		return nil, err
	}
	var count, errors int64
	for _, p := range series {
		count += p.Rows
		errors += p.Errors
	}
	src, err := a.sourcePage(identity(r.Context()).TenantID, 6, 0)
	if err != nil {
		return nil, err
	}
	var total, online int
	now := time.Now()
	err = a.catalog.QueryRow(`SELECT count(*),count(*) FILTER (WHERE s.last_seen_at>=? AND k.revoked_at=0
			AND (k.expires_at=0 OR k.expires_at>?)) FROM sources s LEFT JOIN api_keys k ON k.id=s.token_id AND k.tenant_id=s.tenant_id
 WHERE s.tenant_id=?`, now.Add(-15*time.Minute).UnixMilli(), now.UnixMilli(), identity(r.Context()).TenantID).Scan(&total, &online)
	if err != nil {
		return nil, err
	}
	usage, err := a.usageFor(identity(r.Context()))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"trend": series, "per24h": count, "errors24h": errors, "sources": src, "source_count": total, "online": online, "usage": usage}
	if identity(r.Context()).can(capAuditRead) {
		records, err := a.auditPage(r, 5, 1<<63-1)
		if err != nil {
			return nil, err
		}
		out["audit"] = records
	}
	if !identity(r.Context()).can(capIngestConfig) {
		for i := range src {
			src[i].Token = ""
		}
	}
	return out, nil
}

func (a *application) services(_ http.ResponseWriter, r *http.Request) (any, error) {
	names, err := a.serviceNames(identity(r.Context()).TenantID)
	return map[string]any{"services": names}, err
}

func (a *application) serviceNames(tenant string) ([]string, error) {
	rows, err := a.catalog.Query("SELECT DISTINCT service FROM sources WHERE tenant_id=? UNION SELECT DISTINCT service FROM files WHERE retired_at=0 AND tenant_id=?", tenant, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, rows.Err()
}
