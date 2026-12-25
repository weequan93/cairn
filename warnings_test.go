package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Files merged since an earlier catalog copy come back with it, once.
func TestEarlierCatalogTakesInMergedFiles(t *testing.T) {
	b, ctx := bucketFixture(), t.Context()
	s := openRemote(t, t.TempDir(), b)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	write := func(tenant, id, message string) {
		t.Helper()
		if _, err := s.ingest(batch{tenantID: tenant, events: []event{{ID: id, Service: "api", Message: message, Attributes: `{"n":1}`, Timestamp: hour.Add(time.Minute)}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, org := range []string{"org_a", "org_new"} {
		if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES(?,?,1)", org, org); err != nil {
			t.Fatal(err)
		}
		if org == "org_a" {
			large := strings.Repeat("payload ", 40000)
			for i := range 15 {
				write("org_a", fmt.Sprintf("log-%d", i), fmt.Sprintf("message %d", i))
			}
			write("org_a", "large", large)
			if err := s.uploadPending(ctx, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.backupRemote(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := s.catalog.Exec(`INSERT INTO console_sessions(hash,subject,role,tenant_id,csrf,issued_at,used_at) VALUES('h','kim','owner','org_a','c',1,1)`); err != nil {
				t.Fatal(err)
			}
		}
	}
	name := "hour-" + time.Now().UTC().Format("15")
	early := b.objects[historyKey(name)]
	before := map[string][]byte{}
	for key, data := range b.objects {
		before[key] = data
	}
	if err := s.maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 1 {
		t.Fatal("not merged:", len(s.files))
	}
	write("org_a", "later", "written later")
	write("org_new", "foreign", "an organisation the copy does not know")
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	s.close()
	// The merge stopped before one of its sources was removed.
	for key, data := range before {
		if strings.HasSuffix(key, ".parquet") {
			b.objects[key] = data
			break
		}
	}
	// A file that cannot be read must not stop the rest.
	damaged := "tenant=org_a/service=api/date=2026-01-01/hour=00/broken-0123456789abcdef.parquet"
	for key := range b.objects {
		if strings.HasSuffix(key, ".parquet") && strings.Contains(key, "org_a") {
			damaged = key[:strings.LastIndex(key, "/")] + "/broken-0123456789abcdef.parquet"
		}
	}
	b.objects[damaged] = []byte("not a data file")
	b.objects[historyKey(name)] = early

	target := t.TempDir()
	var left bytes.Buffer
	if err := restoreCopy(ctx, target, b, name, &left); err != nil {
		t.Fatal(err)
	}
	listed := strings.Fields(left.String())
	if len(listed) != 2 || !slices.Contains(listed, damaged) || !strings.Contains(left.String(), "org_new") {
		t.Fatal("listed:", listed)
	}
	s = openRemote(t, target, b)
	total := 0
	seen := map[string]int{}
	for _, p := range s.files {
		total += p.Rows
		if p.UploadedAt == 0 || p.Tenant != "org_a" {
			t.Fatal("not known as archived:", p.Path, p.UploadedAt, p.Tenant)
		}
		if err := s.eachEvent(ctx, p, true, func(e event) error {
			seen[e.ID]++
			if e.ID == "large" && len(e.Message) != 8*40000 {
				t.Fatal("large message cut:", len(e.Message))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if total != 17 || len(seen) != 17 || seen["later"] != 1 || seen["large"] != 1 {
		t.Fatal("logs after the restore:", total, seen)
	}
	var sessions int
	if err := s.catalog.QueryRow("SELECT count(*) FROM console_sessions").Scan(&sessions); err != nil || sessions != 0 {
		t.Fatal("sessions brought back:", sessions, err)
	}
	if _, err := s.verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMissedStripeEventsAreMadeUpFor(t *testing.T) {
	p := newPayingInstance(t)
	check := func(at time.Time) error { return p.a.checkSubscriptions(t.Context(), at) }
	now := time.Now()

	// Paid, but the event never arrives.
	p.owner.request("POST", "billing/checkout", map[string]string{"plan": "business", "interval": "monthly"})
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.stripe.pages[0]["status"], p.stripe.pages[0]["subscription"] = "complete", "sub_1"
	if err := check(now.Add(time.Minute)); err != nil || p.limits().ID != "free" {
		t.Fatal("asked too soon", err, p.limits().ID)
	}
	if err := check(now.Add(11 * time.Minute)); err != nil || p.limits().ID != "business" {
		t.Fatal(err, p.limits().ID)
	}

	// Cancelled, and that event is lost as well.
	p.stripe.set("sub_1", p.tenant, "price_business", "canceled")
	if err := check(now.Add(20 * time.Minute)); err != nil || p.limits().ID != "business" {
		t.Fatal("asked every time", err)
	}
	base := p.a.stripeBase
	p.a.stripeBase = "http://127.0.0.1:1"
	if check(now.Add(25*time.Hour)) == nil || p.limits().ID != "business" {
		t.Fatal("a payment service that is down must change nothing")
	}
	p.a.stripeBase = base
	if err := check(now.Add(25*time.Hour + 5*time.Minute)); err != nil || p.limits().ID != "business" {
		t.Fatal("asked again at once", err)
	}
	if err := check(now.Add(25*time.Hour + 11*time.Minute)); err != nil || p.limits().ID != "free" {
		t.Fatal(err, p.limits().ID)
	}

	// A period that is over is looked at within the hour.
	p.stripe.set("sub_2", p.tenant, "price_team", "active")
	p.announce("sub_2")
	if _, err := p.s.catalog.Exec("UPDATE subscriptions SET checked_at=?,period_end=?", now.UnixMilli(), now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.stripe.set("sub_2", p.tenant, "price_team", "canceled")
	if err := check(now.Add(2 * time.Hour)); err != nil || p.limits().ID != "free" {
		t.Fatal(err, p.limits().ID)
	}

	// One that Stripe does not know is not asked about every minute.
	p.stripe.set("sub_3", p.tenant, "price_team", "active")
	p.announce("sub_3")
	delete(p.stripe.subs, "sub_3")
	if err := check(now.Add(40 * day)); err != nil || p.limits().ID != "team" {
		t.Fatal(err, p.limits().ID)
	}
	var checked int64
	if err := p.s.catalog.QueryRow("SELECT checked_at FROM subscriptions WHERE tenant_id=?", p.tenant).Scan(&checked); err != nil || checked != now.Add(40*day).UnixMilli() {
		t.Fatal(checked, err)
	}
}

func TestShorterRetentionIsAnnounced(t *testing.T) {
	p := newPayingInstance(t)
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.announce("sub_1")
	p.stripe.set("sub_1", p.tenant, "price_business", "canceled")
	p.announce("sub_1")
	items := p.owner.request("GET", "notices", nil)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["kind"] != "retention_shorter" || items[0].(map[string]any)["days"] != 3.0 || items[0].(map[string]any)["until"] == nil {
		t.Fatal(items)
	}
	for range 2 {
		if err := p.a.mailNotices(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if sent := mail.received(t); len(sent) != 1 || !strings.Contains(sent[0], "只保留 3 天") || !strings.Contains(sent[0], "无法找回") {
		t.Fatal(sent)
	}
	if items, err := p.a.notices(p.tenant, time.Now().Add(8*day)); err != nil || len(items) != 0 {
		t.Fatal("still announced afterwards", items, err)
	}
	// Whoever had chosen to keep three days loses nothing.
	if err := inTx(p.s.catalog, func(tx *sql.Tx) error {
		return setSetting(tx, retentionSetting(p.tenant), retention{Default: 3})
	}); err != nil {
		t.Fatal(err)
	}
	if items, err := p.a.notices(p.tenant, time.Now()); err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
}

func TestEveryOwnerHearsOfAClosure(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	p.join(p.owner, "lee-sub", "lee@example.test", "owner")
	p.join(p.owner, "ann-sub", "ann@example.test", "admin")
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	mail.rejectOnly = "lee@"
	p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	now := time.Now()
	tell := func(at time.Time) []string {
		t.Helper()
		if err := p.a.mailClosures(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		return mail.received(t)
	}
	sent := tell(now)
	if len(sent) != 1 || !strings.Contains(sent[0], "kim@example.test") || !strings.Contains(sent[0], "「Acme」") || !strings.Contains(sent[0], "撤销") {
		t.Fatal(sent)
	}
	mail.mu.Lock()
	mail.rejectOnly = ""
	mail.mu.Unlock()
	if len(tell(now.Add(time.Minute))) != 1 {
		t.Fatal("tried again too soon")
	}
	for range 2 {
		sent = tell(now.Add(11 * time.Minute))
	}
	if len(sent) != 2 || !strings.HasPrefix(sent[1], "<lee@example.test>") {
		t.Fatal("the other owner, and nobody twice:", sent)
	}
}

func TestInvitationsCanBeDeclined(t *testing.T) {
	p := newPayingInstance(t)
	p.owner.request("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "viewer"})
	sam, _ := p.signIn("sam-sub", "sam@example.test")
	eve, _ := p.signIn("eve-sub", "eve@example.test")
	waiting := func() []any { return sam.request("GET", "organizations", nil)["invitations"].([]any) }
	path := "invitations/" + waiting()[0].(map[string]any)["id"].(string) + "/decline"
	eve.call("POST", path, map[string]any{}, 404)
	if len(waiting()) != 1 {
		t.Fatal("someone else declined it")
	}
	sam.call("POST", path, map[string]any{}, 200)
	sam.call("POST", path, map[string]any{}, 404)
	if len(waiting()) != 0 {
		t.Fatal("still shown")
	}
	if left := p.owner.request("GET", "invitations", nil)["items"].([]any); len(left) != 0 {
		t.Fatal("the seat is still taken", left)
	}
	var noted int
	if err := p.s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE tenant_id=? AND action='tenant_invite_decline' AND actor='sam-sub'", p.tenant).Scan(&noted); err != nil || noted != 1 {
		t.Fatal(noted, err)
	}
}
