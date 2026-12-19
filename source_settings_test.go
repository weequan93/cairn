package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSourceTimezoneMigrationAndRecovery(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	_, c := adminApp(t, s)
	spec := sourceSpec{Name: "merchant", Scenario: "http", Service: "orders", Env: "prod", Timezone: "Local"}
	c.call("POST", "sources", spec, 422)
	spec.Timezone = "Asia/InvalidZone"
	c.call("POST", "sources", spec, 422)
	spec.Timezone = "UTC"
	response := c.request("POST", "sources", spec)
	src := response["source"].(map[string]any)
	id, token, keyID := src["id"].(string), response["token"].(string), src["token_id"].(string)
	if _, err := s.catalog.Exec("ALTER TABLE sources DROP COLUMN timezone; PRAGMA user_version=5"); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = testStore(t, dir)
	_, c = adminApp(t, s)
	source := func() map[string]any { return c.request("GET", "sources", nil)["items"].([]any)[0].(map[string]any) }
	if got := source(); got["timezone"] != "UTC" || got["token_status"] != "active" {
		t.Fatal(got)
	}
	base := "sources/" + id
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	zone := map[string]string{"previous": "UTC", "timezone": "Asia/Singapore"}
	viewer.call("PUT", base+"/timezone", zone, 403)
	c.request("PUT", base+"/timezone", zone)
	c.call("PUT", base+"/timezone", zone, 409)
	set := func(id, ts string) {
		t.Helper()
		post(t, c.h, "/ingest/ndjson?history=true", token, "application/x-ndjson", "", "", []byte(fmt.Sprintf(`{"log_id":"%s","timestamp":"%s","message":"hello"}`, id, ts)), 200)
	}
	check := func(id, ts string) {
		t.Helper()
		if got := c.request("GET", "logs/"+id, nil)["timestamp"]; got != ts {
			t.Fatal(id, got, ts)
		}
	}
	set("local", "2025-01-01 02:03:04")
	set("explicit", "2025-01-01T02:03:04-02:00")
	check("local", "2024-12-31T18:03:04Z")
	check("explicit", "2025-01-01T04:03:04Z")
	c.call("POST", base+"/reissue", map[string]bool{"confirm": true}, 409)
	c.request("POST", "keys/"+keyID+"/revoke", map[string]bool{"confirm": true})
	if source()["token_status"] != "revoked" {
		t.Fatal("revocation not visible")
	}
	c.call("POST", base+"/reissue", map[string]bool{"confirm": false}, 422)
	viewer.call("POST", base+"/reissue", map[string]bool{"confirm": true}, 403)
	issued := c.request("POST", base+"/reissue", map[string]bool{"confirm": true})
	post(t, c.h, "/ingest/ndjson", token, "application/x-ndjson", "", "", []byte("{}"), 401)
	token = issued["secret"].(string)
	post(t, c.h, "/ingest/ndjson", token, "application/x-ndjson", "", "", []byte(`{"service":"other"}`), 403)
	set("again", "2025-01-01T02:03:04")
	check("again", "2024-12-31T18:03:04Z")
	if got := source(); got["per24h"] != float64(3) || got["id"] != id || got["timezone"] != "Asia/Singapore" || got["token_id"] == keyID {
		t.Fatal(got)
	}
	c.request("PUT", base+"/timezone", map[string]string{"previous": "Asia/Singapore", "timezone": "UTC"})
	set("changed", "2025-01-01T02:03:04")
	check("local", "2024-12-31T18:03:04Z")
	check("changed", "2025-01-01T02:03:04Z")
}

func TestInheritedTimezoneAndLevel(t *testing.T) {
	zone, _ := location("Asia/Singapore")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw := []byte(`time="2026-01-01 07:50:34" level=surprise`)
	b, err := textBatch(raw, "worker", "auto", now, false, zone)
	if err != nil || len(b.events) != 1 {
		t.Fatal(err)
	}
	e := b.events[0]
	if e.Timestamp.Format(time.RFC3339) != "2025-12-31T23:50:34Z" || e.Level != "UNKNOWN" || decodeObject(e.Attributes)["level_raw"] != "surprise" || e.Message != string(raw) {
		t.Fatal(e)
	}
	b, _, err = bulkBatch([]byte("{\"index\":{}}\n"+`{"@timestamp":"2026-01-01T07:50:34","msg":"world"}`), "jobs", now, zone)
	if err != nil || len(b.events) != 1 || !b.events[0].Timestamp.Equal(e.Timestamp) {
		t.Fatal(err, b)
	}
	if got := parseTime("1680012345.12345"); got.UnixNano() != 1680012345123450000 {
		t.Fatal(got)
	}
}

