package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// errorLogs counts records of level ERROR and FATAL by the minute they arrived;
// the other metrics are the usage counters.
const errorLogs = "error_logs"

var alertMetrics = []string{errorLogs, "ingest_events", "ingest_bytes", "query_calls"}

const (
	maxAlertRules = 50
	// Rules limited to a service or keyword search the logs at every check.
	maxScopedRules   = 10
	maxScopedMinutes = 1440
	// After a start, logs need time to arrive before their absence means anything.
	alertSettling = 10 * time.Minute
)

type alertRule struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Metric        string `json:"metric"`
	WindowMinutes int    `json:"window_minutes"`
	// Condition is "above" (value reaches the threshold) or "below".
	Condition string `json:"condition"`
	// Service and Query limit a log count to one service and to messages that
	// contain a text. Such counts go by the time in the log.
	Service         string `json:"service"`
	Query           string `json:"query"`
	Threshold       int64  `json:"threshold"`
	Recovery        int64  `json:"recovery"`
	CooldownMinutes int    `json:"cooldown_minutes"`
	Severity        string `json:"severity"`
	WebhookURL      string `json:"webhook_url,omitempty"`
	WebhookSecret   string `json:"-"`
	WebhookHost     string `json:"webhook_host,omitempty"`
	Enabled         bool   `json:"enabled"`
	// Email notifies the owners and administrators of the organisation.
	Email     bool      `json:"email"`
	CreatedAt time.Time `json:"created_at"`
	// LastError is why the last check of a scoped rule failed, empty if it worked.
	LastError string `json:"last_error,omitempty"`
}

// withoutAddress leaves only the host for answers: whoever knows the rest of a
// webhook's address can often post to it.
func (r alertRule) withoutAddress() alertRule {
	if u, err := url.Parse(r.WebhookURL); err == nil {
		r.WebhookHost = u.Host
	}
	r.WebhookURL = ""
	return r
}

