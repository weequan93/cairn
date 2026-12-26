package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Alert mail goes to the owners and administrators of the organisation, so an
// alert can never be used to write to a stranger. Each event has one row in
// alert_mails, which holds the attempts and what they came to.
const (
	alertMailsPerDay   = 200 // messages of one organisation in 24 hours
	alertMailsPerRule  = 100 // after which one rule leaves the rest to the others
	alertMailAttempts  = 5
	alertMailRetry     = 2 * time.Minute
	alertMailWindow    = 24 * time.Hour
	alertMailTimeLimit = time.Minute // for all recipients; shorter than alertMailRetry
)

var alertMetricNames = map[string][2]string{
	errorLogs: {"错误日志条数", "条"}, "ingest_events": {"写入条数", "条"}, "ingest_bytes": {"写入量", "MB"}, "query_calls": {"查询次数", "次"},
}

func alertAmount(metric string, value int64) string {
	if metric == "ingest_bytes" {
		return strconv.FormatFloat(float64(value)/1e6, 'f', -1, 64) + " MB"
	}
	return strconv.FormatInt(value, 10) + " " + alertMetricNames[metric][1]
}

// consoleLink names the organisation, because whoever opens it may be in several.
func (a *application) consoleLink(page, tenant string) string {
	return a.options.PublicURL + "/console/" + page + ".html?org=" + url.QueryEscape(tenant)
}

func (r alertRule) message(organisation, state string, value int64, at time.Time) (subject, text string) {
	name := "告警规则"
	if !linkLike.MatchString(r.Name) {
		name = r.Name
	}
	subject, text = "Cairn 告警："+name, "「"+name+"」已触发。"
	if state != "firing" {
		subject, text = "Cairn 告警恢复："+name, "「"+name+"」已恢复。"
	}
	if !linkLike.MatchString(organisation) {
		text = "组织「" + organisation + "」：" + text
	}
	scope := ""
	if r.Service != "" && !linkLike.MatchString(r.Service) {
		scope += "\r\n服务：" + r.Service
	}
	if r.Query != "" && !linkLike.MatchString(r.Query) {
		scope += "\r\n包含关键词：" + r.Query
	}
	limit := "达到 "
	if r.Condition == "below" {
		limit = "低于 "
	}
	return subject, text + scope + fmt.Sprintf("\r\n\r\n最近 %d 分钟的%s：%s（告警条件：%s%s）\r\n时间：%s UTC", r.WindowMinutes,
		alertMetricNames[r.Metric][0], alertAmount(r.Metric, value), limit, alertAmount(r.Metric, r.Threshold), at.UTC().Format("2006-01-02 15:04:05"))
}

