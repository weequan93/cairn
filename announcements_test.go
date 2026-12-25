package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAnnouncements(t *testing.T) {
	p := newPayingInstance(t)
	mail := newFakeMailServer(t)
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	lee, _ := p.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Other"})
	lee.follow("POST", "organizations", map[string]string{"name": "Third"})
	eve, _ := p.signIn("eve-sub", "eve@example.test")
	eve.follow("POST", "organizations", map[string]string{"name": "Evil"})
	p.signIn("new-sub", "new@example.test") // owns nothing

	good := map[string]any{"title": "计划维护", "text": "周日 02:00 停机。\n约 10 分钟。", "url": "https://status.example.test/1", "days": 7, "mail": true}
	with := func(key string, value any) map[string]any {
		out := map[string]any{}
		for k, v := range good {
			out[k] = v
		}
		out[key] = value
		return out
	}
	admin.call("POST", "platform/announcements", good, 422) // no mail server yet
	p.a.options.Mail = mail.config()
	for _, bad := range []map[string]any{with("title", ""), with("title", "a\r\nBcc: x@example.test"), with("text", " "), with("text", strings.Repeat("x", 4001)),
		with("days", 0), with("days", 91), with("url", "javascript:alert(1)"), with("url", "http://example.test")} {
		admin.call("POST", "platform/announcements", bad, 422)
	}
	p.owner.call("POST", "platform/announcements", good, 403)
	admin.call("PUT", "platform/accounts", map[string]any{"subject": "eve-sub", "banned": true, "reason": ""}, 200)
	if n := admin.request("GET", "platform/announcements", nil)["recipients"]; n != float64(2) {
		t.Fatal("recipients", n)
	}
	id := admin.request("POST", "platform/announcements", good)["id"].(string)

	seen := func(c *webClient) int { return len(c.request("GET", "announcements", nil)["items"].([]any)) }
	if raw := p.owner.call("GET", "announcements", nil, 200).Body.String(); seen(p.owner) != 1 || strings.Contains(raw, "ends_at") || strings.Contains(raw, "mailed") {
		t.Error(raw)
	}
	now := time.Now()
	run := func(at time.Time) {
		t.Helper()
		if err := p.a.mailAnnouncements(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func(on bool) { mail.mu.Lock(); mail.reject = on; mail.mu.Unlock() }
	refuse(true)
	run(now)
	refuse(false)
	run(now)
	run(now) // nobody gets it twice, not even the owner of two organisations
	got := mail.received(t)
	if len(got) != 2 || !strings.Contains(got[0], "约 10 分钟") || !strings.Contains(got[0], "https://status.example.test/1") || strings.Contains(strings.Join(got, ""), "eve@") {
		t.Fatalf("%d %q", len(got), got)
	}
	item := admin.request("GET", "platform/announcements", nil)["items"].([]any)[0].(map[string]any)
	if item["mailed"] != float64(2) || item["gave_up"] != nil {
		t.Error(item)
	}

	// Withdrawing stops what is left; an address that never works is given up.
	second := admin.request("POST", "platform/announcements", with("title", "第二条"))["id"].(string)
	refuse(true)
	for range announcementAttempts + 2 {
		run(now)
	}
	refuse(false)
	run(now)
	if len(mail.received(t)) != 2 {
		t.Error("tried without end")
	}
	admin.request("DELETE", "platform/announcements/"+second, nil)
	admin.call("DELETE", "platform/announcements/"+second, nil, 404)
	if seen(p.owner) != 1 {
		t.Error("still shown after it was withdrawn")
	}
	if _, err := p.s.catalog.Exec("UPDATE announcements SET ends_at=? WHERE id=?", now.Add(-91*day).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	run(now)
	var left int
	p.s.catalog.QueryRow("SELECT count(*) FROM announcement_mails WHERE announcement_id=?", id).Scan(&left)
	if seen(p.owner) != 0 || left != 0 {
		t.Error("an old announcement is kept", left)
	}
}

func TestSearchResultsDownload(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	lee, _ := p.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Other"})
	p.fill(lee, "neighbour")
	now := time.Now().UTC()
	line := func(service, message string, age time.Duration) string {
		raw, _ := json.Marshal(map[string]any{"service": service, "timestamp": now.Add(-age).Format(time.RFC3339Nano), "message": message, "attributes": map[string]string{"user": "u1"}})
		return string(raw) + "\n"
	}
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(
		line("api", "=HYPERLINK(\"http://evil\")", time.Second)+line("api", "hello, \"world\"\nnext", 2*time.Second)+line("api", "large "+strings.Repeat("x", 20_000), 3*time.Second)), 200)
	ask := func(format, q string) map[string]any {
		return map[string]any{"from": now.Add(-time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339), "q": q, "filters": []any{}, "format": format}
	}
	used := func() (n int) {
		p.s.catalog.QueryRow("SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id=? AND metric='query_calls'", p.tenant).Scan(&n)
		return
	}
	before := used()
	w := p.owner.call("POST", "logs/download", ask("ndjson", ""), 200)
	var rows []downloadRow
	for lines := bufio.NewScanner(w.Body); lines.Scan(); {
		var row downloadRow
		if err := json.Unmarshal(lines.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if len(rows) != 4 || used() != before+1 || strings.Contains(fmt.Sprint(rows), "neighbour") {
		t.Fatal(len(rows), used()-before)
	}
	large := 0
	for _, row := range rows {
		if row.Truncated {
			large++
			if !strings.HasPrefix(row.Message, "large xxx") {
				t.Error("no preview")
			}
		} else if row.Message != "one" && !strings.Contains(string(row.Attributes), `"u1"`) {
			t.Error("no attributes", row)
		}
	}
	if large != 1 {
		t.Error("large logs", large)
	}
	raw := p.owner.call("POST", "logs/download", ask("csv", ""), 200).Body.Bytes()
	cells, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\ufeff")))).ReadAll()
	if err != nil || len(cells) != 5 || !strings.Contains(fmt.Sprint(cells), "'=HYPERLINK") || !strings.Contains(fmt.Sprint(cells), "hello, \"world\"\nnext") {
		t.Error(err, len(cells), string(raw[:200]))
	}
	if n := strings.Count(p.owner.call("POST", "logs/download", ask("ndjson", "hello"), 200).Body.String(), "\n"); n != 1 {
		t.Error("the filter is ignored", n)
	}
	p.owner.call("POST", "logs/download", ask("xlsx", ""), 422)
	p.a.downloads.Store(p.tenant, true)
	p.owner.call("POST", "logs/download", ask("csv", ""), 429)
	p.a.downloads.Delete(p.tenant)

	// The largest one fits the memory of a query.
	for n := range 12 {
		var batch strings.Builder
		for i := range 500 {
			fmt.Fprintf(&batch, `{"service":"bulk","message":"%d %s"}`+"\n", n*500+i, strings.Repeat("y", 3000))
		}
		post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(strings.ReplaceAll(batch.String(), "bulk", "api")), 200)
	}
	if n := strings.Count(p.owner.call("POST", "logs/download", ask("ndjson", ""), 200).Body.String(), "\n"); n != maxDownload {
		t.Error("rows", n)
	}
}
