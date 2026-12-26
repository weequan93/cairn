package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

// Accounts that sign in through the identity provider: who they are, which
// organisations they belong to, and how they join or create one.

const (
	inviteLifetime = 7 * 24 * time.Hour
	// New organisations are free, so one account may only own a few.
	maxOwnedOrganisations = 3
)

// signup reports how strangers may join: "" keeps accounts managed by hand.
func (a *application) signup() string {
	if a.options.OIDC.Signup == "invite" || a.options.OIDC.Signup == "open" {
		return a.options.OIDC.Signup
	}
	return ""
}

// localAccount is one of the instance's own password accounts, which never
// joins or switches organisations.
func localAccount(p principal) bool {
	return p.PlatformAdmin || p.ID == "admin" || p.ID == "viewer"
}

func (a *application) accountEmail(subject string) (string, error) {
	var email string
	err := a.catalog.QueryRow("SELECT email FROM users WHERE subject=?", subject).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

func (a *application) rememberAccount(subject, email string) error {
	now := time.Now().UnixMilli()
	_, err := a.catalog.Exec(`INSERT INTO users(subject,email,created_at,last_login_at) VALUES(?,?,?,?)
 ON CONFLICT(subject) DO UPDATE SET email=excluded.email,last_login_at=excluded.last_login_at`, subject, email, now, now)
	return err
}

// recordTerms notes that a new customer agreed to the terms: the sign-in page
// says that continuing means that. Someone who agreed to an earlier version is
// not taken to agree to the present one; the console tells them and asks.
func (a *application) recordTerms(p principal) error {
	if a.options.TermsVersion == "" {
		return nil
	}
	var known bool
	if err := a.catalog.QueryRow("SELECT EXISTS(SELECT 1 FROM terms_acceptances WHERE subject=?)", p.ID).Scan(&known); err != nil || known {
		return err
	}
	return a.saveAgreement(p)
}

// saveAgreement keeps the first time a person agreed to the present terms. The
// record outlives the account, whose ID it names, because it is there to prove it.
func (a *application) saveAgreement(p principal) error {
	o := a.options
	_, err := a.catalog.Exec("INSERT OR IGNORE INTO terms_acceptances(subject,version,terms_url,privacy_url,accepted_at,source_ip) VALUES(?,?,?,?,?,?)",
		p.ID, o.TermsVersion, o.TermsURL, o.PrivacyURL, time.Now().UnixMilli(), p.IP)
	return err
}

// enter replaces the current session with one for the given organisation.
func (a *application) enter(w http.ResponseWriter, r *http.Request, tenant, role string) (any, error) {
	p := identity(r.Context())
	next := principal{ID: p.ID, Type: role, TenantID: tenant, IP: p.IP, CSRF: randomText(32)}
	if err := a.openSession(w, r, randomText(32), next, time.Now()); err != nil {
		return nil, err
	}
	return a.sessionInfo(next), nil
}

type organisation struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Role    string `json:"role"`
	Status  string `json:"status"`
	Current bool   `json:"current"`
	// Set while the organisation is closing or closed.
	PurgeAfter *time.Time `json:"purge_after,omitempty"`
	PurgedAt   *time.Time `json:"purged_at,omitempty"`
	Files      int        `json:"removed_files,omitempty"`
	Bytes      int64      `json:"removed_bytes,omitempty"`
}

