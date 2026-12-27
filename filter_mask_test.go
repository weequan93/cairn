package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type maskedLogs struct {
	t    *testing.T
	s    *store
	span window
	at   time.Time
}

func newMaskedLogs(t *testing.T) maskedLogs {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Millisecond)
	long := strings.Repeat("padding ", 2000)
	add := func(n int, message string, attributes map[string]any) {
		e := event{ID: fmt.Sprint("m", n), Trace: "bob@example.com", Service: "api", Timestamp: now, Message: message, Attributes: asText(attributes)}
		if _, err := s.ingest(batch{events: []event{e}}, fmt.Sprint("k", n)); err != nil {
			t.Fatal(err)
		}
	}
	for n, tail := range []string{"", long} { // in the log file, and in a file of its own
		add(10*n, "login password=hunter2 timeout "+tail, map[string]any{"password": "hunter2", "dsn": "postgres://app:hunter2@db/x", "status": "503", "headers": []any{"Authorization", "hunter2"},
			"auth": map[string]any{"name": "Authorization", "value": "hunter2"}, "credential": map[string]any{"inner": "hunter2"}, "email": "bob@example.com", "max_tokens": 4096})
		add(10*n+1, `{"password":"hunter2","note":"disk full"}`+strings.Repeat(" ", len(tail)), map[string]any{"by": "bob@example.com", "tel": "+86 138-0013-8000"})
	}
	if _, err := s.ingest(batch{events: []event{{ID: "bob@example.com", Service: "other", Timestamp: now, Message: "m", Attributes: "{}"}}}, "id"); err != nil {
		t.Fatal(err)
	}
	return maskedLogs{t, s, window{now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(time.Minute).Format(time.RFC3339Nano)}, now}
}

func (m maskedLogs) ask(kind, where string) (result, *problem) {
	in := queryInput{SQL: "SELECT log_id FROM logs WHERE service='api' AND " + where, Range: m.span}
	out, issue := m.s.run(asPrincipal(m.t.Context(), principal{ID: "k", Type: kind, TenantID: "tenant_default"}), "http", in)
	if issue != nil {
		return result{}, issue
	}
	return out.(result), nil
}

func TestAIFiltersDoNotRevealSecrets(t *testing.T) {
	m := newMaskedLogs(t)
	// Each pair asks about the secret, once right and once wrong. The answers
	// must be the same.
	for _, form := range []string{
		"attributes.dsn LIKE 'postgres://app:%s%%'", "attributes.dsn ILIKE '%%app:%s%%'", "attributes.dsn > 'postgres://app:%s'", "attributes.dsn <= 'postgres://app:%s'",
		"attributes.dsn = 'postgres://app:%s@db/x'", "attributes.dsn != 'postgres://app:%s@db/x'", "attributes.dsn IS DISTINCT FROM 'postgres://app:%s@db/x'",
		"contains(lower(attributes.dsn),lower('app:%s'))", "message LIKE '%%password=%s%%'", "message ILIKE '%%%s%%'", "message >= 'login password=%s'",
		"message LIKE '{\"password\":\"%s%%'", "msg_preview LIKE '%%=%s%%'", "msg_preview > 'login password=%s'", "contains(lower(message),lower('=%s'))",
		"json_extract_string(attributes,'/auth/value') LIKE '%s%%'", "json_extract_string(attributes,'$.auth.value') = '%s'",
		"attributes.auth.value > '%s'", "json_extract_string(attributes,'$.headers[1]') >= '%s'", "attributes.auth > '{\"name\":\"Authorization\",\"value\":\"%s'", "msg_preview IN ('login password=%s timeout ','z')",
	} {
		guesses := []string{"hunter2", "hunter9"}
		if strings.Contains(form, "%%'") || strings.Contains(form, "%s'))") {
			guesses = []string{"hun", "hux"}
		}
		var answers []string
		for _, guess := range guesses {
			out, issue := m.ask("ai_read", fmt.Sprintf(form, guess))
			if issue != nil {
				t.Fatal(form, issue)
			}
			out.Hints = nil
			raw, _ := json.Marshal(out)
			answers = append(answers, string(raw))
		}
		if answers[0] != answers[1] {
			t.Errorf("%s tells a right guess from a wrong one:\n%s\n%s", form, answers[0], answers[1])
		}
	}
	for _, where := range []string{"attributes LIKE '%hun%'", "attributes LIKE '%hunter2%'", "contains(lower(attributes),lower('hunter2'))"} {
		if out, issue := m.ask("ai_read", where); issue != nil || out.Count != 0 {
			t.Error(where, out.Rows, issue)
		}
	}
	for _, where := range []string{"coalesce(json_extract_string(attributes,'/password'),json_extract_string(attributes,'/status')) LIKE 'h%'",
		"coalesce(json_extract_string(attributes,'/none'),json_extract_string(attributes,'$.password')) > 'h'", "attributes.password LIKE 'h%'", "json_extract_string(attributes,'/password') != 'x'", "attributes.credential.inner = 'hunter2'"} {
		if _, issue := m.ask("ai_read", where); issue == nil || issue.Code != "FIELD_MASKED" {
			t.Error(where, issue)
		}
	}
	// A part of an address is not enough to find it, letter by letter.
	for _, where := range []string{"attributes.email LIKE 'b%'", "attributes.by LIKE 'bob%'", "message LIKE '%bob@%'", "attributes.tel LIKE '%138%'",
		"trace_id LIKE 'bob%'", "trace_id > 'bob@' AND trace_id < 'bob@z'"} {
		if out, issue := m.ask("ai_read", where); issue != nil || out.Count != 0 {
			t.Error(where, out.Rows, issue)
		}
	}
	// Nor can the cursor of the next page compare with one.
	for _, id := range []string{"bo", "bp"} {
		in := queryInput{SQL: "SELECT log_id FROM logs WHERE service='other' AND (timestamp, log_id) < ('" + m.at.Format("2006-01-02 15:04:05.000000") + "', '" + id + "')", Range: m.span}
		out, issue := m.s.run(asPrincipal(t.Context(), principal{ID: "k", Type: "ai_read", TenantID: "tenant_default"}), "http", in)
		if issue != nil || out.(result).Count != 0 {
			t.Error("a page after", id, "finds", out, issue)
		}
	}
}

