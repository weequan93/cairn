package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"math"
	"slices"
	"time"
)

// The wait doubles with each attempt, up to a day.
const closureMailRetry = 10 * time.Minute

// mailClosures tells every owner that the organisation was closed and until
// when that can be undone: any one owner can close it, and all are signed out.
// Each is told once; what fails is tried again until the data is removed.
func (a *application) mailClosures(ctx context.Context, now time.Time) error {
	if !a.options.Mail.enabled() {
		return nil
	}
	type closing struct {
		tenant, name, told, by string
		until                  int64
		attempts               int
	}
	var list []closing
	err := a.each(func(rows *sql.Rows) error {
		var c closing
		err := rows.Scan(&c.tenant, &c.name, &c.told, &c.by, &c.until, &c.attempts)
		list = append(list, c)
		return err
	}, `SELECT c.tenant_id,t.name,c.told,COALESCE(u.email,''),c.purge_after,c.mail_attempts FROM closures c JOIN tenants t ON t.id=c.tenant_id
 LEFT JOIN users u ON u.subject=c.requested_by WHERE c.purging_at=0 AND c.purge_after>?1 AND c.mail_at<=?1 ORDER BY c.mail_at LIMIT 20`, now.UnixMilli())
	if err != nil {
		return err
	}
	failures := 0
	for _, c := range list {
		var told []string
		if err := json.Unmarshal([]byte(c.told), &told); err != nil {
			return err
		}
		owners, err := a.ownerMails(c.tenant)
		if err != nil {
			return err
		}
		subject, text := closureMessage(c.name, c.by, a.options.PublicURL, time.UnixMilli(c.until))
		next := int64(math.MaxInt64)
		for _, o := range owners {
			if slices.Contains(told, o.subject) {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The server itself is probably down after a few: no need to try everyone.
			if failures < 3 {
				if err := a.options.Mail.send(o.email, subject, text); err != nil {
					slog.Warn("closure mail not sent", "tenant", c.tenant, "error", err)
					failures++
				} else {
					told = append(told, o.subject)
					// At once, so that a stopped process does not send it again.
					if _, err := a.catalog.Exec("UPDATE closures SET told=? WHERE tenant_id=? AND requested_at<=?", asText(told), c.tenant, now.UnixMilli()); err != nil {
						return err
					}
					continue
				}
			}
			next = now.Add(mailWait(closureMailRetry, 2, c.attempts+1, day)).UnixMilli()
		}
		if _, err := a.catalog.Exec("UPDATE closures SET mail_at=?,mail_attempts=mail_attempts+1 WHERE tenant_id=? AND requested_at<=?", next, c.tenant, now.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

type ownerMail struct{ subject, email string }

// ownerMails are the owners of an organisation, each address once. Banned
// people cannot sign in, so they hear nothing more about it either.
func (a *application) ownerMails(tenant string) ([]ownerMail, error) {
	var owners []ownerMail
	err := a.each(func(rows *sql.Rows) error {
		var o ownerMail
		err := rows.Scan(&o.subject, &o.email)
		owners = append(owners, o)
		return err
	}, `SELECT min(u.subject),u.email FROM tenant_memberships m JOIN users u ON u.subject=m.subject AND u.email<>''
 WHERE m.tenant_id=? AND m.role='owner' AND `+notBanned+` GROUP BY u.email ORDER BY u.email`, tenant)
	return owners, err
}

func closureMessage(name, by, publicURL string, until time.Time) (subject, text string) {
	organisation, who := "你的一个组织", ""
	if !linkLike.MatchString(name) {
		organisation = "组织「" + name + "」"
	}
	if by != "" {
		who = "由 " + by + " "
	}
	return "Cairn 组织已注销", organisation + "已" + who + "注销。所有成员已退出，日志写入和查询都已停止。\r\n\r\n" +
		"日志、设置和成员会在 " + until.UTC().Format("2006-01-02 15:04") + "（UTC）之后删除，无法找回。在此之前，任何一位所有者都可以撤销：\r\n" +
		"登录控制台，选择「撤销注销」。如果登录后进入了其他组织，先在右上角的组织切换中选择它。\r\n" + publicURL + "/console/\r\n\r\n" +
		"你收到这封邮件是因为你是该组织的所有者。\r\n"
}