func (a *application) organisations(_ http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	items := []organisation{}
	if !localAccount(p) {
		rows, err := a.catalog.Query(`SELECT t.id,t.name,m.role,t.status,COALESCE(c.purge_after,0),COALESCE(c.completed_at,0),COALESCE(c.files,0),COALESCE(c.bytes,0)
 FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id LEFT JOIN closures c ON c.tenant_id=t.id
 WHERE m.subject=? ORDER BY t.name,t.id`, p.ID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var o organisation
			var after, done int64
			if err := rows.Scan(&o.ID, &o.Name, &o.Role, &o.Status, &after, &done, &o.Files, &o.Bytes); err != nil {
				return nil, err
			}
			if after != 0 {
				t := time.UnixMilli(after).UTC()
				o.PurgeAfter = &t
			}
			if done != 0 {
				t := time.UnixMilli(done).UTC()
				o.PurgedAt = &t
			}
			o.Current = o.ID == p.TenantID
			items = append(items, o)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	invited, err := a.receivedInvitations(p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items, "invitations": invited, "can_create": a.signup() == "open" && !localAccount(p)}, nil
}

type receivedInvitation struct {
	ID           string    `json:"id"`
	Organisation string    `json:"organisation"`
	Role         string    `json:"role"`
	Expires      time.Time `json:"expires_at"`
}

// receivedInvitations are the ones waiting for the address this account proved,
// so that someone who signs in without the link still finds them.
func (a *application) receivedInvitations(p principal) ([]receivedInvitation, error) {
	items := []receivedInvitation{}
	if a.signup() == "" || localAccount(p) {
		return items, nil
	}
	err := a.each(func(rows *sql.Rows) error {
		var i receivedInvitation
		var expires int64
		err := rows.Scan(&i.ID, &i.Organisation, &i.Role, &expires)
		i.Expires = time.UnixMilli(expires).UTC()
		items = append(items, i)
		return err
	}, `SELECT i.id,t.name,i.role,i.expires_at FROM users u JOIN invitations i ON i.email=u.email JOIN tenants t ON t.id=i.tenant_id AND t.status='active'
 WHERE u.subject=?1 AND u.email<>'' AND i.accepted_at=0 AND i.revoked_at=0 AND i.expires_at>?2
 AND NOT EXISTS(SELECT 1 FROM tenant_memberships m WHERE m.tenant_id=i.tenant_id AND m.subject=?1) ORDER BY i.created_at DESC LIMIT 20`, p.ID, time.Now().UnixMilli())
	return items, err
}

func (a *application) createOrganisation(w http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	if a.signup() != "open" || localAccount(p) {
		return nil, failure(403, "SIGNUP_CLOSED", "Creating organisations is not open", "Ask for an invitation.")
	}
	if err := a.limiters.check("org:"+p.ID, 5); err != nil {
		return nil, err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name, 100) {
		return nil, invalid("Enter an organisation name of up to 100 bytes")
	}
	email, err := a.accountEmail(p.ID)
	if err != nil {
		return nil, err
	}
	if email == "" {
		return nil, failure(403, "EMAIL_UNVERIFIED", "A verified email is required", "Sign in with a verified email.")
	}
	id, now := newID("org"), time.Now().UnixMilli()
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		var owned int
		if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id AND t.status<>'closed' WHERE m.subject=? AND m.role='owner'", p.ID).Scan(&owned); err != nil {
			return err
		}
		if owned >= maxOwnedOrganisations {
			return failure(409, "ORGANISATION_LIMIT", "This account already owns the most organisations allowed", "Use an existing organisation.")
		}
		if _, err := tx.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES(?,?,'active',?)", id, in.Name, now); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,?)", id, now); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO subscriptions(tenant_id,plan,status,updated_at) VALUES(?,'free','free',?)", id, now); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,?,'owner',?)", id, p.ID, now); err != nil {
			return err
		}
		actor := p
		actor.TenantID = id
		return logAction(tx, actor, "tenant_create", id, in.Name)
	})
	if err != nil {
		return nil, err
	}
	return a.enter(w, r, id, "owner")
}

// renameOrganisation changes the name only; the ID in keys and settings stays.
// Several organisations may have one name: saying that it is taken would tell a
// stranger which customers exist.
func (a *application) renameOrganisation(_ http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	if err := a.limiters.check("org:"+p.ID, 5); err != nil {
		return nil, err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name, 100) {
		return nil, invalid("Enter an organisation name of up to 100 bytes")
	}
	tenant := tenantOrDefault(p.TenantID)
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var before string
		if err := tx.QueryRow("SELECT name FROM tenants WHERE id=?", tenant).Scan(&before); err != nil {
			return err
		}
		if before == in.Name {
			return nil
		}
		if _, err := tx.Exec("UPDATE tenants SET name=? WHERE id=?", in.Name, tenant); err != nil {
			return err
		}
		return logAction(tx, p, "organisation_rename", tenant, before+" → "+in.Name)
	})
	return map[string]string{"name": in.Name}, err
}

