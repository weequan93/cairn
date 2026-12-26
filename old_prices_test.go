package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// Stripe prices cannot change, so a new amount means a new price ID while
// earlier subscribers stay on the old one.
func TestSubscriptionWithAnOldPrice(t *testing.T) {
	p := newPayingInstance(t)
	state := func(tenant string) subscription {
		t.Helper()
		s, _, err := loadSubscription(p.s.catalog, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	unknown := func() []string {
		t.Helper()
		out, err := p.a.platformHealth(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(platformStatus).UnknownPrices
	}
	change := func(status string) subscription {
		t.Helper()
		p.stripe.set("sub_1", p.tenant, "price_team", status)
		p.announce("sub_1")
		return state(p.tenant)
	}
	change("active")
	p.a.options.Stripe.Prices = map[string]string{"team_monthly": "price_team_2", "business_monthly": "price_business"}

	if s := change("past_due"); s.Plan != "team" || s.Status != "past_due" || s.PastDueSince == 0 {
		t.Fatal("a failed payment was not noticed:", s)
	}
	if got := unknown(); !slices.Equal(got, []string{"price_team"}) {
		t.Fatal("the operator is not told:", got)
	}
	p.a.options.Stripe.OldPrices = map[string]string{"price_team": "team"}
	if got := unknown(); len(got) != 0 {
		t.Fatal("still reported after it was configured:", got)
	}
	p.a.options.Stripe.OldPrices = nil
	if s := change("canceled"); s.Status != "canceled" || s.effective(time.Now()).ID != "free" {
		t.Fatal("a cancelled subscription keeps its plan:", s)
	}
	if got := unknown(); len(got) != 0 {
		t.Fatal("an ended subscription is reported:", got)
	}

	// Bought just before the change: the plan is known from the payment page.
	p.owner.request("POST", "billing/checkout", map[string]string{"plan": "business", "interval": "monthly"})
	if form := p.stripe.forms[len(p.stripe.forms)-1]; !strings.Contains(form, "subscription_data%5Bmetadata%5D%5Bplan%5D=business") {
		t.Fatal("the plan is not recorded:", form)
	}
	p.stripe.set("sub_2", p.tenant, "price_gone", "active")
	p.stripe.subs["sub_2"]["metadata"].(map[string]string)["plan"] = "business"
	p.announce("sub_2")
	if s := state(p.tenant); s.Plan != "business" || !s.billed() {
		t.Fatal("a paid subscription was ignored:", s)
	}

	// Nothing says which plan: limits stay, but it cannot be bought twice.
	other := p.owner.follow("POST", "organizations", map[string]string{"name": "Other"})["tenant_id"].(string)
	p.stripe.set("sub_3", other, "price_gone", "active")
	p.announce("sub_3")
	if s := state(other); s.Plan != "free" || !s.billed() {
		t.Fatal(s)
	}
	p.owner.call("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "monthly"}, 409)
	// The next check after configuring it, within an hour, sets the plan.
	p.a.options.Stripe.OldPrices = map[string]string{"price_gone": "business"}
	if err := p.a.checkSubscriptions(t.Context(), time.Now().Add(overdueCheck+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s := state(other); s.Plan != "business" {
		t.Fatal(s)
	}
}

func TestOldPricesConfiguration(t *testing.T) {
	c := stripeConfig{SecretKey: "sk", WebhookSecret: "wh", Prices: map[string]string{"team_monthly": "price_new"}}
	for _, test := range []struct {
		old map[string]string
		ok  bool
	}{
		{map[string]string{"price_old": "team", "price_older": "business"}, true},
		{map[string]string{"price_new": "team"}, true},
		{map[string]string{"price_new": "business"}, false},
		{map[string]string{"price_old": "free"}, false},
		{map[string]string{"price_old": "team_monthly"}, false},
		{map[string]string{"": "team"}, false},
	} {
		c.OldPrices = test.old
		if err := checkStripe(c, "https://logs.example.test"); (err == nil) != test.ok {
			t.Error(test.old, err)
		}
	}
}
