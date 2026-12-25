package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestAnnouncedBodiesTakeNothingFromOthers(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	// Far more is announced than fits, and nothing of it is sent.
	for n := range 100 {
		for range tenantBodies / maxBatch {
			share, ok := p.a.bodies.open(fmt.Sprint("idle", n), maxBatch)
			if !ok || !share.grow(firstRead) {
				t.Fatal("refused", n)
			}
			defer share.close()
		}
	}
	body := []byte(`{"service":"api","message":"` + strings.Repeat("x", 400<<10) + `"}`)
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", body, 200)

	// Even organisations that do send leave room for one that comes later.
	var b bodyBudget
	for n := range 50 {
		for range tenantBodies / maxBatch {
			share, ok := b.open(fmt.Sprint("busy", n), maxBatch)
			if !ok {
				t.Fatal("refused", n)
			}
			for size := int64(firstRead); size <= maxBatch && share.grow(size); size *= 2 {
			}
		}
	}
	late, ok := b.open("late", maxBatch)
	if !ok || !late.grow(smallBody+512) || b.total > allBodies {
		t.Error("no room left:", b.total)
	}
	if _, ok := b.open("busy0", smallBody); ok {
		t.Error("an organisation got more than its own allowance")
	}
}

func TestBodiesAreReadWhole(t *testing.T) {
	broken := errors.New("broken")
	for _, size := range []int{0, 1, firstRead - 1, firstRead, firstRead + 1, smallBody, smallBody + 511, smallBody + 512, smallBody + 513, 1 << 20} {
		var b bodyBudget
		want := bytes.Repeat([]byte("abcdefg"), size/7+1)[:size]
		for _, announced := range []int64{smallBody, maxBatch} {
			share, _ := b.open("t", announced)
			got, err, ok := share.read(iotest.HalfReader(bytes.NewReader(want)))
			if !ok || err != io.EOF || !bytes.Equal(got, want) {
				t.Error(size, announced, len(got), err, ok)
			}
			share.close()
			share, _ = b.open("t", announced)
			if got, err, _ = share.read(io.MultiReader(bytes.NewReader(want), iotest.ErrReader(broken))); err != broken || len(got) != size {
				t.Error("error lost", size, err)
			}
			share.close()
		}
		if b.total != 0 || len(b.arrived) != 0 {
			t.Error("not given back", b.total)
		}
	}
	// A body that finds no room is refused as busy, not as broken.
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	p.a.bodies.total = allBodies
	r := httptest.NewRequest("POST", "http://127.0.0.1/ingest/ndjson", strings.NewReader(`{"message":"x"}`))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/x-ndjson")
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || p.a.bodies.announced[p.tenant] != 0 {
		t.Error(w.Header(), p.a.bodies.announced)
	}
}

func TestSilentStreamsGiveWay(t *testing.T) {
	var s streamPlaces
	var all []*streamPlace
	for n := range allStreams {
		place, ok := s.open(fmt.Sprint("t", n/tenantStreams))
		if !ok {
			t.Fatal(n)
		}
		all = append(all, place)
	}
	if _, ok := s.open("late"); ok {
		t.Fatal("a call that just began was cut off")
	}
	if !all[0].received() {
		t.Fatal("place lost")
	}
	for _, place := range all {
		place.since = time.Now().Add(-2 * streamGrace)
	}
	if _, ok := s.open("t1"); ok {
		t.Error("an organisation has more than its own places")
	}
	if _, ok := s.open("late"); !ok {
		t.Fatal("silent calls keep everyone out")
	}
	// The first one has its message, so the second gave way.
	if _, err := receiveOne(silentStream{end: all[1].cut}, time.Second, all[1].cut); err == nil {
		t.Error("the silent call goes on")
	}
	select {
	case <-all[0].cut:
		t.Error("a call with its message was cut off")
	default:
	}
	if all[1].received() || len(s.list) != allStreams {
		t.Error("the place is held twice", len(s.list))
	}
	for _, place := range all {
		place.close()
	}
	if len(s.list) != 1 {
		t.Error(len(s.list))
	}
}

func TestSlowExportGivesWay(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	line := `{"service":"api","message":"` + strings.Repeat("slow ", 100_000) + `"}` + "\n"
	for range 6 {
		post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(strings.Repeat(line, 6)), 200)
	}
	srv := httptest.NewServer(p.h)
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /api/v1/organization/export HTTP/1.1\r\nHost: 127.0.0.1\r\nCookie: %s=%s\r\n\r\n", p.owner.cookie.Name, p.owner.cookie.Value)
	slots := &p.a.exports
	running := func() *export {
		slots.mu.Lock()
		defer slots.mu.Unlock()
		return slots.running[p.tenant]
	}
	// The receiver takes nothing, so sending comes to a halt.
	var x *export
	last := int64(-1)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if x = running(); x != nil {
			slots.mu.Lock()
			sent, halted := x.sent, !x.sending.IsZero()
			slots.mu.Unlock()
			if halted && sent == last {
				break
			}
			last = sent
		}
		if time.Now().After(deadline) {
			t.Fatal("the export did not wait for its receiver")
		}
	}
	if _, err := slots.begin("other", "other", 1, noDeadline); err == nil {
		t.Fatal("an export was cut off in its first minute")
	}
	if _, err := slots.begin("second", x.account, 9, noDeadline); err == nil || !strings.Contains(err.Error(), "already exporting") {
		t.Error("one account holds two places:", err)
	}
	slots.mu.Lock()
	x.spent += 5 * time.Minute
	slots.mu.Unlock()
	next, err := slots.begin("other", "other", 1, noDeadline)
	if err != nil {
		t.Fatal(err)
	}
	// Its connection breaks off, so the partial file is no complete download.
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := io.ReadAll(c)
	if errors.Is(err, net.ErrClosed) || strings.HasSuffix(string(raw), "0\r\n\r\n") {
		t.Error("the slow export looks complete", err)
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		t.Error("the slow export goes on")
	}
	if running() != nil || slots.running["other"] != next {
		t.Error("the wrong export has the place")
	}
	// A fast one is never cut off.
	slots.mu.Lock()
	next.spent, next.sent = 5*time.Minute, slowExport*301
	slots.mu.Unlock()
	if _, err := slots.begin("third", "third", 1, noDeadline); err == nil {
		t.Error("a fast export gave way")
	}
}

