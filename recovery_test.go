package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFlappingAlertIsOneAlert(t *testing.T) {
	p := newPayingInstance(t)
	calls := 0
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		calls++
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	addRule(t, p.s, p.tenant, "flap", "ingest_events", "https://hooks.example.test/x", 0)
	start := time.Now()
	step := func(at time.Time, n int) string {
		t.Helper()
		if _, err := p.s.catalog.Exec("DELETE FROM usage_events"); err != nil {
			t.Fatal(err)
		}
		if err := p.s.recordUsage(p.tenant, "ingest_events", int64(n), "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := p.s.catalog.Exec("UPDATE usage_events SET occurred_at=?", at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		state, _, err := p.a.evaluateAlert(p.tenant, "flap", at)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	at := start
	for i := range 180 { // three hours, across the limit every minute
		at = start.Add(time.Duration(i) * time.Minute)
		if state := step(at, 12-i%2*5); state != "firing" {
			t.Fatal(i, state)
		}
	}
	if calls != 3 { // at the start and after each cooldown
		t.Error("messages while it goes back and forth:", calls)
	}
	step(at.Add(time.Minute), 1)
	if state := step(at.Add(12*time.Minute), 1); state != "ok" || calls != 4 {
		t.Error("the end is not told:", state, calls)
	}
}

func TestOneRuleLeavesMailForTheOthers(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	now := time.Now()
	for i, id := range []string{"noisy", "quiet"} {
		addRule(t, p.s, p.tenant, id, "ingest_events", "", 0)
		if _, err := p.s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,'firing',1,?,'')", "new-"+id, p.tenant, id, now.UnixMilli()+int64(i)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.s.catalog.Exec("INSERT INTO alert_mails(event_id,tenant_id,updated_at) VALUES(?,?,?)", "new-"+id, p.tenant, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('old',?,'noisy','firing',1,?,'')", p.tenant, now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.catalog.Exec("INSERT INTO alert_mails(event_id,tenant_id,status,messages,updated_at) VALUES('old',?,'sent',?,?)", p.tenant, alertMailsPerRule, now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"noisy": "limited", "quiet": "sent"} {
		if err := p.a.mailAlert(t.Context(), p.tenant, "new-"+id, now); err != nil {
			t.Fatal(err)
		}
		var status string
		if err := p.s.catalog.QueryRow("SELECT status FROM alert_mails WHERE event_id=?", "new-"+id).Scan(&status); err != nil || status != want {
			t.Error(id, status, err)
		}
	}
}

func TestBannedPeopleGetNoMail(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	p.join(p.owner, "sam-sub", "sam@example.test", "owner")
	owners := func() string {
		t.Helper()
		list, err := p.a.ownerMails(p.tenant)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(list)
	}
	if got := owners(); !strings.Contains(got, "sam@example.test") {
		t.Fatal(got)
	}
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	admin.call("PUT", "platform/accounts", map[string]any{"subject": "sam-sub", "banned": true, "reason": "abuse"}, 200)
	if got := owners(); strings.Contains(got, "sam@") || !strings.Contains(got, "kim@example.test") {
		t.Error(got)
	}
	addRule(t, p.s, p.tenant, "r", "ingest_events", "", 0)
	now := time.Now()
	if _, err := p.s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES('e',?,'r','firing',1,?,'')", p.tenant, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.catalog.Exec("INSERT INTO alert_mails(event_id,tenant_id,updated_at) VALUES('e',?,?)", p.tenant, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := p.a.mailAlert(t.Context(), p.tenant, "e", now); err != nil {
		t.Fatal(err)
	}
	var told string
	if err := p.s.catalog.QueryRow("SELECT sent_to FROM alert_mails WHERE event_id='e'").Scan(&told); err != nil || told != `["kim-sub"]` {
		t.Error(told, err)
	}
}

func TestOperatorNamesAnOwnerWhenNoneCanSignIn(t *testing.T) {
	p := newPayingInstance(t) // on the free plan, whose seats are full with sam
	sam := p.join(p.owner, "sam-sub", "sam@example.test", "viewer")
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	path := "platform/organizations/" + p.tenant + "/owner"
	ask := func(email string, status int) string {
		t.Helper()
		return admin.call("POST", path, map[string]string{"email": email, "reason": "ticket 42"}, status).Body.String()
	}
	if got := ask("sam@example.test", 409); !strings.Contains(got, "OWNER_ACTIVE") {
		t.Fatal("the operator can enter an organisation in use", got)
	}
	p.owner.call("POST", path, map[string]string{"email": "kim@example.test", "reason": "x"}, 403)
	admin.call("PUT", "platform/accounts", map[string]any{"subject": "kim-sub", "banned": true, "reason": "stolen"}, 200)
	admin.call("POST", path, map[string]string{"email": "sam@example.test", "reason": " "}, 422)
	admin.call("POST", "platform/organizations/nope/owner", map[string]string{"email": "sam@example.test", "reason": "x"}, 404)
	if got := ask("kim@example.test", 409); !strings.Contains(got, "EMAIL_BANNED") {
		t.Error(got)
	}

	// Somebody new has to accept, for which a full plan makes room.
	if _, err := p.s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?1,'x1','viewer',0),(?1,'x2','viewer',0),(?1,'x3','viewer',0)", p.tenant); err != nil {
		t.Fatal(err)
	}
	var out struct{ Path string }
	if err := json.Unmarshal([]byte(ask("new@example.test", 200)), &out); err != nil || out.Path == "" {
		t.Fatal(out, err)
	}
	newer, _ := p.signIn("new-sub", "new@example.test")
	if s := newer.follow("POST", "invitations/accept", map[string]any{"token": strings.TrimPrefix(out.Path, "/console/#invite=")}); s["role"] != "owner" || s["tenant_id"] != p.tenant {
		t.Fatal(s)
	}
	newer.call("DELETE", "members/kim-sub", map[string]bool{"confirm": true}, 200)
	if log := newer.call("GET", "audit", nil, 200).Body.String(); !strings.Contains(log, "tenant_owner_assign") || !strings.Contains(log, "ticket 42") {
		t.Error("the organisation is not told", log)
	}
	if got := ask("sam@example.test", 409); !strings.Contains(got, "OWNER_ACTIVE") {
		t.Error(got)
	}

	// A member is promoted at once and signs in again.
	if _, err := p.s.catalog.Exec("UPDATE users SET last_login_at=? WHERE subject='new-sub'", time.Now().Add(-31*day).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	mail := newFakeMailServer(t)
	p.a.options.Mail = mail.config()
	if got := ask("sam@example.test", 200); !strings.Contains(got, `"promoted":true`) {
		t.Error(got)
	}
	if m := fmt.Sprint(mail.received(t)); !strings.Contains(m, "new@example.test") {
		t.Error("the owner there is hears nothing", m)
	}
	sam.call("GET", "session", nil, 401)
	var role string
	if err := p.s.catalog.QueryRow("SELECT role FROM tenant_memberships WHERE tenant_id=? AND subject='sam-sub'", p.tenant).Scan(&role); err != nil || role != "owner" {
		t.Error(role, err)
	}
}