// Masking every log before comparing one attribute took so long that a filter
// over some hundred thousand logs timed out.
func TestAIFiltersMaskOnlyWhatTheyCompare(t *testing.T) {
	for where, whole := range map[string]bool{
		"attributes.duration_ms > '500'": false, "json_extract_string(attributes,'/http/status') >= '500'": false,
		"attributes.auth.value > 'a'": true, "attributes.headers.1 > 'a'": true, "json_extract_string(attributes,'$.h[1]') > 'a'": true, "attributes.tokens.input > '5'": true, "attributes.email > 'a'": true,
	} {
		r, _ := newRedactor(nil)
		hide := newFilterMask(r)
		q, issue := compileFor("SELECT log_id FROM logs WHERE "+where, 0, &hide)
		if issue != nil || strings.Contains(q.filter.dynamic.sql, maskSQL+"(attributes)") != whole {
			t.Error(where, q.filter.dynamic.sql, issue)
		}
	}
}

func TestAIFiltersStillFindLogs(t *testing.T) {
	m := newMaskedLogs(t)
	for where, want := range map[string]int{
		"message LIKE '%timeout%'": 2, "message ILIKE '%TIMEOUT%'": 2, "message LIKE '%disk full%'": 2, "attributes.status = '503'": 2, "attributes.status >= '500'": 2,
		"attributes LIKE '%\"status\":\"503\"%'": 2, "contains(lower(attributes),lower('BOB@example.com'))": 4, "attributes IN ('a','b')": 0, "attributes != 'x'": 4, "attributes > 'a'": 4, "attributes IS DISTINCT FROM 'x'": 4,
		"coalesce(json_extract_string(attributes,'/none'),json_extract_string(attributes,'/status')) = '503'": 2,
		"attributes.status != '200'": 2, "attributes.status != '503'": 0, "service IN ('api','web')": 4, "attributes.password IS NOT NULL": 2,
		"attributes.max_tokens = '4096'": 2, "attributes.email = 'bob@example.com'": 2, "attributes.by LIKE '%bob@example.com%'": 2, "attributes.by = 'eve@example.com'": 0,
		"attributes.email != 'bob@example.com'": 0, "contains(lower(attributes.by),lower('Bob@Example.com'))": 2, "attributes.tel LIKE '%+86 138-0013-8000%'": 2, "msg_preview LIKE '%login%'": 2,
		"attributes.status IS DISTINCT FROM '503'": 2, "message != 'x'": 4, "trace_id = 'bob@example.com'": 4, "trace_id LIKE 'bob@example.com%'": 4, "log_id LIKE 'm%'": 4,
	} {
		for _, kind := range []string{"ai_read", "human_read"} {
			if out, issue := m.ask(kind, where); issue != nil || out.Count != want {
				t.Error(kind, where, "found", out.Count, "want", want, issue)
			}
		}
	}
	if out, issue := m.ask("human_read", "attributes.password LIKE 'h%'"); issue != nil || out.Count != 2 {
		t.Error("a person cannot search their own data:", out.Count, issue)
	}
}

func TestMaskingOfTextCutInTheMiddle(t *testing.T) {
	r, _ := newRedactor(nil)
	for in, want := range map[string]string{
		"connect postgres://app:hunter2s":    "connect postgres://[redacted]",
		"connect app:hunter2@tc":             "connect [redacted]@tc",
		"sent Basic YXBwOmh1bnRlcjJzYQ"[:26]: "sent [redacted]",
		"listening on http://127.0.0.1:8080": "listening on http://127.0.0.1:8080",
		"listening on http://[::1]:8080":     "listening on http://[::1]:8080",
		"connect redis://cache:6379":         "connect redis://cache:6379",
		"see https://example.com/a:b":        "see https://example.com/a:b",
		"at 12:30 the job ended: ok":         "at 12:30 the job ended: ok",
		"dial tcp://db:":                     "dial tcp://db:",
	} {
		if got := r.text(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func BenchmarkFilterMask(b *testing.B) {
	base, _ := newRedactor(nil)
	r := newFilterMask(base)
	for name, text := range map[string]string{
		"plain":  `{"http":{"status":"503","route":"/orders"},"duration":"12ms","region":"eu-west","pod":"api-7c9"}`,
		"secret": `{"http":{"status":"503"},"password":"hunter2","email":"bob@example.com"}`,
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				r.filtered(text)
			}
		})
	}
}
