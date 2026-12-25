package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const testWebhookSecret = "whsec_test"

// A stand-in for Stripe holding one subscription per id.
type fakeStripe struct {
	server *httptest.Server
	subs   map[string]map[string]any
	forms  []string
	lists  []string            // queries that listed subscriptions
	pages  []map[string]string // checkout sessions, oldest first
	// afterPage runs once a page has been looked up.
	afterPage func(map[string]string)
	// noCustomer refuses requests that name a customer.
	noCustomer bool
}

func newFakeStripe(t *testing.T) *fakeStripe {
	f := &fakeStripe{subs: map[string]map[string]any{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, _ := r.BasicAuth(); user != "sk_test" || r.Header.Get("Stripe-Version") != stripeVersion {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "POST":
			r.ParseForm()
			f.forms = append(f.forms, r.URL.Path+" "+r.PostForm.Encode())
			if f.noCustomer && r.PostForm.Get("customer") != "" {
				send(w, 400, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "resource_missing", "param": "customer"}})
				return
			}
			if r.URL.Path == "/v1/checkout/sessions" {
				page := map[string]string{"id": fmt.Sprintf("cs_%d", len(f.pages)+1), "status": "open"}
				f.pages = append(f.pages, page)
				send(w, 200, map[string]string{"id": page["id"], "url": "https://pay.example.test/" + page["id"]})
				return
			}
			if page := f.page(r.URL.Path); page != nil {
				if page["status"] != "open" {
					w.WriteHeader(400)
					return
				}
				page["status"] = "expired"
			}
			send(w, 200, map[string]string{"url": "https://pay.example.test" + r.URL.Path})
		case f.page(r.URL.Path) != nil:
			page := f.page(r.URL.Path)
			send(w, 200, page)
			if f.afterPage != nil {
				f.afterPage(page)
			}
		case r.URL.Path == "/v1/subscriptions":
			// One per page, in the order of their ids, without the ended ones.
			f.lists = append(f.lists, r.URL.RawQuery)
			ids := slices.Sorted(maps.Keys(f.subs))
			ids = slices.DeleteFunc(ids, func(id string) bool {
				return f.subs[id]["status"] == "canceled" || id <= r.URL.Query().Get("starting_after")
			})
			data := []any{}
			if len(ids) > 0 {
				data = append(data, f.subs[ids[0]])
			}
			send(w, 200, map[string]any{"data": data, "has_more": len(ids) > 1})
		case strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			sub, ok := f.subs[strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/")]
			if !ok {
				w.WriteHeader(404)
				return
			}
			send(w, 200, sub)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeStripe) page(path string) map[string]string {
	for _, page := range f.pages {
		if strings.TrimSuffix(path, "/expire") == "/v1/checkout/sessions/"+page["id"] {
			return page
		}
	}
	return nil
}

func (f *fakeStripe) set(id, tenant, price, status string) {
	f.subs[id] = map[string]any{"id": id, "status": status, "customer": "cus_1", "metadata": map[string]string{"tenant": tenant},
		"items": map[string]any{"data": []any{map[string]any{"price": map[string]string{"id": price}, "current_period_end": time.Now().Add(30 * day).Unix()}}}}
}

func stripeSignature(body, secret string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

type payingInstance struct {
	*signupInstance
	stripe *fakeStripe
	owner  *webClient
	tenant string
	events int
}

func newPayingInstance(t *testing.T) *payingInstance {
	p := &payingInstance{signupInstance: newSignupInstance(t, "open"), stripe: newFakeStripe(t)}
	p.a.options.PublicURL = "https://logs.example.test"
	p.a.options.Stripe = stripeConfig{SecretKey: "sk_test", WebhookSecret: testWebhookSecret,
		Prices: map[string]string{"team_monthly": "price_team", "business_monthly": "price_business"}}
	p.a.stripeBase = p.stripe.server.URL
	p.h = p.a.routes()
	p.owner, _ = p.signIn("kim-sub", "kim@example.test")
	p.tenant = p.owner.follow("POST", "organizations", map[string]string{"name": "Acme"})["tenant_id"].(string)
	return p
}

func (p *payingInstance) deliver(body, signature string) int {
	r := httptest.NewRequest("POST", "http://127.0.0.1/api/v1/billing/stripe", strings.NewReader(body))
	r.Header.Set("Stripe-Signature", signature)
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w.Code
}

// announce sends a signed event saying the subscription changed.
func (p *payingInstance) announce(id string) {
	p.t.Helper()
	p.events++
	body := fmt.Sprintf(`{"id":"evt_%d","type":"customer.subscription.updated","data":{"object":{"id":%q}}}`, p.events, id)
	if code := p.deliver(body, stripeSignature(body, testWebhookSecret, time.Now())); code != 200 {
		p.t.Fatal("event refused:", code)
	}
}

func (p *payingInstance) plan() map[string]any { return p.owner.request("GET", "plan", nil) }

func (p *payingInstance) limits() pricePlan {
	s, _, err := loadSubscription(p.s.catalog, p.tenant)
	if err != nil {
		p.t.Fatal(err)
	}
	return s.effective(time.Now())
}

func TestWebhookNeedsAValidSignature(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	body := `{"id":"evt_x","type":"customer.subscription.updated","data":{"object":{"id":"sub_1"}}}`
	for name, header := range map[string]string{
		"none":         "",
		"wrong secret": stripeSignature(body, "whsec_other", time.Now()),
		"other body":   stripeSignature(body+" ", testWebhookSecret, time.Now()),
		"old":          stripeSignature(body, testWebhookSecret, time.Now().Add(-time.Hour)),
	} {
		if code := p.deliver(body, header); code != 400 {
			t.Error(name, "accepted:", code)
		}
	}
	if p.limits().ID != "free" {
		t.Fatal("an unsigned event changed the plan")
	}
}

func TestSubscriptionSetsThePlan(t *testing.T) {
	p := newPayingInstance(t)
	if out := p.plan(); out["plan"].(map[string]any)["id"] != "free" || out["retention_days"] != 3.0 {
		t.Fatal(out)
	}
	if got := p.owner.call("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "monthly"}, 200).Body.String(); !strings.Contains(got, "pay.example.test") {
		t.Fatal(got)
	}
	form := p.stripe.forms[0]
	for _, want := range []string{"price_team", "client_reference_id=" + p.tenant, "customer_email=kim%40example.test"} {
		if !strings.Contains(form, want) {
			t.Error("checkout lacks", want, form)
		}
	}
	p.owner.call("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "hourly"}, 422)
	p.owner.call("POST", "billing/portal", map[string]any{}, 409) // nothing bought yet

	p.stripe.set("sub_1", p.tenant, "price_team", "active")
	p.announce("sub_1")
	q, err := p.s.quotaFor(p.tenant)
	if err != nil || p.limits().ID != "team" || q.BytesMonthly != 30_000_000_000 {
		t.Fatal(p.limits().ID, q, err)
	}
	p.owner.call("POST", "billing/checkout", map[string]string{"plan": "business", "interval": "monthly"}, 409)
	p.owner.call("POST", "billing/portal", map[string]any{}, 200)

	// The same event again is not applied twice, even if the data changed.
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	body := `{"id":"evt_1","type":"customer.subscription.updated","data":{"object":{"id":"sub_1"}}}`
	p.deliver(body, stripeSignature(body, testWebhookSecret, time.Now()))
	if p.limits().ID != "team" {
		t.Error("a repeated event was applied")
	}

	// An old cancelled subscription cannot undo the running one.
	p.stripe.set("sub_old", p.tenant, "price_team", "canceled")
	p.announce("sub_old")
	if p.limits().ID != "team" {
		t.Error("a stale subscription cancelled the current one")
	}

	// Cancelled: free limits at once, but the longer retention waits.
	p.stripe.set("sub_1", p.tenant, "price_team", "canceled")
	p.announce("sub_1")
	if out := p.plan(); out["plan"].(map[string]any)["id"] != "free" || out["retention_days"] != 14.0 {
		t.Fatal(out)
	}
	cfg, _, err := p.s.retentionFor(p.tenant)
	if err != nil || cfg.Default != 14 {
		t.Fatal("data would be deleted immediately", cfg, err)
	}
}

func TestOverduePaymentPausesThenFallsBack(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_team", "past_due")
	p.announce("sub_1")
	overdue := func(age time.Duration) error {
		if _, err := p.s.catalog.Exec("UPDATE subscriptions SET past_due_since=? WHERE tenant_id=?", time.Now().Add(-age).UnixMilli(), p.tenant); err != nil {
			t.Fatal(err)
		}
		return p.s.checkQuota(p.tenant, 1, 10)
	}
	if err := overdue(6 * day); err != nil || p.limits().ID != "team" {
		t.Fatal("grace period:", err, p.limits().ID)
	}
	if err := overdue(8 * day); err == nil || !strings.Contains(err.Error(), "PAYMENT_OVERDUE") {
		t.Fatal("writes continued unpaid:", err)
	}
	p.owner.call("GET", "overview", nil, 200) // reading still works
	if err := overdue(31 * day); err != nil || p.limits().ID != "free" {
		t.Fatal("after 30 days:", err, p.limits().ID)
	}
	if s, _, _ := loadSubscription(p.s.catalog, p.tenant); s.retentionDays(time.Now()) != 14 {
		t.Error("retention dropped without its grace period")
	}
}

func TestFreePlanLimits(t *testing.T) {
	p := newPayingInstance(t)
	// Two members: the owner and one more.
	p.owner.call("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "viewer"}, 200)
	p.owner.call("POST", "invitations", map[string]string{"email": "lee@example.test", "role": "viewer"}, 402)
	p.owner.call("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "admin"}, 200) // replaces the first
	p.join(p.owner, "sam-sub", "sam@example.test", "viewer")
	p.owner.call("POST", "invitations", map[string]string{"email": "lee@example.test", "role": "viewer"}, 402)

	p.owner.call("POST", "alerts", alertRule{Name: "n", Metric: "ingest_events", WindowMinutes: 1, Threshold: 1, Severity: "warning"}, 402)

	var policy retention
	if err := json.Unmarshal(p.owner.call("GET", "retention", nil, 200).Body.Bytes(), &policy); err != nil || policy.Default != 3 {
		t.Fatal(policy, err)
	}
	for _, days := range []int{0, 4} {
		p.owner.call("PUT", "retention", map[string]any{"default_days": days, "overrides": map[string]int{}, "dry_run": true}, 402)
	}
	p.owner.call("PUT", "retention", map[string]any{"default_days": 2, "overrides": map[string]int{}, "dry_run": true}, 200)

	// The operator's own policy does not reach a customer on a plan.
	if err := setSetting(p.s.catalog, "retention", retention{Default: 1}); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := p.s.retentionFor(p.tenant); err != nil || cfg.Default != 3 {
		t.Fatal(cfg, err)
	}
}

func TestPlanManagedQuotaAndConfiguration(t *testing.T) {
	p := newPayingInstance(t)
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	admin.call("PUT", "quota?tenant="+p.tenant, tenantQuota{EventsMonthly: 1}, 409)
	admin.call("PUT", "quota", tenantQuota{EventsMonthly: 100}, 200) // managed by hand
	prices := map[string]string{"team_monthly": "price_1"}
	good := stripeConfig{SecretKey: "sk", WebhookSecret: "whsec", Prices: prices}
	if err := checkStripe(stripeConfig{}, ""); err != nil {
		t.Fatal(err)
	}
	if err := checkStripe(good, "https://logs.example.test"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]stripeConfig{
		"no secret":   {WebhookSecret: "whsec", Prices: prices},
		"no webhook":  {SecretKey: "sk", Prices: prices},
		"no prices":   {SecretKey: "sk", WebhookSecret: "whsec"},
		"unknown key": {SecretKey: "sk", WebhookSecret: "whsec", Prices: map[string]string{"gold_monthly": "price_1"}},
	} {
		if checkStripe(c, "https://logs.example.test") == nil {
			t.Error("accepted", name)
		}
	}
	if checkStripe(good, "") == nil {
		t.Error("accepted a configuration without public_url")
	}
}

func TestOnlyOnePaymentPageCanBePaid(t *testing.T) {
	p := newPayingInstance(t)
	buy := func(status int) string {
		t.Helper()
		return p.owner.call("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "monthly"}, status).Body.String()
	}
	pay := func(page map[string]string, sub string) {
		p.stripe.set(sub, p.tenant, "price_team", "active")
		page["status"], page["subscription"] = "complete", sub
	}
	buy(200)
	buy(200)
	if first, second := p.stripe.pages[0]["status"], p.stripe.pages[1]["status"]; first != "expired" || second != "open" {
		t.Fatal(first, second)
	}

	// Paid between looking and ending: no new page.
	p.stripe.afterPage = func(page map[string]string) { pay(page, "sub_1") }
	buy(503)
	p.stripe.afterPage = nil
	// Paid, but the webhook has not arrived.
	if got := buy(409); !strings.Contains(got, "ALREADY_SUBSCRIBED") || p.limits().ID != "team" {
		t.Error(got, p.limits().ID)
	}
	if len(p.stripe.pages) != 2 {
		t.Error("another page was opened", p.stripe.pages)
	}

	// Once it has ended, buying again works, as the same customer.
	p.stripe.set("sub_1", p.tenant, "price_team", "canceled")
	p.announce("sub_1")
	buy(200)
	if last := p.stripe.forms[len(p.stripe.forms)-1]; !strings.Contains(last, "customer=cus_1") {
		t.Error(last)
	}
	// The first payment is still being settled.
	p.stripe.set("sub_2", p.tenant, "price_team", "incomplete")
	p.stripe.pages[2]["status"], p.stripe.pages[2]["subscription"] = "complete", "sub_2"
	buy(409)

	// Pages of another Stripe account do not block buying.
	if _, err := p.s.catalog.Exec("UPDATE subscriptions SET checkout_id='cs_test_gone'"); err != nil {
		t.Fatal(err)
	}
	buy(200)

	release, err := p.a.holdCheckout(p.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if got := buy(409); !strings.Contains(got, "CHECKOUT_BUSY") {
		t.Error(got)
	}
	release()
	buy(200)
}

func TestClosingEndsThePaymentPage(t *testing.T) {
	for _, paid := range []bool{false, true} {
		p := newPayingInstance(t)
		p.owner.call("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "monthly"}, 200)
		page := p.stripe.pages[0]
		if paid {
			p.stripe.set("sub_1", p.tenant, "price_team", "active")
			page["status"], page["subscription"] = "complete", "sub_1"
		}
		p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
		last := p.stripe.forms[len(p.stripe.forms)-1]
		if !paid && page["status"] != "expired" {
			t.Error("a closed organisation can still be paid for")
		}
		if paid && last != "/v1/subscriptions/sub_1 cancel_at_period_end=true" {
			t.Error("renewal not stopped:", last)
		}
	}
}