func (r alertRule) scoped() bool { return r.Service != "" || r.Query != "" }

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
	Condition       *string   `json:"condition,omitempty"`
	Service         *string   `json:"service,omitempty"`
	Query           *string   `json:"query,omitempty"`
	Threshold       int64     `json:"threshold"`
	Recovery        int64     `json:"recovery"`
	CooldownMinutes int       `json:"cooldown_minutes"`
	Severity        string    `json:"severity"`
	WebhookURL      string    `json:"webhook_url,omitempty"`
	WebhookSecret   string    `json:"webhook_secret,omitempty"`
	ClearWebhook    bool      `json:"clear_webhook,omitempty"`
	Enabled         *bool     `json:"enabled,omitempty"`
	Email           *bool     `json:"email,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// check validates what a rule says, after omitted fields were filled in.
func (in *alertRuleInput) check() error {
	if in.Condition == nil || *in.Condition == "" {
		in.Condition = new("above")
	}
	if in.Service == nil {
		in.Service = new("")
	}
	if in.Query == nil {
		in.Query = new("")
	}
	if !validTitle(in.Name, 100) {
		return badTitle(100)
	}
	if !validName(in.Metric, 100) || in.WindowMinutes < 1 || in.WindowMinutes > 10080 || in.Threshold < 1 || in.Recovery < 0 || in.CooldownMinutes < 0 || in.CooldownMinutes > 10080 {
		return invalid("Invalid alert rule")
	}
	switch *in.Condition {
	case "above":
		if in.Recovery > in.Threshold {
			return invalid("The recovery value cannot be above the threshold")
		}
	case "below":
		if in.Recovery > 0 && in.Recovery < in.Threshold {
			return invalid("The recovery value cannot be below the threshold")
		}
	default:
		return invalid("Choose above or below as the condition")
	}
	if in.Severity != "info" && in.Severity != "warning" && in.Severity != "critical" {
		return invalid("Invalid alert severity")
	}
	if *in.Service == "" && *in.Query == "" {
		return nil
	}
	if in.Metric != errorLogs && in.Metric != "ingest_events" {
		return invalid("Only log counts can be limited to a service or keyword")
	}
	if *in.Service != "" && !validName(*in.Service, 128) || *in.Query != "" && !validName(*in.Query, 200) {
		return invalid("Invalid service or keyword")
	}
	if in.WindowMinutes > maxScopedMinutes {
		return invalid("Rules for a service or keyword look back at most 1440 minutes")
	}
	return nil
}

// checkScopedRules refuses one more rule that searches the logs than allowed.
func checkScopedRules(tx *sql.Tx, tenant, except string, rule alertRule) error {
	if !rule.scoped() {
		return nil
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM alert_rules WHERE tenant_id=? AND id<>? AND (service<>'' OR query<>'')", tenant, except).Scan(&n); err != nil {
		return err
	}
	if n >= maxScopedRules {
		return failure(409, "ALERT_SCOPE_LIMIT", "This organisation has the most service and keyword rules allowed", "Delete one of them first.")
	}
	return nil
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
	MailStatus       string    `json:"mail_status,omitempty"`
	RuleName         string    `json:"rule_name,omitempty"`
	Metric           string    `json:"metric,omitempty"`
}

func (a *application) createAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := a.requireAlerts(identity(r.Context()).TenantID); err != nil {
		return nil, err
	}
	var input alertRuleInput
	if err := bodyJSON(r, &input); err != nil {
		return nil, err
	}
	if err := input.check(); err != nil {
		return nil, err
	}
	if !slices.Contains(alertMetrics, input.Metric) {
		return nil, invalid("Choose a supported alert metric")
	}
	if input.WebhookURL != "" {
		if err := checkWebhook(identity(r.Context()).TenantID, input.WebhookURL, input.WebhookSecret); err != nil {
			return nil, err
		}
	}
	if err := a.checkAlertEmail(input.Email); err != nil {
		return nil, err
	}
	in := alertRule{Email: input.Email != nil && *input.Email, Name: input.Name, Metric: input.Metric, WindowMinutes: input.WindowMinutes, Condition: *input.Condition, Service: *input.Service, Query: *input.Query, Threshold: input.Threshold, Recovery: input.Recovery, CooldownMinutes: input.CooldownMinutes, Severity: input.Severity, WebhookURL: input.WebhookURL, WebhookSecret: input.WebhookSecret}
	in.ID = newID("alert")
	in.CreatedAt = time.Now().UTC()
	in.Enabled = true
	tenant := identity(r.Context()).TenantID
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var existing int
		if err := tx.QueryRow("SELECT count(*) FROM alert_rules WHERE tenant_id=? AND metric NOT LIKE 'quota_%'", tenant).Scan(&existing); err != nil {
			return err
		}
		if existing >= maxAlertRules {
			return failure(409, "ALERT_LIMIT", "This organisation has the most alert rules allowed", "Delete a rule first.")
		}
		if err := checkScopedRules(tx, tenant, "", in); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at,email,condition,service,query) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.ID, tenant, in.Name, in.Metric, in.WindowMinutes, in.Threshold, in.Recovery, in.CooldownMinutes, in.Severity, 1, in.WebhookURL, in.WebhookSecret, in.CreatedAt.UnixMilli(), in.Email, in.Condition, in.Service, in.Query)
		if err != nil {
			return conflict(err, "Alert rule")
		}
		return logAction(tx, identity(r.Context()), "alert_rule_create", in.ID, in.Name)
	})
	return in.withoutAddress(), err
}

func (a *application) alertRules(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query(`SELECT id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,created_at,email,condition,service,query,last_error FROM alert_rules WHERE tenant_id=? AND metric NOT LIKE 'quota_%' ORDER BY created_at DESC,id`, identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertRule{}
	for rows.Next() {
		var v alertRule
		var enabled int
		var created int64
		var webhook string
		if err := rows.Scan(&v.ID, &v.Name, &v.Metric, &v.WindowMinutes, &v.Threshold, &v.Recovery, &v.CooldownMinutes, &v.Severity, &enabled, &webhook, &created, &v.Email, &v.Condition, &v.Service, &v.Query, &v.LastError); err != nil {
			return nil, err
		}
		v.Enabled = enabled != 0
		v.WebhookURL = webhook
		v = v.withoutAddress()
		v.CreatedAt = time.UnixMilli(created).UTC()
		out = append(out, v)
	}
	return map[string]any{"items": out, "email_available": a.options.Mail.enabled()}, rows.Err()
}

func (a *application) checkAlertEmail(email *bool) error {
	if email != nil && *email && !a.options.Mail.enabled() {
		return invalid("Email is not configured on this server")
	}
	return nil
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
	var email bool
	var condition, service, query string
	if err := a.catalog.QueryRow(`SELECT name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at,email,condition,service,query FROM alert_rules WHERE id=? AND tenant_id=?`, id, tenant).Scan(&current.Name, &current.Metric, &current.WindowMinutes, &current.Threshold, &current.Recovery, &current.CooldownMinutes, &current.Severity, &enabled, &current.WebhookURL, &current.WebhookSecret, &createdAt, &email, &condition, &service, &query); err != nil {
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
	// Clients that do not know these fields leave them as they are.
	if input.Condition == nil {
		input.Condition = &condition
	}
	if input.Service == nil {
		input.Service = &service
	}
	if input.Query == nil {
		input.Query = &query
	}
	if err := input.check(); err != nil {
		return nil, err
	}
	if input.WebhookURL != "" {
		if err := checkWebhook(identity(r.Context()).TenantID, input.WebhookURL, input.WebhookSecret); err != nil {
			return nil, err
		}
	}
	if input.Metric != current.Metric && !slices.Contains(alertMetrics, input.Metric) {
		return nil, invalid("Choose a supported alert metric")
	}
	if input.Email != nil {
		if err := a.checkAlertEmail(input.Email); err != nil {
			return nil, err
		}
		email = *input.Email
	}
	updated := alertRule{Email: email, ID: id, Name: input.Name, Metric: input.Metric, WindowMinutes: input.WindowMinutes, Condition: *input.Condition, Service: *input.Service, Query: *input.Query, Threshold: input.Threshold, Recovery: input.Recovery, CooldownMinutes: input.CooldownMinutes, Severity: input.Severity, WebhookURL: input.WebhookURL, WebhookSecret: input.WebhookSecret, Enabled: enabled != 0, CreatedAt: time.UnixMilli(createdAt).UTC()}
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		if input.Enabled != nil {
			updated.Enabled = *input.Enabled
		}
		if err := checkScopedRules(tx, tenant, id, updated); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE alert_rules SET last_error='',quiet_since=0,condition=?,service=?,query=?,name=?,metric=?,window_minutes=?,threshold=?,recovery=?,cooldown_minutes=?,severity=?,enabled=?,webhook_url=?,webhook_secret=?,email=? WHERE id=? AND tenant_id=?`, updated.Condition, updated.Service, updated.Query, updated.Name, updated.Metric, updated.WindowMinutes, updated.Threshold, updated.Recovery, updated.CooldownMinutes, updated.Severity, updated.Enabled, updated.WebhookURL, updated.WebhookSecret, updated.Email, id, tenant); err != nil {
			return conflict(err, "Alert rule")
		}
		return logAction(tx, identity(r.Context()), "alert_rule_update", id, updated.Name)
	})
	return updated.withoutAddress(), err
}

