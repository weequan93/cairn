package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc/metadata"
)

// Two organisations send through every entry point, using the same service,
// log IDs, trace ID and idempotency key. Each must read back all of its own
// records and none of the other's, over HTTP and over every MCP tool.
func TestEveryEntryPointKeepsTenantsApart(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	h := a.routes()
	now := time.Now().UTC().Truncate(time.Millisecond)
	stamp := now.Format(time.RFC3339Nano)
	entries := []string{"ndjson", "text", "otlphttp", "bulk", "indexbulk", "loki", "otlpgrpc", "syslog"}
	mark := func(tenant, entry string) string { return "only-" + tenant + "-" + entry }

	tenants := []string{"org_a", "org_b"}
	writeKey, readKey := map[string]string{}, map[string]string{}
	for _, tenant := range tenants {
		if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES(?,?,1); INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,1)", tenant, tenant, tenant); err != nil {
			t.Fatal(err)
		}
		owner := signIn(t, a, h, tenant, "owner")
		writeKey[tenant] = owner.request("POST", "keys", keySpec{Name: "writer", Type: "write", Services: []string{"api"}})["secret"].(string)
		readKey[tenant] = owner.request("POST", "keys", keySpec{Name: "reader", Type: "ai_read", Rate: 1000})["secret"].(string)
	}

	for _, tenant := range tenants {
		key := writeKey[tenant]
		send := func(path, media, body string, want int) {
			t.Helper()
			post(t, h, path, key, media, "", "same-key-"+path, []byte(body), want)
		}
		line := func(entry string) string {
			return fmt.Sprintf(`{"log_id":"id-%s","trace_id":"same-trace","timestamp":%q,"service":"api","message":%q}`, entry, stamp, mark(tenant, entry))
		}
		send("/ingest/ndjson", "application/x-ndjson", line("ndjson"), 200)
		send("/ingest/text?service=api", "text/plain", mark(tenant, "text"), 200)
		send("/v1/logs", "application/json", fmt.Sprintf(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"api"}}]},"scopeLogs":[{"logRecords":[{"timeUnixNano":"%d","body":{"stringValue":%q}}]}]}]}`, now.UnixNano(), mark(tenant, "otlphttp")), 200)
		send("/_bulk", "application/x-ndjson", "{\"index\":{}}\n"+line("bulk")+"\n", 200)
		send("/api/_bulk", "application/x-ndjson", "{\"index\":{}}\n"+line("indexbulk")+"\n", 200)
		send("/loki/api/v1/push", "application/json", fmt.Sprintf(`{"streams":[{"stream":{"service":"api"},"values":[["%d",%q]]}]}`, now.UnixNano(), mark(tenant, "loki")), 204)

		logs := plog.NewLogs()
		resource := logs.ResourceLogs().AppendEmpty()
		resource.Resource().Attributes().PutStr("service.name", "api")
		record := resource.ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
		record.Body().SetStr(mark(tenant, "otlpgrpc"))
		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+key, "idempotency-key", "same-grpc")
		if _, err := plogotlp.NewGRPCClient(dialOTLP(t, a)).Export(ctx, plogotlp.NewExportRequestFromLogs(logs)); err != nil {
			t.Fatal(tenant, "gRPC:", err)
		}

		// Syslog carries no key of its own: the receiver writes as its token.
		t.Setenv("CAIRN_SYSLOG_TOKEN", key)
		sink, err := a.newSyslogSink(configuration{})
		if err != nil {
			t.Fatal(err)
		}
		sink.flush(t.Context(), []sysMessage{{ip: "127.0.0.1", line: "<14>1 " + stamp + " host api - - - " + mark(tenant, "syslog")}})
	}

	around := window{From: now.Add(-time.Hour).Format(time.RFC3339Nano), To: now.Add(time.Hour).Format(time.RFC3339Nano)}
	query := queryInput{SQL: "select log_id, service, message from logs", Range: around, Limit: 50}
	for n, tenant := range tenants {
		other := tenants[1-n]
		rpc := func(name string, args any) string {
			t.Helper()
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
			return string(post(t, h, "/mcp", readKey[tenant], "application/json", "", "", body, 200))
		}
		body, _ := json.Marshal(query)
		for surface, out := range map[string]string{
			"HTTP query": string(post(t, h, "/v1/query", readKey[tenant], "application/json", "", "", body, 200)),
			"query_logs": rpc("query_logs", query),
		} {
			for _, entry := range entries {
				if !strings.Contains(out, mark(tenant, entry)) {
					t.Error(surface, tenant, "lost its", entry, "record")
				}
			}
			if strings.Contains(out, "only-"+other) {
				t.Error(surface, tenant, "read records of", other, out)
			}
		}
		for name, out := range map[string]string{
			"get_log_schema":     rpc("get_log_schema", schemaInput{}),
			"get_trace_detail":   rpc("get_trace_detail", traceInput{Trace: "same-trace", Range: &around}),
			"fetch_full_payload": rpc("fetch_full_payload", payloadInput{ID: "id-ndjson", Field: "message"}),
		} {
			if strings.Contains(out, "only-"+other) || strings.Contains(out, `"isError":true`) {
				t.Error(name, tenant, out)
			}
			if name != "get_log_schema" && !strings.Contains(out, mark(tenant, "ndjson")) {
				t.Error(name, tenant, "did not return its own record", out)
			}
		}
		// A read key cannot write, and a write key cannot read.
		post(t, h, "/ingest/ndjson", readKey[tenant], "application/x-ndjson", "", "", []byte(`{"message":"x"}`), 401)
		post(t, h, "/v1/query", writeKey[tenant], "application/json", "", "", body, 401)
	}
}

func TestUnnamedTenantNeverMeansAll(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES('org_a','A',1); INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('org_a',1)"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, tenant := range []string{"", "org_a"} {
		events := []event{{ID: "id" + tenant, Service: "api", Message: "m", Attributes: "{}", Timestamp: now}}
		if _, err := s.ingest(batch{events: events, tenantID: tenant}, "k"+tenant); err != nil {
			t.Fatal(err)
		}
	}
	sc, issue := s.snapshot(selection{})
	if issue != nil || len(sc.files) != 1 || tenantOrDefault(sc.files[0].Tenant) != "tenant_default" {
		t.Fatal(issue, len(sc.files))
	}
}

// Files of two organisations are never merged, so they are not candidates.
func TestMergeCandidatesPerTenant(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES('org_a','A',1); INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('org_a',1)"); err != nil {
		t.Fatal(err)
	}
	a := newApplication(s, appOptions{})
	hour := time.Now().UTC().Truncate(time.Hour)
	write := func(tenant, id string) string {
		t.Helper()
		events := []event{{ID: id, Service: "api", Message: "m", Attributes: "{}", Timestamp: hour}}
		if _, err := s.ingest(batch{events: events, tenantID: tenant}, id); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/metrics", nil))
		_, rest, _ := strings.Cut(w.Body.String(), "\ncairn_compaction_candidates ")
		n, _, _ := strings.Cut(rest, "\n")
		return n
	}
	for _, id := range []string{"1", "2", "3"} {
		write("", id)
	}
	if got := write("org_a", "4"); got != "0" {
		t.Error("three files and one of another organisation:", got)
	}
	if got := write("", "5"); got != "1" {
		t.Error("four files of one organisation:", got)
	}
}

func TestMetricsClosedWhenExposedWithoutToken(t *testing.T) {
	for host, want := range map[string]int{"127.0.0.1": 200, "0.0.0.0": 401} {
		c := configuration{Host: host, Data: t.TempDir()}
		t.Setenv("CAIRN_ADMIN_PASSWORD", "admin-password-for-test")
		opts, _, err := c.accounts()
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		newApplication(testStore(t, c.Data), opts).routes().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/metrics", nil))
		if w.Code != want {
			t.Error(host, w.Code, w.Body.String())
		}
	}
}
