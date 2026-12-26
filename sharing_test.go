package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestANewIncidentWithinTheCooldownIsReported(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	addRule(t, p.s, p.tenant, "r1", "ingest_events", "", 0) // cools down for 60 minutes
	at := time.Now().UTC().Truncate(time.Hour).Add(5 * time.Minute)
	for _, step := range []struct {
		after    time.Duration
		quantity int
		events   string
	}{
		{0, 50, "firing"},
		{5 * time.Minute, 50, "firing"}, // still on: no repeat yet
		{10 * time.Minute, 0, "firing"}, // normal, but not for long enough
		{15 * time.Minute, 50, "firing"},
		{20 * time.Minute, 0, "firing"},
		{30 * time.Minute, 0, "firing ok"},
		{35 * time.Minute, 50, "firing ok firing"},
		{40 * time.Minute, 50, "firing ok firing"},
		{45 * time.Minute, 0, "firing ok firing"},
		{55 * time.Minute, 0, "firing ok firing ok"},
		{60 * time.Minute, 50, "firing ok firing ok firing"},
		{121 * time.Minute, 50, "firing ok firing ok firing firing"}, // reminder
	} {
		now := at.Add(step.after)
		if _, err := p.s.catalog.Exec("DELETE FROM usage_events"); err != nil {
			t.Fatal(err)
		}
		if step.quantity > 0 {
			if _, err := p.s.catalog.Exec("INSERT INTO usage_events(id,tenant_id,metric,quantity,occurred_at,source) VALUES('u',?,'ingest_events',?,?,'t')", p.tenant, step.quantity, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := p.a.evaluateAlert(p.tenant, "r1", now); err != nil {
			t.Fatal(err)
		}
		if got := alertStates(t, p.s, "r1"); got != step.events {
			t.Fatalf("after %s: %s", step.after, got)
		}
	}
}

func lastHour(value string) predicate {
	now := time.Now()
	return predicate{Field: "message", Op: "=", Value: value, From: now.Add(-time.Hour).Format(time.RFC3339), To: now.Add(time.Minute).Format(time.RFC3339)}
}

func TestReadingLogsDoesNotHoldUpMaintenance(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "x")
	parser := p.owner.request("POST", "parsers", parserDraft{Name: "p", Service: "api", Rule: ruleSpec{Kind: "regex", Spec: `^(?P<word>\w+)$`}})["id"].(string)
	// While maintenance runs, everything that only reads still works.
	p.s.maintenanceMu.Lock()
	estimate := p.owner.request("POST", "deletions/estimate", lastHour("x"))
	p.owner.call("POST", "parsers/"+parser+"/backtest", nil, 200)
	p.owner.call("GET", "parsers/"+parser+"/failures", nil, 200)
	// A removal waits its turn instead of being refused.
	done := make(chan int)
	go func() {
		done <- p.owner.code("POST", "deletions", map[string]any{"predicate": lastHour("x"), "estimate_token": estimate["estimate_token"], "confirm": true})
	}()
	select {
	case code := <-done:
		t.Error("the removal did not wait:", code)
	case <-time.After(200 * time.Millisecond):
	}
	p.s.maintenanceMu.Unlock()
	if code := <-done; code != 200 {
		t.Error("the removal failed after waiting:", code)
	}
}

func TestRemovalsOfOneOrganisationTakeTurns(t *testing.T) {
	p := newPayingInstance(t)
	key := p.fill(p.owner, "x")
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"stay"}`), 200)
	pred := lastHour("x")
	token := p.owner.request("POST", "deletions/estimate", pred)["estimate_token"]
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for range 6 {
		wg.Go(func() {
			code := p.owner.code("POST", "deletions", map[string]any{"predicate": pred, "estimate_token": token, "confirm": true})
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if codes[200] != 1 {
		t.Error("removals accepted:", codes)
	}
	for path, ids := range p.s.hidden {
		if len(ids) != 1 {
			t.Error("hidden more than once", path, ids)
		}
	}
}

func TestBacktestNeedsTheOwnRule(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "x")
	id := p.owner.request("POST", "parsers", parserDraft{Name: "p", Service: "api", Rule: ruleSpec{Kind: "regex", Spec: `^(?P<word>\w+)$`}})["id"].(string)
	lee, _ := p.signIn("lee-sub", "lee@example.test")
	lee.follow("POST", "organizations", map[string]string{"name": "Lee"})
	p.fill(lee, "y")
	lee.call("POST", "parsers/"+id+"/backtest", nil, http.StatusNotFound)
	p.owner.call("POST", "parsers/"+id+"/backtest", nil, 200)
}

func TestOrganisationsHoldALimitedNumberOfItems(t *testing.T) {
	p := newPayingInstance(t)
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := p.s.catalog.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	key := p.fill(p.owner, "w")
	parser := parserDraft{Name: "one more", Service: "api", Rule: ruleSpec{Kind: "json"}}
	source := map[string]any{"scenario": "http", "name": "one more", "service": "api", "env": "prod", "timezone": "UTC"}
	// Rows of an organisation without any limit, and of this one just below it.
	fill := func(tenant string, n int, insert string) {
		for i := range n {
			run(insert, fmt.Sprintf("%s_%d", tenant, i), tenant)
		}
	}
	addParser := "INSERT INTO parsers(id,tenant_id,name,service,source_id,current_version,active_version,updated_at) VALUES(?1,?2,?1,?1,'',1,0,0)"
	addSource := "INSERT INTO sources(id,tenant_id,name,scenario,service,env,token_id,created_at,timezone) VALUES(?1,?2,?1,'http','api','prod','',0,'UTC')"
	fill(p.tenant, maxParsers-1, addParser)
	fill(p.tenant, maxSources-1, addSource)
	id := p.owner.request("POST", "parsers", parser)["id"].(string)
	p.owner.call("POST", "sources", source, 200)
	parser.Name, source["name"] = "too many", "too many"
	p.owner.call("POST", "parsers", parser, http.StatusConflict)
	p.owner.call("POST", "sources", source, http.StatusConflict)
	parser.Name = "changed" // what exists can still be edited
	p.owner.call("PUT", "parsers/"+id, parser, 200)

	// Revoked and expired keys do not count; usable ones do.
	template := "INSERT INTO api_keys(id,tenant_id,name,type,prefix,last4,hash,services,since,since_days,rate_limit,created_at,expires_at,source_id,rotated_from,origins,created_by,revoked_at) SELECT ?1,tenant_id,?1,type,prefix,last4,?1,services,since,since_days,rate_limit,created_at,?2,source_id,rotated_from,origins,created_by,?3 FROM api_keys WHERE hash=?4"
	var used int
	if err := p.s.catalog.QueryRow("SELECT count(*) FROM api_keys WHERE tenant_id=?", p.tenant).Scan(&used); err != nil {
		t.Fatal(err)
	}
	for i := range maxKeys - used - 1 {
		run(template, fmt.Sprint("live", i), 0, 0, digest(key))
	}
	for i := range 10 {
		run(template, fmt.Sprint("revoked", i), 0, 1, digest(key))
		run(template, fmt.Sprint("expired", i), 1, 0, digest(key))
	}
	spec := keySpec{Name: "one more", Type: "write", Services: []string{"api"}}
	p.owner.call("POST", "keys", spec, 200)
	p.owner.call("POST", "keys", spec, http.StatusConflict)

	fill("tenant_default", maxParsers, addParser)
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	admin.call("POST", "parsers", parser, 200)
}

func TestCompiledRulesAreReused(t *testing.T) {
	var c ruleCache
	raw := asText(ruleSpec{Kind: "regex", Spec: `^(?P<a>\w+)$`})
	first, err := c.compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := c.compile(raw); again.rx != first.rx {
		t.Error("compiled twice")
	}
	for i := range maxCachedRules + 5 {
		if _, err := c.compile(asText(ruleSpec{Kind: "json", Mapping: map[string]string{"x": fmt.Sprint("f", i)}})); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.rules) > maxCachedRules {
		t.Error("the cache grows without end:", len(c.rules))
	}
	if _, err := c.compile(`{"kind":"regex","spec":"("}`); err == nil {
		t.Error("an invalid rule was accepted")
	}
}

// code is call for other goroutines, which must not end the test.
func (c *webClient) code(method, path string, in any) int {
	r := httptest.NewRequest(method, "http://127.0.0.1/api/v1/"+path, strings.NewReader(asText(in)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Cairn-CSRF", c.csrf)
	r.AddCookie(c.cookie)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w.Code
}
