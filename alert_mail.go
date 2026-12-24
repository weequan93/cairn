package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

// Alert mail goes to the owners and administrators of the organisation, so an
// alert can never be used to write to a stranger. Each event has one row in
// alert_mails, which holds the attempts and what they came to.
const (
	alertMailsPerDay   = 200 // messages of one organisation in 24 hours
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
	return subject, text + fmt.Sprintf("\r\n\r\n最近 %d 分钟的%s：%s（告警条件：达到 %s）\r\n时间：%s UTC", r.WindowMinutes,
		alertMetricNames[r.Metric][0], alertAmount(r.Metric, value), alertAmount(r.Metric, r.Threshold), at.UTC().Format("2006-01-02 15:04:05"))
}

// mailAlert sends the mail of one event. Claiming the row first keeps two
// workers from sending it twice.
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
	var organisation, state string
	var value, at, used int64
	if err := a.catalog.QueryRow(`SELECT r.name,r.metric,r.window_minutes,r.threshold,t.name,e.state,e.value,e.occurred_at,
 (SELECT COALESCE(sum(messages),0) FROM alert_mails WHERE tenant_id=?2 AND updated_at>?3)
 FROM alert_events e JOIN alert_rules r ON r.id=e.rule_id AND r.tenant_id=e.tenant_id JOIN tenants t ON t.id=e.tenant_id
 WHERE e.id=?1 AND e.tenant_id=?2`, event, tenant, now.Add(-24*time.Hour).UnixMilli()).
		Scan(&rule.Name, &rule.Metric, &rule.WindowMinutes, &rule.Threshold, &organisation, &state, &value, &at, &used); err != nil {
		return err
	}
	var recipients []string
	if err := a.each(func(rows *sql.Rows) error {
		var email string
		err := rows.Scan(&email)
		recipients = append(recipients, email)
		return err
	}, `SELECT DISTINCT u.email FROM tenant_memberships m JOIN users u ON u.subject=m.subject AND u.email<>''
 WHERE m.tenant_id=? AND m.role IN ('owner','admin') ORDER BY u.email`, tenant); err != nil {
		return err
	}
	subject, text := rule.message(organisation, state, value, time.UnixMilli(at))
	text += "\r\n\r\n查看告警：\r\n" + a.options.PublicURL + "/console/alerts.html\r\n\r\n你收到这封邮件是因为你是该组织的所有者或管理员。可以在规则中关闭邮件通知。\r\n"
	started, sent, status := time.Now(), int64(0), "failed"
	if len(recipients) == 0 {
		status = "no_recipient"
	}
	for _, to := range recipients {
		if used+sent >= alertMailsPerDay {
			if sent == 0 {
				status = "limited"
			}
			break
		}
		if ctx.Err() != nil || time.Since(started) > alertMailTimeLimit {
			break
		}
		if err := a.options.Mail.send(to, subject, text); err != nil {
			slog.Warn("alert mail not sent", "tenant", tenant, "event", event, "error", err)
			continue
		}
		sent++
		status = "sent"
	}
	_, err = a.catalog.Exec("UPDATE alert_mails SET status=?,messages=messages+? WHERE event_id=? AND tenant_id=?", status, sent, event, tenant)
	return err
}

// retryAlertMails sends what an earlier attempt or a stopped process left.
func (a *application) retryAlertMails(ctx context.Context, now time.Time) error {
	if !a.options.Mail.enabled() {
		return nil
	}
	type mail struct{ tenant, event string }
	var waiting []mail
	if err := a.each(func(rows *sql.Rows) error {
		var m mail
		err := rows.Scan(&m.tenant, &m.event)
		waiting = append(waiting, m)
		return err
	}, `SELECT m.tenant_id,m.event_id FROM alert_mails m JOIN alert_events e ON e.id=m.event_id AND e.occurred_at>?
 JOIN alert_rules r ON r.id=e.rule_id AND r.enabled=1 AND r.email=1 JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
 WHERE m.status IN ('pending','failed','sending') AND m.attempts<? AND m.updated_at<=? ORDER BY m.updated_at LIMIT 50`,
		now.Add(-alertMailWindow).UnixMilli(), alertMailAttempts, now.Add(-alertMailRetry).UnixMilli()); err != nil {
		return err
	}
	for _, m := range waiting {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := a.mailAlert(ctx, m.tenant, m.event, now); err != nil {
			return err
		}
	}
	return nil
}
