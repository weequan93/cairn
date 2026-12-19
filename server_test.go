package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

func post(t *testing.T, h http.Handler, path, key, media, encoding, idem string, body []byte, status int) []byte {
	t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1"+path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", media)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Encoding", encoding)
	r.Header.Set("Idempotency-Key", idem)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s expected %d, got %d: %s", path, status, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func TestHTTP(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	post(t, h, "/v1/query", "write", "application/json", "", "", nil, 401)
	post(t, h, "/ingest/ndjson", "read", "application/json", "", "", nil, 401)
	post(t, h, "/mcp", "write", "application/json", "", "", nil, 401)
	post(t, h, "/ingest/ndjson", "write", "application/json", "", "", []byte("not json"), 400)
	raw := []byte("bad\n" + `{"app":"worker","msg":"job failed","lvl":"error","extra":9007199254740993}`)
	var gz bytes.Buffer
	g := gzip.NewWriter(&gz)
	g.Write(raw)
	g.Close()
	for i, enc := range []string{"gzip", "zstd"} {
		body := gz.Bytes()
		if i == 1 {
			body = s.encoder.EncodeAll(raw, nil)
		}
		out := post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", enc, "batch", body, 200)
		var rec receipt
		if json.Unmarshal(out, &rec) != nil || rec.Accepted != 1-i || rec.Duplicates != i || rec.Rejected != 1 {
			t.Fatalf("receipt %s", out)
		}
	}
	post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "zstd", "", s.encoder.EncodeAll(make([]byte, maxBatch+1), nil), 413)
	out := post(t, h, "/v1/query", "read", "application/json", "", "", []byte(`{"sql":"select * from logs","time_range":{"from":"2000-01-01T00:00:00Z","to":"2100-01-01T00:00:00Z"}}`), 200)
	if !bytes.Contains(out, []byte("9007199254740993")) || !bytes.Contains(out, []byte("job failed")) {
		t.Fatal(string(out))
	}
	post(t, h, "/v1/query", "read", "application/json", "", "", []byte(`{"sql":"select * from logs"}`), 422)
}

func TestOTLP(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	raw := []byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"billing"}}]},"scopeLogs":[{"logRecords":[{"severityNumber":17,"traceId":"0102030405060708090a0b0c0d0e0f10","body":{"stringValue":"declined"},"attributes":[{"key":"order","value":{"intValue":"123"}}]}]}]}]}`)
	post(t, h, "/v1/logs", "write", "application/json", "", "", raw, 200)
	req := plogotlp.NewExportRequest()
	if err := req.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	body, err := req.MarshalProto()
	if err != nil {
		t.Fatal(err)
	}
	out := post(t, h, "/v1/logs", "write", "application/x-protobuf", "", "", body, 200)
	if err = plogotlp.NewExportResponse().UnmarshalProto(out); err != nil {
		t.Fatal(err)
	}
	data, issue := s.run(t.Context(), "test", traceInput{Trace: "0102030405060708090a0b0c0d0e0f10"})
	if issue != nil {
		t.Fatal(issue)
	}
	res := data.(result)
	if res.Count != 2 {
		t.Fatal(res)
	}
	for _, row := range res.Rows {
		if row[2] != "billing" || row[3] != "ERROR" || row[5] != "declined" || !strings.Contains(row[7].(string), "123") {
			t.Fatal(row)
		}
	}
}

func TestMCP(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	rpc := func(method, params string) string {
		t.Helper()
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)
		return string(post(t, h, "/mcp", "read", "application/json", "", "", []byte(req), 200))
	}
	if out := rpc("initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`); !strings.Contains(out, "serverInfo") {
		t.Fatal(out)
	}
	list := rpc("tools/list", "{}")
	var catalog struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct {
					Required []string
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(list), &catalog); err != nil || len(catalog.Result.Tools) != 4 {
		t.Fatalf("tools/list: %s, %v", list, err)
	}
	for _, tool := range catalog.Result.Tools {
		if slices.Contains(tool.InputSchema.Required, "time_range") != (tool.Name == "query_logs") {
			t.Fatalf("%s: unexpected required fields %v", tool.Name, tool.InputSchema.Required)
		}
	}
	for _, tool := range []string{"query_logs", "get_log_schema", "get_trace_detail", "fetch_full_payload"} {
		if !strings.Contains(list, tool) {
			t.Fatal(list)
		}
	}
	post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(`{"service":"api","trace_id":"foo","log_id":"evt","message":"locked","level":"error","order":23}`), 200)
	for _, tc := range []struct{ params, want string }{
		{`{"name":"get_log_schema","arguments":{}}`, "order"},
		{`{"name":"query_logs","arguments":{"sql":"select * from logs","time_range":{"from":"2000-01-01T00:00:00Z","to":"2100-01-01T00:00:00Z"}}}`, "locked"},
		{`{"name":"get_trace_detail","arguments":{"trace_id":"foo"}}`, "locked"},
		{`{"name":"fetch_full_payload","arguments":{"log_id":"evt","field":"message"}}`, "locked"},
		{`{"name":"query_logs","arguments":{"sql":"select * from logs"}}`, "TIME_RANGE_REQUIRED"},
		{`{"name":"query_logs","arguments":{"sql":"select * from logs","time_range":null}}`, "TIME_RANGE_REQUIRED"},
		{`{"name":"query_logs","arguments":{"sql":"select * from logs","time_range":{"to":"2100-01-01T00:00:00Z"}}}`, "TIME_RANGE_REQUIRED"},
	} {
		out := rpc("tools/call", tc.params)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%s: %s", tc.params, out)
		}
	}
}
