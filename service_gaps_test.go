package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// dialOTLP serves OTLP over gRPC on a local port and connects to it.
func dialOTLP(t *testing.T, a *application) *grpc.ClientConn {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := (&otlpServer{app: a}).serve()
	go server.Serve(l)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestGRPCAnswersBeforeTheBodyArrives(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "first")
	conn := dialOTLP(t, p.a)
	// Only headers are sent, so an answer shows that no body was waited for.
	open := func(token string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "Export", ClientStreams: true}, "/"+otlpService+"/Export")
		if err != nil {
			t.Fatal(err)
		}
		return stream.RecvMsg(new(any))
	}
	if err := open("wrong"); status.Code(err) != codes.Unauthenticated {
		t.Fatal("wrong key:", err)
	}
	var places []*streamPlace
	for range tenantStreams {
		place, ok := p.a.streams.open(p.tenant)
		if !ok {
			t.Fatal("no room to begin with")
		}
		places = append(places, place)
	}
	if err := open(key); status.Code(err) != codes.Unavailable {
		t.Fatal("a full allowance must be a reason to retry:", err)
	}
	for _, place := range places {
		place.close()
	}

	request := plogotlp.NewExportRequest()
	record := request.Logs().ResourceLogs().AppendEmpty()
	record.Resource().Attributes().PutStr("service.name", "api")
	record.ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr(strings.Repeat("large ", 100_000))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+key)
	client := plogotlp.NewGRPCClient(conn)
	for _, opts := range [][]grpc.CallOption{nil, {grpc.UseCompressor(gzip.Name)}} {
		if _, err := client.Export(ctx, request, opts...); err != nil {
			t.Fatal(err)
		}
	}
	record.ScopeLogs().At(0).LogRecords().At(0).Body().SetStr(strings.Repeat("x", maxBatch))
	if _, err := client.Export(ctx, request); status.Code(err) != codes.ResourceExhausted {
		t.Fatal("over the size limit:", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		p.a.streams.mu.Lock()
		held := len(p.a.streams.list)
		p.a.streams.mu.Unlock()
		if held == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("room not given back:", held)
		}
	}
}

type silentStream struct {
	grpc.ServerStream
	end chan struct{}
}

func (s silentStream) RecvMsg(any) error { <-s.end; return context.Canceled }

func TestGRPCBodyHasATimeLimit(t *testing.T) {
	s := silentStream{end: make(chan struct{})}
	defer close(s.end)
	if _, err := receiveOne(s, 10*time.Millisecond, nil); status.Code(err) != codes.DeadlineExceeded {
		t.Fatal(err)
	}
}

