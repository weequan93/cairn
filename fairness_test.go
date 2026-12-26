package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

func (p *payingInstance) writeKey(c *webClient) string {
	p.t.Helper()
	return c.request("POST", "keys", keySpec{Name: "w", Type: "write"})["secret"].(string)
}

func (p *payingInstance) send(path, key, media, idem string, body []byte) (int, string) {
	r := httptest.NewRequest("POST", "http://127.0.0.1"+path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", media)
	r.Header.Set("Idempotency-Key", idem)
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func manyServices(t *testing.T, count int) []byte {
	t.Helper()
	logs := plog.NewLogs()
	for i := range count {
		rl := logs.ResourceLogs().AppendEmpty()
		rl.Resource().Attributes().PutStr("service.name", fmt.Sprintf("s%d", i))
		r := rl.ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
		r.Body().SetStr("x")
		r.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	}
	raw, err := plogotlp.NewExportRequestFromLogs(logs).MarshalProto()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// One person with two organisations must not stop the writes of the others.
func TestWideBatchesDoNotHoldUpOthers(t *testing.T) {
	p := newPayingInstance(t)
	key := p.writeKey(p.owner)
	mallory, _ := p.signIn("mallory", "mallory@example.test")
	heavy := manyServices(t, 1500)
	done := make(chan string, 2)
	for _, name := range []string{"one", "two"} {
		mallory.follow("POST", "organizations", map[string]string{"name": name})
		secret := p.writeKey(mallory)
		go func() {
			// On a busy machine it takes more than one attempt.
			code, body := 429, ""
			for try := 0; try < 5 && code == 429; try++ {
				code, body = p.send("/v1/logs", secret, "application/x-protobuf", "", heavy)
			}
			done <- fmt.Sprint(code, " ", body)
		}()
	}
	sent, running := 0, 2
	for running > 0 {
		select {
		case result := <-done:
			if !strings.HasPrefix(result, "200") {
				t.Error(result)
			}
			running--
		default:
			if code, body := p.send("/v1/logs", key, "application/x-protobuf", "", otlpBatch(t, 1, fmt.Sprint(sent))); code != 200 {
				t.Fatal("after", sent, "writes:", code, body)
			}
			sent++
		}
	}
	if sent < 5 {
		t.Error("too few writes to tell:", sent)
	}
}

func TestLateLogsPassDuringAnImport(t *testing.T) {
	p := newPayingInstance(t)
	key := p.writeKey(p.owner)
	other, _ := p.signIn("other", "other@example.test")
	other.follow("POST", "organizations", map[string]string{"name": "importer"})
	importer := p.writeKey(other)
	late := time.Now().Add(-3 * time.Hour)
	stop := make(chan struct{})
	var work sync.WaitGroup
	defer work.Wait()
	defer close(stop)
	started := make(chan struct{})
	work.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			line := fmt.Sprintf(`{"service":"old","timestamp":%q,"message":"%d %s"}`+"\n", late.Format(time.RFC3339), n, strings.Repeat("m", 200))
			if code, body := p.send("/ingest/ndjson?history=true", importer, "application/x-ndjson", fmt.Sprint(n), []byte(strings.Repeat(line, 5000))); code != 200 {
				t.Error("import:", code, body)
			}
			if n == 0 {
				close(started)
			}
		}
	})
	<-started
	for n := range 20 {
		line := fmt.Sprintf(`{"service":"api","timestamp":%q,"message":"late %d"}`, late.Format(time.RFC3339), n)
		if code, body := p.send("/ingest/ndjson", key, "application/x-ndjson", "", []byte(line)); code != 200 {
			t.Fatal("late log", n, code, body)
		}
	}
}