func (a *application) deleteAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	actor := identity(r.Context())
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		// Its events refer to it, so they go too. What was mailed stays until it
		// is pruned: it counts towards the daily limit.
		if _, err := tx.Exec("DELETE FROM alert_deliveries WHERE tenant_id=?1 AND event_id IN (SELECT id FROM alert_events WHERE tenant_id=?1 AND rule_id=?2)", actor.TenantID, id); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM alert_events WHERE tenant_id=? AND rule_id=?", actor.TenantID, id); err != nil {
			return err
		}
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

// evaluateAlert records a change of state and then calls the webhook. The lock
// is not held meanwhile. Mail is sent apart from this (sendAlertMails), so
// that a slow mail server never delays a webhook.
func (a *application) evaluateAlert(tenant, ruleID string, now time.Time) (string, int64, error) {
	if err := a.requireActiveTenant(principal{TenantID: tenant}); err != nil {
		return "", 0, err
	}
	state, value, event, err := a.recordAlert(tenant, ruleID, now)
	if err != nil || event == "" {
		return state, value, err
	}
	var endpoint, secret string
	if err := a.catalog.QueryRow("SELECT webhook_url,webhook_secret FROM alert_rules WHERE id=? AND tenant_id=?", ruleID, tenant).Scan(&endpoint, &secret); err != nil {
		return state, value, err
	}
	if endpoint != "" {
		// Delivery status is durable evidence. A transient webhook failure must
		// not turn a successfully recorded alert evaluation into an API failure.
		if err := a.deliverAlert(event, tenant, endpoint, secret, state, value, ruleID, now); err != nil {
			_ = logAction(a.catalog, principal{ID: "system", TenantID: tenant}, "alert_delivery_failed", event, err.Error())
			return state, value, nil
		}
		_ = logAction(a.catalog, principal{ID: "system", TenantID: tenant}, "alert_delivery_succeeded", event, "Webhook delivered")
	}
	return state, value, nil
}

// An alert is over once the value has been normal for this long, or for the
// cooldown if that is shorter. A value that goes back and forth around the
// limit is one alert, not a message each time.
const alertCalm = 10 * time.Minute

