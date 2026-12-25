package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOriginBoundKeys(t *testing.T) {
	dir := t.TempDir()
	s := testStore(t, dir)
	a, c := adminApp(t, s)
	origin := "https://shop.example"
	spec := keySpec{Name: "web", Type: "write", Services: []string{"checkout"}, Origins: []string{origin}}
	for _, other := range []string{"*", "https://*.example", "null", "https://shop.example/", "http://example.org", "https://other@shop.example", "https://shop.example?a", "https://shop.example:0"} {
		k := spec
		k.Origins = []string{other}
		c.call("POST", "keys", k, 422)
	}
	for _, k := range []keySpec{{Name: "unbounded", Type: "write", Origins: spec.Origins}, {Name: "read", Type: "ai_read", Origins: spec.Origins, Services: spec.Services}, {Name: "abuse", Type: "write", Rate: 121, Origins: spec.Origins, Services: spec.Services}} {
		c.call("POST", "keys", k, 422)
	}
	issued := c.request("POST", "keys", spec)
	token := issued["secret"].(string)
	id := issued["key"].(map[string]any)["id"].(string)
	if _, err := a.verify(token, "write", "127.0.0.1"); err == nil {
		t.Fatal("browser key accepted over a non-HTTP transport")
	}
	send := func(method, path, origin, token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		if method == "OPTIONS" {
			r.Header.Set("Access-Control-Request-Method", "POST")
			r.Header.Set("Access-Control-Request-Headers", "Content-Type, Authorization, idempotency-key")
		} else {
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		c.h.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatal(method, path, w.Code, w.Body.String())
		}
		if w.Code < 300 && w.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Fatal(w.Header())
		}
		return w
	}
	const path = "/ingest/ndjson"
	const log = `{"log_id":"collision","message":"event"}`
	send("OPTIONS", path, origin, "", "", 204)
	send("OPTIONS", path, "https://other.example", "", "", 403)
	send("POST", path, origin, "write", log, 403)
	send("POST", path, "", token, log, 403)
	send("POST", path, "https://other.example", token, log, 403)
	send("POST", path+"?history=true", origin, token, log, 422)
	send("POST", "/api/v1/logout", origin, token, "{}", 403)
	send("POST", "/v1/query", origin, token, "{}", 403)
	send("POST", "/_bulk", origin, token, "{}", 403)
	send("POST", path, origin, token, `{"service":"backend"}`, 403)
	send("POST", path, origin, token, strings.Repeat("x", browserBytes+1), 413)
	send("POST", path, origin, token, log, 200)
	send("POST", path, origin, token, log, 200)
	if len(s.files) != 1 || s.files[0].Service != "checkout" || hasArrived(t, s, "tenant_default", "id:"+digest("collision")) {
		t.Fatal("unscoped browser event")
	}
	rotated := c.request("POST", "keys/"+id+"/rotate", map[string]any{"confirm": true, "grace_hours": 0})
	other := rotated["secret"].(string)
	nextID := rotated["key"].(map[string]any)["id"].(string)
	s.close()
	s = testStore(t, dir)
	_, c = adminApp(t, s)
	send("POST", path, origin, token, log, 401)
	send("POST", "/v1/logs", origin, other, `{"resourceLogs":[]}`, http.StatusOK)
	send("POST", path, "", other, log, 403)
	c.request("POST", "keys/"+nextID+"/revoke", map[string]any{"confirm": true})
	send("OPTIONS", path, origin, "", "", 403)
	send("POST", path, origin, other, log, 401)
}

func TestCollectorRetryMetrics(t *testing.T) {
	s := testStore(t, t.TempDir())
	a, c := adminApp(t, s)
	origin := "https://shop.example"
	key := c.request("POST", "keys", keySpec{Name: "limited", Type: "write", Services: []string{"checkout"}, Origins: []string{origin}, Rate: 1})["secret"].(string)
	for _, status := range []int{200, 429} {
		r := httptest.NewRequest("POST", "http://localhost/ingest/ndjson", strings.NewReader(`{"message":"one"}`))
		r.Header.Set("Origin", origin)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		c.h.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Access-Control-Allow-Origin") != origin || w.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatal(w.Code, w.Header())
		}
		if status == 429 && (w.Header().Get("Access-Control-Expose-Headers") != "Retry-After" || w.Header().Get("Retry-After") != "60") {
			t.Fatal(w.Header())
		}
	}
	a.observeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { send(w, 503, internalError) })).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/readyz", nil))
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, metric := range []string{"cairn_http_429_total 1", "cairn_http_503_total 1", "cairn_buffer_bytes 0", "cairn_disk_available_bytes ", "cairn_ingested_total 1"} {
		if !strings.Contains(w.Body.String(), metric) {
			t.Fatal(metric, w.Body.String())
		}
	}
}
