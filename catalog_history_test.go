package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCatalogHistorySlots(t *testing.T) {
	seen := map[string]bool{}
	start := time.Date(2026, 12, 25, 0, 30, 0, 0, time.UTC)
	for h := range 24 * 40 {
		for key := range historySlots(start.Add(time.Duration(h) * time.Hour)) {
			name := strings.TrimSuffix(strings.TrimPrefix(key, historyPrefix), ".sqlite")
			if !historyName.MatchString(name) {
				t.Fatal("restore would not accept", name)
			}
			seen[key] = true
		}
	}
	if len(seen) != 24+historyDays {
		t.Fatal("copies kept:", len(seen))
	}
}

func TestEarlierCatalogCopies(t *testing.T) {
	b, ctx := bucketFixture(), t.Context()
	s := openRemote(t, t.TempDir(), b)
	write := func(id string) {
		t.Helper()
		if _, err := s.ingest(batch{events: []event{{ID: id, Message: "text of " + id, Timestamp: time.Now().UTC(), Service: "payments", Attributes: "{}"}}}, id); err != nil {
			t.Fatal(err)
		}
		if err := s.uploadPending(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	write("second")
	if err := s.backupRemote(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	hour := "hour-" + now.UTC().Format("15")
	copied := bytes.Clone(b.objects[historyKey(hour)])
	if len(copied) == 0 || !bytes.Equal(copied, b.objects[snapshotKey]) {
		t.Fatal("no earlier copy kept")
	}

	// A mistake afterwards reaches the newest snapshot, not the earlier copy,
	// and neither does a restart in between.
	if _, err := s.catalog.Exec("UPDATE tenants SET name='Ruined' WHERE id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	write("third")
	s.disk.history = nil
	if err := s.backupRemote(ctx); err != nil {
		t.Fatal(err)
	}
	if time.Now().UTC().Hour() == now.UTC().Hour() && !bytes.Equal(copied, b.objects[historyKey(hour)]) {
		t.Fatal("the earlier copy was replaced within its hour")
	}
	// The next hour has a copy of its own, and so has the next day.
	s.keepHistory(ctx, bytes.NewReader([]byte("next")), 4, now.Add(time.Hour))
	s.keepHistory(ctx, bytes.NewReader([]byte("next")), 4, now.Add(24*time.Hour))
	if got := b.objects[historyKey("hour-"+now.Add(time.Hour).UTC().Format("15"))]; string(got) != "next" {
		t.Fatal("no copy for the next hour")
	}
	b.objects[historyKey(hour)] = copied

	// Since the copy one of its two files was merged away.
	delete(b.objects, s.files[0].parquet().key)
	s.close()

	var list bytes.Buffer
	if err := listCopies(ctx, b, &list); err != nil || !strings.Contains(list.String(), hour) || !strings.Contains(list.String(), "day-") {
		t.Fatal(err, list.String())
	}
	for _, wrong := range []string{"hour-24", "day-14", "../catalog", "hour-1"} {
		if err := restoreCopy(ctx, t.TempDir(), b, wrong, &list); err == nil {
			t.Fatal("restored", wrong)
		}
	}
	target := t.TempDir()
	var newer bytes.Buffer
	if err := restoreCopy(ctx, target, b, hour, &newer); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(newer.String(), "\n"); n != 1 || !strings.Contains(newer.String(), ".parquet") {
		t.Fatal("the file written since is not listed:", newer.String())
	}
	s = openRemote(t, target, b)
	var name string
	if err := s.catalog.QueryRow("SELECT name FROM tenants WHERE id='tenant_default'").Scan(&name); err != nil || name == "Ruined" {
		t.Fatal(name, err)
	}
	if len(s.files) != 1 {
		t.Fatal("data files:", len(s.files))
	}
	found := 0
	for _, id := range []string{"first", "second"} {
		if out, issue := s.run(ctx, "test", payloadInput{ID: id}); issue == nil && out.(map[string]string)["message"] == "text of "+id {
			found++
		}
	}
	if found != 1 {
		t.Fatal("logs readable after the restore:", found)
	}
}

func TestInvitationsAreFoundWithoutTheLink(t *testing.T) {
	p := newPayingInstance(t)
	p.owner.request("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "viewer"})
	received := func(c *webClient) []any { return c.request("GET", "organizations", nil)["invitations"].([]any) }
	eve, _ := p.signIn("eve-sub", "eve@example.test")
	if len(received(eve)) != 0 {
		t.Fatal("someone else's invitation is shown")
	}
	sam, _ := p.signIn("sam-sub", "sam@example.test")
	waiting := received(sam)
	if len(waiting) != 1 || waiting[0].(map[string]any)["organisation"] != "Acme" || waiting[0].(map[string]any)["role"] != "viewer" {
		t.Fatal(waiting)
	}
	id := waiting[0].(map[string]any)["id"].(string)
	eve.call("POST", "invitations/accept", map[string]string{"id": id}, 404)
	sam.call("POST", "invitations/accept", map[string]string{}, 404)
	if joined := sam.follow("POST", "invitations/accept", map[string]string{"id": id}); joined["role"] != "viewer" || joined["tenant_id"] != p.tenant {
		t.Fatal(joined)
	}
	if len(received(sam)) != 0 {
		t.Fatal("an accepted invitation is still shown")
	}
	sam.call("POST", "logs/download", map[string]string{"format": "csv"}, 403)
}

func TestSigningOutOtherDevices(t *testing.T) {
	p := newPayingInstance(t)
	second, _ := p.signIn("kim-sub", "kim@example.test")
	third, _ := p.signIn("kim-sub", "kim@example.test")
	other, _ := p.signIn("eve-sub", "eve@example.test")
	devices := func(c *webClient) []any { return c.request("GET", "account/sessions", nil)["items"].([]any) }
	list := devices(second)
	if len(list) != 3 || list[0].(map[string]any)["current"] != true || list[1].(map[string]any)["current"] != false || len(devices(other)) != 1 {
		t.Fatal(list)
	}
	raw := second.call("GET", "account/sessions", nil, 200).Body.String()
	for _, c := range []*webClient{p.owner, second, third} {
		if strings.Contains(raw, digest(c.cookie.Value)) || strings.Contains(raw, c.cookie.Value) {
			t.Fatal("the list gives a session away")
		}
	}
	mine := list[0].(map[string]any)["id"].(string)
	second.call("DELETE", "account/sessions/"+mine, nil, 404)
	other.call("DELETE", "account/sessions/"+mine, nil, 404)
	second.call("DELETE", "account/sessions/"+list[1].(map[string]any)["id"].(string), nil, 200)
	if len(devices(second)) != 2 {
		t.Fatal("one device was to be signed out")
	}
	second.call("DELETE", "account/sessions", nil, 200)
	if len(devices(second)) != 1 {
		t.Fatal("others are still signed in")
	}
	other.call("GET", "session", nil, 200)
	var stored int
	if err := p.s.catalog.QueryRow("SELECT count(*) FROM console_sessions WHERE subject='kim-sub'").Scan(&stored); err != nil || stored != 1 {
		t.Fatal("sessions that would return after a restart:", stored, err)
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("User-Agent", "Browser\x01 "+strings.Repeat("界", 400))
	if name := deviceName(r); len(name) > 310 || strings.Contains(name, "\x01") || !strings.HasPrefix(name, "Browser 界") {
		t.Fatal(len(name), name)
	}
}

// An unknown cookie is answered from memory, however busy the catalog is.
func TestUnknownCookiesDoNotReachTheCatalog(t *testing.T) {
	p := newPayingInstance(t)
	tx, err := p.s.catalog.Begin() // takes the only connection
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	done := make(chan int, 1)
	go func() {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/session", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "made-up"})
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code != 401 {
			t.Fatal(code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an unknown cookie waits for the catalog")
	}
}

func TestHealthCommand(t *testing.T) {
	status := map[string]int{"/readyz": 200, "/healthz": 200}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status[r.URL.Path]) }))
	u, _ := url.Parse(server.URL)
	t.Setenv("CAIRN_LISTEN", "0.0.0.0")
	t.Setenv("CAIRN_PORT", u.Port())
	if err := runCommand(t.Context(), []string{"health"}); err != nil {
		t.Fatal(err)
	}
	status["/readyz"] = 503
	if err := runCommand(t.Context(), []string{"health"}); err == nil {
		t.Fatal("a server that cannot store logs passes")
	}
	if err := runCommand(t.Context(), []string{"health", "-live"}); err != nil {
		t.Fatal(err)
	}
	server.Close()
	if err := runCommand(t.Context(), []string{"health", "-live"}); err == nil {
		t.Fatal("a server that is gone passes")
	}
}
