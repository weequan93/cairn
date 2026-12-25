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
)

// checkSubscriptions looks up the ones that are due. It stops at the first
// failure, because the payment service itself is then probably down.
func (a *application) checkSubscriptions(ctx context.Context, now time.Time) error {
	if !a.options.Stripe.enabled() {
		return nil
	}
	type due struct {
		tenant, id string
		page       bool
		wait       int64 // milliseconds between two looks
	}
	var list []due
	err := a.each(func(rows *sql.Rows) error {
		var d due
		err := rows.Scan(&d.tenant, &d.id, &d.page, &d.wait)
		list = append(list, d)
		return err
	}, `SELECT tenant_id,CASE WHEN live THEN stripe_subscription_id ELSE checkout_id END,NOT live,
 CASE WHEN NOT live THEN ?6 WHEN period_end>0 AND period_end<?2 THEN ?7 ELSE ?8 END FROM
 (SELECT *,stripe_subscription_id<>'' AND status IN ('active','trialing','past_due','unpaid','paused','incomplete') live FROM subscriptions)
 WHERE live AND (checked_at<?1 OR period_end>0 AND period_end<?2 AND checked_at<?2)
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
		check := a.checkSubscription
		if d.page {
			check = a.checkPaidPage
		}
		checked, failed := now, check(d.id)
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

func (a *application) checkSubscription(id string) error {
	a.billingMu.Lock()
	defer a.billingMu.Unlock()
	_, err := a.syncSubscription(id)
	return err
}

// checkPaidPage applies a payment whose event has not arrived.
func (a *application) checkPaidPage(id string) error {
	var session struct{ Status, Subscription string }
	if err := a.stripe(http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(id), nil, &session); err != nil {
		return err
	}
	if session.Status != "complete" || session.Subscription == "" {
		return nil
	}
	return a.checkSubscription(session.Subscription)
}
