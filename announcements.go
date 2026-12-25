package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// The operator tells all customers something, such as planned maintenance or new
// terms: as a banner in the console and, if asked, by mail to the owners.

const (
	announcementMailBatch = 50 // each minute, so that other work is not held up
	announcementAttempts  = 5  // for each recipient
	announcementMaxDays   = 90
)

type announcement struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Text      string    `json:"text"`
	URL       string    `json:"url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// For the operator only.
	EndsAt    *time.Time `json:"ends_at,omitempty"`
	Withdrawn bool       `json:"withdrawn,omitempty"`
	Mail      bool       `json:"mail,omitempty"`
	Mailed    int        `json:"mailed,omitempty"`
	GaveUp    int        `json:"gave_up,omitempty"`
}

// Owners who can still sign in, of organisations in use.
const ownersToTell = `SELECT DISTINCT u.subject,u.email FROM users u JOIN tenant_memberships m ON m.subject=u.subject AND m.role='owner'
 JOIN tenants t ON t.id=m.tenant_id AND t.status IN ('active','suspended')
 WHERE u.email<>'' AND NOT EXISTS (SELECT 1 FROM banned_accounts b WHERE b.subject=u.subject)`

// currentAnnouncements is what every signed-in person sees, with the terms if
// this person has yet to agree to the present version.
func (a *application) currentAnnouncements(_ http.ResponseWriter, r *http.Request) (any, error) {
	items := []announcement{}
	err := a.each(func(rows *sql.Rows) error {
		var n announcement
		var created int64
		err := rows.Scan(&n.ID, &n.Title, &n.Text, &n.URL, &created)
		n.CreatedAt = time.UnixMilli(created).UTC()
		items = append(items, n)
		return err
	}, "SELECT id,title,body,url,created_at FROM announcements WHERE withdrawn_at=0 AND ends_at>? ORDER BY created_at DESC LIMIT 5", time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	out := map[string]any{"items": items}
	o, p := a.options, identity(r.Context())
	if o.TermsVersion == "" {
		return out, nil
	}
	// Local accounts belong to the operator, whose terms these are.
	var waiting bool
	if err := a.catalog.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE subject=?1)
 AND NOT EXISTS(SELECT 1 FROM terms_acceptances WHERE subject=?1 AND version=?2)`, p.ID, o.TermsVersion).Scan(&waiting); err != nil {
		return nil, err
	}
	if waiting {
		out["terms"] = map[string]string{"version": o.TermsVersion, "terms_url": o.TermsURL, "privacy_url": o.PrivacyURL}
	}
	return out, nil
}

func (a *application) agreeToTerms(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Version string `json:"version"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	p := identity(r.Context())
	if localAccount(p) {
		return nil, invalid("Local accounts do not agree to the terms")
	}
	if a.options.TermsVersion == "" || in.Version != a.options.TermsVersion {
		return nil, failure(409, "TERMS_CHANGED", "These are not the present terms", "Reload the page and read the present version.")
	}
	return map[string]bool{"agreed": true}, a.saveAgreement(p)
}

func (a *application) platformAnnouncements(_ http.ResponseWriter, _ *http.Request) (any, error) {
	items := []announcement{}
	err := a.each(func(rows *sql.Rows) error {
		var n announcement
		var created, ends int64
		err := rows.Scan(&n.ID, &n.Title, &n.Text, &n.URL, &created, &ends, &n.Withdrawn, &n.Mail, &n.Mailed, &n.GaveUp)
		n.CreatedAt, n.EndsAt = time.UnixMilli(created).UTC(), timestamp(ends)
		items = append(items, n)
		return err
	}, `SELECT id,title,body,url,created_at,ends_at,withdrawn_at>0,mail,
 (SELECT count(*) FROM announcement_mails m WHERE m.announcement_id=a.id AND m.sent_at>0),
 (SELECT count(*) FROM announcement_mails m WHERE m.announcement_id=a.id AND m.sent_at=0 AND m.attempts>=?)
 FROM announcements a ORDER BY created_at DESC LIMIT 50`, announcementAttempts)
	if err != nil {
		return nil, err
	}
	var recipients int
	if err := a.catalog.QueryRow("SELECT count(*) FROM (" + ownersToTell + ")").Scan(&recipients); err != nil {
		return nil, err
	}
	return map[string]any{"items": items, "recipients": recipients, "mail_enabled": a.options.Mail.enabled()}, nil
}

func (a *application) publishAnnouncement(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Title string `json:"title"`
		Text  string `json:"text"`
		URL   string `json:"url"`
		Days  int    `json:"days"`
		Mail  bool   `json:"mail"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Title, in.Text, in.URL = strings.TrimSpace(in.Title), strings.TrimSpace(in.Text), strings.TrimSpace(in.URL)
	if !validName(in.Title, 200) || in.Text == "" || len(in.Text) > 4000 || !utf8.ValidString(in.Text) || strings.ContainsRune(in.Text, 0) {
		return nil, invalid("Enter a title of up to 200 bytes and a text of up to 4000 bytes")
	}
	if in.Days < 1 || in.Days > announcementMaxDays {
		return nil, invalid("Show it for 1 to 90 days")
	}
	if in.URL != "" {
		if u, err := url.Parse(in.URL); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(in.URL) > 500 {
			return nil, invalid("The link must be an HTTPS address")
		}
	}
	if in.Mail && !a.options.Mail.enabled() {
		return nil, invalid("Mail is not configured")
	}
	now := time.Now()
	n := announcement{ID: newID("ann"), Title: in.Title, Text: in.Text, URL: in.URL, CreatedAt: now.UTC(), Mail: in.Mail}
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO announcements(id,title,body,url,mail,created_at,ends_at) VALUES(?,?,?,?,?,?,?)",
			n.ID, n.Title, n.Text, n.URL, n.Mail, now.UnixMilli(), now.Add(time.Duration(in.Days)*day).UnixMilli()); err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "announcement_publish", n.ID, n.Title)
	})
	return n, err
}

