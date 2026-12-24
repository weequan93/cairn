package main

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUndoneClosureKeepsAnEarlierCancellation(t *testing.T) {
	for _, field := range []string{"cancel_at_period_end", "cancel_at"} {
		p := newPayingInstance(t)
		p.stripe.set("sub_1", p.tenant, "price_team", "active")
		p.announce("sub_1")
		// Cancelled at Stripe; the event has not arrived yet.
		p.stripe.subs["sub_1"][field] = map[string]any{"cancel_at_period_end": true, "cancel_at": time.Now().Add(day).Unix()}[field]
		before := len(p.stripe.forms)
		p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
		p.owner.follow("POST", "organizations/"+p.tenant+"/restore", nil)
		if sent := p.stripe.forms[before:]; len(sent) != 0 {
			t.Error(field, "the cancelled subscription was changed:", sent)
		}
	}
}

func TestClientAddressBehindProxies(t *testing.T) {
	proxies, err := parseProxies([]string{"10.0.0.0/16", " fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ remote, forwarded, want string }{
		{"10.0.0.5:4000", "203.0.113.7", "203.0.113.7"},
		{"10.0.0.5:4000", "1.1.1.1, 203.0.113.7", "203.0.113.7"}, // the left part is the caller's claim
		{"10.0.0.5:4000", "203.0.113.7, 10.0.1.9", "203.0.113.7"},
		{"10.0.0.5:4000", "203.0.113.7:51000", "203.0.113.7"},
		{"10.0.0.5:4000", "203.0.113.7, junk", "10.0.0.5"},
		{"10.0.0.5:4000", "", "10.0.0.5"},
		{"[::ffff:10.0.0.5]:4000", "2001:db8::1", "2001:db8::1"},
		{"[fd00::1]:4000", "[2001:db8::1]:443", "2001:db8::1"},
		{"198.51.100.9:4000", "203.0.113.7", "198.51.100.9"}, // not a proxy: no say
	} {
		if got := clientIP(proxies, c.remote, []string{c.forwarded}); got != c.want {
			t.Error(c, "got", got)
		}
	}
	if got := clientIP(nil, "10.0.0.5:4000", []string{"203.0.113.7"}); got != "10.0.0.5" {
		t.Error("believed without configuration:", got)
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "10.0.0.5", "alb"} {
		if _, err := parseProxies([]string{bad}); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestSignInLimitIsPerCaller(t *testing.T) {
	i := newSignupInstance(t, "open")
	i.a.options.Proxies, _ = parseProxies([]string{"10.0.0.0/16"})
	i.h = i.a.routes()
	start := func(remote, forwarded string) int {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", forwarded)
		w := httptest.NewRecorder()
		i.h.ServeHTTP(w, r)
		return w.Code
	}
	for n := range 30 {
		if code := start("10.0.0.5:4000", "203.0.113."+string(rune('0'+n%10))+string(rune('0'+n/10))); code != 200 && n < 10 {
			t.Fatal("caller", n, "shares a limit:", code)
		}
	}
	refused := 0
	for n := range 20 {
		if start("10.0.0.5:4000", "192.0.2."+string(rune('0'+n%10))+", 198.51.100.77") == 429 {
			refused++
		}
	}
	if refused == 0 {
		t.Error("a forged address escapes the limit")
	}
}

func TestMonthlyUsageIsMigratedAndMaintained(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	insert := func(id, tenant string, at time.Time, metric string, n int) {
		t.Helper()
		if _, err := s.catalog.Exec("INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source) VALUES(?,?,?,?,?,'t') ON CONFLICT(tenant_id,occurred_at,metric,source) DO NOTHING", id, tenant, at.UnixMilli(), metric, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES('tenant_other','Other',1)"); err != nil {
		t.Fatal(err)
	}
	jan := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)
	// As an earlier release left it.
	if _, err := s.catalog.Exec("DROP TRIGGER usage_months_add; DROP TABLE usage_months"); err != nil {
		t.Fatal(err)
	}
	insert("a", "tenant_default", jan, "ingest_bytes", 5)
	insert("b", "tenant_default", jan.Add(-time.Hour), "ingest_bytes", 7)
	for range 2 { // running it again changes nothing
		if err := createUsageMonths(s.catalog); err != nil {
			t.Fatal(err)
		}
	}
	insert("c", "tenant_default", jan.Add(-2*time.Hour), "ingest_bytes", 1)
	insert("d", "tenant_default", jan.Add(-2*time.Hour), "ingest_bytes", 100) // a refused duplicate
	insert("e", "tenant_default", jan.Add(time.Second), "ingest_bytes", 2)
	insert("f", "tenant_other", jan, "ingest_bytes", 50)
	for month, want := range map[string]int64{"2026-01": 13, "2026-02": 2, "2026-03": 0} {
		got, err := s.monthUsage("tenant_default", month)
		if err != nil || got["ingest_bytes"] != want {
			t.Error(month, got, err, "want", want)
		}
	}
	var differ int
	if err := s.catalog.QueryRow(`SELECT count(*) FROM (SELECT tenant_id,strftime('%Y-%m',occurred_at/1000,'unixepoch') AS month,metric,SUM(quantity) AS n FROM usage_events GROUP BY 1,2,3) e
 LEFT JOIN usage_months m USING(tenant_id,month,metric) WHERE m.quantity IS NOT e.n`).Scan(&differ); err != nil || differ != 0 {
		t.Error("sums differ from the events", differ, err)
	}
}

func TestConsoleSearchUsesTheQueryQuota(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "hello")
	now := time.Now().UTC()
	body := map[string]any{"from": now.Add(-time.Hour), "to": now.Add(time.Minute)}
	queries := func() float64 { return p.plan()["used"].(map[string]any)["queries"].(float64) }
	before := queries()
	p.owner.call("POST", "logs/search", body, 200)
	if got := queries() - before; got != 1 {
		t.Fatal("one search counted as", got)
	}
	if err := p.s.recordUsage(p.tenant, "query_calls", plans[0].QueriesMonthly, "test"); err != nil {
		t.Fatal(err)
	}
	used := queries()
	if w := p.owner.call("POST", "logs/search", body, 429); !strings.Contains(w.Body.String(), "QUOTA_QUERIES") {
		t.Fatal(w.Body.String())
	}
	if queries() != used {
		t.Error("a refused search was counted")
	}
	// The rest of the console keeps working.
	p.owner.call("GET", "overview", nil, 200)
}

// The SHA-1 vectors of RFC 6238, shortened to six digits.
func TestTOTPVectors(t *testing.T) {
	key := []byte("12345678901234567890")
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130"} {
		if got := totpCode(key, at/totpStep); got != want {
			t.Error(at, got, want)
		}
	}
}

func TestOperatorSignInNeedsACode(t *testing.T) {
	i := newSignupInstance(t, "open")
	key := []byte("12345678901234567890")
	i.a.options.AdminTOTP = key
	c := &webClient{t: t, h: i.h}
	try := func(password, code string, want int) string {
		t.Helper()
		return c.call("POST", "login", map[string]string{"username": "admin", "password": password, "code": code}, want).Body.String()
	}
	good := totpCode(key, time.Now().Unix()/totpStep)
	wrongPassword := try("nope", good, 401)
	if missing := try("admin-test", "", 401); missing != wrongPassword {
		t.Error("the answer reveals that the password is right:", missing)
	}
	try("admin-test", good, 200)
	try("admin-test", good, 401) // each code works once
	var refused int
	if err := i.s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='login_code_refused'").Scan(&refused); err != nil || refused != 2 {
		t.Error("refusals recorded:", refused, err)
	}
	// Guessing is limited for all addresses together.
	limited := false
	for n := range 15 {
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/v1/login", strings.NewReader(`{"username":"admin","password":"admin-test","code":"000000"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "203.0.113." + string(rune('1'+n%9)) + ":1"
		w := httptest.NewRecorder()
		i.h.ServeHTTP(w, r)
		limited = limited || w.Code == 429
	}
	if !limited {
		t.Error("codes can be guessed without limit")
	}
}

func TestSignUpInstancesGetAnOperatorCode(t *testing.T) {
	t.Setenv("CAIRN_ADMIN_PASSWORD", "a-test-password")
	cfg := configuration{Host: "127.0.0.1", Data: t.TempDir()}
	if opts, _, err := cfg.accounts(); err != nil || opts.AdminTOTP != nil {
		t.Fatal("a closed instance must keep working with a password", err)
	}
	cfg.OIDC.Signup = "open"
	first, _, err := cfg.accounts()
	if err != nil || len(first.AdminTOTP) != 20 {
		t.Fatal(err)
	}
	if info, err := os.Stat(first.AdminTOTPFile); err != nil || info.Mode().Perm() != 0600 {
		t.Error(info, err)
	}
	if again, _, err := cfg.accounts(); err != nil || string(again.AdminTOTP) != string(first.AdminTOTP) {
		t.Error("the secret changed on restart", err)
	}
	t.Setenv("CAIRN_ADMIN_TOTP_SECRET", "short")
	if _, _, err := cfg.accounts(); err == nil {
		t.Error("a weak secret was accepted")
	}
}
