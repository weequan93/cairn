package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func (p *payingInstance) ingest(key, address, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://127.0.0.1/ingest/ndjson", strings.NewReader(`{"service":"web","message":"hello"}`))
	r.RemoteAddr = address + ":4000"
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/x-ndjson")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w
}

func TestWrongKeysAreLimited(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	issue := func(name string) (string, string) {
		out := p.owner.request("POST", "keys", keySpec{Name: name, Type: "write", Rate: 1000})
		return out["secret"].(string), out["key"].(map[string]any)["id"].(string)
	}
	used, _ := issue("used")
	fresh, _ := issue("fresh")
	expect := func(key, address string, status int) {
		t.Helper()
		if w := p.ingest(key, address, ""); w.Code != status {
			t.Fatalf("expected %d, got %d: %s", status, w.Code, w.Body)
		}
	}
	expect(used, "203.0.113.5", 200)
	for i := range badKeysPerMinute {
		expect(fmt.Sprint("cairn_w_wrong", i), "203.0.113.5", 401)
	}
	expect("cairn_w_another", "203.0.113.5", 429)
	expect("cairn_w_wrong1", "203.0.113.5", 401) // already known to be wrong
	expect(used, "203.0.113.5", 200)             // a working key on the same network
	expect(fresh, "203.0.113.5", 429)
	expect(fresh, "198.51.100.7", 200)
	expect(fresh, "203.0.113.5", 200) // it has worked by now

	// The same wrong key again costs nobody anything.
	for range 3 * badKeysPerMinute {
		expect("cairn_w_same", "198.51.100.8", 401)
	}
	expect("cairn_w_other", "198.51.100.8", 401)

	// Keys in use are known after a restart.
	p.a.keyGuard = keyGuard{}
	if err := p.a.loadGoodKeys(); err != nil {
		t.Fatal(err)
	}
	expect(used, "203.0.113.5", 200)

	// Revoking takes effect at once, also for a key known to work.
	revoked, id := issue("revoked")
	expect(revoked, "198.51.100.7", 200)
	p.owner.call("POST", "keys/"+id+"/revoke", map[string]any{"confirm": true}, 200)
	expect(revoked, "198.51.100.7", 401)
}

func TestCustomerRatesHaveACeiling(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	spec := keySpec{Name: "w", Type: "write", Rate: maxKeyRate + 1}
	p.owner.call("POST", "keys", spec, 422)
	spec.Rate = maxKeyRate
	out := p.owner.request("POST", "keys", spec)
	key, id := out["secret"].(string), out["key"].(map[string]any)["id"].(string)
	p.owner.call("PUT", "keys/"+id+"/limit", map[string]int{"previous": maxKeyRate, "rate_limit": maxKeyRate + 1}, 422)
	if got := p.owner.request("GET", "keys?type=write", nil)["max_rate"]; got != float64(maxKeyRate) {
		t.Error(got)
	}
	if rateLimit("tenant_default") != 1000000 {
		t.Error("the operator's own organisation is limited")
	}

	// A key from before the ceiling can be replaced, and gets the ceiling.
	if _, err := p.s.catalog.Exec("UPDATE api_keys SET rate_limit=1000000 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	next := p.owner.request("POST", "keys/"+id+"/rotate", map[string]any{"confirm": true})
	if got := next["key"].(map[string]any)["rate_limit"]; got != float64(maxKeyRate) {
		t.Error("rotated to", got)
	}

	// All keys of one organisation share a limit; another one is not affected.
	for p.a.limiters.check("data-org:"+p.tenant, maxTenantRate) == nil {
	}
	if w := p.ingest(key, "198.51.100.7", ""); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Error(w.Code, w.Body)
	}
	neighbour, _ := p.signIn("lee-sub", "lee@example.test")
	neighbour.follow("POST", "organizations", map[string]string{"name": "Other"})
	other := neighbour.request("POST", "keys", keySpec{Name: "w", Type: "write", Rate: 60})["secret"].(string)
	if w := p.ingest(other, "198.51.100.7", ""); w.Code != 200 {
		t.Error(w.Code, w.Body)
	}
}

