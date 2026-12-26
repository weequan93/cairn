package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Payments go through Stripe's hosted checkout and customer portal, so card
// details never reach Cairn. A webhook only says that something changed; the
// subscription is then read back from Stripe, so delivery order does not matter.
// checkSubscriptions makes up for events that never arrive.

const (
	stripeAPIBase   = "https://api.stripe.com"
	stripeVersion   = "2026-12-16.endive"
	stripeTolerance = 5 * time.Minute
)

type stripeConfig struct {
	// Prices maps team_monthly, team_yearly, business_monthly and
	// business_yearly to Stripe price IDs.
	Prices map[string]string `json:"prices"`
	// OldPrices maps price IDs that are no longer sold to their plan. Stripe
	// prices cannot change, so earlier subscribers stay on the one they bought.
	OldPrices     map[string]string `json:"old_prices"`
	SecretKey     string            `json:"-"`
	WebhookSecret string            `json:"-"`
}

func (c stripeConfig) enabled() bool { return c.SecretKey != "" }

func (c stripeConfig) planFor(price string) string {
	for name, id := range c.Prices {
		if id == price {
			plan, _, _ := strings.Cut(name, "_")
			return plan
		}
	}
	return c.OldPrices[price]
}

// paidPlan reports whether this names a plan that is sold.
func paidPlan(id string) bool { return id != "free" && planByID(id).ID == id }

// errStripeMissing means Stripe does not know the object that was asked for.
var errStripeMissing = failure(503, "PAYMENT_PROVIDER", "The payment service does not know this item", "Contact the operator.")

// errNoCustomer means that about the customer named in a request: it was
// deleted, or belongs to another Stripe account or mode.
var errNoCustomer = failure(409, "BILLING_RESET", "The payment service no longer knows this organisation", "Choose a plan again.")

