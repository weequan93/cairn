package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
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
	WebhookURL      string    `json:"webhook_url,omitempty"`
	WebhookSecret   string    `json:"-"`
	Enabled         bool      `json:"enabled"`
	CreatedAt       time.Time `json:"created_at"`
}

// alertRuleInput accepts the write-only webhook secret. Keep it separate from
// alertRule so a create response can never serialize the secret back to a
// caller.
type alertRuleInput struct {
	// These fields are accepted for compatibility with alertRule-shaped clients
	// and are intentionally ignored because the server owns them.
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Metric          string    `json:"metric"`
	WindowMinutes   int       `json:"window_minutes"`
	Threshold       int64     `json:"threshold"`
	Recovery        int64     `json:"recovery"`
	CooldownMinutes int       `json:"cooldown_minutes"`
	Severity        string    `json:"severity"`
	WebhookURL      string    `json:"webhook_url,omitempty"`
	WebhookSecret   string    `json:"webhook_secret,omitempty"`
	ClearWebhook    bool      `json:"clear_webhook,omitempty"`
	Enabled         *bool     `json:"enabled,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

type alertEvent struct {
	ID               string    `json:"id"`
	RuleID           string    `json:"rule_id"`
	State            string    `json:"state"`
	Value            int64     `json:"value"`
	OccurredAt       time.Time `json:"occurred_at"`
	Detail           string    `json:"detail"`
	DeliveryStatus   string    `json:"delivery_status,omitempty"`
	DeliveryAttempts int       `json:"delivery_attempts,omitempty"`
	DeliveryError    string    `json:"delivery_error,omitempty"`
}

func (a *application) createAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := a.requireAlerts(identity(r.Context()).TenantID); err != nil {
		return nil, err
	}
	var input alertRuleInput
	if err := bodyJSON(r, &input); err != nil {
		return nil, err
	}
	if !validName(input.Name, 100) || !validName(input.Metric, 100) || input.WindowMinutes < 1 || input.WindowMinutes > 10080 || input.Threshold < 1 || input.Recovery < 0 || input.Recovery > input.Threshold || input.CooldownMinutes < 0 || input.CooldownMinutes > 10080 {
		return nil, invalid("Invalid alert rule")
	}
	if input.Severity != "info" && input.Severity != "warning" && input.Severity != "critical" {
		return nil, invalid("Invalid alert severity")
	}
	if input.WebhookURL != "" {
		if err := checkWebhook(identity(r.Context()).TenantID, input.WebhookURL, input.WebhookSecret); err != nil {
			return nil, err
		}
	}
	in := alertRule{Name: input.Name, Metric: input.Metric, WindowMinutes: input.WindowMinutes, Threshold: input.Threshold, Recovery: input.Recovery, CooldownMinutes: input.CooldownMinutes, Severity: input.Severity, WebhookURL: input.WebhookURL, WebhookSecret: input.WebhookSecret}
	in.ID = newID("alert")
	in.CreatedAt = time.Now().UTC()
	in.Enabled = true
	tenant := identity(r.Context()).TenantID
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.ID, tenant, in.Name, in.Metric, in.WindowMinutes, in.Threshold, in.Recovery, in.CooldownMinutes, in.Severity, 1, in.WebhookURL, in.WebhookSecret, in.CreatedAt.UnixMilli())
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

func (a *application) updateAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := a.requireAlerts(identity(r.Context()).TenantID); err != nil {
		return nil, err
	}
	var input alertRuleInput
	if err := bodyJSON(r, &input); err != nil {
		return nil, err
	}
	tenant, id := identity(r.Context()).TenantID, r.PathValue("id")
	var current alertRuleInput
	var enabled int
	var createdAt int64
	if err := a.catalog.QueryRow(`SELECT name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at FROM alert_rules WHERE id=? AND tenant_id=?`, id, tenant).Scan(&current.Name, &current.Metric, &current.WindowMinutes, &current.Threshold, &current.Recovery, &current.CooldownMinutes, &current.Severity, &enabled, &current.WebhookURL, &current.WebhookSecret, &createdAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, missing()
		}
		return nil, err
	}
	if input.WebhookSecret == "" && input.WebhookURL == current.WebhookURL {
		input.WebhookSecret = current.WebhookSecret
	}
	if !input.ClearWebhook && input.WebhookURL == "" && input.WebhookSecret == "" && current.WebhookURL != "" {
		input.WebhookURL = current.WebhookURL
		input.WebhookSecret = current.WebhookSecret
	}
	if input.ClearWebhook {
		input.WebhookURL = ""
		input.WebhookSecret = ""
	}
	if !validName(input.Name, 100) || !validName(input.Metric, 100) || input.WindowMinutes < 1 || input.WindowMinutes > 10080 || input.Threshold < 1 || input.Recovery < 0 || input.Recovery > input.Threshold || input.CooldownMinutes < 0 || input.CooldownMinutes > 10080 {
		return nil, invalid("Invalid alert rule")
	}
	if input.Severity != "info" && input.Severity != "warning" && input.Severity != "critical" {
		return nil, invalid("Invalid alert severity")
	}
	if input.WebhookURL != "" {
		if err := checkWebhook(identity(r.Context()).TenantID, input.WebhookURL, input.WebhookSecret); err != nil {
			return nil, err
		}
	}
	updated := alertRule{ID: id, Name: input.Name, Metric: input.Metric, WindowMinutes: input.WindowMinutes, Threshold: input.Threshold, Recovery: input.Recovery, CooldownMinutes: input.CooldownMinutes, Severity: input.Severity, WebhookURL: input.WebhookURL, WebhookSecret: input.WebhookSecret, Enabled: enabled != 0, CreatedAt: time.UnixMilli(createdAt).UTC()}
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		if input.Enabled != nil {
			updated.Enabled = *input.Enabled
		}
		if _, err := tx.Exec(`UPDATE alert_rules SET name=?,metric=?,window_minutes=?,threshold=?,recovery=?,cooldown_minutes=?,severity=?,enabled=?,webhook_url=?,webhook_secret=? WHERE id=? AND tenant_id=?`, updated.Name, updated.Metric, updated.WindowMinutes, updated.Threshold, updated.Recovery, updated.CooldownMinutes, updated.Severity, updated.Enabled, updated.WebhookURL, updated.WebhookSecret, id, tenant); err != nil {
			return conflict(err, "Alert rule")
		}
		return logAction(tx, identity(r.Context()), "alert_rule_update", id, updated.Name)
	})
	return updated, err
}

func (a *application) deleteAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	actor := identity(r.Context())
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		result, err := tx.Exec("DELETE FROM alert_rules WHERE id=? AND tenant_id=?", id, actor.TenantID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return missing()
		}
		return logAction(tx, actor, "alert_rule_delete", id, "Deleted alert rule")
	})
	return map[string]bool{"deleted": true}, err
}

func (a *application) evaluateAlert(tenant, ruleID string, now time.Time) (string, int64, error) {
	if err := a.requireActiveTenant(principal{TenantID: tenant}); err != nil {
		return "", 0, err
	}
	a.alertMu.Lock()
	defer a.alertMu.Unlock()
	return a.evaluateAlertLocked(tenant, ruleID, now)
}

func (a *application) evaluateAlertLocked(tenant, ruleID string, now time.Time) (string, int64, error) {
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
	if err == sql.ErrNoRows {
		err = nil
	}
	if err == nil && previousState == state && now.Sub(time.UnixMilli(previousAt)) < time.Duration(cooldown)*time.Minute {
		return state, value, nil
	}
	bucketMinutes := cooldown
	if bucketMinutes < 1 {
		bucketMinutes = 1
	}
	eventID := "alert_event_" + digest(fmt.Sprintf("%s|%s|%s|%d", tenant, ruleID, state, now.Unix()/(int64(bucketMinutes)*60)))
	var inserted int64
	result, insertErr := a.catalog.Exec(`INSERT OR IGNORE INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,?,?,?,?)`, eventID, tenant, ruleID, state, value, now.UnixMilli(), fmt.Sprintf("%s=%d", metric, value))
	if insertErr != nil {
		return state, value, insertErr
	}
	inserted, _ = result.RowsAffected()
	if inserted == 1 {
		if auditErr := logAction(a.catalog, principal{ID: "system", TenantID: tenant}, "alert_"+state, ruleID, fmt.Sprintf("%s=%d event=%s", metric, value, eventID)); auditErr != nil {
			return state, value, auditErr
		}
		var endpoint, secret string
		if scanErr := a.catalog.QueryRow("SELECT webhook_url,webhook_secret FROM alert_rules WHERE id=? AND tenant_id=?", ruleID, tenant).Scan(&endpoint, &secret); scanErr != nil {
			return state, value, scanErr
		}
		if endpoint != "" {
			// Delivery status is durable evidence. A transient webhook failure must
			// not turn a successfully recorded alert evaluation into an API failure.
			if deliveryErr := a.deliverAlert(eventID, tenant, endpoint, secret, state, value, ruleID, now); deliveryErr != nil {
				_ = logAction(a.catalog, principal{ID: "system", TenantID: tenant}, "alert_delivery_failed", eventID, deliveryErr.Error())
				return state, value, nil
			}
			_ = logAction(a.catalog, principal{ID: "system", TenantID: tenant}, "alert_delivery_succeeded", eventID, "Webhook delivered")
		}
	}
	return state, value, err
}

// alertWorker evaluates enabled rules independently of the control API. It is
// intentionally best-effort because the durable alert event is already scoped
// and deduplicated in SQLite, while a temporary storage or webhook failure can
// be retried on the next tick.
func (a *application) alertWorker(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			a.retryAlertDeliveries(ctx, now.UTC())
			rows, err := a.catalog.QueryContext(ctx, "SELECT r.tenant_id,r.id FROM alert_rules r JOIN tenants t ON t.id=r.tenant_id AND t.status='active' WHERE r.enabled=1")
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("alert evaluation query failed", "error", err)
				}
				continue
			}
			for rows.Next() {
				var tenant, ruleID string
				if err := rows.Scan(&tenant, &ruleID); err != nil {
					slog.Warn("alert rule scan failed", "error", err)
					break
				}
				if _, _, err := a.evaluateAlert(tenant, ruleID, now.UTC()); err != nil && ctx.Err() == nil {
					slog.Warn("alert evaluation failed", "tenant", tenant, "rule", ruleID, "error", err)
				}
			}
			rows.Close()
		}
	}
}

func (a *application) retryAlertDeliveries(ctx context.Context, now time.Time) {
	rows, err := a.catalog.QueryContext(ctx, `SELECT d.event_id,d.tenant_id,e.rule_id,e.state,e.value,e.occurred_at,r.webhook_url,r.webhook_secret,d.attempts
