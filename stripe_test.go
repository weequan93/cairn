package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
			send(w, 200, map[string]string{"url": "https://pay.example.test" + r.URL.Path})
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
	p.owner.call("PUT", "members/a", tenantMember{Subject: "a", Role: "viewer"}, 200)
	p.owner.call("PUT", "members/b", tenantMember{Subject: "b", Role: "viewer"}, 402)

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
