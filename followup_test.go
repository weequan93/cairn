package main

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRetentionGrowsWithThePlan(t *testing.T) {
	p := newPayingInstance(t)
	save := func(days, service int) {
		t.Helper()
		in := map[string]any{"default_days": days, "overrides": map[string]int{"api": service}}
		in["estimate_token"] = p.owner.request("PUT", "retention?dry_run=true", in)["estimate_token"]
		in["confirm"] = true
		p.owner.request("PUT", "retention", in)
	}
	check := func(days, service, most float64) {
		t.Helper()
		got := p.owner.request("GET", "retention", nil)
		if got["default_days"] != days || got["overrides"].(map[string]any)["api"] != service || got["max_days"] != most || p.plan()["kept_days"] != days {
			t.Fatal(got, p.plan()["kept_days"])
		}
	}
	save(3, 2) // all that Free allows, and less for one service
	check(3, 2, 3)
	p.subscribe("business")
	check(30, 2, 30)
	save(10, 30)
	check(10, 30, 30)

	// While a smaller plan still honours the old retention, taking its whole
	// allowance must not delete anything early.
	hour := time.Now().UTC().Add(-8 * day)
	if _, err := p.s.ingest(batch{tenantID: p.tenant, events: []event{{ID: "old", Service: "web", Message: "m", Attributes: "{}", Timestamp: hour}}}, ""); err != nil {
		t.Fatal(err)
	}
	p.stripe.set("sub_1", p.tenant, "price_business", "canceled")
	p.announce("sub_1")
	in := map[string]any{"default_days": 3, "overrides": map[string]int{}}
	if impact := p.owner.request("PUT", "retention?dry_run=true", in); impact["files"] != 0.0 {
		t.Fatal("the grace period ends early", impact)
	}
	in["default_days"] = 2
	if impact := p.owner.request("PUT", "retention?dry_run=true", in); impact["files"] != 1.0 {
		t.Fatal(impact)
	}
}

func TestClosingWithoutTheStripeSubscription(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.announce("sub_1")
	delete(p.stripe.subs, "sub_1")
	p.setStatus("suspended")
	if err := p.a.syncCollection(); err != nil {
		t.Fatal("suspending is tried for ever:", err)
	}
	p.setStatus("active")
	p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	p.owner.follow("POST", "organizations/"+p.tenant+"/restore", map[string]any{})
	p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	if err := p.a.purgeClosed(t.Context(), time.Now().Add(8*day)); err != nil {
		t.Fatal(err)
	}
	if status, err := p.a.organisationStatus(p.tenant); err != nil || status != "closed" {
		t.Fatal(status, err)
	}

	// Stripe being down is another matter: nothing may be skipped then.
	q := newPayingInstance(t)
	q.stripe.set("sub_1", q.tenant, "price_business", "active")
	q.announce("sub_1")
	q.a.stripeBase = "http://127.0.0.1:1"
	q.owner.call("POST", "organization/close", map[string]string{"confirm": "Acme"}, 503)
}