func TestOversizeReceiptAndIngestMask(t *testing.T) {
	s := openRemote(t, t.TempDir(), bucketFixture())
	_, c := adminApp(t, s)
	msg := strings.Repeat("物", maxField/3+16)
	payload := strings.Repeat("私<&>", maxField/5)
	raw, err := json.Marshal(map[string]any{"log_id": "oversize", "message": msg, "attributes": map[string]any{"large": payload, "user_id": "customer", "small": 42, "cairn.truncated": "client"}})
	if err != nil || len(raw) > maxBatch {
		t.Fatal(err, len(raw))
	}
	for i := 0; i < 2; i++ {
		r := post(t, c.h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", raw, 200)
		var rec receipt
		if json.Unmarshal(r, &rec) != nil || rec.Truncated != 1-i || rec.Accepted != 1-i || rec.Duplicates != i {
			t.Fatal(string(r))
		}
	}
	got := c.request("GET", "logs/oversize/payload", nil)
	message := got["message"].(string)
	attrs := got["attributes"].(string)
	if !utf8.ValidString(message) || message != preview(msg, maxField) || len(attrs) > maxField || !json.Valid([]byte(attrs)) {
		t.Fatal("invalid prefix or attributes")
	}
	values := decodeObject(attrs)
	warning, ok := values["cairn.truncated"].(map[string]any)
	if !ok || warning["message"] == nil || warning["attributes"] == nil || values["user_id"] != "customer" || asText(values["small"]) != "42" || values["original.cairn.truncated"] != "client" {
		t.Fatal("invalid truncation metadata", warning)
	}
	// An MCP field projection can otherwise lose the ingestion warning
	// when it discards the attributes that carry the original sizes.
	ctx := asPrincipal(t.Context(), principal{ID: "assistant", Type: "ai_read"})
	for _, field := range []string{"message", "attributes", "attributes.large", ""} {
		out, issue := s.run(ctx, "mcp", payloadInput{ID: "oversize", Field: field})
		if issue != nil {
			t.Fatal(field, issue)
		}
		if out.(map[string]string)["source_truncated"] != "true" {
			t.Errorf("missing ingestion warning for %q", field)
		}
	}
	for _, tc := range []struct {
		id, message, details, clipped, complete string
	}{
		{"short-attrs", msg, "complete", "message", "attributes.error"},
		{"short-message", "complete", payload, "attributes.error", "message"},
	} {
		event, err := json.Marshal(map[string]any{"log_id": tc.id, "message": tc.message,
			"attributes": map[string]any{"error": tc.details}})
		if err != nil {
			t.Fatal(err)
		}
		post(t, c.h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", event, 200)
		for _, field := range []string{tc.clipped, tc.complete, ""} {
			out, issue := s.run(ctx, "mcp", payloadInput{ID: tc.id, Field: field})
			if issue != nil {
				t.Fatal(tc.id, field, issue)
			}
			body := out.(map[string]string)
			if (body["source_truncated"] == "true") != (field != tc.complete) {
				t.Errorf("%s incorrect warning for %q", tc.id, field)
			}
			if field == tc.complete && body["value"] != "complete" && body["message"] != "complete" {
				t.Errorf("%s changed unabridged field %q", tc.id, field)
			}
		}
	}
	s.redactOnIngest = true
	s.redact, err = newRedactor([]string{`reference-\d+`})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"log_id":"sensitive","message":"password=confidential ref reference-918 customer@example.com","attributes":{"token":"private-value","child":[{"api_key":"do-not-store"}],"message":"reference-220"}}`
	post(t, c.h, "/ingest/ndjson", "write", "application/x-ndjson", "", "", []byte(input), 200)
	file := s.files[len(s.files)-1]
	zipped, err := os.ReadFile(s.path("pending", file.segmentID()+".zst"))
	if err != nil {
		t.Fatal(err)
	}
	wal, err := s.decoder.DecodeAll(zipped, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := c.call("GET", "logs/sensitive/payload", nil, 200).Body.Bytes()
	for _, body := range [][]byte{wal, out} {
		if !bytes.Contains(body, []byte("cairn.redacted")) || !bytes.Contains(body, []byte("[redacted]")) {
			t.Fatal("missing ingest marker")
		}
		for _, secret := range []string{"confidential", "reference-", "customer@example.com", "private-value", "do-not-store"} {
			if bytes.Contains(body, []byte(secret)) {
				t.Fatal("redaction missing in stored data", secret)
			}
		}
	}
}