func (a *application) withdrawAnnouncement(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	return map[string]bool{"withdrawn": true}, inTx(a.catalog, func(tx *sql.Tx) error {
		var title string
		err := tx.QueryRow("UPDATE announcements SET withdrawn_at=? WHERE id=? AND withdrawn_at=0 RETURNING title", time.Now().UnixMilli(), id).Scan(&title)
		if errors.Is(err, sql.ErrNoRows) {
			return missing()
		}
		if err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "announcement_withdraw", id, title)
	})
}

// mailAnnouncements sends the next few mails. The attempt is noted first, so a
// crash cannot make it send the same mail without end.
func (a *application) mailAnnouncements(ctx context.Context, now time.Time) error {
	if !a.options.Mail.enabled() {
		return nil
	}
	if _, err := a.catalog.Exec("DELETE FROM announcement_mails WHERE announcement_id IN (SELECT id FROM announcements WHERE ends_at<?)", now.Add(-90*day).UnixMilli()); err != nil {
		return err
	}
	type mail struct{ id, title, text, url, subject, email string }
	var queue []mail
	err := a.each(func(rows *sql.Rows) error {
		var m mail
		err := rows.Scan(&m.id, &m.title, &m.text, &m.url, &m.subject, &m.email)
		queue = append(queue, m)
		return err
	}, `SELECT a.id,a.title,a.body,a.url,o.subject,o.email FROM announcements a JOIN (`+ownersToTell+`) o
 LEFT JOIN announcement_mails m ON m.announcement_id=a.id AND m.subject=o.subject
 WHERE a.mail=1 AND a.withdrawn_at=0 AND a.ends_at>? AND COALESCE(m.sent_at,0)=0 AND COALESCE(m.attempts,0)<?
 ORDER BY COALESCE(m.attempts,0),a.created_at,o.subject LIMIT ?`, now.UnixMilli(), announcementAttempts, announcementMailBatch)
	if err != nil {
		return err
	}
	failures := 0
	for _, m := range queue {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := a.catalog.Exec(`INSERT INTO announcement_mails(announcement_id,subject,attempts) VALUES(?,?,1)
 ON CONFLICT(announcement_id,subject) DO UPDATE SET attempts=attempts+1`, m.id, m.subject); err != nil {
			return err
		}
		text := strings.ReplaceAll(strings.ReplaceAll(m.text, "\r\n", "\n"), "\n", "\r\n")
		if m.url != "" {
			text += "\r\n\r\n" + m.url
		}
		text += "\r\n\r\n控制台：\r\n" + a.options.PublicURL + "/console/\r\n\r\n你收到这封邮件是因为你是 Cairn 组织的所有者。\r\n"
		if err := a.options.Mail.send(m.email, m.title, text); err != nil {
			slog.Warn("announcement mail not sent", "announcement", m.id, "error", err)
			// The server itself is probably down: no need to try everyone.
			if failures++; failures == 3 {
				break
			}
			continue
		}
		failures = 0
		if _, err := a.catalog.Exec("UPDATE announcement_mails SET sent_at=? WHERE announcement_id=? AND subject=?", now.UnixMilli(), m.id, m.subject); err != nil {
			return err
		}
	}
	return nil
}