func TestExpiredImportsAreRefused(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "one")
	policy, _, err := p.s.retentionFor(p.tenant)
	if err != nil || policy.Default == 0 {
		t.Fatal(policy, err)
	}
	line := func(age time.Duration, text string) string {
		return fmt.Sprintf(`{"service":"api","timestamp":"%s","message":"%s"}`+"\n", time.Now().UTC().Add(-age).Format(time.RFC3339), text)
	}
	old, recent := time.Duration(policy.Default)*day+2*time.Hour, time.Duration(policy.Default)*day-2*time.Hour
	usage := func() (n int) {
		p.s.catalog.QueryRow("SELECT COALESCE(SUM(quantity),0) FROM usage_events WHERE tenant_id=? AND metric='ingest_events'", p.tenant).Scan(&n)
		return
	}
	send := func(body, id string) (rec receipt) {
		t.Helper()
		raw := post(t, p.h, "/ingest/ndjson?history=true", key, "application/x-ndjson", "", id, []byte(body), 200)
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := usage()
	if rec := send(line(old, "a")+line(old, "b"), "all-old"); rec.Accepted != 0 || rec.Expired != 2 || rec.Rejected != 2 || len(rec.Errors) != 1 {
		t.Error("all old", rec)
	}
	mixed := line(old, "gone") + line(recent, "kept") + line(old, "gone") + line(time.Hour, "kept")
	if rec := send(mixed, "mixed"); rec.Accepted != 2 || rec.Expired != 2 || rec.Rejected != 2 {
		t.Error("mixed", rec)
	}
	if rec := send(mixed, "mixed"); rec.Duplicates != 2 || rec.Expired != 2 || rec.Accepted != 0 {
		t.Error("repeated", rec)
	}
	// With a longer retention the same file adds what was skipped, once.
	if _, err := p.s.catalog.Exec("UPDATE subscriptions SET plan='team',status='active' WHERE tenant_id=?", p.tenant); err != nil {
		t.Fatal(err)
	}
	for _, want := range []receipt{{Accepted: 2, Duplicates: 2}, {Duplicates: 4}} {
		if rec := send(mixed, "mixed"); rec.Accepted != want.Accepted || rec.Duplicates != want.Duplicates || rec.Rejected != 0 {
			t.Error("kept longer", rec, "want", want)
		}
	}
	if got := usage() - before; got != 4 {
		t.Error("charged for", got)
	}
	// What was accepted survives the next round of maintenance.
	if err := p.s.expire(time.Now()); err != nil {
		t.Fatal(err)
	}
	export := p.owner.call("GET", "organization/export", nil, 200).Body.String()
	if strings.Count(export, `"kept"`) != 2 || strings.Count(export, `"gone"`) != 2 {
		t.Error(export)
	}
}

func TestCommandLineImportSkipsExpired(t *testing.T) {
	reply := receipt{Accepted: 1, Rejected: 1, Expired: 1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { send(w, 200, reply) }))
	defer srv.Close()
	u := uploader{endpoint: srv.URL, client: srv.Client()}
	if err := u.send(t.Context(), 1, []byte("a\nb\n")); err != nil || u.total.Expired != 1 {
		t.Error(err, u.total)
	}
	reply = receipt{Rejected: 2, Expired: 1}
	if err := u.send(t.Context(), 1, []byte("a\nb\n")); err == nil {
		t.Error("another refusal is hidden")
	}
}

func TestUnknownProxyIsReported(t *testing.T) {
	p := newPayingInstance(t)
	from := func(remote, forwarded string) *string {
		r := httptest.NewRequest("GET", "http://127.0.0.1/healthz", nil)
		r.RemoteAddr = remote
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		p.h.ServeHTTP(httptest.NewRecorder(), r)
		return p.a.unknownProxy.Load()
	}
	p.a.options.Proxies, _ = parseProxies([]string{"10.0.0.0/16"})
	// No proxy, a caller who invents the header, and a proxy that is known.
	if from("10.1.0.5:4000", "") != nil || from("198.51.100.9:4000", "203.0.113.7") != nil || from("10.0.0.5:4000", "203.0.113.7") != nil {
		t.Fatal("reported without reason")
	}
	if got := from("10.1.0.5:4000", "203.0.113.7"); got == nil || *got != "10.1.0.5" {
		t.Fatal("not reported", got)
	}
	admin := signIn(t, p.a, p.h, "tenant_default", "owner")
	admin.call("GET", "platform/health", nil, 403)
	out, err := p.a.platformHealth(nil, nil)
	if err != nil || *out.(platformStatus).UnknownProxy != "10.1.0.5" {
		t.Error(out, err)
	}
}
