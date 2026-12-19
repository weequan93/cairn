package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Every supported spelling of the transport fields must produce the same
// UTC instant and preserve arbitrary text and nested identifiers.
func FuzzNormalizeAliases(f *testing.F) {
	for i, msg := range []string{"汉字", "trace\n  at line 7", "", "<a>&\"'", "😀", "\u0000"} {
		f.Add(uint32(i), msg, int64(i)*987654321)
	}
	zone, err := location("Asia/Singapore")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, n uint32, msg string, delay int64) {
		if len(msg) > 32768 || !utf8.ValidString(msg) {
			t.Skip()
		}
		index := int(n)
		now := time.Date(2026, 12, 15, 7, 5, 2, 0, time.UTC)
		when := now.Add(-time.Duration(delay % int64(time.Hour*12))).Truncate(time.Microsecond)
		stamps := []any{when.In(zone).Format("2006-01-02 15:04:05.000000"), when.Format(time.RFC3339Nano), when.UnixMicro(), when.UnixNano(), when.Format("2006-01-02T15:04:05.000000-0700")}
		level := []string{"warn", "W", "WARNING", "eRr", "critical", "arbitrary", "info", "panic"}
		expected := []string{"WARN", "WARN", "WARN", "ERROR", "FATAL", "UNKNOWN", "INFO", "FATAL"}
		fields := map[string]any{
			[]string{"timestamp", "ts", "@timestamp", "time"}[index%4]: stamps[index%len(stamps)],
			[]string{"traceId", "trace_id"}[index%2]:                   "trace-42",
			[]string{"msg", "message", "log"}[index%3]:                 msg,
			[]string{"service", "service.name", "app"}[(index/3)%3]:    "payments",
			[]string{"level", "severity", "lvl"}[(index/9)%3]:          level[index%len(level)],
			"attributes": map[string]any{"user_id": json.Number("9223372036854775807"), "input": map[string]any{"nested": msg}, "source": "custom"},
		}
		line, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ndjsonInput(line, now, "", false, zone)
		if err != nil || len(b.events) != 1 || b.Rejected != 0 {
			t.Fatal(err, b.receipt)
		}
		e := b.events[0]
		if e.Timestamp.Location() != time.UTC || !e.Timestamp.Equal(when) || e.Message != msg || e.Service != "payments" || e.Trace != "trace-42" || e.Level != expected[index%len(level)] {
			t.Fatalf("normalization changed fields: timestamp=%v expected=%v level=%s", e.Timestamp, when, e.Level)
		}
		attrs := decodeObject(e.Attributes)
		if attrs == nil || attrs["source"] != "ndjson" || attrs["original.source"] != "custom" || attrs["timestamp_fallback"] != nil || asText(attrs["user_id"]) != "9223372036854775807" || e.Level == "UNKNOWN" && attrs["level_raw"] != "arbitrary" {
			t.Fatal("metadata or numeric precision lost")
		}
		if val, ok := attribute(e.Attributes, "input.nested"); !ok || val != msg {
			t.Fatal("nested data changed")
		}
		clipped := preview(msg, int(n)%1025)
		if !utf8.ValidString(clipped) || len(clipped) > int(n)%1025 || !strings.HasPrefix(msg, clipped) {
			t.Fatal("invalid UTF-8 prefix")
		}
	})
}

// A format mismatch must never drop the message or turn a client field
// into a server-owned parser or routing attribute.
func FuzzTextParserPreservesMessage(f *testing.F) {
	for i, line := range []string{
		`{"msg":"test","level":"ERROR","cairn.source_id":"example"}`,
		`level=info msg="hello world"`,
		`10.0.0.1 - - [14/Dec/2026:10:00:01 +0800] "GET / HTTP/1.1" 200 1`,
		`<34>Oct 11 22:14:15 host app[123]: hello`,
		`2026-12-14 10:00:01,123 [main] ERROR app.Logger - failed`,
		`unstructured text`,
	} {
		f.Add(uint8(i), line)
	}
	now := time.Date(2026, 12, 15, 7, 5, 2, 0, time.UTC)
	kinds := []string{"json", "logfmt", "nginx", "syslog", "log4j", "auto", "text"}
	f.Fuzz(func(t *testing.T, n uint8, line string) {
		if len(line) == 0 || len(line) > 8192 || strings.ContainsAny(line, "\n\r") || !utf8.ValidString(line) {
			t.Skip()
		}
		format := kinds[int(n)%len(kinds)]
		b, err := textBatch([]byte(line), "verified", format, now, false, time.UTC)
		if err != nil || len(b.events) != 1 || b.Rejected != 0 {
			t.Fatal(err, b.receipt)
		}
		e := b.events[0]
		attrs := decodeObject(e.Attributes)
		if attrs == nil || e.Message != line || e.Service != "verified" || attrs["source"] != "text" || attrs["cairn.source_id"] != nil || e.ParseError != (attrs["parse_error"] == true) {
			t.Fatalf("lost message or attribution in %s for %s", format, strconv.QuoteToASCII(preview(line, 128)))
		}
		if e.ParseError && attrs["parse_reason"] == nil {
			t.Fatal("missing reason")
		}
	})
}