func (a *application) stripe(method, path string, form url.Values, out any) error {
	base := a.stripeBase
	if base == "" {
		base = stripeAPIBase
	}
	req, err := http.NewRequest(method, base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(a.options.Stripe.SecretKey, "")
	req.Header.Set("Stripe-Version", stripeVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := &http.Client{Transport: a.stripeTransport, Timeout: 10 * time.Second, CheckRedirect: noRedirect}
	unavailable := failure(503, "PAYMENT_PROVIDER", "The payment service did not answer", "Retry in a moment.")
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("payment service unreachable", "error", err)
		return unavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		var refused struct {
			Error struct{ Type, Code, Message, Param string }
		}
		json.Unmarshal(raw, &refused)
		slog.Warn("payment service refused a request", "path", path, "status", resp.StatusCode, "code", refused.Error.Code, "message", refused.Error.Message)
		if err == nil && resp.StatusCode == http.StatusNotFound {
			return errStripeMissing
		}
		if err == nil && refused.Error.Code == "resource_missing" && refused.Error.Param == "customer" {
			return errNoCustomer
		}
		return unavailable
	}
	return json.Unmarshal(raw, out)
}

// payer is the subscription of an organisation that can pay, or why it cannot.
func (a *application) payer(r *http.Request) (string, subscription, error) {
	tenant := tenantOrDefault(identity(r.Context()).TenantID)
	if !a.options.Stripe.enabled() {
		return "", subscription{}, failure(409, "PAYMENTS_DISABLED", "Payments are not configured", "Contact the operator.")
	}
	s, planned, err := loadSubscription(a.catalog, tenant)
	if err == nil && !planned {
		err = failure(409, "NOT_ON_A_PLAN", "This organisation is managed by the operator", "Contact the operator.")
	}
	if err != nil {
		return "", s, err
	}
	return tenant, s, a.limiters.check("billing:"+tenant, 10)
}

// running reports whether Stripe is still billing this subscription.
func running(status string) bool {
	return status == "active" || status == "trialing" || status == "past_due" || status == "unpaid" || status == "paused"
}

type redirect struct {
	URL string `json:"url"`
}

// holdCheckout keeps two requests from replacing one payment page at once.
func (a *application) holdCheckout(tenant string) (func(), error) {
	if _, busy := a.checkoutBusy.LoadOrStore(tenant, true); busy {
		return nil, failure(409, "CHECKOUT_BUSY", "A payment page is already being opened", "Retry in a moment.")
	}
	return func() { a.checkoutBusy.Delete(tenant) }, nil
}

// endCheckout makes the last payment page unusable, so that only one can ever
// be paid. If it was paid already, the subscription is applied without waiting
// for the webhook, and paid is true. The caller holds the checkout.
func (a *application) endCheckout(tenant string) (paid bool, err error) {
	var id string
	err = a.catalog.QueryRow("SELECT checkout_id FROM subscriptions WHERE tenant_id=?", tenant).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (id == "" || !a.options.Stripe.enabled()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	path := "/v1/checkout/sessions/" + url.PathEscape(id)
	var session struct{ Status, Subscription string }
	if err := a.stripe(http.MethodGet, path, nil, &session); errors.Is(err, errStripeMissing) {
		return false, nil // made with the keys of another Stripe account or mode
	} else if err != nil {
		return false, err
	}
	switch session.Status {
	case "open":
		// Stripe refuses this if the page was paid in the meantime.
		var out struct{}
		return false, a.stripe(http.MethodPost, path+"/expire", nil, &out)
	case "complete":
		if session.Subscription == "" {
			return false, nil
		}
		a.billingMu.Lock()
		defer a.billingMu.Unlock()
		status, err := a.syncSubscription(session.Subscription)
		if errors.Is(err, errStripeMissing) {
			return false, nil
		}
		// An incomplete one still waits for its first payment.
		return running(status) || status == "incomplete", err
	}
	return false, nil
}

func (a *application) checkout(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Plan     string `json:"plan"`
		Interval string `json:"interval"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	price := a.options.Stripe.Prices[in.Plan+"_"+in.Interval]
	if price == "" {
		return nil, invalid("Choose an available plan and billing interval")
	}
	tenant, s, err := a.payer(r)
	if err != nil {
		return nil, err
	}
	release, err := a.holdCheckout(tenant)
	if err != nil {
		return nil, err
	}
	defer release()
	paid, err := a.endCheckout(tenant)
	if err != nil {
		return nil, err
	}
	// Read again: a payment may have arrived since.
	if s, _, err = loadSubscription(a.catalog, tenant); err != nil {
		return nil, err
	}
	if !paid && s.ID != "" && running(s.Status) {
		// Ask before refusing: one that Stripe does not know can never be changed there.
		if err := a.checkSubscription(tenant, s.ID, time.Now()); err != nil && !errors.Is(err, errStripeMissing) {
			return nil, err
		}
		if s, _, err = loadSubscription(a.catalog, tenant); err != nil {
			return nil, err
		}
	}
	if paid || s.billed() {
		return nil, failure(409, "ALREADY_SUBSCRIBED", "This organisation already has a subscription", "Change it in the billing portal.")
	}
	page := a.options.PublicURL + "/console/plan.html"
	form := url.Values{
		"mode": {"subscription"}, "line_items[0][price]": {price}, "line_items[0][quantity]": {"1"},
		"success_url": {page + "?checkout=done"}, "cancel_url": {page},
		"client_reference_id": {tenant}, "subscription_data[metadata][tenant]": {tenant},
		// Only read when the price is unknown: the portal can change the plan later.
		"subscription_data[metadata][plan]": {in.Plan},
	}
	email, err := a.accountEmail(identity(r.Context()).ID)
	if err != nil {
		return nil, err
	}
	var out struct{ ID, URL string }
	err = errNoCustomer
	if s.Customer != "" {
		form.Set("customer", s.Customer)
		err = a.stripe(http.MethodPost, "/v1/checkout/sessions", form, &out)
		form.Del("customer")
	}
	if errors.Is(err, errNoCustomer) {
		if email != "" {
			form.Set("customer_email", email)
		}
		err = a.stripe(http.MethodPost, "/v1/checkout/sessions", form, &out)
	}
	if err != nil {
		return nil, err
	}
	// Recorded before the page is handed out, so it can always be ended.
	now := time.Now().UnixMilli()
	if _, err := a.catalog.Exec("UPDATE subscriptions SET checkout_id=?,checkout_at=?,checked_at=? WHERE tenant_id=?", out.ID, now, now, tenant); err != nil {
		return nil, err
	}
	return redirect{out.URL}, logAction(a.catalog, identity(r.Context()), "billing_checkout", tenant, in.Plan+" "+in.Interval)
}

func (a *application) billingPortal(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant, s, err := a.payer(r)
	if err != nil {
		return nil, err
	}
	if s.Customer == "" {
		return nil, failure(409, "NO_CUSTOMER", "Nothing has been bought yet", "Choose a plan first.")
	}
	var out redirect
	form := url.Values{"customer": {s.Customer}, "return_url": {a.options.PublicURL + "/console/plan.html"}}
	err = a.stripe(http.MethodPost, "/v1/billing_portal/sessions", form, &out)
	if errors.Is(err, errNoCustomer) {
		// Without a subscription to look after, the customer is simply forgotten.
		if s.ID != "" && running(s.Status) {
			if check := a.checkSubscription(tenant, s.ID, time.Now()); check != nil && !errors.Is(check, errStripeMissing) {
				return nil, check
			}
		} else if _, clear := a.catalog.Exec("UPDATE subscriptions SET stripe_customer_id='' WHERE tenant_id=? AND stripe_customer_id=?", tenant, s.Customer); clear != nil {
			return nil, clear
		}
	}
	return &out, err
}

// verifyStripe checks the Stripe-Signature header: t=<seconds>,v1=<hex HMAC of
// "t.body">. Several v1 entries appear while a secret is being rotated.
func verifyStripe(header string, body []byte, secret string, now time.Time) bool {
	var stamp string
	var signatures [][]byte
	for _, part := range strings.Split(header, ",") {
		key, value, _ := strings.Cut(part, "=")
		switch key {
		case "t":
			stamp = value
		case "v1":
			if signature, err := hex.DecodeString(value); err == nil {
				signatures = append(signatures, signature)
			}
		}
	}
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || secret == "" || now.Sub(time.Unix(seconds, 0)).Abs() > stripeTolerance {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stamp + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, signature := range signatures {
		if hmac.Equal(signature, want) {
			return true
		}
	}
	return false
}

// stripeWebhook has no session: the signature is what proves the sender.
func (a *application) stripeWebhook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil || !a.options.Stripe.enabled() || !verifyStripe(r.Header.Get("Stripe-Signature"), body, a.options.Stripe.WebhookSecret, time.Now()) {
		writeFailure(w, failure(400, "SIGNATURE", "The event could not be verified", "Check the endpoint signing secret."))
		return
	}
	if err := a.handleStripeEvent(body); err != nil {
		writeFailure(w, err) // Stripe retries anything but success
		return
	}
	send(w, 200, map[string]bool{"received": true})
}

func (a *application) handleStripeEvent(body []byte) error {
	var event struct {
		ID, Type string
		Data     struct {
			Object struct {
				ID           string `json:"id"`
				Subscription string `json:"subscription"`
				Parent       struct {
					Details struct {
						Subscription string `json:"subscription"`
					} `json:"subscription_details"`
				} `json:"parent"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &event); err != nil || event.ID == "" {
		return invalid("Not a Stripe event")
	}
	object := event.Data.Object
	var id string
	switch event.Type {
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		id = object.ID
	case "checkout.session.completed":
		id = object.Subscription
	case "invoice.paid", "invoice.payment_failed":
		if id = object.Parent.Details.Subscription; id == "" {
			id = object.Subscription
		}
	}
	if id == "" {
		return nil
	}
	// One at a time, so an older read cannot overwrite a newer one.
	a.billingMu.Lock()
	defer a.billingMu.Unlock()
	var seen int
	if err := a.catalog.QueryRow("SELECT count(*) FROM stripe_events WHERE id=?", event.ID).Scan(&seen); err != nil || seen > 0 {
		return err
	}
	if _, err := a.syncSubscription(id); err != nil {
		return err
	}
	_, err := a.catalog.Exec("INSERT OR IGNORE INTO stripe_events(id,type,received_at) VALUES(?,?,?)", event.ID, event.Type, time.Now().UnixMilli())
	return err
}

// syncSubscription copies a subscription from Stripe and returns its status there.
func (a *application) syncSubscription(id string) (string, error) {
	var remote struct {
		ID, Status, Customer string
		CancelAtPeriodEnd    bool  `json:"cancel_at_period_end"`
		CancelAt             int64 `json:"cancel_at"`
		Metadata             map[string]string
		Items                struct {
			Data []struct {
				Price struct {
					ID string `json:"id"`
				} `json:"price"`
				PeriodEnd int64 `json:"current_period_end"`
			} `json:"data"`
		} `json:"items"`
	}
	if err := a.stripe(http.MethodGet, "/v1/subscriptions/"+url.PathEscape(id), nil, &remote); err != nil {
		return "", err
	}
	tenant := remote.Metadata["tenant"]
	if tenant == "" || len(remote.Items.Data) == 0 {
		slog.Warn("subscription without an organisation ignored", "subscription", id)
		return remote.Status, nil
	}
	item := remote.Items.Data[0]
	bought := a.options.Stripe.planFor(item.Price.ID)
	unknown := ""
	if bought == "" {
		slog.Error("subscription uses a price that is not configured; add it to stripe.old_prices", "subscription", id, "price", item.Price.ID)
		if running(remote.Status) {
			unknown = item.Price.ID
		}
	}
	now := time.Now()
	return remote.Status, inTx(a.catalog, func(tx *sql.Tx) error {
		old, planned, err := loadSubscription(tx, tenant)
		if err != nil {
			return err
		}
		if !planned {
			slog.Warn("subscription for an organisation without a plan ignored", "subscription", id, "tenant", tenant)
			return nil
		}
		// A late event about a replaced subscription must not undo the current one.
		if old.ID != "" && old.ID != remote.ID && old.billed() {
			if running(remote.Status) {
				slog.Error("organisation has two running subscriptions; cancel one in Stripe", "tenant", tenant, "kept", old.ID, "other", remote.ID)
			}
			return nil
		}
		plan := bought
		if plan == "" {
			// The price only says which plan it is. Payment and cancellation
			// count all the same, and the subscription must not be bought twice.
			plan = "free"
			if old.ID == remote.ID && old.Plan != "free" {
				plan = old.Plan
			} else if paidPlan(remote.Metadata["plan"]) {
				plan = remote.Metadata["plan"]
			}
		}
		next := subscription{Plan: plan, Status: remote.Status, Customer: remote.Customer, ID: remote.ID,
			PeriodEnd: item.PeriodEnd * 1000, Cancelling: remote.CancelAtPeriodEnd || remote.CancelAt > 0}
		if next.Status == "past_due" || next.Status == "unpaid" {
			next.PastDueSince = old.PastDueSince
			if next.PastDueSince == 0 {
				next.PastDueSince = now.UnixMilli()
			}
		}
		old.keepAfter(&next, now)
		if _, err := tx.Exec(`UPDATE subscriptions SET plan=?,status=?,stripe_customer_id=?,stripe_subscription_id=?,period_end=?,past_due_since=?,cancelling=?,keep_days=?,keep_until=?,missing_since=0,unknown_price=?,updated_at=? WHERE tenant_id=?`,
			next.Plan, next.Status, next.Customer, next.ID, next.PeriodEnd, next.PastDueSince, next.Cancelling, next.KeepDays, next.KeepUntil, unknown, now.UnixMilli(), tenant); err != nil {
			return err
		}
		if next.Plan == old.Plan && next.Status == old.Status && next.Cancelling == old.Cancelling {
			return nil
		}
		return logAction(tx, principal{ID: "stripe", TenantID: tenant}, "subscription_update", next.ID, next.Plan+" "+next.Status)
	})
}

// checkStripe validates the payment configuration at start-up.
func checkStripe(c stripeConfig, publicURL string) error {
	if c.SecretKey == "" && c.WebhookSecret == "" && len(c.Prices) == 0 {
		return nil
	}
	if c.SecretKey == "" || c.WebhookSecret == "" || len(c.Prices) == 0 || publicURL == "" {
		return errors.New("payments need public_url, stripe.prices, CAIRN_STRIPE_SECRET_KEY and CAIRN_STRIPE_WEBHOOK_SECRET")
	}
	for name, id := range c.Prices {
		switch name {
		case "team_monthly", "team_yearly", "business_monthly", "business_yearly":
		default:
			return errors.New("stripe.prices keys are team_monthly, team_yearly, business_monthly and business_yearly")
		}
		if !validName(id, 200) {
			return errors.New("stripe.prices holds Stripe price IDs")
		}
	}
	for id, plan := range c.OldPrices {
		if !validName(id, 200) || !paidPlan(plan) {
			return errors.New("stripe.old_prices maps Stripe price IDs to team or business")
		}
		for name, sold := range c.Prices {
			if sold == id && !strings.HasPrefix(name, plan+"_") {
				return errors.New("stripe.old_prices gives " + id + " another plan than stripe.prices")
			}
		}
	}
	return nil
}