// While a key waits, the answer is repeated without a lookup, but only for the
// same use of it.
func TestPausedBrowserKeyStaysWithItsSite(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	key := p.owner.request("POST", "keys", keySpec{Name: "web", Type: "write", Rate: 1, Services: []string{"web"}, Origins: []string{"https://shop.example.test"}})["secret"].(string)
	if w := p.ingest(key, "198.51.100.7", "https://shop.example.test"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for range 2 {
		w := p.ingest(key, "198.51.100.7", "https://shop.example.test")
		if w.Code != 429 || w.Header().Get("Access-Control-Allow-Origin") != "https://shop.example.test" {
			t.Fatal(w.Code, w.Header())
		}
	}
	if w := p.ingest(key, "198.51.100.7", "https://evil.example.test"); w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestTermsAcceptanceIsKept(t *testing.T) {
	p := newPayingInstance(t)
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	find := func() map[string]any {
		t.Helper()
		return admin.request("GET", "platform/accounts?q=ann@example.test", nil)["items"].([]any)[0].(map[string]any)
	}
	p.signIn("ann", "ann@example.test") // no terms configured
	if got := find(); got["terms_version"] != "" || got["terms_accepted_at"] != nil {
		t.Fatal(got)
	}
	p.a.options.TermsURL, p.a.options.PrivacyURL, p.a.options.TermsVersion = "https://example.test/terms", "https://example.test/privacy", "2026-01"
	p.signIn("ann", "ann@example.test")
	first := find()
	p.signIn("ann", "ann@example.test")
	if again := find(); first["terms_version"] != "2026-01" || first["terms_accepted_at"] == nil || again["terms_accepted_at"] != first["terms_accepted_at"] {
		t.Fatal(first, again)
	}
	time.Sleep(2 * time.Millisecond)
	p.a.options.TermsVersion = "2026-02"
	// Signing in is not agreeing to a version that is new to this person.
	ann, _ := p.signIn("ann", "ann@example.test")
	waiting := ann.request("GET", "announcements", nil)["terms"]
	if got := find(); got["terms_version"] != "2026-01" || waiting.(map[string]any)["version"] != "2026-02" {
		t.Fatal(got, waiting)
	}
	ann.call("POST", "terms", map[string]string{"version": "2026-01"}, 409)
	ann.call("POST", "terms", map[string]string{"version": "2026-02"}, 200)
	if got := find(); got["terms_version"] != "2026-02" || ann.request("GET", "announcements", nil)["terms"] != nil {
		t.Fatal(got)
	}
	if admin.request("GET", "announcements", nil)["terms"] != nil {
		t.Error("the operator is asked to agree")
	}
	ann.call("DELETE", "account", map[string]string{"confirm": "ann@example.test"}, 200)
	var records int
	if err := p.s.catalog.QueryRow("SELECT count(*) FROM terms_acceptances WHERE subject='ann' AND source_ip<>'' AND accepted_at>0 AND terms_url<>''").Scan(&records); err != nil || records != 2 {
		t.Fatal(records, err)
	}
}

func TestNamesBecomeSharable(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	// Put the table back as it was in earlier releases, with data that refers to it.
	c, err := s.catalog.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"PRAGMA foreign_keys=OFF",
		"CREATE TABLE old(id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active')",
		"INSERT INTO old SELECT id,name,created_at,status FROM tenants", "DROP TABLE tenants", "ALTER TABLE old RENAME TO tenants",
		"INSERT INTO tenants VALUES('org_a','Acme',7,'suspended')", "INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('org_a',1)", "PRAGMA foreign_keys=ON"} {
		if _, err := c.ExecContext(context.Background(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	c.Close()
	if _, err := s.catalog.Exec("INSERT INTO tenants VALUES('org_b','Acme',8,'active')"); err == nil {
		t.Fatal("the old table should refuse the name")
	}
	for range 2 { // the second time there is nothing to do
		if err := allowSameNames(s.catalog); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.catalog.Exec("INSERT INTO tenants VALUES('org_b','Acme',8,'active')"); err != nil {
		t.Fatal(err)
	}
	var created int64
	var status string
	if err := s.catalog.QueryRow("SELECT created_at,status FROM tenants WHERE id='org_a'").Scan(&created, &status); err != nil || created != 7 || status != "suspended" {
		t.Fatal(created, status, err)
	}
	var broken string
	if err := s.catalog.QueryRow("SELECT \"table\" FROM pragma_foreign_key_check").Scan(&broken); err != sql.ErrNoRows {
		t.Fatal(broken, err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('nobody',1)"); err == nil {
		t.Fatal("references are no longer checked")
	}
}

// Queries write an audit line, so they must not wait while old lines are read.
func TestAuditPurgeDoesNotHoldUpQueries(t *testing.T) {
	s := testStore(t, t.TempDir())
	line := `{"actor":"key_other","tenant_id":"org_b","sql":"` + strings.Repeat("x", 900) + "\"}\n"
	mine := `{"actor":"key_mine","tenant_id":"org_a"}` + "\n"
	if err := os.WriteFile(s.path("audit.ndjson"), []byte(strings.Repeat(line, 100000)+mine), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := time.Now()
	go func() { done <- s.removeAudit(context.Background(), "org_a") }()
	var longest time.Duration
	for {
		select {
		case err := <-done:
			total := time.Since(started)
			t.Log("purge", total, "longest wait", longest)
			if err != nil {
				t.Fatal(err)
			}
			if longest > total/2 {
				t.Error("queries waited", longest, "of", total)
			}
			return
		default:
			at := time.Now()
			s.auditMu.Lock()
			s.auditMu.Unlock() //nolint:staticcheck // only the wait matters
			longest = max(longest, time.Since(at))
			time.Sleep(time.Millisecond)
		}
	}
}