func TestOrganisationListIsSearchedAndPaged(t *testing.T) {
	p := newPayingInstance(t)
	for i := range 30 {
		status := "active"
		if i == 29 {
			status = "closed"
		}
		if _, err := p.s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES(?,?,?,?)", fmt.Sprintf("org_x%02d", i), fmt.Sprintf("Bulk %02d", i), status, time.Now().UnixMilli()+int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	seen, cursor, last := map[string]bool{}, "", ""
	for pages := 0; ; pages++ {
		got := admin.request("GET", "platform/organizations?limit=10&cursor="+cursor, nil)
		for _, o := range got["items"].([]any) {
			last = o.(map[string]any)["id"].(string)
			if seen[last] {
				t.Error("twice:", last)
			}
			seen[last] = true
		}
		if cursor = got["next_cursor"].(string); cursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("no end")
		}
	}
	if len(seen) != 32 || last != "org_x29" { // with Acme and Default; removed ones last
		t.Error(len(seen), last)
	}
	for q, want := range map[string]int{"bulk%2007": 1, "KIM@": 1, "org_x1": 10, "%25": 0} {
		if n := len(admin.request("GET", "platform/organizations?q="+q, nil)["items"].([]any)); n != want {
			t.Error(q, n)
		}
	}
	admin.call("GET", "platform/organizations?limit=0", nil, 422)
}

