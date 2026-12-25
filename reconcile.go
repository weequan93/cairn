package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Stripe gives up on an event after some days, and an endpoint can be switched
// off. So subscriptions are also read back from time to time: what a missed
// event would have said is then applied late instead of never.
const (
	subscriptionCheck = day
	// A paid period that is over means that something should have arrived.
	overdueCheck  = time.Hour
	checkoutCheck = 10 * time.Minute
	checkoutLife  = 2 * day // Stripe closes an unpaid page after one
	stripeRetry   = 10 * time.Minute
	stripeBatch   = 50
	// A subscription that Stripe does not know may be the operator's mistake, such
	// as the key of another account. The plan ends only after this long.
	missingGrace = 7 * day
)

// checkSubscriptions looks up the ones that are due. It stops at the first
// failure, because the payment service itself is then probably down.
func (a *application) checkSubscriptions(ctx context.Context, now time.Time) error {
	if !a.options.Stripe.enabled() {
		return nil
	}
	type due struct {
		tenant, id, checkout string
		page, missing        bool
		wait                 int64 // milliseconds between two looks
	}
	var list []due
	err := a.each(func(rows *sql.Rows) error {
		var d due
		err := rows.Scan(&d.tenant, &d.id, &d.checkout, &d.page, &d.missing, &d.wait)
		list = append(list, d)
		return err
	}, `SELECT tenant_id,CASE WHEN live THEN stripe_subscription_id ELSE checkout_id END,checkout_id,NOT live,missing_since>0,
 CASE WHEN NOT live THEN ?6 WHEN overdue THEN ?7 ELSE ?8 END FROM
 (SELECT *,stripe_subscription_id<>'' AND status IN ('active','trialing','past_due','unpaid','paused','incomplete') live,
 period_end>0 AND period_end<?2 OR missing_since>0 overdue FROM subscriptions)
 WHERE live AND (checked_at<?1 OR overdue AND checked_at<?2)
 OR NOT live AND checkout_id<>'' AND checkout_at>?3 AND checked_at<?4 ORDER BY checked_at LIMIT ?5`,
		now.Add(-subscriptionCheck).UnixMilli(), now.Add(-overdueCheck).UnixMilli(), now.Add(-checkoutLife).UnixMilli(), now.Add(-checkoutCheck).UnixMilli(), stripeBatch,
		checkoutCheck.Milliseconds(), overdueCheck.Milliseconds(), subscriptionCheck.Milliseconds())
	if err != nil {
		return err
	}
	for _, d := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var failed error
		if d.page {
			failed = a.checkPaidPage(d.tenant, d.id, now)
		} else {
			failed = a.checkSubscription(d.tenant, d.id, now)
			// Perhaps another one was bought in its place.
			if errors.Is(failed, errStripeMissing) && d.missing && d.checkout != "" {
				failed = a.checkPaidPage(d.tenant, d.checkout, now)
			}
		}
		checked := now
		if errors.Is(failed, errStripeMissing) {
			slog.Error("Stripe does not know this item", "tenant", d.tenant, "item", d.id)
			failed = nil
		}
		if failed != nil {
			// Others go first next time, so that one bad item cannot hold them up.
			checked = now.Add(stripeRetry - time.Duration(d.wait)*time.Millisecond)
		}
		if _, err := a.catalog.Exec("UPDATE subscriptions SET checked_at=? WHERE tenant_id=?", checked.UnixMilli(), d.tenant); err != nil {
			return err
		}
		if failed != nil {
			return failed
		}
	}
	return nil
}

// checkSubscription reads a subscription back and notes when Stripe does not
// know it, which is also returned as errStripeMissing.
func (a *application) checkSubscription(tenant, id string, now time.Time) error {
	a.billingMu.Lock()
	defer a.billingMu.Unlock()
	_, err := a.syncSubscription(id)
	if errors.Is(err, errStripeMissing) {
		if failed := a.missingSubscription(tenant, id, now); failed != nil {
			return failed
		}
		return err
	}
	if err == nil {
		_, err = a.catalog.Exec("UPDATE subscriptions SET missing_since=0 WHERE tenant_id=? AND stripe_subscription_id=? AND missing_since<>0", tenant, id)
	}
	return err
}

// missingSubscription ends the plan once Stripe has not known the subscription
// for the whole grace period. Logs then keep the grace of any smaller plan.
func (a *application) missingSubscription(tenant, id string, now time.Time) error {
	return inTx(a.catalog, func(tx *sql.Tx) error {
		s, planned, err := loadSubscription(tx, tenant)
		if err != nil || !planned || s.ID != id || !running(s.Status) && s.Status != "incomplete" {
			return err
		}
		if s.MissingSince == 0 {
			_, err := tx.Exec("UPDATE subscriptions SET missing_since=? WHERE tenant_id=?", now.UnixMilli(), tenant)
			return err
		}
		if now.Sub(time.UnixMilli(s.MissingSince)) < missingGrace {
			return nil
		}
		next := subscription{Plan: s.Plan, Status: "canceled"}
		s.keepAfter(&next, now)
		if _, err := tx.Exec(`UPDATE subscriptions SET status=?,stripe_customer_id='',period_end=0,past_due_since=0,cancelling=0,missing_since=0,keep_days=?,keep_until=?,updated_at=? WHERE tenant_id=?`,
			next.Status, next.KeepDays, next.KeepUntil, now.UnixMilli(), tenant); err != nil {
			return err
		}
		return logAction(tx, principal{ID: "system", TenantID: tenant}, "subscription_update", id, "Not known to Stripe")
	})
}

// checkPaidPage applies a payment whose event has not arrived.
func (a *application) checkPaidPage(tenant, id string, now time.Time) error {
	var session struct{ Status, Subscription string }
	if err := a.stripe(http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(id), nil, &session); err != nil {
		return err
	}
	if session.Status != "complete" || session.Subscription == "" {
		return nil
	}
	return a.checkSubscription(tenant, session.Subscription, now)
}
