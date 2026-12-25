package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAFullSessionTableLocksNobodyOut(t *testing.T) {
	p := newPayingInstance(t)
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	now := time.Now()
	for i := 0; len(p.a.sessions) < maxSessions; i++ {
		// The crowd is busier than anyone else.
		p.a.sessions[fmt.Sprint("crowd-", i)] = &session{subject: fmt.Sprint("crowd-", i/10), role: "owner", tenant: "org_x", issued: now, used: now.Add(time.Minute)}
	}
	if c, landed := p.signIn("new-sub", "new@example.test"); c == nil {
		t.Fatal("a new customer cannot sign in", landed)
	}
	second := &webClient{t: t, h: p.h}
	second.login("admin")
	if n := len(p.a.sessions); n != maxSessions {
		t.Fatal("sessions held:", n)
	}
	p.owner.call("GET", "session", nil, 200) // signed in once: not the one to go
	admin.call("GET", "session", nil, 200)
}

func TestReadinessLooksOnlyNowAndThen(t *testing.T) {
	b := &probeBucket{testBucket: bucketFixture()}
	s, err := openUsing(t.TempDir(), archiveConfig{Type: "minio", Bucket: "logs"}, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	a := newApplication(s, appOptions{})
	b.checks = 0
	ask := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		a.readiness(w, httptest.NewRequest("GET", "http://127.0.0.1/readyz", nil))
		if w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	for range 50 {
		ask(200)
	}
	if b.checks != 1 {
		t.Fatal("bucket requests:", b.checks)
	}
	b.err = fmt.Errorf("private-host is away")
	a.ready.at = time.Now().Add(-readyFor)
	ask(503)
	ask(503)
	if b.checks != 2 {
		t.Fatal("bucket requests while it is away:", b.checks)
	}
	b.err = nil
	a.ready.at = time.Now().Add(-readyFor)
	ask(200)
}

func TestAlertsReachGroupChats(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_business", "active")
	p.announce("sub_1")
	rules := 0
	rule := func(address, secret string) map[string]any {
		return map[string]any{"name": fmt.Sprint("太多 <at> ", rules), "metric": "ingest_events", "window_minutes": 10, "threshold": 1, "recovery": 0, "cooldown_minutes": 1, "severity": "warning",
			"webhook_url": address, "webhook_secret": secret}
	}
	for _, wrong := range []string{"https://oapi.dingtalk.com/robot/send", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k&x=1", "https://hooks.slack.com/", "https://u:p@hooks.slack.com/services/T/B/x",
		"http://hooks.slack.com/services/T/B/x", "https://hooks.example.test/x?access_token=t", "https://hooks.example.test/x"} {
		p.owner.call("POST", "alerts", rule(wrong, ""), 422)
	}

	answer := ""
	var sent *http.Request
	var body map[string]any
	p.a.publicAlertClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent, body = r, map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if answer == "" {
			return nil, fmt.Errorf("away")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
	})}
	deliver := func(address, secret string) error {
		t.Helper()
		rules++
		created := p.owner.call("POST", "alerts", rule(address, secret), 200).Body.String()
		if strings.Contains(created, "secret-token") {
			t.Fatal("the answer repeats the address", created)
		}
		var made map[string]any
		json.Unmarshal([]byte(created), &made)
		id := made["id"].(string)
		change := rule("", "")
		if changed := p.owner.call("PUT", "alerts/"+id, change, 200).Body.String(); strings.Contains(changed, "secret-token") || !strings.Contains(changed, `"webhook_host":"`) {
			t.Fatal("the address is shown to whoever edits the rule", changed)
		}
		event := newID("evt")
		if _, err := p.s.catalog.Exec("INSERT INTO alert_events(id,tenant_id,rule_id,state,value,occurred_at,detail) VALUES(?,?,?,'firing',4,?,'')", event, p.tenant, id, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		return p.a.deliverAlert(event, p.tenant, address, secret, "firing", 4, id, time.Now())
	}
	check := func(text any, name string) {
		t.Helper()
		for _, part := range []string{"Cairn 告警", name, "最近 10 分钟的写入条数：4 条", "/console/alerts.html?org=" + p.tenant} {
			if s, _ := text.(string); !strings.HasPrefix(s, "Cairn") || !strings.Contains(s, part) || strings.Contains(s, "\r") {
				t.Fatalf("message without %q: %v", part, body)
			}
		}
		if sent.Header.Get("X-Cairn-Signature") != "" {
			t.Fatal("a chat got the generic signature")
		}
	}

	answer = "ok"
	if err := deliver("https://hooks.slack.com/services/T/B/secret-token", ""); err != nil {
		t.Fatal(err)
	}
	check(body["text"], "太多 &lt;at&gt;")

	answer = `{"code":0,"msg":"success","data":{}}`
	if err := deliver("https://open.feishu.cn/open-apis/bot/v2/hook/secret-token", "s1"); err != nil {
		t.Fatal(err)
	}
	check(body["content"].(map[string]any)["text"], "太多 ＜at＞")
	if stamp := body["timestamp"].(string); len(stamp) != 10 || body["sign"] != chatSignature(stamp+"\ns1", "") {
		t.Fatal("wrong Feishu signature", body)
	}

	answer = `{"errcode":0,"errmsg":"ok"}`
	if err := deliver("https://oapi.dingtalk.com/robot/send?access_token=secret-token", "s2"); err != nil {
		t.Fatal(err)
	}
	check(body["text"].(map[string]any)["content"], "太多 <at>")
	if q := sent.URL.Query(); q.Get("access_token") != "secret-token" || len(q.Get("timestamp")) != 13 || q.Get("sign") != chatSignature("s2", q.Get("timestamp")+"\ns2") {
		t.Fatal("wrong DingTalk signature", sent.URL)
	}
	if err := deliver("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=secret-token", ""); err != nil {
		t.Fatal(err)
	}
	check(body["text"].(map[string]any)["content"], "太多 <at>")

	// A refusal can come with status 200.
	answer = `{"errcode":310000,"errmsg":"keywords not in content"}`
	if err := deliver("https://oapi.dingtalk.com/robot/send?access_token=secret-token", ""); err == nil {
		t.Fatal("a refused message counts as delivered")
	}
	answer = ""
	if err := deliver("https://oapi.dingtalk.com/robot/send?access_token=secret-token", ""); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatal(err)
	}
	if events := p.owner.call("GET", "alerts/events", nil, 200).Body.String(); !strings.Contains(events, "310000 keywords not in content") || strings.Contains(events, "secret-token") {
		t.Fatal(events)
	}
	// The operator sees the reason, but not the address either.
	p.a.alertClient = p.a.publicAlertClient
	if err := p.a.deliverAlert("evt-own", "tenant_default", "https://oapi.dingtalk.com/robot/send?access_token=secret-token", "", "firing", 1, "none", time.Now()); err == nil || strings.Contains(err.Error(), "secret-token") || !strings.Contains(err.Error(), "away") {
		t.Fatal(err)
	}
}
