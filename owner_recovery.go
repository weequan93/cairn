package main

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// An organisation whose owners can no longer sign in cannot help itself, so
// the operator may name another one. That must never be a way for the operator
// into a customer's logs: it is refused while an owner still signs in, needs a
// reason, and shows in the organisation's audit log and in its owners' mail.
const ownerAbsence = 30 * day

func (a *application) assignOwner(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Email  string `json:"email"`
		Reason string `json:"reason"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	email, ok := normalEmail(in.Email)
	in.Reason = strings.TrimSpace(in.Reason)
	if !ok || !validName(in.Reason, 300) {
		return nil, invalid("Enter an email address and a reason of up to 300 bytes")
	}
	actor, tenant := identity(r.Context()), r.PathValue("id")
	actor.TenantID = tenant // the record belongs to the tenant that changed
	if err := a.limiters.check("invite:"+tenant, 20); err != nil {
		return nil, err
	}
	var name, promoted string
	token, id, now := randomText(32), newID("inv"), time.Now().UTC()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRow("SELECT name,status FROM tenants WHERE id=?", tenant).Scan(&name, &status); errors.Is(err, sql.ErrNoRows) {
			return failure(404, "TENANT_NOT_FOUND", "Tenant not found", "Check the tenant ID.")
		} else if err != nil {
			return err
		}
		if status != "active" {
			return failure(409, "TENANT_INACTIVE", "The organisation is not active", "Resume it first.")
		}
		var present, banned bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenant_memberships m JOIN users u ON u.subject=m.subject
 WHERE m.tenant_id=?1 AND m.role='owner' AND u.last_login_at>?2 AND `+notBanned+`),
 EXISTS(SELECT 1 FROM users u WHERE u.email=?3 AND NOT `+notBanned+`) OR EXISTS(SELECT 1 FROM banned_accounts WHERE email=?3)`,
			tenant, now.Add(-ownerAbsence).UnixMilli(), email).Scan(&present, &banned); err != nil {
			return err
		}
		if present {
			return failure(409, "OWNER_ACTIVE", "An owner has signed in within the last 30 days", "Ask that owner to change the members, or ban the account first if it was taken over.")
		}
		if banned {
			return failure(409, "EMAIL_BANNED", "This account has been banned", "Name someone else.")
		}
		var role string
		err := tx.QueryRow(`SELECT m.subject,m.role FROM tenant_memberships m JOIN users u ON u.subject=m.subject
 WHERE m.tenant_id=? AND u.email=? ORDER BY u.last_login_at DESC LIMIT 1`, tenant, email).Scan(&promoted, &role)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if role == "owner" {
			return failure(409, "ALREADY_OWNER", "This person is already an owner", "Ask them to sign in.")
		}
		if promoted != "" {
			if _, err := tx.Exec("UPDATE tenant_memberships SET role='owner' WHERE tenant_id=? AND subject=?", tenant, promoted); err != nil {
				return err
			}
		} else {
			if a.signup() == "" {
				return failure(409, "SIGNUP_DISABLED", "Invitations need single sign-on sign-up", "Set oidc.signup to invite or open.")
			}
			// One such invitation is out at a time.
			if _, err := tx.Exec("UPDATE invitations SET revoked_at=? WHERE tenant_id=? AND accepted_at=0 AND revoked_at=0 AND (email=? OR invited_by=?)", now.UnixMilli(), tenant, email, actor.ID); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO invitations(id,tenant_id,email,role,token_hash,invited_by,created_at,expires_at) VALUES(?,?,?,'owner',?,?,?,?)", id, tenant, email, digest(token), actor.ID, now.UnixMilli(), now.Add(inviteLifetime).UnixMilli()); err != nil {
				return err
			}
		}
		return logAction(tx, actor, "tenant_owner_assign", email, in.Reason)
	})
	if err != nil {
		return nil, err
	}
	a.mailOwnerAssigned(tenant, name, email, in.Reason)
	if promoted != "" {
		a.endSessions(tenant, promoted)
		return map[string]any{"promoted": true}, nil
	}
	path := "/console/#invite=" + token
	return map[string]any{"promoted": false, "path": path, "email": a.mailInvitation(tenant, actor.ID, email, path)}, nil
}

// mailOwnerAssigned tells the owners there are, who may after all still read
// their mail. The audit log holds the same, so a failure is only noted.
func (a *application) mailOwnerAssigned(tenant, name, email, reason string) {
	if !a.options.Mail.enabled() {
		return
	}
	owners, err := a.ownerMails(tenant)
	if err != nil {
		slog.Warn("owner mail not sent", "tenant", tenant, "error", err)
		return
	}
	organisation, why := "你的组织", ""
	if !linkLike.MatchString(name) {
		organisation = "组织「" + name + "」"
	}
	if !linkLike.MatchString(reason) {
		why = "原因：" + reason + "\r\n\r\n"
	}
	text := organisation + "的所有者超过 30 天没有登录，或账号已被封禁，平台运营方指定 " + email + " 为新的所有者。\r\n\r\n" + why +
		"如果你不同意，请尽快登录，在「成员」页撤销邀请或移除对方，并联系运营方：\r\n" + a.consoleLink("members", tenant) +
		"\r\n\r\n你收到这封邮件是因为你是该组织的所有者。\r\n"
	for _, o := range owners {
		if o.email == email {
			continue
		}
		if err := a.options.Mail.send(o.email, "Cairn 组织指定了新的所有者", text); err != nil {
			slog.Warn("owner mail not sent", "tenant", tenant, "error", err)
			return
		}
	}
}
