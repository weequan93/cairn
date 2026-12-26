package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

type tenantMember struct {
	Subject   string    `json:"subject"`
	Email     string    `json:"email,omitempty"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *application) members(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	rows, err := a.catalog.Query("SELECT m.subject,COALESCE(u.email,''),m.role,m.created_at FROM tenant_memberships m LEFT JOIN users u ON u.subject=m.subject WHERE m.tenant_id=? ORDER BY m.subject", tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tenantMember{}
	for rows.Next() {
		var m tenantMember
		var ms int64
		if err := rows.Scan(&m.Subject, &m.Email, &m.Role, &ms); err != nil {
			return nil, err
		}
		m.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, m)
	}
	return map[string]any{"items": out}, rows.Err()
}

func (a *application) addMember(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		tenantMember
		RevokeKeys bool `json:"revoke_keys"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !validName(in.Subject, 200) || in.Role != "owner" && in.Role != "admin" && in.Role != "operator" && in.Role != "viewer" {
		return nil, invalid("Invalid tenant member")
	}
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	actor := identity(r.Context())
	other := tenant != tenantOrDefault(actor.TenantID)
	actor.TenantID = tenant // the record belongs to the tenant that changed
	seats, err := memberLimit(a.catalog, tenant)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var changed bool
	var revoked, left int64
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		var oldRole string
		if err := tx.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, in.Subject).Scan(&oldRole); err != nil && err != sql.ErrNoRows {
			return err
		}
		var owners int
		if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=? AND role='owner'", tenant).Scan(&owners); err != nil {
			return err
		}
		// Elsewhere the platform administrator only gives an ownerless
		// organisation its first owner.
		if other && (in.Role != "owner" || owners > 0) {
			return forbidden()
		}
		if !other && (oldRole == "owner" || in.Role == "owner") && !actor.can(capOwners) {
			return forbidden()
		}
		if oldRole == "" {
			// Where people sign up by themselves they also choose what to join:
			// an unasked membership would be where their next sign-in lands.
			if !other && a.signup() != "" {
				return failure(409, "INVITE_REQUIRED", "People join by accepting an invitation", "Invite them by email.")
			}
			if !other {
				if err := checkSeats(tx, tenant, seats, false); err != nil {
					return err
				}
			}
		}
		if oldRole == "owner" && in.Role != "owner" {
			if owners <= 1 {
				return failure(409, "LAST_OWNER", "A tenant must retain an owner", "Assign another owner before changing this member.")
			}
		}
		_, err := tx.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,?,?,?) ON CONFLICT(tenant_id,subject) DO UPDATE SET role=excluded.role", tenant, in.Subject, in.Role, now.UnixMilli())
		if err != nil {
			return conflict(err, "Tenant member")
		}
		changed = oldRole != "" && oldRole != in.Role
		if changed {
			if err := withdrawInvitations(tx, tenant, in.Subject, in.Role); err != nil {
				return err
			}
		}
		detail := in.Role
		// Someone who may no longer make query keys has still seen the old ones.
		if changed && !(principal{Type: in.Role}).can(capReadKeys) {
			if revoked, left, err = settleQueryKeys(tx, tenant, in.Subject, in.RevokeKeys, now.UnixMilli()); err != nil {
				return err
			}
			if revoked > 0 {
				detail += fmt.Sprintf(", revoked %d query keys", revoked)
			}
		}
		return logAction(tx, actor, "tenant_member_update", in.Subject, detail)
	})
	if err == nil && changed {
		a.endSessions(tenant, in.Subject)
	}
	in.CreatedAt = now
	return struct {
		tenantMember
		Revoked int64 `json:"revoked_keys"`
		Left    int64 `json:"remaining_keys"`
	}{in.tenantMember, revoked, left}, err
}

// settleQueryKeys revokes the query keys a member has seen, or counts them.
func settleQueryKeys(tx *sql.Tx, tenant, subject string, revoke bool, now int64) (revoked, left int64, err error) {
	if !revoke {
		err = tx.QueryRow("SELECT count(*) FROM api_keys WHERE "+liveQueryKeys, tenant, subject, now, now).Scan(&left)
		return 0, left, err
	}
	res, err := tx.Exec("UPDATE api_keys SET revoked_at=? WHERE "+liveQueryKeys, now, tenant, subject, now, now)
	if err != nil {
		return 0, 0, err
	}
	revoked, err = res.RowsAffected()
	return revoked, 0, err
}

func (a *application) removeMember(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Confirm    bool `json:"confirm"`
		RevokeKeys bool `json:"revoke_keys"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !in.Confirm {
		return nil, invalid("Explicit confirmation is required")
	}
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	actor, subject := identity(r.Context()), r.PathValue("subject")
	if tenant != tenantOrDefault(actor.TenantID) {
		return nil, forbidden()
	}
	actor.TenantID = tenant
	var revoked, left int64
	now := time.Now().UnixMilli()
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		var role string
		if err := tx.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, subject).Scan(&role); err != nil {
			if err == sql.ErrNoRows {
				return missing()
			}
			return err
		}
		if role == "owner" {
			if !actor.can(capOwners) {
				return forbidden()
			}
			var owners int
			if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=? AND role='owner'", tenant).Scan(&owners); err != nil {
				return err
			}
			if owners <= 1 {
				return failure(409, "LAST_OWNER", "A tenant must retain an owner", "Assign another owner before removing this member.")
			}
		}
		if _, err := tx.Exec("DELETE FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, subject); err != nil {
			return err
		}
		if err := withdrawInvitations(tx, tenant, subject, ""); err != nil {
			return err
		}
		detail := "Removed tenant member"
		var err error
		if revoked, left, err = settleQueryKeys(tx, tenant, subject, in.RevokeKeys, now); err != nil {
			return err
		}
		if in.RevokeKeys {
			detail += fmt.Sprintf(", revoked %d query keys", revoked)
		}
		return logAction(tx, actor, "tenant_member_delete", subject, detail)
	})
	if err == nil {
		a.endSessions(tenant, subject)
	}
	return map[string]any{"deleted": true, "revoked_keys": revoked, "remaining_keys": left}, err
}

// liveQueryKeys selects the working keys that read data and whose secret this
// member has seen. A key outlives its maker's membership unless it is revoked.
const liveQueryKeys = `tenant_id=? AND created_by=? AND type<>'write' AND revoked_at=0
 AND (expires_at=0 OR expires_at>?) AND (grace_until=0 OR grace_until>?)`

// withdrawInvitations revokes what a member sent and may no longer send, so
// that nobody returns, or lets anyone in, through a link made before.
func withdrawInvitations(tx *sql.Tx, tenant, subject, role string) error {
	still := principal{Type: role}
	if still.can(capOwners) {
		return nil
	}
	query := "UPDATE invitations SET revoked_at=? WHERE tenant_id=? AND invited_by=? AND accepted_at=0 AND revoked_at=0"
	if still.can(capMembers) {
		query += " AND role='owner'"
	}
	_, err := tx.Exec(query, time.Now().UnixMilli(), tenant, subject)
	return err
}