// mailAlert sends the mail of one event. Claiming the row first keeps two
// workers from sending it twice, and each recipient is noted once served.
func (a *application) mailAlert(ctx context.Context, tenant, event string, now time.Time) error {
	claimed, err := a.catalog.Exec(`UPDATE alert_mails SET status='sending',attempts=attempts+1,updated_at=?1
 WHERE event_id=?2 AND tenant_id=?3 AND attempts<?4 AND (status='pending' OR status IN ('failed','sending') AND updated_at<=?5)`,
		now.UnixMilli(), event, tenant, alertMailAttempts, now.Add(-alertMailRetry).UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := claimed.RowsAffected(); n != 1 {
		return nil
	}
	var rule alertRule
	var organisation, state, delivered string
	var value, at, used, byRule int64
	if err := a.catalog.QueryRow(`SELECT r.name,r.metric,r.window_minutes,r.threshold,r.condition,r.service,r.query,m.sent_to,t.name,e.state,e.value,e.occurred_at,
 (SELECT COALESCE(sum(messages),0) FROM alert_mails WHERE tenant_id=?2 AND updated_at>?3),
 (SELECT COALESCE(sum(o.messages),0) FROM alert_mails o JOIN alert_events oe ON oe.id=o.event_id WHERE o.tenant_id=?2 AND o.updated_at>?3 AND oe.rule_id=e.rule_id AND o.event_id<>e.id)
 FROM alert_events e JOIN alert_mails m ON m.event_id=e.id JOIN alert_rules r ON r.id=e.rule_id AND r.tenant_id=e.tenant_id JOIN tenants t ON t.id=e.tenant_id
 WHERE e.id=?1 AND e.tenant_id=?2`, event, tenant, now.Add(-24*time.Hour).UnixMilli()).
		Scan(&rule.Name, &rule.Metric, &rule.WindowMinutes, &rule.Threshold, &rule.Condition, &rule.Service, &rule.Query, &delivered, &organisation, &state, &value, &at, &used, &byRule); err != nil {
		return err
	}
	// By account, not address: who already has this message on an earlier attempt.
	var done []string
	if err := json.Unmarshal([]byte(delivered), &done); err != nil {
		return err
	}
	type recipient struct{ subject, email string }
	var recipients []recipient
	if err := a.each(func(rows *sql.Rows) error {
		var r recipient
		err := rows.Scan(&r.subject, &r.email)
		recipients = append(recipients, r)
		return err
	}, `SELECT min(u.subject),u.email FROM tenant_memberships m JOIN users u ON u.subject=m.subject AND u.email<>''
 WHERE m.tenant_id=? AND m.role IN ('owner','admin') AND `+notBanned+` GROUP BY u.email ORDER BY u.email`, tenant); err != nil {
		return err
	}
	subject, text := rule.message(organisation, state, value, time.UnixMilli(at))
	text += "\r\n\r\n查看告警：\r\n" + a.consoleLink("alerts", tenant) + "\r\n\r\n你收到这封邮件是因为你是该组织的所有者或管理员。可以在规则中关闭邮件通知。\r\n"
	started, sent, status := time.Now(), int64(0), "sent"
	if len(recipients) == 0 {
		status = "no_recipient"
	}
	for _, to := range recipients {
		if slices.Contains(done, to.subject) {
			continue
		}
		if used+sent >= alertMailsPerDay || byRule >= alertMailsPerRule {
			status = "limited"
			break
		}
		if ctx.Err() != nil || time.Since(started) > alertMailTimeLimit {
			status = "failed"
			break
		}
		if err := a.options.Mail.send(to.email, subject, text); err != nil {
			slog.Warn("alert mail not sent", "tenant", tenant, "event", event, "error", err)
			status = "failed" // the others still get theirs now
			continue
		}
		sent++
		done = append(done, to.subject)
		// At once, so that a stopped process does not send it again.
		if _, err := a.catalog.Exec("UPDATE alert_mails SET messages=messages+1,sent_to=? WHERE event_id=? AND tenant_id=?", asText(done), event, tenant); err != nil {
			return err
		}
	}
	_, err = a.catalog.Exec("UPDATE alert_mails SET status=? WHERE event_id=? AND tenant_id=?", status, event, tenant)
	return err
}

const waitingAlertMails = ` FROM alert_mails m JOIN alert_events e ON e.id=m.event_id AND e.occurred_at>?
 JOIN alert_rules r ON r.id=e.rule_id AND r.enabled=1 AND r.email=1 JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
 WHERE (m.status='pending' OR m.status IN ('failed','sending') AND m.updated_at<=?) AND m.attempts<?`

// alertMailTenants lists the organisations with mail that is due.
func (a *application) alertMailTenants(now time.Time) ([]string, error) {
	if !a.options.Mail.enabled() {
		return nil, nil
	}
	var tenants []string
	err := a.each(func(rows *sql.Rows) error {
		var tenant string
		err := rows.Scan(&tenant)
		tenants = append(tenants, tenant)
		return err
	}, "SELECT DISTINCT m.tenant_id"+waitingAlertMails, now.Add(-alertMailWindow).UnixMilli(), now.Add(-alertMailRetry).UnixMilli(), alertMailAttempts)
	return tenants, err
}

// sendAlertMails sends what is new and what an earlier attempt or a stopped
// process left.
func (a *application) sendAlertMails(ctx context.Context, tenant string, now time.Time) error {
	if !a.options.Mail.enabled() || a.requireAlerts(tenant) != nil {
		return nil
	}
	var events []string
	if err := a.each(func(rows *sql.Rows) error {
		var event string
		err := rows.Scan(&event)
		events = append(events, event)
		return err
	}, "SELECT m.event_id"+waitingAlertMails+" AND m.tenant_id=? ORDER BY m.updated_at LIMIT 50", now.Add(-alertMailWindow).UnixMilli(), now.Add(-alertMailRetry).UnixMilli(), alertMailAttempts, tenant); err != nil {
		return err
	}
	started := time.Now()
	for _, event := range events {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := a.mailAlert(ctx, tenant, event, now.Add(time.Since(started))); err != nil {
			return err
		}
	}
	return nil
}