func TestInterruptedLongWriteContinues(t *testing.T) {
	s := testStore(t, t.TempDir())
	var l longWrites
	l.turn = make(chan struct{}, 1)
	turn, done, ok := l.enter(t.Context(), "a", 1<<20, true)
	if !ok {
		t.Fatal("refused")
	}
	if _, _, ok := l.enter(t.Context(), "a", longWriteBytes/3, true); ok {
		t.Error("more than a third of the memory for one organisation")
	}
	release, err := turn(0)
	if err != nil {
		t.Fatal(err)
	}
	release()
	done()
	if l.total != 0 || len(l.held) != 0 || len(l.turn) != 0 {
		t.Error("not given back", l.total, l.held)
	}
	// The first part of a batch was stored before its sender got a 429.
	events := make([]event, 9000)
	for i := range events {
		events[i] = event{Timestamp: time.Now(), Service: "api", Level: "INFO", Message: fmt.Sprint(i), Attributes: "{}", line: i + 1}
	}
	actor := principal{ID: "writer", Type: "write", TenantID: "tenant_default"}
	b := batch{events: events, size: 1 << 20, tenantID: "tenant_default"}
	copied := b
	copied.events = append([]event(nil), events...)
	parts, key := copied.split(scopedKey(actor, "k"))
	if len(parts) < 3 {
		t.Fatal(len(parts))
	}
	if _, err := s.bufferedIngest(parts[0], key); err != nil {
		t.Fatal(err)
	}
	rec, err := s.accept(b, actor, "k")
	if err != nil || rec.Accepted+rec.Duplicates != len(events) || rec.Duplicates != len(parts[0].events) {
		t.Fatal(rec, err)
	}
	total := 0
	for _, f := range s.files {
		total += int(f.Rows)
	}
	if total != len(events) {
		t.Error("stored", total)
	}
}

func TestServiceNamesAreLimited(t *testing.T) {
	p := newPayingInstance(t)
	key := p.writeKey(p.owner)
	if code, body := p.send("/v1/logs", key, "application/x-protobuf", "", manyServices(t, maxServices)); code != 200 {
		t.Fatal(code, body)
	}
	kinds := func() string { return asText(p.owner.request("GET", "notices", nil)) }
	if strings.Contains(kinds(), "services_full") {
		t.Error("warned within the limit")
	}
	bound := p.fill(p.owner, "named by its key")
	for _, line := range []string{`{"service":"req-1","message":"m"}`, `{"service":"s3","message":"m"}`} {
		if code, body := p.send("/ingest/ndjson", key, "application/x-ndjson", "", []byte(line)); code != 200 {
			t.Fatal(code, body)
		}
	}
	if bound == "" || !strings.Contains(kinds(), "services_full") {
		t.Error("no notice:", kinds())
	}
	now := time.Now()
	in := searchRequest{From: now.Add(-time.Hour).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339), Limit: 5}
	for service, want := range map[string]int{"other": 1, "req-1": 0, "s3": 2, "api": 1} {
		in.Services = []string{service}
		got, err := p.s.search(asPrincipal(t.Context(), principal{TenantID: p.tenant}), in)
		if err != nil || int(got.Total) != want {
			t.Error(service, got.Total, err)
		}
	}
	in.Services, in.Filters = nil, []searchFilter{{"attributes.service_raw", "=", "req-1"}}
	if got, err := p.s.search(asPrincipal(t.Context(), principal{TenantID: p.tenant}), in); err != nil || got.Total != 1 || got.Rows[0].Service != "other" {
		t.Error("the original name is lost", got.Rows, err)
	}
	// Known names stay known when they are read from the files again.
	p.s.services.tenants = nil
	if ok, _ := p.s.admitService(p.tenant, "s3"); !ok {
		t.Error("an existing service is refused")
	}
	if ok, _ := p.s.admitService(p.tenant, "req-2"); ok {
		t.Error("the limit is forgotten")
	}
	if ok, _ := p.s.admitService("tenant_default", "req-2"); !ok {
		t.Error("another organisation is limited")
	}
}