// recordAlert compares the metric with the rule. It returns an event only when
// the alert starts, is still on after the cooldown, or ends.
func (a *application) recordAlert(tenant, ruleID string, now time.Time) (state string, value int64, event string, err error) {
	var r alertRule
	if err := a.catalog.QueryRow(`SELECT metric,window_minutes,condition,service,query,threshold,recovery,cooldown_minutes,email,webhook_url,last_error FROM alert_rules WHERE id=? AND tenant_id=? AND enabled=1`, ruleID, tenant).
		Scan(&r.Metric, &r.WindowMinutes, &r.Condition, &r.Service, &r.Query, &r.Threshold, &r.Recovery, &r.CooldownMinutes, &r.Email, &r.WebhookURL, &r.LastError); err != nil {
		return "", 0, "", err
	}
	window := time.Duration(r.WindowMinutes) * time.Minute
	below := r.Condition == "below"
	if below && now.Sub(a.started) < min(window, alertSettling) {
		return "starting", 0, "", nil
	}
	if value, err = a.measureAlert(tenant, r, now.Add(-window), now); err != nil {
		var refused *apiError
		if errors.As(err, &refused) && refused.body.Code != "RATE_LIMIT" && refused.body.Code != r.LastError {
			_, failed := a.catalog.Exec("UPDATE alert_rules SET last_error=? WHERE id=? AND tenant_id=?", refused.body.Code, ruleID, tenant)
			err = errors.Join(err, failed)
		}
		return "", 0, "", err
	}
	if r.LastError != "" {
		if _, err := a.catalog.Exec("UPDATE alert_rules SET last_error='' WHERE id=? AND tenant_id=?", ruleID, tenant); err != nil {
			return "", 0, "", err
		}
	}
	a.alertMu.Lock()
	defer a.alertMu.Unlock()
	recovery, cooldown := r.Recovery, r.CooldownMinutes
	state = "ok"
	if value >= r.Threshold != below {
		state = "firing"
	} else if recovery > 0 && (below && value >= recovery || !below && value <= recovery) {
		state = "resolved"
	}
	var last, previous string
	var at, quiet int64
	if err := a.catalog.QueryRow("SELECT quiet_since FROM alert_rules WHERE id=? AND tenant_id=?", ruleID, tenant).Scan(&quiet); err != nil {
		return "", 0, "", err
	}
	quietFrom := func(since int64) error {
		if since == quiet {
			return nil
		}
		quiet = since
		_, err := a.catalog.Exec("UPDATE alert_rules SET quiet_since=? WHERE id=? AND tenant_id=?", since, ruleID, tenant)
		return err
	}
	if err := a.catalog.QueryRow(`SELECT id,state,occurred_at FROM alert_events WHERE tenant_id=? AND rule_id=? ORDER BY occurred_at DESC,id DESC LIMIT 1`, tenant, ruleID).Scan(&last, &previous, &at); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, "", err
	}
	switch {
	case state != "firing" && previous != "firing":
		return state, value, "", nil
	case state == "ok" && recovery > 0: // between the two limits: not over yet
		return previous, value, "", quietFrom(0)
	case state != "firing":
		if quiet == 0 {
			if err := quietFrom(now.UnixMilli()); err != nil {
				return "", 0, "", err
			}
		}
		if now.Sub(time.UnixMilli(quiet)) < min(alertCalm, time.Duration(cooldown)*time.Minute) {
			return previous, value, "", nil
		}
	case state == previous && now.Sub(time.UnixMilli(at)) < time.Duration(cooldown)*time.Minute:
		return state, value, "", quietFrom(0)
	}
	// Named after the event it follows, so that two evaluators who both saw that
	// one record a single successor, while a new incident is never a repeat.
	event = "alert_event_" + digest(fmt.Sprintf("%s|%s|%s|%s", tenant, ruleID, state, last))
	detail := fmt.Sprintf("%s=%d", r.Metric, value)
	recorded := false
	// What is to be delivered is kept with the event, so that a process that
	// stops here leaves it to the retries.
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		result, err := tx.Exec(`INSERT OR IGNORE INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,?,?,?,?)`, event, tenant, ruleID, state, value, now.UnixMilli(), detail)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil
		}
		recorded = true
		if _, err := tx.Exec("UPDATE alert_rules SET quiet_since=0 WHERE id=? AND tenant_id=?", ruleID, tenant); err != nil {
			return err
		}
		if r.WebhookURL != "" {
			if _, err := tx.Exec("INSERT OR IGNORE INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,?,0,'pending','',?)", event, tenant, now.UnixMilli()); err != nil {
				return err
			}
		}
		if r.Email && a.options.Mail.enabled() {
			if _, err := tx.Exec("INSERT OR IGNORE INTO alert_mails(event_id,tenant_id,updated_at) VALUES(?,?,?)", event, tenant, now.UnixMilli()); err != nil {
				return err
			}
		}
		return logAction(tx, principal{ID: "system", TenantID: tenant}, "alert_"+state, ruleID, detail+" event="+event)
	})
	if err != nil || !recorded {
		event = ""
	}
	return state, value, event, err
}