func (a *application) switchOrganisation(w http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	if localAccount(p) {
		return nil, forbidden()
	}
	// Each switch starts a session with a fresh request allowance.
	if err := a.limiters.check("switch:"+p.ID, 20); err != nil {
		return nil, err
	}
	tenant := r.PathValue("id")
	role, err := a.consoleRole(tenant, p.ID)
	if err != nil {
		return nil, err
	}
	return a.enter(w, r, tenant, role)
}

type invitation struct {
	ID      string    `json:"id"`
	Email   string    `json:"email"`
	Role    string    `json:"role"`
	By      string    `json:"invited_by"`
	Expires time.Time `json:"expires_at"`
}

func normalEmail(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	parsed, err := mail.ParseAddress(value)
	return value, err == nil && parsed.Address == value && validName(value, 254)
}

func (a *application) invitations(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	rows, err := a.catalog.Query("SELECT id,email,role,invited_by,expires_at FROM invitations WHERE tenant_id=? AND accepted_at=0 AND revoked_at=0 AND expires_at>? ORDER BY expires_at DESC,id", tenant, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []invitation{}
	for rows.Next() {
		var i invitation
		var ms int64
		if err := rows.Scan(&i.ID, &i.Email, &i.Role, &i.By, &ms); err != nil {
			return nil, err
		}
		i.Expires = time.UnixMilli(ms).UTC()
		items = append(items, i)
	}
	return map[string]any{"items": items}, rows.Err()
}

func (a *application) createInvitation(_ http.ResponseWriter, r *http.Request) (any, error) {
	if a.signup() == "" {
		return nil, failure(409, "SIGNUP_DISABLED", "Invitations need single sign-on sign-up", "Set oidc.signup to invite or open.")
	}
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	email, ok := normalEmail(in.Email)
	if !ok || !validOIDCRole(in.Role) {
		return nil, invalid("Enter an email address and a role")
	}
	tenant, err := a.managedTenant(r)
	if err != nil {
		return nil, err
	}
	actor := identity(r.Context())
	other := tenant != tenantOrDefault(actor.TenantID)
	actor.TenantID = tenant
	if err := a.limiters.check("invite:"+tenant, 20); err != nil {
		return nil, err
	}
	seats, err := memberLimit(a.catalog, tenant)
	if err != nil {
		return nil, err
	}
	token, id, now := randomText(32), newID("inv"), time.Now().UTC()
	expires := now.Add(inviteLifetime)
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		// The same rules as adding a member directly.
		if other {
			var owners int
			if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=? AND role='owner'", tenant).Scan(&owners); err != nil {
				return err
			}
			if in.Role != "owner" || owners > 0 {
				return forbidden()
			}
		} else if in.Role == "owner" && !actor.can(capOwners) {
			return forbidden()
		}
		// A new invitation replaces the pending one for the same address, and an
		// ownerless organisation has one invitation out at a time.
		replace := "UPDATE invitations SET revoked_at=? WHERE tenant_id=? AND accepted_at=0 AND revoked_at=0"
		args := []any{now.UnixMilli(), tenant}
		if !other {
			replace += " AND email=?"
			args = append(args, email)
		}
		if _, err := tx.Exec(replace, args...); err != nil {
			return err
		}
		// A full plan must not keep an ownerless organisation without one.
		if !other {
			if err := checkSeats(tx, tenant, seats, true); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO invitations(id,tenant_id,email,role,token_hash,invited_by,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)", id, tenant, email, in.Role, digest(token), actor.ID, now.UnixMilli(), expires.UnixMilli()); err != nil {
			return err
		}
		return logAction(tx, actor, "tenant_invite", email, in.Role)
	})
	if err != nil {
		return nil, err
	}
	// The token is in the fragment so it stays out of server and proxy logs.
	path := "/console/#invite=" + token
	sent := a.mailInvitation(tenant, actor.ID, email, path)
	return map[string]any{"invitation": invitation{ID: id, Email: email, Role: in.Role, By: actor.ID, Expires: expires}, "token": token, "path": path, "email": sent}, nil
}

