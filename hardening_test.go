package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func addRule(t *testing.T, s *store, tenant, id, metric, webhook string, recovery int) {
	t.Helper()
	if _, err := s.catalog.Exec(`INSERT INTO alert_rules(id,tenant_id,name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled,webhook_url,webhook_secret,created_at)
 VALUES(?,?,?,?,10,10,?,60,'warning',1,?,'s',0)`, id, tenant, id, metric, recovery, webhook); err != nil {
		t.Fatal(err)
	}
}

func (p *payingInstance) subscribe(plan string) {
	p.t.Helper()
	if _, err := p.s.catalog.Exec("UPDATE subscriptions SET plan=?,status='active' WHERE tenant_id=?", plan, p.tenant); err != nil {
		p.t.Fatal(err)
	}
}

func alertStates(t *testing.T, s *store, rule string) string {
	t.Helper()
	var states string
	if err := s.catalog.QueryRow("SELECT COALESCE(group_concat(state,' '),'') FROM (SELECT state FROM alert_events WHERE rule_id=? ORDER BY occurred_at)", rule).Scan(&states); err != nil {
		t.Fatal(err)
	}
	return states
}

func TestAlertRoundDoesNotBlockTheCatalog(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	hold, asked := make(chan struct{}), make(chan struct{}, 1)
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		asked <- struct{}{}
		<-hold
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	addRule(t, p.s, p.tenant, "slow", "ingest_events", "https://hooks.example.test/x", 0)
	addRule(t, p.s, "tenant_default", "other", "ingest_events", "", 0)
	for _, tenant := range []string{p.tenant, "tenant_default"} {
		if err := p.s.recordUsage(tenant, "ingest_events", 10, "test"); err != nil {
			t.Fatal(err)
		}
	}
	var work sync.WaitGroup
	finished := make(chan struct{})
	go func() {
		p.a.alertRound(t.Context(), time.Now(), &work)
		<-asked
		// One customer's webhook hangs. The rest of the instance goes on.
		p.owner.call("GET", "alerts", nil, 200)
		for alertStates(t, p.s, "other") != "firing" {
			time.Sleep(5 * time.Millisecond)
		}
		p.a.alertRound(t.Context(), time.Now(), &work) // skips the one still busy
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("alerts block the catalog")
	}
	close(hold)
	work.Wait()
	if got := alertStates(t, p.s, "slow"); got != "firing" {
		t.Error("events:", got)
	}
}

func TestAlertRulesRestWithoutThePlan(t *testing.T) {
	p := newPayingInstance(t)
	addRule(t, p.s, p.tenant, "lapsed", "ingest_events", "", 0)
	if err := p.s.recordUsage(p.tenant, "ingest_events", 10, "test"); err != nil {
		t.Fatal(err)
	}
	var work sync.WaitGroup
	p.a.alertRound(t.Context(), time.Now(), &work)
	work.Wait()
	if got := alertStates(t, p.s, "lapsed"); got != "" {
		t.Error("a free plan got alerts:", got)
	}
}

func TestErrorLogAlertReportsStartAndEnd(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	rule := map[string]any{"name": "errors", "metric": "error_logs", "window_minutes": 5, "threshold": 2, "cooldown_minutes": 60, "severity": "critical",
		"webhook_url": "https://hooks.example.test/secret-path", "webhook_secret": "s"}
	var sent []string
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	id := p.owner.request("POST", "alerts", rule)["id"].(string)
	rule["metric"] = "erorr_logs"
	p.owner.call("POST", "alerts", rule, 422)
	if body := p.owner.call("GET", "alerts", nil, 200).Body.String(); !strings.Contains(body, `"webhook_host":"hooks.example.test"`) || strings.Contains(body, "secret-path") {
		t.Error(body)
	}
	key := p.fill(p.owner, "fine")
	now := time.Now()
	check := func(at time.Time, want string) {
		t.Helper()
		if state, _, err := p.a.evaluateAlert(p.tenant, id, at); err != nil || state != want {
			t.Fatal(state, err)
		}
	}
	check(now, "ok") // quiet before anything happened
	if len(sent) != 0 {
		t.Fatal("notified about nothing", sent)
	}
	for _, level := range []string{"ERROR", "FATAL", "WARN"} {
		post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","level":"`+level+`","message":"m"}`), 200)
	}
	check(now.Add(time.Second), "firing")
	check(now.Add(2*time.Second), "firing")
	check(now.Add(10*time.Minute), "firing") // normal again, but for how long
	check(now.Add(20*time.Minute), "ok")
	check(now.Add(3*time.Hour), "ok")
	if got := alertStates(t, p.s, id); got != "firing ok" || len(sent) != 2 || !strings.Contains(sent[0], `"rule_name":"errors"`) || !strings.Contains(sent[0], `"value":2`) {
		t.Error(got, sent)
	}
	events := p.owner.call("GET", "alerts/events", nil, 200).Body.String()
	if !strings.Contains(events, `"rule_name":"errors"`) || !strings.Contains(events, `"delivery_status":"delivered"`) {
		t.Error(events)
	}
	p.owner.call("DELETE", "alerts/"+id, map[string]bool{"confirm": true}, 200)
	if got := alertStates(t, p.s, id); got != "" {
		t.Error("events outlive their rule:", got)
	}
}

