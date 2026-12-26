package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The operator can keep a person out of the console. A ban holds for the
// account and for its email address, and outlives the account's records.

const bannedAccount = `SELECT count(*) FROM banned_accounts b LEFT JOIN users u ON u.subject=?1
 WHERE b.subject=?1 OR b.email<>'' AND b.email=u.email`

// notBanned is the same rule for the recipients of a mail, as users u.
const notBanned = `NOT EXISTS (SELECT 1 FROM banned_accounts b WHERE b.subject=u.subject OR b.email<>'' AND b.email=u.email)`

func (a *application) refuseBanned(subject string) error {
	var banned int
	if err := a.catalog.QueryRow(bannedAccount, subject).Scan(&banned); err != nil {
		return err
	}
	if banned > 0 {
		return failure(403, "ACCOUNT_BANNED", "This account has been banned", "Contact the operator.")
	}
	return nil
}

type platformAccount struct {
	Subject       string     `json:"subject"`
	Email         string     `json:"email"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
	LastLogin     *time.Time `json:"last_login_at,omitempty"`
	Organisations string     `json:"organisations"`
	BannedAt      *time.Time `json:"banned_at,omitempty"`
	Reason        string     `json:"reason"`
	TermsVersion  string     `json:"terms_version"`
	TermsAt       *time.Time `json:"terms_accepted_at,omitempty"`
}

// platformAccounts finds accounts by email or ID. Without a search it lists the
// banned ones first, then the latest sign-ins.
func (a *application) platformAccounts(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	items := []platformAccount{}
	err = a.each(func(rows *sql.Rows) error {
		var p platformAccount
		var created, login, banned, agreed int64
		if err := rows.Scan(&p.Subject, &p.Email, &created, &login, &banned, &p.Reason, &p.Organisations, &p.TermsVersion, &agreed); err != nil {
			return err
		}
		p.CreatedAt, p.LastLogin, p.BannedAt, p.TermsAt = timestamp(created), timestamp(login), timestamp(banned), timestamp(agreed)
		items = append(items, p)
		return nil
	}, `SELECT p.subject,p.email,p.created_at,p.last_login_at,COALESCE(b.banned_at,0),COALESCE(b.reason,''),
 COALESCE((SELECT group_concat(t.name,'、') FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id AND t.status<>'closed' WHERE m.subject=p.subject),''),
 COALESCE(c.version,''),COALESCE(c.accepted_at,0)
 FROM (SELECT subject,email,created_at,last_login_at FROM users
  UNION ALL SELECT subject,email,0,0 FROM banned_accounts WHERE subject NOT IN (SELECT subject FROM users)) p
 LEFT JOIN banned_accounts b ON b.subject=(SELECT x.subject FROM banned_accounts x WHERE x.subject=p.subject OR x.email<>'' AND x.email=p.email ORDER BY x.subject=p.subject DESC LIMIT 1)
 LEFT JOIN terms_acceptances c ON c.rowid=(SELECT y.rowid FROM terms_acceptances y WHERE y.subject=p.subject ORDER BY y.accepted_at DESC LIMIT 1)
 WHERE ?1='' OR instr(lower(p.email),lower(?1))>0 OR p.subject=?1
 ORDER BY b.subject IS NULL,p.last_login_at DESC,p.subject LIMIT ?2 OFFSET ?3`, strings.TrimSpace(r.URL.Query().Get("q")), limit+1, offset)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(items) > limit {
		items, next = items[:limit], strconv.Itoa(offset+limit)
	}
	return map[string]any{"items": items, "next_cursor": next}, nil
}

func (a *application) banAccount(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Subject string `json:"subject"`
		Banned  bool   `json:"banned"`
		Reason  string `json:"reason"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if !validName(in.Subject, 200) || in.Reason != "" && !validName(in.Reason, 300) {
		return nil, invalid("Name the account, with a reason of up to 300 bytes")
	}
	if in.Subject == "admin" || in.Subject == "viewer" {
		return nil, failure(409, "LOCAL_ACCOUNT", "This account belongs to the instance", "Change its password in the configuration.")
	}
	subjects, now := []string{}, time.Now().UnixMilli()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var email string
		err := tx.QueryRow("SELECT email FROM users WHERE subject=?1 UNION ALL SELECT email FROM banned_accounts WHERE subject=?1 LIMIT 1", in.Subject).Scan(&email)
		if errors.Is(err, sql.ErrNoRows) {
			return missing()
		}
		if err != nil {
			return err
		}
		if !in.Banned {
			// Also a ban on another account with the same address.
			res, err := tx.Exec("DELETE FROM banned_accounts WHERE subject=?1 OR email<>'' AND email=?2", in.Subject, email)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			return logAction(tx, identity(r.Context()), "account_unban", in.Subject, email)
		}
		if _, err := tx.Exec(`INSERT INTO banned_accounts(subject,email,reason,banned_at) VALUES(?,?,?,?)
 ON CONFLICT(subject) DO UPDATE SET email=excluded.email,reason=excluded.reason`, in.Subject, email, in.Reason, now); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT subject FROM users WHERE subject=?1 OR ?2<>'' AND email=?2", in.Subject, email)
		if err != nil {
			return err
		}
		defer rows.Close()
		subjects = append(subjects, in.Subject)
		for rows.Next() {
			var subject string
			if err := rows.Scan(&subject); err != nil {
				return err
			}
			subjects = append(subjects, subject)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, subject := range subjects {
			if _, err := tx.Exec("UPDATE invitations SET revoked_at=? WHERE invited_by=? AND accepted_at=0 AND revoked_at=0", now, subject); err != nil {
				return err
			}
		}
		return logAction(tx, identity(r.Context()), "account_ban", in.Subject, strings.TrimSpace(email+" "+in.Reason))
	})
	if err != nil {
		return nil, err
	}
	// After the ban is stored: openSession checks it under the same lock, so a
	// sign-in under way cannot slip through.
	for _, subject := range subjects {
		a.endAccountSessions(subject)
	}
	return map[string]bool{"banned": in.Banned}, nil
}

// endAccountSessions signs a person out of every organisation.
func (a *application) endAccountSessions(subject string) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	for key, s := range a.sessions {
		if s.subject == subject {
			a.dropSession(key)
		}
	}
}