FROM alert_deliveries d JOIN alert_events e ON e.id=d.event_id AND e.tenant_id=d.tenant_id
JOIN alert_rules r ON r.id=e.rule_id AND r.tenant_id=e.tenant_id
JOIN tenants t ON t.id=r.tenant_id AND t.status='active'
WHERE d.status IN ('failed','retrying') AND d.attempts<9 AND r.enabled=1 AND d.updated_at<=? LIMIT 50`, now.Add(-time.Minute).UnixMilli())
	if err != nil {
		return
	}
	type retry struct {
		eventID, tenant, ruleID, state, endpoint, secret string
		value, occurred, attempts                        int64
	}
	var pending []retry
	for rows.Next() {
		var item retry
		if err := rows.Scan(&item.eventID, &item.tenant, &item.ruleID, &item.state, &item.value, &item.occurred, &item.endpoint, &item.secret, &item.attempts); err != nil {
			continue
		}
		pending = append(pending, item)
	}
	rows.Close()
	for _, item := range pending {
		claimed, err := a.catalog.Exec(`UPDATE alert_deliveries SET status='retrying',updated_at=?
WHERE event_id=? AND tenant_id=? AND attempts=? AND (status='failed' OR (status='retrying' AND updated_at<=?))`, now.UnixMilli(), item.eventID, item.tenant, item.attempts, now.Add(-time.Minute).UnixMilli())
		if err != nil {
			continue
		}
		if n, _ := claimed.RowsAffected(); n != 1 {
			continue
		}
		_ = a.deliverAlertContext(ctx, item.eventID, item.tenant, item.endpoint, item.secret, item.state, item.value, item.ruleID, time.UnixMilli(item.occurred).UTC())
	}
}

func (a *application) deliverAlert(eventID, tenant, endpoint, secret, state string, value int64, ruleID string, occurred time.Time) error {
	return a.deliverAlertContext(context.Background(), eventID, tenant, endpoint, secret, state, value, ruleID, occurred)
}

func (a *application) deliverAlertContext(ctx context.Context, eventID, tenant, endpoint, secret, state string, value int64, ruleID string, occurred time.Time) error {
	body, err := json.Marshal(map[string]any{"event_id": eventID, "tenant_id": tenant, "rule_id": ruleID, "state": state, "value": value, "occurred_at": occurred})
	if err != nil {
		return err
	}
	sig := hmac.New(sha256.New, []byte(secret))
	_, _ = sig.Write(body)
	signature := hex.EncodeToString(sig.Sum(nil))
	lastErr := ""
	var priorAttempts int
	_ = a.catalog.QueryRow("SELECT attempts FROM alert_deliveries WHERE event_id=? AND tenant_id=?", eventID, tenant).Scan(&priorAttempts)
	start := priorAttempts + 1
	client := a.alertClient
	if !ownTenant(tenant) {
		client = a.publicAlertClient
	}
	for attempt := start; attempt < start+3 && attempt <= 9; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if reqErr == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Cairn-Signature", "sha256="+signature)
			resp, callErr := client.Do(req)
			if callErr == nil {
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					_, _ = a.catalog.Exec(`INSERT OR REPLACE INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,?,?,?,?,?)`, eventID, tenant, attempt, "delivered", "", time.Now().UnixMilli())
					return nil
				}
				lastErr = fmt.Sprintf("webhook status %d", resp.StatusCode)
			} else {
				lastErr = callErr.Error()
				if !ownTenant(tenant) {
					// Connection errors name resolved addresses; tenants see none of that.
					lastErr = "webhook could not be reached"
				}
			}
		} else {
			lastErr = reqErr.Error()
		}
		if attempt < start+2 && attempt < 9 {
			timer := time.NewTimer(time.Duration(1<<(attempt-1)) * 25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	attempts := start + 2
	if attempts > 9 {
		attempts = 9
	}
	_, _ = a.catalog.Exec(`INSERT OR REPLACE INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,?,?,?,?,?)`, eventID, tenant, attempts, "failed", lastErr, time.Now().UnixMilli())
	return fmt.Errorf("alert webhook delivery failed: %s", lastErr)
}

func (a *application) alertEvents(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query(`SELECT e.id,e.rule_id,e.state,e.value,e.occurred_at,e.detail,COALESCE(d.status,''),COALESCE(d.attempts,0),COALESCE(d.last_error,'') FROM alert_events e LEFT JOIN alert_deliveries d ON d.event_id=e.id AND d.tenant_id=e.tenant_id WHERE e.tenant_id=? ORDER BY e.occurred_at DESC,e.id DESC LIMIT 200`, identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertEvent{}
	for rows.Next() {
		var e alertEvent
		var ms int64
		if err := rows.Scan(&e.ID, &e.RuleID, &e.State, &e.Value, &ms, &e.Detail, &e.DeliveryStatus, &e.DeliveryAttempts, &e.DeliveryError); err != nil {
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

// requireAlerts refuses alert rules on a plan without them.
func (a *application) requireAlerts(tenant string) error {
	sub, planned, err := loadSubscription(a.catalog, tenantOrDefault(tenant))
	if err == nil && planned && !sub.effective(time.Now()).Alerts {
		err = planRequired("Alerts are not part of this plan")
	}
	return err
}
