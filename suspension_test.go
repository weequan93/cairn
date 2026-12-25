package main

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (p *payingInstance) setStatus(status string) map[string]any {
	p.t.Helper()
	admin := &webClient{t: p.t, h: p.h}
	admin.login("admin")
	return admin.request("PUT", "tenants/"+p.tenant, map[string]string{"status": status})
}

func TestSuspensionStopsCollection(t *testing.T) {
	const pause, resume = "/v1/subscriptions/sub_1 pause_collection%5Bbehavior%5D=void", "/v1/subscriptions/sub_1 pause_collection="
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_team", "active")
	p.announce("sub_1")
	last := func() string { return p.stripe.forms[len(p.stripe.forms)-1] }

	p.setStatus("suspended")
	if last() != pause {
		t.Fatal("still collecting:", last())
	}
	sent := len(p.stripe.forms)
	if err := p.a.syncCollection(); err != nil || len(p.stripe.forms) != sent {
		t.Fatal("told Stripe twice", p.stripe.forms, err)
	}
	p.setStatus("active")
	if last() != resume {
		t.Fatal("collection not resumed:", last())
	}

	// Stripe is down: the organisation is suspended anyway, and it catches up.
	base := p.a.stripeBase
	p.a.stripeBase = "http://127.0.0.1:1"
	if out := p.setStatus("suspended"); out["status"] != "suspended" || out["billing_pending"] != true {
		t.Fatal(out)
	}
	p.a.stripeBase = base
	if err := p.a.syncCollection(); err != nil || last() != pause {
		t.Fatal("not tried again:", last(), err)
	}
}

func TestSuspendedOrganisationCanLeave(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "keep me")
	p.setStatus("suspended")
	p.a.sessionMu.Lock()
	clear(p.a.sessions)
	p.a.sessionMu.Unlock()

	owner, landed := p.signIn("kim-sub", "kim@example.test")
	if owner == nil {
		t.Fatal("cannot sign in:", landed)
	}
	if s := owner.request("GET", "session", nil); s["organisation_status"] != "suspended" || s["role"] != "owner" {
		t.Fatal(s)
	}
	for _, path := range []string{"overview", "plan", "notices", "members", "keys", "usage"} {
		owner.call("GET", path, nil, 403)
	}
	owner.call("POST", "billing/portal", map[string]any{}, 403)
	owner.call("POST", "logs/search", map[string]any{}, 403)
	if body := owner.call("GET", "organization/export", nil, 200).Body.String(); !strings.Contains(body, "keep me") {
		t.Fatal("export is empty:", body)
	}
	viewer := signIn(t, p.a, p.h, p.tenant, "viewer")
	viewer.call("GET", "organization/export", nil, 403)

	owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	back := owner.follow("POST", "organizations/"+p.tenant+"/restore", nil)
	if back["organisation_status"] != "suspended" {
		t.Fatal("closing and undoing it lifted the suspension", back)
	}
	owner.call("GET", "overview", nil, 403)
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"x"}`), 403)

	// With another organisation, sign-in goes there first.
	owner.follow("POST", "organizations", map[string]string{"name": "Second"})
	again, _ := p.signIn("kim-sub", "kim@example.test")
	if s := again.request("GET", "session", nil); s["organisation_status"] != "active" {
		t.Fatal("signed in to the suspended one", s)
	}
	again.follow("POST", "organizations/"+p.tenant+"/session", nil)

	// A stranger gains nothing.
	eve, _ := p.signIn("eve-sub", "eve@example.test")
	eve.call("POST", "organizations/"+p.tenant+"/session", nil, 403)
}

func TestNoticesAreShownAndMailedOnce(t *testing.T) {
	p := newPayingInstance(t)
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	kinds := func() []string {
		out := []string{}
		for _, item := range p.owner.request("GET", "notices", nil)["items"].([]any) {
			out = append(out, item.(map[string]any)["kind"].(string))
		}
		return out
	}
	tick := func(at time.Time, want int, part string) {
		t.Helper()
		for range 2 { // the second run must add nothing
			if err := p.a.mailNotices(t.Context(), at); err != nil {
				t.Fatal(err)
			}
		}
		got := mail.received(t)
		if len(got) != want || want > 0 && !strings.Contains(got[want-1], part) {
			t.Fatalf("%d mails, want %d with %q: %q", len(got), want, part, got)
		}
	}
	now := time.Now()
	tick(now, 0, "")
	free := plans[0].BytesMonthly
	p.s.recordUsage(p.tenant, "ingest_bytes", free*85/100, "test")
	if got := kinds(); !slices.Equal(got, []string{"bytes_near"}) {
		t.Fatal(got)
	}
	mail.mu.Lock()
	mail.reject = true
	mail.mu.Unlock()
	tick(now, 0, "")
	mail.mu.Lock()
	mail.reject = false
	mail.mu.Unlock()
	tick(now.Add(noticeMailRetry), 1, "已使用 85%")

	// A refused batch leaves the total below the limit.
	if err := p.s.checkQuota(p.tenant, 1, free/5); err == nil {
		t.Fatal("over the limit")
	}
	if got := kinds(); !slices.Equal(got, []string{"bytes_full"}) {
		t.Fatal(got)
	}
	tick(now, 2, "写入额度已用完")

	// A bigger plan clears it; a failed payment is a new matter.
	p.stripe.set("sub_1", p.tenant, "price_team", "active")
	p.announce("sub_1")
	if got := kinds(); len(got) != 0 {
		t.Fatal("still shown after upgrading", got)
	}
	p.stripe.set("sub_1", p.tenant, "price_team", "past_due")
	p.announce("sub_1")
	tick(now.Add(time.Minute), 3, "扣款没有成功")
	p.s.catalog.Exec("UPDATE subscriptions SET past_due_since=? WHERE tenant_id=?", now.Add(-8*day).UnixMilli(), p.tenant)
	if got := kinds(); !slices.Equal(got, []string{"payment_writes_paused"}) {
		t.Fatal(got)
	}
	tick(now, 4, "新日志会被拒绝")

	// Nothing old is sent when mail starts working much later.
	p.s.catalog.Exec("UPDATE subscriptions SET past_due_since=? WHERE tenant_id=?", now.Add(-9*day).UnixMilli(), p.tenant)
	p.s.recordNotice(p.tenant, "payment_writes_paused", strconv.FormatInt(now.Add(-9*day).UnixMilli(), 10), now.Add(-2*day))
	tick(now, 4, "新日志会被拒绝")
}
