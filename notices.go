package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// Notices tell an organisation that a limit or a payment needs attention before
// something stops or is deleted: as a banner on every console page and once by mail to the
// owners. The period keeps them apart: a new month, a higher limit or another
// failed payment is a new notice.

type notice struct {
	Kind    string     `json:"kind"`
	Percent int64      `json:"percent,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
	// Days are all that is kept from Until on.
	Days  int        `json:"days,omitempty"`
	Until *time.Time `json:"until,omitempty"`
	// KeyID and Name are the write key that stops working at Until.
	KeyID  string `json:"key_id,omitempty"`
	Name   string `json:"name,omitempty"`
	period string
}

const (
	noticeInterval = 5 * time.Minute
	// A notice that could not be mailed for this long is out of date.
	noticeMailWindow = 24 * time.Hour
	keyNoticeAhead   = 7 * day
	keyRetireAhead   = 3 * day
	maxKeyNotices    = 5
	// An address that refuses mail must not be tried all day: that harms the
	// standing of the sender. The wait triples each time: 5 minutes to 7 hours.
	noticeMailAttempts = 6
	noticeMailRetry    = 5 * time.Minute
)

// mailWait is how long to wait after the given number of failed attempts.
func mailWait(first time.Duration, factor int, attempts int, most time.Duration) time.Duration {
	for ; attempts > 1 && first < most; attempts-- {
		first *= time.Duration(factor)
	}
	return min(first, most)
}

// expiringKeys are the write keys in use that stop working soon. A key made for
// less than a week is meant to be short; one that replaced another keeps the
// expiry of that one, so its own age says nothing. A key that was replaced counts
// once it is still used in the second half of its grace period, or its last days.
func (s *store) expiringKeys(tenant string, now time.Time) ([]notice, error) {
	rows, err := s.catalog.Query(`SELECT 'key_expiring',id,name,expires_at at FROM api_keys WHERE tenant_id=?1 AND type='write' AND revoked_at=0 AND grace_until=0
 AND expires_at>?2 AND expires_at<=?3 AND last_used_at>=?4 AND (created_at<=?4 OR rotated_from<>'')
 UNION ALL SELECT 'key_retiring',k.id,k.name,k.grace_until FROM api_keys k JOIN api_keys n ON n.tenant_id=k.tenant_id AND n.rotated_from=k.id
 WHERE k.tenant_id=?1 AND k.type='write' AND k.revoked_at=0 AND k.grace_until>?2
 AND k.last_used_at>=k.grace_until-min((k.grace_until-n.created_at)/2,?6) ORDER BY at,id LIMIT ?5`,
		tenant, now.UnixMilli(), now.Add(keyNoticeAhead).UnixMilli(), now.Add(-keyNoticeAhead).UnixMilli(), maxKeyNotices, keyRetireAhead.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []notice
	for rows.Next() {
		var n notice
		var expires int64
		if err := rows.Scan(&n.Kind, &n.KeyID, &n.Name, &expires); err != nil {
			return nil, err
		}
		n.Until, n.period = timestamp(expires), n.KeyID
		out = append(out, n)
	}
	return out, rows.Err()
}

func limitPeriod(now time.Time, limit int64) string {
	return usageMonth(now) + "/" + strconv.FormatInt(limit, 10)
}

func (s *store) recordNotice(tenant, kind, period string, now time.Time) error {
	_, err := s.catalog.Exec("INSERT OR IGNORE INTO notices(tenant_id,kind,period,created_at) VALUES(?,?,?,?)", tenant, kind, period, now.UnixMilli())
	return err
}

// noteLimitReached remembers a refusal. Usage alone does not show it: the batch
// that would pass the limit is refused, so the total stays below.
func (s *store) noteLimitReached(tenant, metric string, limit int64) {
	now := time.Now()
	if err := s.recordNotice(tenant, metric+"_full", limitPeriod(now, limit), now); err != nil {
		slog.Error("limit notice not recorded", "tenant", tenant, "error", err)
	}
}

// timesAhead is further than clocks usually differ. Such logs mostly have local
// times without a zone, which count as UTC, and no recent range shows them.
const timesAhead = 30 * time.Minute

// noteTimesAhead remembers the days with such logs, so that the notice goes
// away once they stop.
func (s *store) noteTimesAhead(tenant string, now time.Time) {
	tenant = tenantOrDefault(tenant)
	today := now.UTC().Format(time.DateOnly)
	if noted, _ := s.ahead.Load(tenant); noted == today {
		return
	}
	if err := s.recordNotice(tenant, "times_ahead_day", today, now); err != nil {
		slog.Error("notice of times ahead not recorded", "tenant", tenant, "error", err)
		return
	}
	s.ahead.Store(tenant, today)
}

func (s *store) notices(tenant string, now time.Time) ([]notice, error) {
	out := []notice{}
	sub, planned, err := loadSubscription(s.catalog, tenant)
	if err != nil {
		return nil, err
	}
	if overdue := sub.overdue(now); planned && overdue > 0 {
		kind := "payment_failed"
		if overdue >= pastDueExpire {
			kind = "payment_lapsed"
		} else if sub.writesPaused(now) {
			kind = "payment_writes_paused"
		}
		out = append(out, notice{Kind: kind, Since: timestamp(sub.PastDueSince), period: strconv.FormatInt(sub.PastDueSince, 10)})
	}
	if kept := sub.effective(now).RetentionDays; planned && sub.KeepUntil > now.UnixMilli() && sub.KeepDays > kept {
		own, _, err := s.retentionFor(tenant)
		if err != nil {
			return nil, err
		}
		// Nothing is lost when the organisation had chosen to keep less anyway.
		if max(own.Default, slices.Max(append(slices.Collect(maps.Values(own.Overrides)), 0))) > kept {
			out = append(out, notice{Kind: "retention_shorter", Days: kept, Until: timestamp(sub.KeepUntil), period: strconv.FormatInt(sub.KeepUntil, 10)})
		}
	}
	keys, err := s.expiringKeys(tenant, now)
	if err != nil {
		return nil, err
	}
	out = append(out, keys...)
	var crowded bool
	if err := s.catalog.QueryRow("SELECT count(*)>0 FROM notices WHERE tenant_id=? AND kind='services_full' AND period=?", tenant, usageMonth(now)).Scan(&crowded); err != nil {
		return nil, err
	}
	if crowded {
		out = append(out, notice{Kind: "services_full", period: usageMonth(now)})
	}
	var ahead bool
	if err := s.catalog.QueryRow("SELECT count(*)>0 FROM notices WHERE tenant_id=? AND kind='times_ahead_day' AND created_at>?", tenant, now.Add(-day).UnixMilli()).Scan(&ahead); err != nil {
		return nil, err
	}
	if ahead {
		out = append(out, notice{Kind: "times_ahead", period: usageMonth(now)})
	}
	q, err := s.quotaFor(tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	used, err := s.monthUsage(tenant, usageMonth(now))
	if err != nil {
		return nil, err
	}
	for _, m := range []struct {
		name              string
		used, limit, soft int64
	}{
		{"bytes", used["ingest_bytes"], q.BytesMonthly, q.BytesSoftPercent},
		{"events", used["ingest_events"], q.EventsMonthly, q.EventsSoftPercent},
		{"queries", used["query_calls"], q.QueriesMonthly, q.QueriesSoftPercent},
	} {
		if m.limit <= 0 || float64(m.used) < float64(m.limit)*float64(m.soft)/100 {
			continue
		}
		n := notice{Kind: m.name + "_near", Percent: int64(float64(m.used) / float64(m.limit) * 100), period: limitPeriod(now, m.limit)}
		full := m.used >= m.limit
		if !full {
			if err := s.catalog.QueryRow("SELECT count(*)>0 FROM notices WHERE tenant_id=? AND kind=? AND period=?", tenant, m.name+"_full", n.period).Scan(&full); err != nil {
				return nil, err
			}
		}
		if full {
			n.Kind = m.name + "_full"
		}
		out = append(out, n)
	}
	return out, nil
}

func (a *application) currentNotices(_ http.ResponseWriter, r *http.Request) (any, error) {
	items, err := a.notices(tenantOrDefault(identity(r.Context()).TenantID), time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

// mailNotices finds what is new and mails it. It is safe to run again: a notice
// is mailed until every owner has it, once each, or the attempts are used up.
func (a *application) mailNotices(ctx context.Context, now time.Time) error {
	if !a.options.Mail.enabled() {
		return nil
	}
	var tenants []string
	err := a.each(func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		tenants = append(tenants, id)
		return err
	}, `SELECT t.id FROM tenants t WHERE t.status='active' AND EXISTS
 (SELECT 1 FROM tenant_memberships m JOIN users u ON u.subject=m.subject AND u.email<>'' WHERE m.tenant_id=t.id AND m.role='owner')`)
	if err != nil {
		return err
	}
	var failed error
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		items, err := a.notices(tenant, now)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		for _, n := range items {
			if err := a.mailNotice(tenant, n, now); err != nil {
				failed = errors.Join(failed, err)
			}
		}
	}
	return failed
}

func (a *application) mailNotice(tenant string, n notice, now time.Time) error {
	if err := a.recordNotice(tenant, n.Kind, n.period, now); err != nil {
		return err
	}
	var created, mailed, next int64
	var attempts int
	var name, reached string
	if err := a.catalog.QueryRow(`SELECT n.created_at,n.mailed_at,n.mail_at,n.attempts,n.told,t.name FROM notices n JOIN tenants t ON t.id=n.tenant_id
 WHERE n.tenant_id=? AND n.kind=? AND n.period=?`, tenant, n.Kind, n.period).Scan(&created, &mailed, &next, &attempts, &reached, &name); err != nil {
		return err
	}
	if mailed != 0 || attempts >= noticeMailAttempts || now.UnixMilli() < next || now.Sub(time.UnixMilli(created)) > noticeMailWindow {
		return nil
	}
	var told []string
	if err := json.Unmarshal([]byte(reached), &told); err != nil {
		return err
	}
	owners, err := a.ownerMails(tenant)
	if err != nil {
		return err
	}
	subject, text := n.message(now)
	if !linkLike.MatchString(name) {
		text = "组织「" + name + "」：" + text
	}
	about, page := "查看用量和套餐：", "plan"
	if n.KeyID != "" {
		about, page = "查看密钥：", "keys"
	}
	if n.Kind == "services_full" {
		about, page = "查看日志：", "logs"
	}
	if n.Kind == "times_ahead" {
		about, page = "查看数据源：", "sources"
	}
	text += "\r\n\r\n" + about + "\r\n" + a.consoleLink(page, tenant) + "\r\n\r\n你收到这封邮件是因为你是该组织的所有者。\r\n"
	left := 0
	for _, to := range owners {
		if slices.Contains(told, to.subject) {
			continue
		}
		if err := a.options.Mail.send(to.email, subject, text); err != nil {
			slog.Warn("notice mail not sent", "tenant", tenant, "kind", n.Kind, "error", err)
			left++
			continue
		}
		told = append(told, to.subject)
		// At once, so that a stopped process does not send it again.
		if _, err := a.catalog.Exec("UPDATE notices SET told=? WHERE tenant_id=? AND kind=? AND period=?", asText(told), tenant, n.Kind, n.period); err != nil {
			return err
		}
	}
	if left > 0 {
		_, err = a.catalog.Exec("UPDATE notices SET attempts=attempts+1,mail_at=? WHERE tenant_id=? AND kind=? AND period=?",
			now.Add(mailWait(noticeMailRetry, 3, attempts+1, noticeMailWindow)).UnixMilli(), tenant, n.Kind, n.period)
		return err
	}
	if len(told) == 0 {
		return nil // nobody to tell yet
	}
	_, err = a.catalog.Exec("UPDATE notices SET mailed_at=? WHERE tenant_id=? AND kind=? AND period=?", now.UnixMilli(), tenant, n.Kind, n.period)
	return err
}

func (n notice) message(now time.Time) (subject, text string) {
	next := time.Date(now.UTC().Year(), now.UTC().Month()+1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	switch n.Kind {
	case "payment_failed":
		return "Cairn 扣款失败", "订阅扣款没有成功。请更新付款方式；逾期 7 天会暂停写入新日志，逾期 30 天按免费套餐的限额执行。"
	case "payment_writes_paused":
		return "Cairn 已暂停写入新日志", "扣款已逾期 7 天，新日志会被拒绝，已有数据仍可查询和导出。更新付款方式并扣款成功后恢复写入。"
	case "payment_lapsed":
		return "Cairn 已改用免费套餐限额", "扣款已逾期 30 天，现在按免费套餐的限额执行。超出免费留存期的日志会在 7 天后删除，请尽快更新付款方式或导出数据。"
	case "retention_shorter":
		return "Cairn 将删除超出留存期的日志", fmt.Sprintf("套餐变更后，日志只保留 %d 天。更早的日志会在 %s（UTC）之后删除，无法找回。需要保留时，请在此之前由所有者导出数据，或升级套餐。", n.Days, n.Until.UTC().Format("2006-01-02 15:04"))
	case "key_expiring":
		what := "一个写入密钥"
		if !linkLike.MatchString(n.Name) {
			what = "写入密钥「" + n.Name + "」"
		}
		return "Cairn 写入密钥即将到期", what + "将在 " + n.Until.UTC().Format("2006-01-02 15:04") + "（UTC）到期，之后用它发送的日志会被拒绝。请在此之前创建新的写入密钥，并更换到采集端。轮换不会延长到期时间。"
	case "key_retiring":
		what := "一个已轮换的旧写入密钥"
		if !linkLike.MatchString(n.Name) {
			what = "已轮换的旧写入密钥「" + n.Name + "」"
		}
		return "Cairn 旧写入密钥即将停用", what + "仍在使用，将在 " + n.Until.UTC().Format("2006-01-02 15:04") + "（UTC）停用，之后用它发送的日志会被拒绝。请在此之前把采集端换成轮换时得到的新密钥。"
	case "services_full":
		return "Cairn 服务名数量已达上限", fmt.Sprintf("一个组织最多有 %d 个服务名。超出后，新服务名的日志仍会保存，但归入服务「%s」，原名在属性 service_raw 中。常见原因是把请求 ID 或主机名当成了服务名，请检查采集端的设置。", maxServices, otherServices)
	case "times_ahead":
		return "Cairn 收到时间在未来的日志", "部分日志的时间比现在晚半小时以上，按「最近」的时间范围搜索时看不到。常见原因是日志时间没有写时区，被当成了 UTC。请在数据源中设置默认时区，或让日志时间带上时区，并检查发送端的时钟。修改只影响之后写入的日志。"
	case "bytes_full", "events_full":
		return "Cairn 本月写入额度已用完", "本月写入额度已用完，新日志会被拒绝，已有数据仍可查询。额度在 " + next + "（UTC）恢复，也可以升级套餐。"
	case "queries_full":
		return "Cairn 本月查询次数已用完", "本月查询次数已用完，检索和 AI 查询会被拒绝，日志写入不受影响。额度在 " + next + "（UTC）恢复，也可以升级套餐。"
	case "queries_near":
		return "Cairn 本月查询次数即将用完", fmt.Sprintf("本月查询次数已使用 %d%%。用完后检索和 AI 查询会被拒绝，日志写入不受影响。", n.Percent)
	}
	return "Cairn 本月写入额度即将用完", fmt.Sprintf("本月写入额度已使用 %d%%。用完后新日志会被拒绝，已有数据仍可查询。", n.Percent)
}
