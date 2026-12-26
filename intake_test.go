package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

func otlpBatch(t *testing.T, records int, resource string) []byte {
	t.Helper()
	logs := plog.NewLogs()
	rl := logs.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "api")
	rl.Resource().Attributes().PutStr("k8s", resource)
	sl := rl.ScopeLogs().AppendEmpty()
	for i := range records {
		r := sl.LogRecords().AppendEmpty()
		r.Body().SetStr(fmt.Sprintf("line %d", i))
		r.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	}
	raw, err := plogotlp.NewExportRequestFromLogs(logs).MarshalProto()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Collectors send thousands of logs at once and never repeat a refused batch.
func TestLargeCollectorBatches(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	count := func() int {
		n := 0
		for _, f := range s.files {
			n += int(f.Rows)
		}
		return n
	}
	// 8192 is the default of the OpenTelemetry Collector. Its resource
	// attributes are repeated in every log: about 12 MiB here.
	batch := otlpBatch(t, 8192, strings.Repeat("a", 1400))
	post(t, h, "/v1/logs", "write", "application/x-protobuf", "", "", batch, 200)
	if n := count(); n != 8192 {
		t.Fatal(n)
	}
	post(t, h, "/v1/logs", "write", "application/x-protobuf", "", "", batch, 200)
	if n := count(); n != 8192 {
		t.Fatal("a repeated batch was stored again", n)
	}
	var bulk struct {
		Errors bool
		Items  []map[string]struct{ Status int }
	}
	lines := strings.Repeat("{\"index\":{\"_index\":\"x\"}}\n{\"message\":\"m\",\"service\":\"api\"}\n", 5000)
	if err := json.Unmarshal(post(t, h, "/_bulk", "write", "application/x-ndjson", "", "", []byte(lines), 200), &bulk); err != nil {
		t.Fatal(err)
	}
	if bulk.Errors || len(bulk.Items) != 5000 || bulk.Items[4999]["index"].Status != 201 {
		t.Fatal(bulk.Errors, len(bulk.Items))
	}
	var rec receipt
	line := "{\"message\":\"n\",\"service\":\"api\"}\n"
	if err := json.Unmarshal(post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(strings.Repeat(line, 5000)), 200), &rec); err != nil || rec.Accepted != 5000 {
		t.Fatal(rec, err)
	}
	// 413 tells importers to split.
	post(t, h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(strings.Repeat(line, maxEntries+1)), 413)
	post(t, h, "/v1/logs", "write", "application/x-protobuf", "", "", otlpBatch(t, 8192, strings.Repeat("a", 5000)), 413)
}

func TestCommonLevelsAndTimes(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct{ line, level, raw string }{
		{`{"level":50,"msg":"pino"}`, "ERROR", "50"},
		{`{"level":"crit","msg":"m"}`, "FATAL", ""},
		{`{"level":"emergency","msg":"m"}`, "FATAL", "emergency"},
		{`{"level":"SEVERE","msg":"m"}`, "ERROR", "SEVERE"},
		{`{"level":"notice","msg":"m"}`, "INFO", "notice"},
		{`{"level":"[ERROR]","msg":"m"}`, "ERROR", ""},
		{`{"log.level":"warn","message":"ecs"}`, "WARN", ""},
		{`{"log":{"level":"warn"},"message":"ecs"}`, "WARN", ""},
		{`{"levelname":"ERROR","message":"python"}`, "ERROR", ""},
		{`{"level":400,"level_name":"ERROR","message":"monolog"}`, "ERROR", "400"},
		{`{"level":"purple","message":"m"}`, "UNKNOWN", "purple"},
	} {
		b, err := ndjson([]byte(c.line), now)
		if err != nil {
			t.Fatal(err)
		}
		if e := b.events[0]; e.Level != c.level || asText(decodeObject(e.Attributes)["level_raw"]) != c.raw {
			t.Error(c.line, e.Level, e.Attributes)
		}
		if b, err = textBatch([]byte(c.line), "api", "json", now, false, nil); err != nil || b.events[0].Level != c.level {
			t.Error("parsed", c.line, b.events[0].Level, err)
		}
	}
	want := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	for _, field := range []string{`"asctime":"2026-12-26 01:00:00,000"`, `"datetime":"2026-12-26T01:00:00+00:00"`, `"@t":"2026-12-26T01:00:00Z"`,
		`"timestamp":"2026/12/26 01:00:00"`, `"timestamp":"Sat, 26 Dec 2026 01:00:00 GMT"`} {
		for _, history := range []bool{false, true} {
			b, err := ndjsonInput([]byte(`{"message":"m",`+field+`}`), now, "", history, time.UTC)
			if err != nil || len(b.events) != 1 || !b.events[0].Timestamp.Equal(want) || strings.Contains(b.events[0].Attributes, "timestamp_fallback") {
				t.Error(field, history, b.events, err)
			}
		}
	}
	// A field that only looks like a time is left alone.
	b, _ := ndjsonInput([]byte(`{"message":"m","datetime":"soon"}`), now, "", true, time.UTC)
	if len(b.events) != 1 || !b.events[0].Timestamp.Equal(now) {
		t.Error(b)
	}
}

// The IDs that Cairn gives to the logs of a divided batch are not the customer's data.
func TestSplitBatchCostsTheSame(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	key := p.fill(p.owner, "hello")
	used := func() float64 { return p.owner.request("GET", "plan", nil)["used"].(map[string]any)["bytes"].(float64) }
	send := func(hours int) float64 {
		before := used()
		var body strings.Builder
		for i := range 140 {
			fmt.Fprintf(&body, "{\"message\":\"hi\",\"service\":\"api\",\"timestamp\":%q}\n", time.Now().Add(-time.Duration(i%hours)*time.Hour).Format(time.RFC3339))
		}
		post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(body.String()), 200)
		return used() - before
	}
	if one, split := send(60), send(70); split > one*1.05 {
		t.Fatal(one, split)
	}
}