func TestErrorAlertSeesEverySecond(t *testing.T) {
	p := newPayingInstance(t)
	base := time.Now().UTC().Truncate(time.Hour)
	rule := alertRule{Metric: errorLogs, WindowMinutes: 1, Threshold: 1}
	put := func(minute, errors int64) {
		if _, err := p.s.catalog.Exec(`INSERT INTO traffic(minute,source_id,accepted,errors,failed,raw_bytes,compressed_bytes,tenant_id) VALUES(?,?,?,?,0,0,0,?)`,
			minute, "s", errors, errors, p.tenant); err != nil {
			t.Fatal(err)
		}
	}
	first := base.Unix() / 60
	put(first+5, 50)
	for phase := range 60 {
		seen, most := false, int64(0)
		for tick := range 10 {
			to := base.Add(time.Duration(tick)*time.Minute + time.Duration(phase)*time.Second)
			// Only what is stored by then can be counted.
			if to.Before(base.Add(5*time.Minute + 59*time.Second)) {
				continue
			}
			value, err := p.a.measureAlert(p.tenant, rule, to.Add(-time.Minute), to)
			if err != nil {
				t.Fatal(err)
			}
			seen, most = seen || value > 0, max(most, value)
		}
		if !seen || most != 50 {
			t.Error("phase", phase, seen, most)
		}
	}
	put(first+6, 50)
	to := base.Add(6*time.Minute + 30*time.Second)
	if value, err := p.a.measureAlert(p.tenant, rule, to.Add(-time.Minute), to); err != nil || value != 50 {
		t.Error("two minutes counted as one", value, err)
	}
}

func TestLevelsAndMissingAttributesInFilters(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC()
	var events []event
	for i, attrs := range []string{`{"env":"prod"}`, `{"env":"dev"}`, `{}`} {
		events = append(events, event{ID: fmt.Sprint("r", i), Timestamp: now, Service: "api", Level: []string{"ERROR", "WARN", "INFO"}[i], Message: "m", Attributes: attrs})
	}
	if _, err := s.ingest(batch{events: events}, ""); err != nil {
		t.Fatal(err)
	}
	w := window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	for where, want := range map[string]int64{
		"level='error'": 1, "level='Warning'": 1, "level!='error'": 2, "level<>'err'": 2, "level IN ('error','warning')": 2, "level='nonsense'": 0,
		"json_extract_string(attributes,'$.env') IS DISTINCT FROM 'prod'": 2, "json_extract_string(attributes,'$.env')!='prod'": 1,
	} {
		got := runQuery(t, s, queryInput{SQL: "SELECT count(*) FROM logs WHERE " + where, Range: w})
		if got.Rows[0][0] != want {
			t.Error(where, got.Rows)
		}
	}
	for _, c := range []struct {
		filter searchFilter
		want   int
	}{{searchFilter{"attributes.env", "!=", "prod"}, 2}, {searchFilter{"attributes.env", "=", "prod"}, 1}, {searchFilter{"level", "=", "error"}, 1}, {searchFilter{"level", "!=", "warning"}, 2}} {
		got, err := s.search(t.Context(), searchRequest{From: w.From, To: w.To, Limit: 10, Filters: []searchFilter{c.filter}})
		if err != nil || int(got.Total) != c.want {
			t.Error(c.filter, got.Total, err)
			continue
		}
		if replay := runQuery(t, s, queryInput{SQL: got.SQL, Range: w}); replay.Count != c.want {
			t.Error("the shown query differs", got.SQL, replay.Count)
		}
	}
}

func TestSignInKeysOfOtherKindsAreSkipped(t *testing.T) {
	key, err := generateOIDCTestKey()
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	rsaKey := func(kid, use string) map[string]any {
		return map[string]any{"kid": kid, "use": use, "kty": "RSA", "n": enc(key.N.Bytes()), "e": enc([]byte{1, 0, 1})}
	}
	ec := map[string]any{"kid": "ec", "kty": "EC", "crv": "P-256", "x": "AA", "y": "AA"}
	raw, _ := json.Marshal(map[string]any{"keys": []any{ec, map[string]any{"kty": "OKP"}, rsaKey("enc", "enc"), rsaKey("sig", "sig")}})
	keys, err := parseOIDCJWKS(raw)
	if err != nil || len(keys) != 1 || keys["sig"] == nil {
		t.Fatal(keys, err)
	}
	raw, _ = json.Marshal(map[string]any{"keys": []any{ec}})
	if _, err := parseOIDCJWKS(raw); err == nil {
		t.Error("accepted a set without a usable key")
	}
}