func TestAlertWaitsForRecoveryLimit(t *testing.T) {
	p := newPayingInstance(t)
	addRule(t, p.s, p.tenant, "band", "ingest_events", "", 2)
	set := func(n int, at time.Time) {
		if _, err := p.s.catalog.Exec("DELETE FROM usage_events"); err != nil {
			t.Fatal(err)
		}
		if err := p.s.recordUsage(p.tenant, "ingest_events", int64(n), "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := p.s.catalog.Exec("UPDATE usage_events SET occurred_at=?", at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for i, step := range []struct {
		value int
		want  string
	}{{12, "firing"}, {5, "firing"}, {2, "firing"}, {5, "firing"}, {2, "firing"}, {2, "firing"}, {2, "resolved"}, {5, "ok"}} {
		at := now.Add(time.Duration(i+1) * 5 * time.Minute)
		set(step.value, at)
		if state, _, err := p.a.evaluateAlert(p.tenant, "band", at); err != nil || state != step.want {
			t.Fatal(step, state, err)
		}
	}
	if got := alertStates(t, p.s, "band"); got != "firing resolved" {
		t.Error(got)
	}
}

func TestSlowUploadsHoldOnlyTheirOwnShare(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	lee, _ := p.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Other"})
	victim := p.fill(lee, "two")
	srv := httptest.NewServer(p.h)
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	for n := range 40 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		length := 1000
		if n%2 == 0 {
			length = 1 << 20
		}
		fmt.Fprintf(c, "POST /ingest/ndjson HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\n\r\n{", key, length)
	}
	deadline := time.Now().Add(10 * time.Second)
	announced := func() int64 {
		p.a.bodies.mu.Lock()
		defer p.a.bodies.mu.Unlock()
		return p.a.bodies.announced[p.tenant]
	}
	for announced() < tenantBodies-1<<20 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := announced(); got > tenantBodies || got < tenantBodies/2 {
		t.Fatal("announced", got)
	}
	// One byte each has arrived, and only that is taken from the others.
	if held := p.a.bodies.held(p.tenant); held > 40*firstRead {
		t.Fatal("held", held)
	}
	for _, size := range []int{10, 100 << 10} {
		body := []byte(`{"service":"api","message":"` + strings.Repeat("x", size) + `"}`)
		r, _ := http.NewRequest("POST", srv.URL+"/ingest/ndjson", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+victim)
		r.Header.Set("Content-Type", "application/x-ndjson")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Error("another organisation is refused", size, resp.StatusCode)
		}
	}
	srv.CloseClientConnections()
	for p.a.bodies.held("") > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if held := p.a.bodies.held(""); held != 0 {
		t.Error("not given back:", held)
	}
}

// held is what a tenant holds, or everyone for "".
func (b *bodyBudget) held(tenant string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if tenant == "" {
		return b.total
	}
	return b.arrived[tenant]
}

func TestWriteSlotsAreShared(t *testing.T) {
	p := newPayingInstance(t)
	for _, small := range []bool{false, true} {
		var held []func()
		each := cap(p.a.writing) / 2
		if small {
			each = cap(p.a.smallWrites) / 2
		}
		for range each {
			release, ok := p.a.acquireWrite(t.Context(), p.tenant, small)
			if !ok {
				t.Fatal("refused within its share")
			}
			held = append(held, release)
		}
		if _, ok := p.a.acquireWrite(t.Context(), p.tenant, small); ok {
			t.Error("took more than its share")
		}
		if release, ok := p.a.acquireWrite(t.Context(), "tenant_default", small); !ok {
			t.Error("another organisation is locked out")
		} else {
			release()
		}
		for _, release := range held {
			release()
		}
	}
	if len(p.a.writing)+len(p.a.smallWrites) != 0 {
		t.Error("slots not given back")
	}
}