func countLogs(t *testing.T, s *store) (n int) {
	t.Helper()
	res := runQuery(t, s, queryInput{SQL: "select count(*) from logs", Range: window{time.Now().Add(-200 * time.Hour).Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)}})
	fmt.Sscan(fmt.Sprint(res.Rows[0][0]), &n)
	return n
}

func TestLokiKeepsTheOtherEntries(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	at := time.Now().UnixNano()
	values := func(from, n int) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf(`["%d","line %d"]`, at+int64(from+i), from+i))
		}
		return out
	}
	push := func(streams ...string) []byte { return []byte(`{"streams":[` + strings.Join(streams, ",") + `]}`) }
	stream := func(labels string, values ...string) string {
		return `{"stream":` + labels + `,"values":[` + strings.Join(values, ",") + `]}`
	}
	body := push(stream(`{"app":"api"}`, values(0, 5)...),
		stream(`{"app":"api"}`, fmt.Sprintf(`["%d","bad trace",{"trace_id":"a\tb"}]`, at), fmt.Sprintf(`["%d","long trace",{"trace_id":"%s"}]`, at, strings.Repeat("t", 300))),
		stream(`{"app":" two\nlines "}`, values(5, 1)...), stream(`{"app":"`+strings.Repeat("长", 60)+`"}`, values(6, 1)...))
	post(t, h, "/loki/api/v1/push", "write", "application/json", "", "", body, 204)
	if n := countLogs(t, s); n != 9 {
		t.Fatal(n)
	}
	res := runQuery(t, s, queryInput{SQL: "select trace_id, attributes from logs where message='bad trace'", Range: window{time.Now().Add(-time.Hour).Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)}})
	if raw, _ := json.Marshal(res.Rows); len(res.Rows) != 1 || !strings.Contains(string(raw), `a\\tb`) {
		t.Error("the original trace is lost", string(raw))
	}

	// More services and hours than one commit takes, and more lines. Sent
	// again, nothing is stored twice.
	var many []string
	for i := range 150 {
		many = append(many, stream(fmt.Sprintf(`{"app":"svc-%d"}`, i), values(1000+i, 1)...))
	}
	many = append(many, stream(`{"app":"busy"}`, values(2000, 5000)...))
	for range 2 {
		post(t, h, "/loki/api/v1/push", "write", "application/json", "", "", push(many...), 204)
		if n := countLogs(t, s); n != 9+5150 {
			t.Fatal(n)
		}
	}
}

func TestSplitBatchIsStoredOnce(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	var lines []string
	at := time.Now().UTC().Truncate(time.Hour)
	for i := range 100 {
		lines = append(lines, fmt.Sprintf(`{"timestamp":%q,"service":"api","message":"m"}`, at.Add(-time.Duration(i)*time.Hour).Format(time.RFC3339)))
	}
	body := []byte(strings.Join(lines, "\n"))
	for _, key := range []string{"", "k1"} {
		for i, want := range []receipt{{Accepted: 100}, {Duplicates: 100}} {
			var got receipt
			if err := json.Unmarshal(post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", key, body, 200), &got); err != nil {
				t.Fatal(err)
			}
			if got.Accepted != want.Accepted || got.Duplicates != want.Duplicates {
				t.Error(key, i, got)
			}
		}
	}
	var used int
	if err := s.catalog.QueryRow("SELECT sum(quantity) FROM usage_events WHERE metric='ingest_events'").Scan(&used); err != nil || used != 200 {
		t.Error(used, err)
	}
}