// measureAlert is the value a rule compares. Whole organisations are read from
// the counters; a service or keyword needs a search. That is not counted as one
// of the customer's queries.
func (a *application) measureAlert(tenant string, r alertRule, from, to time.Time) (value int64, err error) {
	if r.scoped() {
		in := searchRequest{From: from.UTC().Format(time.RFC3339Nano), To: to.UTC().Format(time.RFC3339Nano), Q: r.Query}
		if r.Service != "" {
			in.Services = []string{r.Service}
		}
		if r.Metric == errorLogs {
			in.Levels = []string{"ERROR", "FATAL"}
		}
		// One at a time, so that alerts never take every query slot.
		a.alertSearch.Lock()
		defer a.alertSearch.Unlock()
		return a.countLogs(asPrincipal(context.Background(), principal{ID: "system", TenantID: tenant}), in)
	}
	query, args := `SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id=? AND metric=? AND occurred_at>=?`, []any{tenant, r.Metric, from.UnixMilli()}
	if r.Metric == errorLogs {
		// Counted by the minute. The minute in progress would hide part of the
		// oldest one, so the latest complete ones are looked at as well.
		first := from.UnixMilli() / 60000
		query, args = `SELECT max(COALESCE(SUM(errors) FILTER (WHERE minute>?2),0),COALESCE(SUM(errors) FILTER (WHERE minute<?3),0)) FROM traffic
 WHERE tenant_id=?1 AND minute>=?2`, []any{tenant, first, to.UnixMilli() / 60000}
	}
	err = a.catalog.QueryRow(query, args...).Scan(&value)
	return value, err
}

// enabledAlerts lists what to evaluate. It finishes reading before returning:
// the catalog has one connection, so nothing else may use it meanwhile.
func (a *application) enabledAlerts() (map[string][]string, error) {
	rules := map[string][]string{}
	err := a.each(func(rows *sql.Rows) error {
		var tenant, rule string
		err := rows.Scan(&tenant, &rule)
		rules[tenant] = append(rules[tenant], rule)
		return err
	}, "SELECT r.tenant_id,r.id FROM alert_rules r JOIN tenants t ON t.id=r.tenant_id AND t.status='active' WHERE r.enabled=1 ORDER BY r.tenant_id,r.id")
	return rules, err
}

// alertWorker evaluates enabled rules independently of the control API. It is
// intentionally best-effort because the durable alert event is already scoped
// and deduplicated in SQLite, while a temporary storage or webhook failure can
// be retried on the next tick.
func (a *application) alertWorker(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var work sync.WaitGroup
	defer work.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_ = a.guard("alert round", func() error { a.alertRound(ctx, now.UTC(), &work); return nil })
		}
	}
}

// alertRound starts one evaluation for each organisation and does not wait: a
// webhook that answers slowly delays only the organisation that chose it.
func (a *application) alertRound(ctx context.Context, now time.Time, work *sync.WaitGroup) {
	start := func(key string, run func()) {
		if _, running := a.alertBusy.LoadOrStore(key, true); running {
			return
		}
		work.Go(func() {
			defer a.alertBusy.Delete(key)
			_ = a.guard("alerts "+key, func() error { run(); return nil })
		})
	}
	start("retries", func() { a.retryAlertDeliveries(ctx, now) })
	mail := func(tenant string) {
		start("mail:"+tenant, func() {
			if err := a.sendAlertMails(ctx, tenant, now); err != nil && ctx.Err() == nil {
				slog.Warn("alert mails not sent", "tenant", tenant, "error", err)
			}
		})
	}
	if waiting, err := a.alertMailTenants(now); err != nil {
		slog.Warn("alert mail query failed", "error", err)
	} else {
		for _, tenant := range waiting {
			mail(tenant)
		}
	}
	rules, err := a.enabledAlerts()
	if err != nil {
		slog.Warn("alert evaluation query failed", "error", err)
		return
	}
	for tenant, ids := range rules {
		start("tenant:"+tenant, func() {
			// The rules stay when a plan ends, but rest until it returns.
			if a.requireAlerts(tenant) != nil {
				return
			}
			for _, id := range ids {
				if ctx.Err() != nil {
					return
				}
				err := a.guard("alert rule", func() error {
					_, _, err := a.evaluateAlert(tenant, id, now)
					return err
				})
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					slog.Warn("alert evaluation failed", "tenant", tenant, "rule", id, "error", err)
				}
			}
			mail(tenant)
		})
	}
}