func TestManyAddressesDoNotBlockSignIn(t *testing.T) {
	p := newPayingInstance(t)
	attempt := func(remote string) int {
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/v1/login", strings.NewReader(`{"username":"admin","password":"bad"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		return w.Code
	}
	for i := range maxQuotas + 100 {
		if code := attempt(fmt.Sprintf("[2001:db8:%x:%x::1]:1", i>>16, i&0xffff)); code != 401 {
			t.Fatal(i, code)
		}
	}
	if n := len(p.a.visitors.entries); n > maxQuotas {
		t.Error("table grew to", n)
	}
	if code := attempt("192.0.2.2:1"); code != 401 {
		t.Error("a new address is refused:", code)
	}
	// One network is one visitor, whichever of its addresses it uses.
	refused := false
	for i := range 20 {
		refused = refused || attempt(fmt.Sprintf("[2001:db8:ffff:1::%x]:1", i+1)) == 429
	}
	if !refused {
		t.Error("addresses of one network each get their own allowance")
	}
	if visitor("[::ffff:192.0.2.9]:1") != "192.0.2.9" || visitor("192.0.2.9:5") != "192.0.2.9" {
		t.Error(visitor("[::ffff:192.0.2.9]:1"))
	}
}

func TestRemovedMemberLosesKeysAndInvitations(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	sam := p.join(p.owner, "sam-sub", "sam@example.test", "admin")
	secret := func(c *webClient, kind string) (string, string) {
		out := c.request("POST", "keys", keySpec{Name: kind, Type: kind, Services: []string{}})
		return out["key"].(map[string]any)["id"].(string), out["secret"].(string)
	}
	reads := func(key string, status int) {
		t.Helper()
		post(t, p.h, "/v1/query", key, "application/json", "", "", []byte(`{}`), status)
	}
	const works = 422 // past the key check: a query without a time range is refused
	_, own := secret(sam, "ai_read")
	_, write := secret(sam, "write")
	ownersID, owners := secret(p.owner, "human_read")
	// Rotating shows the new secret to whoever does it.
	rotated := sam.request("POST", "keys/"+ownersID+"/rotate", map[string]any{"confirm": true, "grace_hours": 1})["secret"].(string)
	token := sam.request("POST", "invitations", map[string]string{"email": "alt@example.test", "role": "admin"})["token"]
	reads(own, works)
	reads(rotated, works)

	if listed := p.owner.call("GET", "keys?type=ai_read", nil, 200).Body.String(); !strings.Contains(listed, `"created_by_email":"sam@example.test"`) || strings.Contains(listed, "created_by_gone") {
		t.Error(listed)
	}
	out := p.owner.request("DELETE", "members/sam-sub", map[string]bool{"confirm": true, "revoke_keys": true})
	if out["revoked_keys"].(float64) != 2 {
		t.Error(out)
	}
	reads(own, 401)
	reads(rotated, 401)
	reads(owners, works) // in its grace period, and never shown to them
	post(t, p.h, "/ingest/ndjson", write, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"m"}`), 200)
	alt, _ := p.signIn("alt-sub", "alt@example.test")
	alt.call("POST", "invitations/accept", map[string]any{"token": token}, 404)

	// Keeping the keys is a choice the answer and the list make visible.
	lee := p.join(p.owner, "lee-sub", "lee@example.test", "admin")
	_, kept := secret(lee, "ai_read")
	if out := p.owner.request("DELETE", "members/lee-sub", map[string]bool{"confirm": true}); out["remaining_keys"].(float64) != 1 {
		t.Error(out)
	}
	reads(kept, works)
	if listed := p.owner.call("GET", "keys?type=ai_read", nil, 200).Body.String(); !strings.Contains(listed, `"created_by_gone":true`) {
		t.Error(listed)
	}
}

func TestDemotedMemberCannotUseOldInvitations(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	sam := p.join(p.owner, "sam-sub", "sam@example.test", "owner")
	sam.request("POST", "invitations", map[string]string{"email": "a@example.test", "role": "owner"})
	sam.request("POST", "invitations", map[string]string{"email": "b@example.test", "role": "viewer"})
	open := func() (n int) {
		if err := p.s.catalog.QueryRow("SELECT count(*) FROM invitations WHERE invited_by='sam-sub' AND revoked_at=0").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, step := range []struct {
		role string
		left int
	}{{"admin", 1}, {"operator", 0}} {
		p.owner.call("PUT", "members/sam-sub", map[string]string{"subject": "sam-sub", "role": step.role}, 200)
		if n := open(); n != step.left {
			t.Error(step.role, n)
		}
	}
}

func TestOlderKeysGetTheirCreatorFromTheAudit(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	_, c := adminApp(t, s)
	first := c.request("POST", "keys", keySpec{Name: "k", Type: "ai_read"})["key"].(map[string]any)["id"].(string)
	second := c.request("POST", "keys/"+first+"/rotate", map[string]any{"confirm": true})["key"].(map[string]any)["id"].(string)
	if _, err := s.catalog.Exec("ALTER TABLE api_keys DROP COLUMN created_by"); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	for _, id := range []string{first, second} {
		if k, err := (&application{store: s}).keyBy("id", id); err != nil || k.CreatedBy != "admin" {
			t.Error(id, k.CreatedBy, err)
		}
	}
}
