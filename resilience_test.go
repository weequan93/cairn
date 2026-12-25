package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// The overview reads what removals change. Run with -race to be of use.
func TestOverviewDuringRemovals(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "x")
	before := p.s.usageSummaryTenant(p.tenant)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					p.s.usageSummaryTenant(p.tenant)
				}
			}
		})
	}
	const rounds = 8
	for i := range rounds {
		word := fmt.Sprintf("word%dq", i)
		post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"`+word+`"}`), 200)
		pred := lastHour(word)
		token := p.owner.request("POST", "deletions/estimate", pred)["estimate_token"]
		if code := p.owner.code("POST", "deletions", map[string]any{"predicate": pred, "estimate_token": token, "confirm": true}); code != 200 {
			t.Error("removal refused:", code)
		}
	}
	close(stop)
	wg.Wait()
	after := p.s.usageSummaryTenant(p.tenant)
	if after.Rows != before.Rows || after.Files != before.Files+rounds || before.Rows == 0 {
		t.Fatal(before, after)
	}
	if other := p.s.usageSummaryTenant("org_other"); other.Files != 0 {
		t.Fatal("counted for another organisation", other)
	}
}

func TestSubscriptionStripeDoesNotKnow(t *testing.T) {
	p := newPayingInstance(t)
	check := func(at time.Time) {
		t.Helper()
		if err := p.a.checkSubscriptions(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	since := func() int64 {
		s, _, err := loadSubscription(p.s.catalog, p.tenant)
		if err != nil {
			t.Fatal(err)
		}
		return s.MissingSince
	}
	buy := map[string]string{"plan": "team", "interval": "monthly"}
	now := time.Now()
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.announce("sub_1")
	p.owner.call("POST", "billing/checkout", buy, 409)
	known := p.stripe.subs["sub_1"]

	// The wrong key for a while changes nothing for good.
	delete(p.stripe.subs, "sub_1")
	check(now.Add(25 * time.Hour))
	if since() == 0 || p.limits().ID != "business" || p.plan()["missing_until"] == nil {
		t.Fatal("not noted, or too harsh", since(), p.limits().ID)
	}
	if out, err := p.a.platformHealth(nil, nil); err != nil || out.(platformStatus).LostPlans != 1 {
		t.Fatal(out, err)
	}
	p.stripe.subs["sub_1"] = known
	check(now.Add(27 * time.Hour))
	if since() != 0 {
		t.Fatal("still noted")
	}

	// It can be bought again at once, and that one replaces it, event or not.
	delete(p.stripe.subs, "sub_1")
	p.owner.request("POST", "billing/checkout", buy)
	if since() == 0 {
		t.Fatal("not noted when buying")
	}
	p.stripe.set("sub_2", p.tenant, "price_team", "active")
	page := p.stripe.pages[len(p.stripe.pages)-1]
	page["status"], page["subscription"] = "complete", "sub_2"
	check(now.Add(2 * time.Hour))
	if since() != 0 || p.limits().ID != "team" {
		t.Fatal(since(), p.limits().ID)
	}

	// Otherwise the plan ends after a week, and the logs keep their grace.
	delete(p.stripe.subs, "sub_2")
	for days := 2; days <= 8; days++ {
		check(now.Add(time.Duration(days) * day))
	}
	if p.limits().ID != "team" {
		t.Fatal("ended early")
	}
	end := now.Add(9*day + time.Hour)
	check(end)
	s, _, err := loadSubscription(p.s.catalog, p.tenant)
	if err != nil || s.effective(end).ID != "free" || s.Customer != "" || s.KeepDays != 14 || s.KeepUntil != end.Add(retentionGrace).UnixMilli() {
		t.Fatal(s, err)
	}
	p.owner.request("POST", "billing/checkout", buy)
}

func TestCustomerStripeDoesNotKnow(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_team", "canceled")
	p.announce("sub_1")
	p.stripe.noCustomer = true
	p.owner.request("POST", "billing/checkout", map[string]string{"plan": "team", "interval": "monthly"})
	last := p.stripe.forms[len(p.stripe.forms)-1]
	if strings.Contains(last, "customer=") || !strings.Contains(last, "customer_email=kim") {
		t.Fatal(last)
	}
	if out := p.owner.call("POST", "billing/portal", map[string]any{}, 409); !strings.Contains(fmt.Sprint(out), "BILLING_RESET") {
		t.Fatal(out)
	}
	if out := p.owner.call("POST", "billing/portal", map[string]any{}, 409); !strings.Contains(fmt.Sprint(out), "NO_CUSTOMER") {
		t.Fatal(out)
	}
}

func TestRefusedNoticeMailIsGivenUp(t *testing.T) {
	p := newPayingInstance(t)
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	mail.reject = true
	p.stripe.set("sub_1", p.tenant, "price_team", "past_due")
	p.announce("sub_1")
	now := time.Now()
	for i := range 24 * 12 {
		if err := p.a.mailNotices(t.Context(), now.Add(time.Duration(i)*noticeInterval)); err != nil {
			t.Fatal(err)
		}
	}
	if mail.refused != noticeMailAttempts {
		t.Fatal("tries in a day:", mail.refused)
	}
	for i, want := range []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute} {
		if got := mailWait(closureMailRetry, 2, i+1, day); got != want {
			t.Fatal(i, got)
		}
	}
	if got := mailWait(closureMailRetry, 2, 500, day); got != day {
		t.Fatal(got)
	}
}

func TestReplacedKeyStillInUseIsAnnounced(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	now := time.Now()
	replaced := func(name string, rotated, until, used time.Duration, more string) {
		t.Helper()
		if err := inTx(p.s.catalog, func(tx *sql.Tx) error {
			old, _, err := issueKey(tx, keySpec{Name: name, Type: "write", TenantID: p.tenant}, "", "")
			if err != nil {
				return err
			}
			next, _, err := issueKey(tx, keySpec{Name: name, Type: "write", TenantID: p.tenant}, "", old.ID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE api_keys SET created_at=? WHERE id=?", now.Add(rotated).UnixMilli(), next.ID); err != nil {
				return err
			}
			_, err = tx.Exec("UPDATE api_keys SET grace_until=?,last_used_at=?"+more+" WHERE id=?", now.Add(until).UnixMilli(), now.Add(used).UnixMilli(), old.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	replaced("forgotten", -13*time.Hour, 11*time.Hour, -time.Minute, "")
	replaced("changed", -13*time.Hour, 11*time.Hour, -10*time.Hour, "")
	replaced("early", -time.Hour, 23*time.Hour, -time.Minute, "")
	replaced("month", -20*day, 10*day, -time.Minute, "")
	replaced("over", -25*time.Hour, -time.Hour, -2*time.Hour, "")
	replaced("revoked", -13*time.Hour, 11*time.Hour, -time.Minute, ",revoked_at=1")
	items, err := p.s.notices(p.tenant, now)
	if err != nil || len(items) != 1 || items[0].Kind != "key_retiring" || items[0].Name != "forgotten" {
		t.Fatal(items, err)
	}
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	for range 2 {
		if err := p.a.mailNotices(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	if sent := mail.received(t); len(sent) != 1 || !strings.Contains(sent[0], "「forgotten」仍在使用") || !strings.Contains(sent[0], "/console/keys.html") {
		t.Fatal(sent)
	}
}

func TestAlertMailCanBeTried(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	p.join(p.owner, "lee-sub", "lee@example.test", "owner")
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	rule := map[string]any{"name": "errors", "metric": "error_logs", "window_minutes": 5, "threshold": 10, "recovery": 0, "cooldown_minutes": 60, "severity": "warning", "email": true}
	id := p.owner.request("POST", "alerts", rule)["id"].(string)
	try := func() map[string]any { return p.owner.request("POST", "alerts/"+id+"/test", map[string]any{}) }
	if out := try(); out["delivered"] != true || out["mailed_to"] != "kim@example.test" {
		t.Fatal(out)
	}
	if sent := mail.received(t); len(sent) != 1 || !strings.HasPrefix(sent[0], "<kim@example.test>") || !strings.Contains(sent[0], "没有发生告警") {
		t.Fatal("only whoever asks:", sent)
	}
	mail.mu.Lock()
	mail.reject = true
	mail.mu.Unlock()
	if out := try(); out["delivered"] != false || out["mail_failed"] != true {
		t.Fatal(out)
	}
	for range alertTestMails {
		if err := logAction(p.s.catalog, principal{ID: "kim-sub", TenantID: p.tenant}, "alert_rule_test", id, "Mailed"); err != nil {
			t.Fatal(err)
		}
	}
	p.owner.call("POST", "alerts/"+id+"/test", map[string]any{}, http.StatusTooManyRequests)
}

func TestOldRuleVersionsAreDropped(t *testing.T) {
	p := newPayingInstance(t)
	draft := map[string]any{"name": "nginx", "service": "api", "rule": map[string]any{"kind": "json"}}
	id := p.owner.request("POST", "parsers", draft)["id"].(string)
	if _, err := p.s.catalog.Exec("UPDATE parsers SET active_version=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.catalog.Exec(`WITH RECURSIVE n(v) AS (SELECT 2 UNION ALL SELECT v+1 FROM n WHERE v<60)
 INSERT INTO parser_versions(parser_id,tenant_id,version,spec,created_at) SELECT ?1,?2,v,'{"kind":"json"}',1 FROM n`, id, p.tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.catalog.Exec("UPDATE parsers SET current_version=60 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	p.owner.request("PUT", "parsers/"+id, draft)
	versions := p.owner.request("GET", "parsers/"+id, nil)["versions"].([]any)
	first, last := versions[0].(map[string]any)["version"], versions[len(versions)-1].(map[string]any)["version"]
	if len(versions) != maxParserVersions+1 || first != 61.0 || last != 1.0 {
		t.Fatal(len(versions), first, last)
	}
}

// What was bought after a backup is found again once that backup is in use.
func TestSubscriptionsBoughtAfterTheBackup(t *testing.T) {
	p := newPayingInstance(t)
	other := p.owner.follow("POST", "organizations", map[string]string{"name": "Other"})["tenant_id"].(string)
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.announce("sub_1")
	find := func() {
		t.Helper()
		if err := p.a.findSubscriptions(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(tenant string) string {
		t.Helper()
		s, _, err := loadSubscription(p.s.catalog, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return s.ID + " " + s.effective(time.Now()).ID
	}
	find()
	if len(p.stripe.lists) != 0 {
		t.Fatal("listed without a restore")
	}

	// A snapshot says when it was taken; the catalog in use does not.
	file := t.TempDir() + "/copy.sqlite"
	if err := p.s.catalogSnapshot(t.Context(), file, false, false); err != nil {
		t.Fatal(err)
	}
	copied, err := sql.Open("sqlite3", file)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	var taken string
	if err := copied.QueryRow("SELECT value FROM settings WHERE name=?", snapshotTaken).Scan(&taken); err != nil {
		t.Fatal(err)
	}
	find()
	if len(p.stripe.lists) != 0 {
		t.Fatal("the running catalog was marked")
	}

	// Since then one was replaced, one bought, and one belongs to nobody here.
	p.stripe.set("sub_1", p.tenant, "price_business", "canceled")
	p.stripe.set("sub_2", p.tenant, "price_team", "active")
	p.stripe.set("sub_3", "org_unknown", "price_team", "active")
	p.stripe.set("sub_4", other, "price_business", "active")
	if _, err := p.s.catalog.Exec("INSERT INTO settings(name,value) VALUES(?,?)", snapshotTaken, taken); err != nil {
		t.Fatal(err)
	}
	address := p.a.stripeBase
	p.a.stripeBase = "http://127.0.0.1:1"
	if p.a.findSubscriptions(t.Context(), time.Now()) == nil {
		t.Fatal("an unreachable Stripe went unnoticed")
	}
	p.a.stripeBase = address
	find()
	if got := plan(p.tenant); got != "sub_2 team" {
		t.Error(got)
	}
	if got := plan(other); got != "sub_4 business" {
		t.Error(got)
	}
	if len(p.stripe.lists) != 3 || !strings.Contains(p.stripe.lists[0], "created%5Bgte%5D=") {
		t.Error(p.stripe.lists)
	}
	find()
	if len(p.stripe.lists) != 3 {
		t.Error("listed again")
	}
}
