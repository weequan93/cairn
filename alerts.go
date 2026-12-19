package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

type alertRule struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Metric          string    `json:"metric"`
	WindowMinutes   int       `json:"window_minutes"`
	Threshold       int64     `json:"threshold"`
	Recovery        int64     `json:"recovery"`
	CooldownMinutes int       `json:"cooldown_minutes"`
	Severity        string    `json:"severity"`
	Enabled         bool      `json:"enabled"`
	CreatedAt       time.Time `json:"created_at"`
}

type alertEvent struct {
	ID         string    `json:"id"`
	RuleID     string    `json:"rule_id"`
	State      string    `json:"state"`
	Value      int64     `json:"value"`
	OccurredAt time.Time `json:"occurred_at"`
	Detail     string    `json:"detail"`
}

func (a *application) createAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in alertRule
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !validName(in.Name, 100) || !validName(in.Metric, 100) || in.WindowMinutes < 1 || in.WindowMinutes > 10080 || in.Threshold < 1 || in.Recovery < 0 || in.Recovery > in.Threshold || in.CooldownMinutes < 0 || in.CooldownMinutes > 10080 {
		return nil, invalid("Invalid alert rule")
	}
	if in.Severity != "info" && in.Severity != "warning" && in.Severity != "critical" {
		return nil, invalid("Invalid alert severity")
	}
	in.ID = newID("alert")
	in.CreatedAt = time.Now().UTC()
	in.Enabled = true
	tenant := identity(r.Context()).TenantID
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, in.ID, tenant, in.Name, in.Metric, in.WindowMinutes, in.Threshold, in.Recovery, in.CooldownMinutes, in.Severity, 1, in.CreatedAt.UnixMilli())
		if err != nil {
			return conflict(err, "Alert rule")
		}
		return logAction(tx, identity(r.Context()), "alert_rule_create", in.ID, in.Name)
	})
	return in, err
}

func (a *application) alertRules(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query(`SELECT id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,created_at FROM alert_rules WHERE tenant_id=? ORDER BY created_at DESC,id`, identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertRule{}
	for rows.Next() {
		var v alertRule
		var enabled int
		var created int64
		if err := rows.Scan(&v.ID, &v.Name, &v.Metric, &v.WindowMinutes, &v.Threshold, &v.Recovery, &v.CooldownMinutes, &v.Severity, &enabled, &created); err != nil {
			return nil, err
		}
		v.Enabled = enabled != 0
		v.CreatedAt = time.UnixMilli(created).UTC()
		out = append(out, v)
	}
	return map[string]any{"items": out}, rows.Err()
}

func (a *application) evaluateAlert(tenant, ruleID string, now time.Time) (string, int64, error) {
	var metric string
	var window int
	var cooldown int
	var threshold, recovery int64
	if err := a.catalog.QueryRow(`SELECT metric,window_minutes,threshold,recovery,cooldown_minutes FROM alert_rules WHERE id=? AND tenant_id=? AND enabled=1`, ruleID, tenant).Scan(&metric, &window, &threshold, &recovery, &cooldown); err != nil {
		return "", 0, err
	}
	var value int64
	if err := a.catalog.QueryRow(`SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id=? AND metric=? AND occurred_at>=?`, tenant, metric, now.Add(-time.Duration(window)*time.Minute).UnixMilli()).Scan(&value); err != nil {
		return "", 0, err
	}
	state := "ok"
	if value >= threshold {
		state = "firing"
	} else if recovery > 0 && value <= recovery {
		state = "resolved"
	}
	var previousState string
	var previousAt int64
	err := a.catalog.QueryRow(`SELECT state,occurred_at FROM alert_events WHERE tenant_id=? AND rule_id=? ORDER BY occurred_at DESC,id DESC LIMIT 1`, tenant, ruleID).Scan(&previousState, &previousAt)
	if err != nil && err != sql.ErrNoRows {
		return "", 0, err
	}
	if err == nil && previousState == state && now.Sub(time.UnixMilli(previousAt)) < time.Duration(cooldown)*time.Minute {
		return state, value, nil
	}
	_, err = a.catalog.Exec(`INSERT OR IGNORE INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,?,?,?,?)`, newID("alert_event"), tenant, ruleID, state, value, now.UnixMilli(), fmt.Sprintf("%s=%d", metric, value))
	return state, value, err
}

func (a *application) alertEvents(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query(`SELECT id,rule_id,state,value,occurred_at,detail FROM alert_events WHERE tenant_id=? ORDER BY occurred_at DESC,id DESC LIMIT 200`, identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertEvent{}
	for rows.Next() {
		var e alertEvent
		var ms int64
		if err := rows.Scan(&e.ID, &e.RuleID, &e.State, &e.Value, &ms, &e.Detail); err != nil {
			return nil, err
		}
		e.OccurredAt = time.UnixMilli(ms).UTC()
		out = append(out, e)
	}
	return map[string]any{"items": out}, rows.Err()
}

func (a *application) evaluateAlertHTTP(_ http.ResponseWriter, r *http.Request) (any, error) {
	state, value, err := a.evaluateAlert(identity(r.Context()).TenantID, r.PathValue("id"), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return map[string]any{"state": state, "value": value, "evaluated_at": time.Now().UTC()}, nil
}