// A webhook gets three quick attempts per round. The rounds spread over about
// ten hours, so that an outage of the receiver does not lose the notification.
const (
	alertQuick    = 3
	alertAttempts = 7 * alertQuick
	alertRetryAge = day
)

// alertWait is the pause in milliseconds after the attempts so far.
const alertWait = `CASE WHEN d.attempts<6 THEN 60000 WHEN d.attempts<9 THEN 300000 WHEN d.attempts<12 THEN 900000
 WHEN d.attempts<15 THEN 3600000 WHEN d.attempts<18 THEN 10800000 ELSE 21600000 END`

// alertRetried holds for a delivery d of event e and rule r that is tried
// again. One that is older than what the receiver has already been told about
// the same rule is not, because it would look like the latest state. ?1 is the
// oldest event to retry, ?2 the number of attempts.
const alertRetried = `(d.status<>'delivered' AND d.attempts<?2 AND e.occurred_at>?1 AND r.enabled=1 AND r.webhook_url<>''
 AND NOT EXISTS(SELECT 1 FROM alert_events n JOIN alert_deliveries m ON m.event_id=n.id AND m.tenant_id=n.tenant_id
 WHERE n.tenant_id=e.tenant_id AND n.rule_id=e.rule_id AND n.occurred_at>e.occurred_at AND m.status='delivered'))`

func (a *application) retryAlertDeliveries(ctx context.Context, now time.Time) {
	rows, err := a.catalog.QueryContext(ctx, `SELECT d.event_id,d.tenant_id,e.rule_id,e.state,e.value,e.occurred_at,r.webhook_url,r.webhook_secret,d.attempts,d.updated_at
FROM alert_deliveries d JOIN alert_events e ON e.id=d.event_id AND e.tenant_id=d.tenant_id
JOIN alert_rules r ON r.id=e.rule_id AND r.tenant_id=e.tenant_id
JOIN tenants t ON t.id=r.tenant_id AND t.status='active'
WHERE `+alertRetried+` AND d.updated_at+`+alertWait+`<=?3 ORDER BY e.occurred_at LIMIT 50`, now.Add(-alertRetryAge).UnixMilli(), alertAttempts, now.UnixMilli())
	if err != nil {
		return
	}
	type retry struct {
		eventID, tenant, ruleID, state, endpoint, secret string
		value, occurred, attempts, updated               int64
	}
	var pending []retry
	for rows.Next() {
		var item retry
		if err := rows.Scan(&item.eventID, &item.tenant, &item.ruleID, &item.state, &item.value, &item.occurred, &item.endpoint, &item.secret, &item.attempts, &item.updated); err != nil {
			continue
		}
		pending = append(pending, item)
	}
	rows.Close()
	byTenant := map[string][]retry{}
	for _, item := range pending {
		byTenant[item.tenant] = append(byTenant[item.tenant], item)
	}
	var work sync.WaitGroup
	defer work.Wait()
	deliver := func(item retry) {
		claimed, err := a.catalog.Exec(`UPDATE alert_deliveries SET status='retrying',updated_at=?
WHERE event_id=? AND tenant_id=? AND attempts=? AND updated_at=? AND status<>'delivered'`, now.UnixMilli(), item.eventID, item.tenant, item.attempts, item.updated)
		if err != nil {
			return
		}
		if n, _ := claimed.RowsAffected(); n != 1 {
			return
		}
		_ = a.deliverAlertContext(ctx, item.eventID, item.tenant, item.endpoint, item.secret, item.state, item.value, item.ruleID, time.UnixMilli(item.occurred).UTC())
	}
	for _, items := range byTenant {
		work.Go(func() {
			for _, item := range items {
				_ = a.guard("alert delivery", func() error { deliver(item); return nil })
			}
		})
	}
}

func (a *application) deliverAlert(eventID, tenant, endpoint, secret, state string, value int64, ruleID string, occurred time.Time) error {
	return a.deliverAlertContext(context.Background(), eventID, tenant, endpoint, secret, state, value, ruleID, occurred)
}

