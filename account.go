package main

import (
	"cmp"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

// What a person can do about their own membership and account, whatever their
// role is. An organisation in use always keeps an owner.

func (a *application) leaveOrganisation(w http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	p, tenant := identity(r.Context()), r.PathValue("id")
	if localAccount(p) {
		return nil, forbidden()
	}
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var role, status string
		var owners int
		err := tx.QueryRow(`SELECT m.role,t.status,(SELECT count(*) FROM tenant_memberships o WHERE o.tenant_id=t.id AND o.role='owner')
 FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id WHERE m.tenant_id=? AND m.subject=?`, tenant, p.ID).Scan(&role, &status, &owners)
		if errors.Is(err, sql.ErrNoRows) {
			return missing()
		}
		if err != nil {
			return err
		}
		if role == "owner" && owners <= 1 && status != "closed" {
			return failure(409, "LAST_OWNER", "A tenant must retain an owner", "Make someone else an owner, or close the organisation.")
		}
		if _, err := tx.Exec("DELETE FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, p.ID); err != nil {
			return err
		}
		if err := withdrawInvitations(tx, tenant, p.ID, ""); err != nil {
			return err
		}
		actor := p
		actor.TenantID = tenant
		return logAction(tx, actor, "tenant_member_leave", p.ID, role)
	})
	if err != nil {
		return nil, err
	}
	a.endSessions(tenant, p.ID)
	if tenant == p.TenantID {
		return a.enter(w, r, "", "")
	}
	return map[string]bool{"left": true}, nil
}

func (a *application) deleteAccount(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Confirm string `json:"confirm"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	p := identity(r.Context())
	if localAccount(p) {
		return nil, forbidden()
	}
	email, err := a.accountEmail(p.ID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(in.Confirm), cmp.Or(email, p.ID)) {
		return nil, invalid("Type your email address to confirm")
	}
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		// One that is closing goes on without its owner.
		var stranded int
		if err := tx.QueryRow(`SELECT count(*) FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id AND t.status IN ('active','suspended')
 WHERE m.subject=? AND m.role='owner' AND NOT EXISTS
 (SELECT 1 FROM tenant_memberships o WHERE o.tenant_id=m.tenant_id AND o.role='owner' AND o.subject<>m.subject)`, p.ID).Scan(&stranded); err != nil {
			return err
		}
		if stranded > 0 {
			return failure(409, "LAST_OWNER", "You are the only owner of an organisation", "Make someone else an owner, or close the organisation.")
		}
		// Each organisation sees that the member is gone. Audit records are kept.
		if _, err := tx.Exec(`INSERT INTO audit_log(tenant_id,ts,actor,action,object,detail,source_ip)
 SELECT tenant_id,unixepoch()*1000,subject,'tenant_member_leave',subject,'Account deleted','' FROM tenant_memberships WHERE subject=?`, p.ID); err != nil {
			return err
		}
		for _, statement := range []string{"DELETE FROM tenant_memberships WHERE subject=?", "DELETE FROM console_sessions WHERE subject=?", "DELETE FROM users WHERE subject=?"} {
			if _, err := tx.Exec(statement, p.ID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE invitations SET revoked_at=? WHERE invited_by=? AND accepted_at=0 AND revoked_at=0", time.Now().UnixMilli(), p.ID); err != nil {
			return err
		}
		if email != "" {
			if _, err := tx.Exec("DELETE FROM invitations WHERE email=?", email); err != nil {
				return err
			}
		}
		// Cairn cannot remove the sign-in itself; this tells the operator to.
		return logAction(tx, principal{ID: "system", TenantID: "tenant_default"}, "account_deleted", p.ID, "Remove this user from the identity provider")
	})
	if err != nil {
		return nil, err
	}
	a.sessionMu.Lock()
	for key, s := range a.sessions {
		if s.subject == p.ID {
			a.dropSession(key)
		}
	}
	a.sessionMu.Unlock()
	http.SetCookie(w, a.cookie(r, "", -1))
	out := map[string]any{"deleted": true}
	if a.options.OIDC.LogoutURL != "" {
		out["redirect"] = a.options.OIDC.LogoutURL
	}
	return out, nil
}