func (a *application) revokeInvitation(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	actor, id := identity(r.Context()), r.PathValue("id")
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var email, role string
		if err := tx.QueryRow("SELECT email,role FROM invitations WHERE id=? AND tenant_id=? AND accepted_at=0 AND revoked_at=0", id, tenantOrDefault(actor.TenantID)).Scan(&email, &role); err != nil {
			return err
		}
		if role == "owner" && !actor.can(capOwners) {
			return forbidden()
		}
		if _, err := tx.Exec("UPDATE invitations SET revoked_at=? WHERE id=?", time.Now().UnixMilli(), id); err != nil {
			return err
		}
		return logAction(tx, actor, "tenant_invite_revoke", email, role)
	})
	return map[string]bool{"revoked": true}, err
}

// acceptInvitation takes the secret link, or the ID the console lists. Either
// way the sign-in must have proved the invited address, so a forwarded link or
// a guessed ID is no use to anyone else.
func (a *application) acceptInvitation(w http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	if a.signup() == "" || localAccount(p) {
		return nil, forbidden()
	}
	if err := a.limiters.check("accept:"+p.ID, 10); err != nil {
		return nil, err
	}
	var in struct {
		Token string `json:"token"`
		ID    string `json:"id"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	email, err := a.accountEmail(p.ID)
	if err != nil {
		return nil, err
	}
	// Someone else's ID must look the same as one that does not exist.
	match, args := "i.token_hash=?", []any{digest(in.Token)}
	if in.Token == "" {
		match, args = "i.id=? AND i.email=?", []any{in.ID, email}
	}
	var tenant, role string
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		var id, invited, by string
		now := time.Now().UnixMilli()
		err := tx.QueryRow("SELECT i.id,i.tenant_id,i.email,i.role,i.invited_by FROM invitations i JOIN tenants t ON t.id=i.tenant_id AND t.status='active' WHERE "+match+
			" AND i.accepted_at=0 AND i.revoked_at=0 AND i.expires_at>?", append(args, now)...).Scan(&id, &tenant, &invited, &role, &by)
		if errors.Is(err, sql.ErrNoRows) {
			return failure(404, "INVITATION_INVALID", "This invitation is no longer valid", "Ask for a new invitation.")
		}
		if err != nil {
			return err
		}
		if email == "" || email != invited {
			return failure(403, "INVITATION_EMAIL", "This invitation is for another email address", "Sign in with the invited email.")
		}
		var member int
		if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, p.ID).Scan(&member); err != nil {
			return err
		}
		// The operator invites only the owner an organisation is missing.
		if member == 0 && by != "admin" {
			seats, err := memberLimit(tx, tenant)
			if err != nil {
				return err
			}
			if err := checkSeats(tx, tenant, seats, false); err != nil {
				return err
			}
		}
		// An existing member keeps their role; an invitation never changes one.
		if _, err := tx.Exec("INSERT OR IGNORE INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,?,?,?)", tenant, p.ID, role, now); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, p.ID).Scan(&role); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE invitations SET accepted_at=? WHERE id=?", now, id); err != nil {
			return err
		}
		actor := p
		actor.TenantID = tenant
		return logAction(tx, actor, "tenant_invite_accept", invited, role)
	})
	if err != nil {
		return nil, err
	}
	return a.enter(w, r, tenant, role)
}

// declineInvitation removes one of the caller's own from their console, and
// tells the organisation's audit log.
func (a *application) declineInvitation(_ http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	if a.signup() == "" || localAccount(p) {
		return nil, forbidden()
	}
	if err := a.limiters.check("accept:"+p.ID, 10); err != nil {
		return nil, err
	}
	email, err := a.accountEmail(p.ID)
	if err != nil {
		return nil, err
	}
	return map[string]bool{"declined": true}, inTx(a.catalog, func(tx *sql.Tx) error {
		actor := p
		var role string
		now := time.Now().UnixMilli()
		err := tx.QueryRow(`UPDATE invitations SET revoked_at=?1 WHERE id=?2 AND email=?3 AND ?3<>'' AND accepted_at=0 AND revoked_at=0 AND expires_at>?1
 RETURNING tenant_id,role`, now, r.PathValue("id"), email).Scan(&actor.TenantID, &role)
		if errors.Is(err, sql.ErrNoRows) {
			return failure(404, "INVITATION_INVALID", "This invitation is no longer valid", "Ask for a new invitation.")
		}
		if err != nil {
			return err
		}
		return logAction(tx, actor, "tenant_invite_decline", email, role)
	})
}
