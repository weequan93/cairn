package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// withoutPatterns takes the patterns out of the AI's masking rules, so that
// those of this kind panic where one is needed.
func withoutPatterns(s *store, contact bool) {
	rules := append([]maskRule{}, s.filterMask.rules...)
	for i := range rules {
		if rules[i].contact == contact {
			rules[i].re = nil
		}
	}
	s.filterMask.rules = rules
}

func TestOneBadRequestDoesNotEndTheProcess(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{ReadToken: "read", WriteToken: "write"})
	server := httptest.NewServer(a.routes())
	defer server.Close()
	call := func(path, body string) (int, string) {
		r, _ := http.NewRequest("POST", server.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer read")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	post(t, a.routes(), "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(`{"service":"api","message":"password=x mail bob@example.com"}`), 200)
	now := time.Now().UTC()
	query := fmt.Sprintf(`{"sql":"SELECT log_id FROM logs WHERE service='api' AND message LIKE '%%bob@example.com%%'","time_range":{"from":%q,"to":%q}}`, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	tool := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_logs","arguments":` + query + `}}`
	withoutPatterns(s, true)
	if code, body := call("/v1/query", query); code != 500 || !strings.Contains(body, internalError.Code) {
		t.Error("query answered", code, body)
	}
	if code, body := call("/mcp", tool); code != 200 || !strings.Contains(body, internalError.Code) || !strings.Contains(body, `"isError":true`) {
		t.Error("MCP answered", code, body)
	}
	if n := s.stats.panics.Load(); n != 2 {
		t.Error("counted", n)
	}
	// Text is also masked inside DuckDB, on threads of its own.
	s.setRedactor(nil)
	withoutPatterns(s, false)
	if code, body := call("/v1/query", strings.Replace(query, "bob@example.com", "mail", 1)); code == 200 {
		t.Error("query with broken masking answered", code, body)
	}
	if n := s.stats.panics.Load(); n < 3 {
		t.Error("counted", n)
	}
	// Nothing they held is left behind.
	s.setRedactor(nil)
	if code, body := call("/v1/query", query); code != 200 || !strings.Contains(body, `"row_count":1`) {
		t.Error("the next query answered", code, body)
	}
	var failed int
	if err := s.catalog.QueryRow("SELECT count(*) FROM audit_log WHERE action='ai_query' AND detail LIKE '%\"status\":\"'||?||'\"%'", internalError.Code).Scan(&failed); err != nil || failed != 2 {
		t.Error("audited as failed", failed, err)
	}
}

func TestHTTPAnswersAPanic(t *testing.T) {
	a := newApplication(testStore(t, t.TempDir()), appOptions{})
	answer := func(run http.HandlerFunc) (w *httptest.ResponseRecorder, cause any) {
		w = httptest.NewRecorder()
		defer func() { cause = recover() }()
		a.observeHTTP(run).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return w, nil
	}
	w, cause := answer(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "3")
		panic("x")
	})
	if cause != nil || w.Code != 500 || w.Header().Get("Content-Length") != "" || !strings.Contains(w.Body.String(), internalError.Code) {
		t.Error(cause, w)
	}
	if _, cause = answer(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("half")); panic("x") }); cause != http.ErrAbortHandler {
		t.Error("an answer sent in part must be cut off, got", cause)
	}
	if _, cause = answer(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }); cause != http.ErrAbortHandler || a.stats.panics.Load() != 2 {
		t.Error("an intended abort is not a failure", cause, a.stats.panics.Load())
	}
}

func TestGRPCSurvivesAPanic(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "first")
	conn := dialOTLP(t, p.a)
	request := plogotlp.NewExportRequest()
	record := request.Logs().ResourceLogs().AppendEmpty()
	record.Resource().Attributes().PutStr("service.name", "api")
	record.ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("hello")
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+key)
	catalog := p.a.catalog
	p.a.catalog = nil // every use panics
	if _, err := plogotlp.NewGRPCClient(conn).Export(ctx, request); status.Code(err) != codes.Internal || p.a.stats.panics.Load() != 1 {
		t.Fatal(err, p.a.stats.panics.Load())
	}
	p.a.catalog = catalog
	if _, err := plogotlp.NewGRPCClient(conn).Export(ctx, request); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundWorkSurvivesAPanic(t *testing.T) {
	s := testStore(t, t.TempDir())
	catalog := s.catalog
	s.catalog = nil // every use panics
	var work sync.WaitGroup
	for n := range 2 {
		work.Go(func() {
			b := batch{events: []event{{ID: fmt.Sprint(n), Service: "api", Timestamp: time.Now().UTC(), Message: "m", Attributes: "{}"}}}
			if _, err := s.bufferedIngest(b, ""); !errors.Is(err, errPanicked) {
				t.Error("write", n, err)
			}
		})
	}
	work.Wait() // those who wait for the group are told as well
	if !s.writeMu.TryLock() {
		t.Fatal("the write lock is still held")
	}
	s.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s.worker(ctx)
	if _, err := s.failingSince(); !errors.Is(err, errPanicked) {
		t.Error("maintenance reports", err)
	}
	s.catalog = catalog
	if err := s.maintenance(t.Context(), true); err != nil {
		t.Error(err)
	}
}