func TestLowerRoleAndQueryKeys(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("business")
	p.join(p.owner, "ann-sub", "ann@example.test", "admin")
	setRole := func(role string, revoke bool) map[string]any {
		t.Helper()
		return p.owner.request("PUT", "members/ann-sub", map[string]any{"subject": "ann-sub", "role": role, "revoke_keys": revoke})
	}
	key := func(kind string) string {
		t.Helper()
		ann, _ := p.signIn("ann-sub", "ann@example.test")
		return ann.request("POST", "keys", map[string]any{"name": kind, "type": kind, "services": []string{}})["secret"].(string)
	}
	status := func(secret string) int {
		r := httptest.NewRequest("POST", "http://127.0.0.1/v1/query", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		return w.Code
	}
	read, write := key("ai_read"), key("write")
	if out := setRole("viewer", false); out["remaining_keys"] != 1.0 || status(read) == 401 {
		t.Fatal(out)
	}
	setRole("admin", false)
	if out := setRole("owner", true); out["revoked_keys"] != 0.0 || status(read) == 401 {
		t.Fatal("a role that may hold keys keeps them", out)
	}
	if out := setRole("operator", true); out["revoked_keys"] != 1.0 || out["role"] != "operator" || status(read) != 401 {
		t.Fatal(out)
	}
	if _, err := p.a.verify(write, "write", "127.0.0.1"); err != nil {
		t.Fatal("write keys stay:", err)
	}
}

func TestNoticesReachEveryOwner(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("business")
	p.join(p.owner, "lee-sub", "lee@example.test", "owner")
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	mail.rejectOnly = "lee@"
	now := time.Now()

	add := func(name string, created, expires, used time.Duration, more string) {
		t.Helper()
		in := keySpec{Name: name, Type: "write", TenantID: p.tenant}
		if err := inTx(p.s.catalog, func(tx *sql.Tx) error {
			k, _, err := issueKey(tx, in, "", "")
			if err != nil {
				return err
			}
			_, err = tx.Exec("UPDATE api_keys SET created_at=?,expires_at=?,last_used_at=?"+more+" WHERE id=?", now.Add(created).UnixMilli(), now.Add(expires).UnixMilli(), now.Add(used).UnixMilli(), k.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("collector", -90*day, 3*day, -time.Hour, "")
	add("replacement", -time.Hour, 5*day, -time.Minute, ",rotated_from='key_old'")
	add("later", -90*day, 8*day, -time.Hour, "")
	add("unused", -90*day, 3*day, -30*day, "")
	add("short", -time.Hour, day, -time.Minute, "")
	add("replaced", -90*day, 3*day, -time.Hour, ",grace_until=1")
	add("revoked", -90*day, 3*day, -time.Hour, ",revoked_at=1")

	items := p.owner.request("GET", "notices", nil)["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "collector" || items[1].(map[string]any)["name"] != "replacement" {
		t.Fatal(items)
	}
	send := func(at time.Time) []string {
		t.Helper()
		if err := p.a.mailNotices(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		return mail.received(t)
	}
	if sent := send(now); len(sent) != 2 || !strings.Contains(sent[0], "「collector」") || !strings.Contains(sent[0], "keys") {
		t.Fatal(sent)
	}
	mail.mu.Lock()
	mail.rejectOnly = ""
	mail.mu.Unlock()
	for range 2 {
		sent := send(now.Add(10 * time.Minute))
		if len(sent) != 4 || !strings.HasPrefix(sent[2], "<lee@example.test>") || !strings.HasPrefix(sent[3], "<lee@example.test>") {
			t.Fatal("the other owner, and nobody twice:", len(sent), sent)
		}
	}
}

func TestAlertAddressCanBeTried(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	rule := map[string]any{"name": "errors", "metric": "error_logs", "window_minutes": 5, "threshold": 10, "recovery": 0, "cooldown_minutes": 60, "severity": "warning"}
	silent := p.owner.request("POST", "alerts", rule)["id"].(string)
	p.owner.call("POST", "alerts/"+silent+"/test", map[string]any{}, 422)
	rule["name"] = "more errors"
	rule["webhook_url"], rule["webhook_secret"] = "https://hooks.example.test/x", "s3cret"
	id := p.owner.request("POST", "alerts", rule)["id"].(string)

	status, body := 204, ""
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		if status == 0 {
			return nil, fmt.Errorf("dial 10.0.0.7: refused")
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	try := func() map[string]any { return p.owner.request("POST", "alerts/"+id+"/test", map[string]any{}) }
	if out := try(); out["delivered"] != true || !strings.Contains(body, `"test":true`) || strings.Contains(body, "s3cret") {
		t.Fatal(out, body)
	}
	status = 500
	if out := try(); out["delivered"] != false || out["error"] != "webhook status 500" {
		t.Fatal(out)
	}
	status = 0
	if out := try(); out["error"] != "webhook could not be reached" {
		t.Fatal(out)
	}
	if events := p.owner.request("GET", "alerts/events", nil)["items"].([]any); len(events) != 0 {
		t.Fatal("a test is no alert", events)
	}
	other, _ := p.signIn("eve-sub", "eve@example.test")
	other.follow("POST", "organizations", map[string]string{"name": "Eve"})
	other.call("POST", "alerts/"+id+"/test", map[string]any{}, 402)
	if _, err := p.s.catalog.Exec("UPDATE subscriptions SET plan='team',status='active'"); err != nil {
		t.Fatal(err)
	}
	other.call("POST", "alerts/"+id+"/test", map[string]any{}, 404)
	for range 3 {
		try()
	}
	p.owner.call("POST", "alerts/"+id+"/test", map[string]any{}, 429)
}

// The frame stays around every page, and looking up an ID finds the frame's.
func TestPagesDoNotReuseFrameIDs(t *testing.T) {
	id := regexp.MustCompile(`id="([a-z][a-z0-9-]*)"`)
	frame, err := os.ReadFile("console/shell.js")
	if err != nil {
		t.Fatal(err)
	}
	_, shell, found := strings.Cut(string(frame), "async function shell()")
	if !found {
		t.Fatal("shell() not found")
	}
	taken := map[string]bool{}
	for _, m := range id.FindAllStringSubmatch(shell, -1) {
		taken[m[1]] = true
	}
	if !taken["invitations"] {
		t.Fatal("frame IDs not read", taken)
	}
	files, _ := filepath.Glob("console/*.js")
	for _, file := range files {
		if name := filepath.Base(file); name == "shell.js" || name == "onboarding.js" { // that one replaces the frame
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range id.FindAllStringSubmatch(string(raw), -1) {
			if taken[m[1]] {
				t.Errorf("%s reuses the frame's ID %q", file, m[1])
			}
		}
	}
}
