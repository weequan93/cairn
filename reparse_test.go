package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReparseHistoricalVersion(t *testing.T) {
	b := bucketFixture()
	s := openRemote(t, t.TempDir(), b)
	_, c := adminApp(t, s)
	ctx := t.Context()
	src := c.request("POST", "sources", sourceSpec{Name: "orders", Scenario: "server", Service: "api", Env: "prod"})
	id := src["source"].(map[string]any)["id"].(string)
	draft := parserDraft{Name: "old records", Source: id, Rule: ruleSpec{Kind: "regex", Spec: "^code=(?<number>[0-9]+) "}}
	path := "parsers/" + c.request("POST", "parsers", draft)["id"].(string)
	draft.Rule = ruleSpec{Kind: "logfmt"}
	c.request("PUT", path, draft)
	now := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	msg := "code=5151 body=" + strings.Repeat("sample", 1250)
	start := now.Format(time.RFC3339)
	attrs := fmt.Sprintf(`{"cairn.source_id":%q,"user_id":"test"}`, id)
	for i, values := range [][]string{{msg, attrs}, {"failed", attrs}, {"from different source", `{"cairn.source_id":"elsewhere"}`}, {"code=222 outsourced", fmt.Sprintf(`{"cairn":{"source_id":%q}}`, id)}, {"code=999 ", attrs}} {
		e := event{ID: fmt.Sprint("record-", i), Timestamp: now.Add(time.Duration(i) * time.Second), Level: "INFO", Service: "api", Message: values[0], Attributes: values[1]}
		if _, err := s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rewriteLarge(ctx, s.files, 256); err != nil {
		t.Fatal(err)
	}
	if err := s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.evictCold(time.Now()); err != nil {
		t.Fatal(err)
	}
	end := now.Add(4 * time.Second).Format(time.RFC3339)
	api := path + "/reparse"
	in := reparseRequest{From: start, To: end, Version: 1}
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	viewer.call("POST", api, in, 403)
	c.call("POST", api, reparseRequest{Version: 1}, 422)
	c.call("POST", api, reparseRequest{From: start, To: end, Version: 999}, 404)
	c.call("POST", api+"?format=bad", in, 422)
	preview := c.request("POST", api, in)
	if preview["total"] != float64(2) || preview["passed"] != float64(1) || !strings.Contains(asText(preview), "number") {
		t.Fatal(preview)
	}
	export := c.call("POST", api+"?format=ndjson", in, 200)
	if export.Header().Get("Content-Type") != "application/x-ndjson" || float64(export.Body.Len()) != preview["output_bytes"] {
		t.Fatal(export.Header())
	}
	lines := strings.Split(strings.TrimSpace(export.Body.String()), "\n")
	if len(lines) != 2 {
		t.Fatal(len(lines))
	}
	var row parsedRecord
	if err := json.Unmarshal([]byte(lines[1]), &row); err != nil || row.Message != msg || row.Version != 1 || string(row.Fields) != `{"number":"5151"}` {
		t.Fatal("exported wrong data", err, string(row.Fields))
	}
	if !strings.Contains(lines[0], "parse_error") {
		t.Fatal("failed line lost", lines[0])
	}
	if r, err := s.search(ctx, searchRequest{From: start, To: end, Filters: []searchFilter{{"attributes.cairn.source_id", "=", id}}}); err != nil || r.Total != 2 {
		t.Fatal("nested source impersonation", err, r.Total)
	}
	if out := c.request("GET", path, nil)["parser"].(map[string]any); out["active_version"] != float64(0) || out["tested"] != float64(0) {
		t.Fatal("reparse changed activation or backtest", out)
	}
	if got := c.request("GET", "logs/record-0/payload", nil); got["message"] != msg || strings.Contains(got["attributes"].(string), "number") {
		t.Fatal("changed historical record")
	}
	audit := c.request("GET", "audit?type=parser_export", nil)
	if len(audit["items"].([]any)) != 1 || strings.Contains(asText(audit), "code=5151") {
		t.Fatal(audit)
	}
	filter := predicate{Field: "log_id", Op: "=", Value: "record-0", From: start, To: end}
	estimate := c.request("POST", "deletions/estimate", filter)
	c.request("POST", "deletions", map[string]any{"predicate": filter, "estimate_token": estimate["estimate_token"], "confirm": true})
	masked := c.request("POST", api, in)
	if masked["total"] != float64(1) || masked["passed"] != float64(0) || strings.Contains(asText(masked), "record-0") {
		t.Fatal(masked)
	}
	after := c.call("POST", api+"?format=ndjson", in, 200)
	if strings.Contains(after.Body.String(), "record-0") {
		t.Fatal("exported hidden event")
	}
}