func TestPurgeCleansTheAuditFiles(t *testing.T) {
	p := newPayingInstance(t)
	neighbour, _ := p.signIn("lee-sub", "lee@example.test")
	other := neighbour.follow("POST", "organizations", map[string]string{"name": "Other"})["tenant_id"].(string)
	ask := func(c *webClient, tool string) {
		key := c.request("POST", "keys", keySpec{Name: "r", Type: "ai_read"})["secret"].(string)
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{}}})
		post(t, p.h, "/mcp", key, "application/json", "", "", body, 200)
	}
	ask(p.owner, "get_schema")
	ask(neighbour, "get_schema")
	var key string
	if err := p.s.catalog.QueryRow("SELECT id FROM api_keys WHERE tenant_id=? LIMIT 1", p.tenant).Scan(&key); err != nil {
		t.Fatal(err)
	}
	// A line from before lines named the organisation, and one that only
	// mentions it.
	old, written := p.s.path("audit-20250101T000000.000.ndjson"), time.Now().Add(-100*day).Truncate(time.Second)
	keep := `{"actor":"key_other","input":{"tenant_id":"` + p.tenant + `"},"tenant_id":"` + other + `"}` + "\n" + `{"actor":"key_unknown","sql":"select 2"}` + "\n"
	if err := os.WriteFile(old, []byte(`{"actor":"`+key+`","sql":"select 1"}`+"\n"+keep), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, written, written); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	current := p.s.path("audit.ndjson")
	if text := read(current); !strings.Contains(text, p.tenant) || !strings.Contains(text, other) {
		t.Fatal("lines do not name the organisation:", text)
	}
	p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	if err := p.a.purgeClosed(t.Context(), time.Now().Add(closureGrace+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if text := read(old); text != keep {
		t.Fatalf("rotated file: %q", text)
	}
	if info, err := os.Stat(old); err != nil || !info.ModTime().Equal(written) {
		t.Fatal("the age of the file changed", err)
	}
	// The file in use was set aside, and its other lines kept there.
	var kept string
	aside, _ := filepath.Glob(p.s.path("audit-*.ndjson"))
	for _, name := range aside {
		if name != old {
			kept += read(name)
		}
	}
	before := read(current)
	if len(aside) != 2 || strings.Contains(kept+before, p.tenant) || !strings.Contains(kept, other) {
		t.Fatal("current file:", aside, kept, before)
	}
	ask(neighbour, "get_schema")
	if after := read(current); len(after) <= len(before) || !strings.HasPrefix(after, before) {
		t.Fatal("new lines do not reach the file")
	}
}

func TestAlertMail(t *testing.T) {
	server := newFakeMailServer(t)
	p := newPayingInstance(t)
	p.subscribe("team")
	rule := map[string]any{"name": "Errors", "metric": "ingest_events", "window_minutes": 60, "threshold": 1, "cooldown_minutes": 0, "severity": "warning", "email": true}
	p.owner.call("POST", "alerts", rule, 422) // no mail server yet
	p.a.options.Mail = server.config()
	p.join(p.owner, "ann", "ann@example.test", "admin")
	p.join(p.owner, "sam", "sam@example.test", "operator")
	id := p.owner.request("POST", "alerts", rule)["id"].(string)
	p.fill(p.owner, "one")
	now := time.Now()
	fire := func(at time.Time) {
		t.Helper()
		if _, _, err := p.a.evaluateAlert(p.tenant, id, at); err != nil {
			t.Fatal(err)
		}
		if err := p.a.sendAlertMails(t.Context(), p.tenant, at); err != nil {
			t.Fatal(err)
		}
	}
	mailStatus := func() string {
		t.Helper()
		return p.owner.request("GET", "alerts/events", nil)["items"].([]any)[0].(map[string]any)["mail_status"].(string)
	}
	server.mu.Lock()
	server.messages = nil // the invitations
	server.mu.Unlock()

	fire(now)
	mails := server.received(t)
	if len(mails) != 2 || !strings.HasPrefix(mails[0], "<ann@") || !strings.HasPrefix(mails[1], "<kim@") {
		t.Fatal("owners and administrators only:", mails)
	}
	for _, part := range []string{"组织「Acme」", "「Errors」已触发", "最近 60 分钟的写入条数：1 条", "https://logs.example.test/console/alerts.html?org=" + p.tenant} {
		if !strings.Contains(mails[0], part) {
			t.Error("missing", part, "in", mails[0])
		}
	}
	if mailStatus() != "sent" {
		t.Error(mailStatus())
	}

	// Kept when a client that does not know the option saves the rule; a name
	// that looks like a link stays out of the mail.
	delete(rule, "email")
	rule["name"] = "visit evil.example.com"
	if p.owner.request("PUT", "alerts/"+id, rule)["email"] != true {
		t.Fatal("the option was lost")
	}
	server.mu.Lock()
	server.reject = true
	server.mu.Unlock()
	fire(now.Add(time.Second))
	if mailStatus() != "failed" {
		t.Error(mailStatus())
	}
	server.mu.Lock()
	server.reject = false
	server.mu.Unlock()
	for _, later := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute} {
		if err := p.a.sendAlertMails(t.Context(), p.tenant, now.Add(later)); err != nil {
			t.Fatal(err)
		}
	}
	if mails = server.received(t); len(mails) != 4 || strings.Contains(mails[3], "evil") {
		t.Fatal("one retry for each recipient:", mails)
	}

	if _, err := p.s.catalog.Exec("UPDATE alert_mails SET messages=? WHERE tenant_id=?", alertMailsPerDay, p.tenant); err != nil {
		t.Fatal(err)
	}
	fire(now.Add(2 * time.Second))
	if mailStatus() != "limited" || len(server.received(t)) != 4 {
		t.Error("daily limit ignored:", mailStatus())
	}
	rule["email"] = false
	p.owner.request("PUT", "alerts/"+id, rule)
	fire(now.Add(25 * time.Hour))
	if n := len(server.received(t)); n != 4 {
		t.Error("mailed although switched off", n)
	}
}

func TestOwnerRenamesOrganisation(t *testing.T) {
	p := newPayingInstance(t)
	neighbour, _ := p.signIn("lee-sub", "lee@example.test")
	neighbour.follow("POST", "organizations", map[string]string{"name": "Other"})
	admin := p.join(p.owner, "ann", "ann@example.test", "admin")
	admin.call("PUT", "organization", map[string]string{"name": "Mine"}, 403)
	for _, bad := range []string{" ", strings.Repeat("a", 101), "a\nb"} {
		p.owner.call("PUT", "organization", map[string]string{"name": bad}, 422)
	}
	name := func() string {
		return p.owner.request("GET", "organizations", nil)["items"].([]any)[0].(map[string]any)["name"].(string)
	}
	p.a.limiters = quotas{}
	if got := p.owner.request("PUT", "organization", map[string]string{"name": " Acme 2 "})["name"]; got != "Acme 2" || name() != "Acme 2" {
		t.Fatal(got, name())
	}
	// A taken name is neither refused nor changed: both would reveal another customer.
	got := p.owner.request("PUT", "organization", map[string]string{"name": "Other"})["name"].(string)
	if got != "Other" || name() != got {
		t.Fatal(got, name())
	}
	if again := p.owner.request("PUT", "organization", map[string]string{"name": got})["name"]; again != got {
		t.Fatal(again)
	}
	audit := p.owner.request("GET", "audit?type=organisation_rename", nil)["items"].([]any)
	if len(audit) != 2 {
		t.Fatal(audit)
	}
}

func TestLegalLinksAreChecked(t *testing.T) {
	parse := func(terms, privacy, version string) error {
		t.Setenv("CAIRN_TERMS_VERSION", version)
		t.Setenv("CAIRN_TERMS_URL", terms)
		t.Setenv("CAIRN_PRIVACY_URL", privacy)
		_, err := parseConfig("serve", nil)
		return err
	}
	for _, bad := range [][3]string{{"https://example.test/terms", "", "1"}, {"javascript:alert(1)", "https://example.test/p", "1"}, {"/terms", "/privacy", "1"},
		{"https://example.test/terms", "https://example.test/privacy", ""}, {"", "", "1"}, {"https://example.test/terms", "https://example.test/privacy", "a\nb"}} {
		if parse(bad[0], bad[1], bad[2]) == nil {
			t.Error("accepted", bad)
		}
	}
	if err := parse("https://example.test/terms", "https://example.test/privacy", "2026-12-25"); err != nil {
		t.Error(err)
	}
}