func (a *application) deliverAlertContext(ctx context.Context, eventID, tenant, endpoint, secret, state string, value int64, ruleID string, occurred time.Time) error {
	var r alertRule
	_ = a.catalog.QueryRow("SELECT name,metric,condition,service,query,threshold,window_minutes FROM alert_rules WHERE id=? AND tenant_id=?", ruleID, tenant).
		Scan(&r.Name, &r.Metric, &r.Condition, &r.Service, &r.Query, &r.Threshold, &r.WindowMinutes)
	body, err := json.Marshal(map[string]any{"rule_name": r.Name, "metric": r.Metric, "condition": r.Condition, "service": r.Service, "query": r.Query, "threshold": r.Threshold, "window_minutes": r.WindowMinutes, "event_id": eventID, "tenant_id": tenant, "rule_id": ruleID, "state": state, "value": value, "occurred_at": occurred})
	if err != nil {
		return err
	}
	var organisation string
	_ = a.catalog.QueryRow("SELECT name FROM tenants WHERE id=?", tenant).Scan(&organisation)
	title, detail := r.message(organisation, state, value, occurred)
	text := strings.ReplaceAll(title+"\n"+detail, "\r\n", "\n")
	if a.options.PublicURL != "" {
		text += "\n" + a.consoleLink("alerts", tenant)
	}
	lastErr := errors.New("no attempts left")
	var priorAttempts int
	_ = a.catalog.QueryRow("SELECT attempts FROM alert_deliveries WHERE event_id=? AND tenant_id=?", eventID, tenant).Scan(&priorAttempts)
	start := priorAttempts + 1
	for attempt := start; attempt < start+alertQuick && attempt <= alertAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lastErr = a.postWebhook(ctx, tenant, endpoint, secret, body, text); lastErr == nil {
			_, _ = a.catalog.Exec(`INSERT OR REPLACE INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,?,?,?,?,?)`, eventID, tenant, attempt, "delivered", "", time.Now().UnixMilli())
			return nil
		}
		if attempt < start+alertQuick-1 && attempt < alertAttempts {
			timer := time.NewTimer(time.Duration(1<<(attempt-start)) * 25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	attempts := min(start+alertQuick-1, alertAttempts)
	_, _ = a.catalog.Exec(`INSERT OR REPLACE INTO alert_deliveries(event_id,tenant_id,attempts,status,last_error,updated_at) VALUES(?,?,?,?,?,?)`, eventID, tenant, attempts, "failed", lastErr.Error(), time.Now().UnixMilli())
	return fmt.Errorf("alert webhook delivery failed: %w", lastErr)
}

// postWebhook makes one attempt. Its error is fit to show to the tenant.
func (a *application) postWebhook(ctx context.Context, tenant, endpoint, secret string, body []byte, text string) error {
	req, err := webhookRequest(ctx, endpoint, secret, body, text, time.Now())
	if err != nil {
		return err
	}
	client := a.alertClient
	if !ownTenant(tenant) {
		client = a.publicAlertClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if !ownTenant(tenant) {
			// Connection errors name resolved addresses; tenants see none of that.
			return errors.New("webhook could not be reached")
		}
		// The address itself can be a secret; the error around it repeats it.
		var failed *url.Error
		if errors.As(err, &failed) {
			return failed.Err
		}
		return err
	}
	defer resp.Body.Close()
	return webhookRefusal(req, resp)
}

// alertEvaluations is how often an organisation may check rules by hand in a minute.
const alertEvaluations = 6

// alertTestMails is how many test messages an organisation may mail in a day.
const alertTestMails = 30

// testAlertRule sends a message marked as a test to the address of a rule and,
// if it notifies by mail, to the person who asks: that shows that mail works
// without bothering the others. It makes no alert.
func (a *application) testAlertRule(_ http.ResponseWriter, r *http.Request) (any, error) {
	p, id := identity(r.Context()), r.PathValue("id")
	tenant := tenantOrDefault(p.TenantID)
	if err := a.requireAlerts(tenant); err != nil {
		return nil, err
	}
	var name, metric, endpoint, secret string
	var byMail bool
	if err := a.catalog.QueryRow("SELECT name,metric,webhook_url,webhook_secret,email FROM alert_rules WHERE id=? AND tenant_id=?", id, tenant).Scan(&name, &metric, &endpoint, &secret, &byMail); err != nil {
		return nil, err
	}
	byMail = byMail && a.options.Mail.enabled()
	if endpoint == "" && !byMail {
		return nil, invalid("This rule has no notification address")
	}
	to := ""
	if byMail {
		var err error
		if to, err = a.accountEmail(p.ID); err != nil {
			return nil, err
		}
		if to == "" && endpoint == "" {
			return nil, failure(409, "NO_EMAIL", "Your account has no email address to send a test to", "Sign in with an account that has one.")
		}
	}
	if err := a.limiters.check("alert-test:"+tenant, 6); err != nil {
		return nil, err
	}
	if to != "" {
		var sent int
		if err := a.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE tenant_id=? AND action='alert_rule_test' AND ts>?", tenant, time.Now().Add(-day).UnixMilli()).Scan(&sent); err != nil {
			return nil, err
		}
		if sent >= alertTestMails {
			return nil, failure(429, "ALERT_TEST_LIMIT", "Too many test messages today", "Retry tomorrow.")
		}
	}
	text := "告警规则「" + name + "」的通知会发到这里。现在没有发生告警。"
	out, detail := map[string]any{"delivered": true}, []string{}
	if endpoint != "" {
		body, err := json.Marshal(map[string]any{"test": true, "state": "test", "rule_name": name, "metric": metric, "event_id": newID("alert_test"), "tenant_id": tenant, "rule_id": id, "occurred_at": time.Now().UTC()})
		if err != nil {
			return nil, err
		}
		if err := a.postWebhook(r.Context(), tenant, endpoint, secret, body, "Cairn 测试消息\n"+text); err != nil {
			out["delivered"], out["error"] = false, err.Error()
			detail = append(detail, "Not delivered: "+err.Error())
		} else {
			detail = append(detail, "Delivered")
		}
	}
	if to != "" {
		out["mailed_to"] = to
		if linkLike.MatchString(name) {
			text = "告警规则的通知会发到所有者和管理员的邮箱。现在没有发生告警。"
		} else {
			text = "告警规则「" + name + "」的通知会发到所有者和管理员的邮箱。现在没有发生告警。"
		}
		if err := a.options.Mail.send(to, "Cairn 测试消息", text+"\r\n\r\n查看告警：\r\n"+a.consoleLink("alerts", tenant)+"\r\n\r\n你收到这封邮件是因为你在控制台点了「测试通知」。\r\n"); err != nil {
			slog.Warn("test mail not sent", "tenant", tenant, "error", err)
			out["delivered"], out["mail_failed"] = false, true
			detail = append(detail, "Mail failed")
		} else {
			detail = append(detail, "Mailed")
		}
	}
	return out, logAction(a.catalog, p, "alert_rule_test", id, strings.Join(detail, ", "))
}

func (a *application) alertEvents(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query(`SELECT e.id,e.rule_id,e.state,e.value,e.occurred_at,e.detail,CASE WHEN d.status IN ('failed','retrying') THEN CASE WHEN `+alertRetried+` THEN 'retrying' ELSE 'failed' END ELSE COALESCE(d.status,'') END,COALESCE(d.attempts,0),COALESCE(d.last_error,''),CASE WHEN m.status='failed' AND m.messages>0 THEN 'partial' ELSE COALESCE(m.status,'') END,COALESCE(r.name,''),COALESCE(r.metric,'') FROM alert_events e LEFT JOIN alert_mails m ON m.event_id=e.id AND m.tenant_id=e.tenant_id LEFT JOIN alert_rules r ON r.id=e.rule_id AND r.tenant_id=e.tenant_id LEFT JOIN alert_deliveries d ON d.event_id=e.id AND d.tenant_id=e.tenant_id WHERE e.tenant_id=?3 ORDER BY e.occurred_at DESC,e.id DESC LIMIT 200`, time.Now().Add(-alertRetryAge).UnixMilli(), alertAttempts, identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertEvent{}
	for rows.Next() {
		var e alertEvent
		var ms int64
		if err := rows.Scan(&e.ID, &e.RuleID, &e.State, &e.Value, &ms, &e.Detail, &e.DeliveryStatus, &e.DeliveryAttempts, &e.DeliveryError, &e.MailStatus, &e.RuleName, &e.Metric); err != nil {
			return nil, err
		}
		e.OccurredAt = time.UnixMilli(ms).UTC()
		out = append(out, e)
	}
	return map[string]any{"items": out}, rows.Err()
}

// evaluateAlertHTTP checks a rule at once. All organisations share the search
// for rules, so each has one evaluation at a time, this or its regular round,
// and only a few by hand.
func (a *application) evaluateAlertHTTP(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant := tenantOrDefault(identity(r.Context()).TenantID)
	if err := a.requireAlerts(tenant); err != nil {
		return nil, err
	}
	if err := a.limiters.check("alert-evaluate:"+tenant, alertEvaluations); err != nil {
		return nil, err
	}
	if _, running := a.alertBusy.LoadOrStore("tenant:"+tenant, true); running {
		return nil, limited()
	}
	defer a.alertBusy.Delete("tenant:" + tenant)
	state, value, err := a.evaluateAlert(tenant, r.PathValue("id"), time.Now().UTC())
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
