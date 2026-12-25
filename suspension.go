package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
)

// An organisation the operator has suspended keeps its data. Members can still
// sign in to see why nothing works, its owner can export and close it, and
// Stripe stops collecting until it is active again.

func (a *application) organisationStatus(tenant string) (string, error) {
	var status string
	err := a.catalog.QueryRow("SELECT status FROM tenants WHERE id=?", tenant).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

func isSuspended(err error) bool {
	var refused *apiError
	return errors.As(err, &refused) && refused.body.Code == "TENANT_SUSPENDED"
}

// consoleRole is the role to open a console session with. Unlike
// oidcMembershipRole it admits members of a suspended organisation;
// checkSession then limits what that session can reach.
func (a *application) consoleRole(tenant, subject string) (string, error) {
	role, err := a.oidcMembershipRole(tenant, subject)
	if !isSuspended(err) {
		return role, err
	}
	if err := a.catalog.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject=?", tenant, subject).Scan(&role); err != nil || !validOIDCRole(role) {
		return "", forbidden()
	}
	return role, nil
}

// syncCollection makes Stripe collect for active organisations only. It runs
// when a status changes and again every minute, so a failure is made good.
func (a *application) syncCollection() error {
	if !a.options.Stripe.enabled() {
		return nil
	}
	a.collectionMu.Lock()
	defer a.collectionMu.Unlock()
	type change struct {
		tenant, subscription, status string
		suspended                    bool
	}
	var changes []change
	err := a.each(func(rows *sql.Rows) error {
		var c change
		err := rows.Scan(&c.tenant, &c.subscription, &c.status, &c.suspended)
		changes = append(changes, c)
		return err
	}, `SELECT s.tenant_id,s.stripe_subscription_id,s.status,t.status='suspended' FROM subscriptions s JOIN tenants t ON t.id=s.tenant_id
 WHERE t.status='suspended' AND s.stripe_subscription_id<>'' AND s.uncollected_id<>s.stripe_subscription_id
 OR t.status='active' AND s.uncollected_id<>''`)
	if err != nil {
		return err
	}
	var failed error
	for _, c := range changes {
		mark, form := "", url.Values{"pause_collection": {""}}
		if c.suspended {
			mark, form = c.subscription, url.Values{"pause_collection[behavior]": {"void"}}
		}
		if running(c.status) {
			var out struct{}
			if err := a.unlessMissing(c.tenant, c.subscription, a.stripe(http.MethodPost, "/v1/subscriptions/"+url.PathEscape(c.subscription), form, &out)); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
		} else if c.suspended {
			continue // nothing to stop
		}
		if _, err := a.catalog.Exec("UPDATE subscriptions SET uncollected_id=? WHERE tenant_id=?", mark, c.tenant); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}
