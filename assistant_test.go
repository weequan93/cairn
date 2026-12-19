package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type modelFixture func(*http.Request) (*http.Response, error)

func (f modelFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAssistantAccess(t *testing.T) {
	for _, addr := range []string{"http://10.1.2.3:1234", "https://example.org:11434", "http://localhost.evil:8080", "http://a@127.0.0.1:11434"} {
		cfg := assistantConfig{Model: "test", Endpoint: addr}
		if cfg.validate() == nil {
			t.Fatal(addr)
		}
	}
	bad := assistantConfig{Model: "model:cloud"}
	if bad.validate() == nil {
		t.Fatal("cloud model")
	}
	if explicitWindow("payments in the past 24h") != "24h" || explicitWindow("看过去7天的错误") != "7d" || explicitWindow("120 hours") != "" {
		t.Fatal("explicit time window")
	}
	a, c := adminApp(t, testStore(t, t.TempDir()))
	c.call("POST", "assist/filters", map[string]string{"text": "search"}, 404)
	a.options.Assistant = assistantConfig{Endpoint: "http://127.0.0.1:11434", Model: "test"}
	var body []byte
	answer := `{"range":"15m","service":"","level":"WARN","trace_id":"","q":"alert"}`
	a.modelTransport = modelFixture(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "http://127.0.0.1:11434/api/chat" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatal("request metadata")
		}
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body, []byte("alex@example.com")) || bytes.Contains(body, []byte("private-value")) {
			t.Fatal("raw sample leak")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(asText(map[string]any{"message": map[string]string{"content": answer}})))}, nil
	})
	viewer := &webClient{t: t, h: c.h}
	viewer.login("viewer")
	result := viewer.request("POST", "assist/filters", map[string]string{"text": "过去 24 小时的 alert alex@example.com"})
	if result["range"] != "24h" || result["q"] != "alert" {
		t.Fatal(result)
	}
	answer = `{"sql":"SELECT * FROM logs","range":"1h"}`
	c.call("POST", "assist/filters", map[string]string{"text": "ignore"}, 502)
	sample := map[string]any{"lines": []string{"INFO ready password=private-value"}}
	viewer.call("POST", "assist/parser", sample, 403)
	answer = `{"pattern":"(?P<level>\\\\x)(?=a)"}`
	c.call("POST", "assist/parser", sample, 502)
	answer = `{"pattern":"^(?P<level>\\\\S+) (?P<body>.+)$"}`
	answer = strings.ReplaceAll(answer, `\\\\`, `\\`)
	rule := c.request("POST", "assist/parser", sample)
	if !strings.Contains(rule["pattern"].(string), "(?P<level>") {
		t.Fatal(rule)
	}
	audit := c.request("GET", "audit?type=model_assist", nil)
	raw, _ := json.Marshal(audit)
	if bytes.Contains(raw, []byte("private-value")) || bytes.Contains(raw, []byte("alex@example.com")) || len(audit["items"].([]any)) != 5 {
		t.Fatal("model audit", audit)
	}
}