func TestOneBadAlertDoesNotStopTheOthers(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	p.fill(p.owner, "first")
	for _, rule := range []alertRule{{Name: "bad", Metric: "ingest_events", Query: "first", WindowMinutes: 5, Threshold: 1, Severity: "warning", Enabled: true},
		{Name: "good", Metric: "ingest_events", WindowMinutes: 5, Threshold: 1, Severity: "warning", Enabled: true}} {
		p.owner.request("POST", "alerts", rule)
	}
	reader := p.a.reader
	p.a.reader = nil
	var work sync.WaitGroup
	p.a.alertRound(t.Context(), time.Now(), &work)
	work.Wait()
	p.a.reader = reader
	var fired string
	if err := p.a.catalog.QueryRow("SELECT group_concat(r.name) FROM alert_events e JOIN alert_rules r ON r.id=e.rule_id").Scan(&fired); err != nil || fired != "good" || p.a.stats.panics.Load() == 0 {
		t.Fatal(fired, err, p.a.stats.panics.Load())
	}
	p.a.alertRound(t.Context(), time.Now(), &work) // nothing is left marked as busy
	work.Wait()
	if err := p.a.catalog.QueryRow("SELECT count(DISTINCT rule_id) FROM alert_events").Scan(&fired); err != nil || fired != "2" {
		t.Error("alerts after the repair", fired, err)
	}
}

func TestSyslogDropsWhatItCannotHandle(t *testing.T) {
	b := newSyslogBench(t, 6000)
	b.sink.rule = compiledRule{ruleSpec: ruleSpec{Kind: "regex"}} // has no pattern
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.sink.flush(t.Context(), []sysMessage{{ip: "10.0.0.1", line: syslogLine("api", 1)}, {ip: "10.0.0.2", line: syslogLine("api", 2)}})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still repeating")
	}
	if n := b.a.stats.rejected.Load(); n != 2 || b.a.stats.panics.Load() != 3 {
		t.Error("rejected", n, "panics", b.a.stats.panics.Load())
	}
}

// Whatever the grammar allows has to run. The seed is fixed, so that a failure
// can be repeated.
func TestQueriesOfEveryFormRun(t *testing.T) {
	m := newMaskedLogs(t)
	rnd := rand.New(rand.NewSource(7))
	pick := func(of ...string) string { return of[rnd.Intn(len(of))] }
	columns := []string{"attributes", "message", "msg_preview", "user_id", "log_id", "trace_id", "service", "level", "timestamp", "has_payload", "attributes.a.b",
		"attributes.password", "json_extract_string(attributes,'/a')", "json_extract_string(attributes,'$.a[0]')", "coalesce(json_extract_string(attributes,'/a'),json_extract_string(attributes,'/b'))"}
	value := func() string { return pick("'x'", "''", "'%'", "'a%b'", "'2026-01-01'", "'bob@example.com'", "true") }
	predicate := func() string {
		c := pick(columns...)
		switch rnd.Intn(6) {
		case 0:
			return c + " IN (" + value() + "," + value() + ")"
		case 1:
			return "contains(lower(" + c + "),lower(" + value() + "))"
		case 2:
			return c + pick(" IS NULL", " IS NOT NULL")
		case 3:
			return c + " IS DISTINCT FROM " + value()
		}
		return c + " " + pick("=", "!=", "<>", "<", ">", "<=", ">=", "LIKE", "ILIKE") + " " + value()
	}
	ran := 0
	for range 400 {
		statement := "SELECT " + pick("log_id", "*", "count(*)", "service, count(*)", pick(columns...)+", log_id") + " FROM logs WHERE service='api' AND " + predicate()
		if rnd.Intn(2) == 0 {
			statement += " AND " + predicate()
		}
		if rnd.Intn(4) == 0 {
			statement += " ORDER BY " + pick(columns...)
		}
		for _, kind := range []string{"ai_read", "human_read"} {
			_, issue := m.s.run(asPrincipal(t.Context(), principal{ID: "k", Type: kind, TenantID: "tenant_default"}), "http", queryInput{SQL: statement, Range: m.span})
			if issue == nil {
				ran++
			} else if issue == internalError {
				t.Error(kind, statement)
			}
		}
	}
	if m.s.stats.panics.Load() != 0 || ran < 150 {
		t.Error("panics", m.s.stats.panics.Load(), "answered", ran)
	}
}
