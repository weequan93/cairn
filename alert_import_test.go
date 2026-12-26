package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// All organisations share the search for rules.
func TestEvaluationsByHandAreLimited(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "hello")
	addRule(t, p.s, p.tenant, "r", "error_logs", "", 0)
	evaluate := func() int { return p.owner.code("POST", "alerts/r/evaluate", map[string]any{}) }
	if code := evaluate(); code != 402 && code != 403 {
		t.Fatal("evaluated on a plan without alerts:", code)
	}
	p.subscribe("team")
	p.a.alertBusy.Store("tenant:"+p.tenant, true)
	if code := evaluate(); code != 429 {
		t.Error("ran beside the regular round:", code)
	}
	p.a.alertBusy.Delete("tenant:" + p.tenant)
	if code := evaluate(); code != 200 {
		t.Error("refused:", code)
	}
	var work sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for range 20 {
		work.Go(func() {
			code := evaluate()
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	work.Wait()
	if codes[200] > alertEvaluations-2 || codes[200]+codes[429] != 20 {
		t.Error(codes)
	}
	if _, busy := p.a.alertBusy.Load("tenant:" + p.tenant); busy {
		t.Error("the regular round is locked out")
	}
}

func TestImportedErrorsRaiseNoAlert(t *testing.T) {
	p := newPayingInstance(t)
	p.subscribe("team")
	key := p.writeKey(p.owner)
	addRule(t, p.s, p.tenant, "errs", "error_logs", "", 0)
	send := func(query, id string, age time.Duration) {
		t.Helper()
		line := fmt.Sprintf(`{"service":"api","level":"ERROR","timestamp":%q,"message":"m"}`+"\n", time.Now().Add(-age).UTC().Format(time.RFC3339))
		if code, body := p.send("/ingest/ndjson"+query, key, "application/x-ndjson", id, []byte(strings.Repeat(line, 20))); code != 200 {
			t.Fatal(code, body)
		}
	}
	value := func() int64 {
		t.Helper()
		_, v, err := p.a.evaluateAlert(p.tenant, "errs", time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	send("?history=true", "old", 48*time.Hour)
	if v := value(); v != 0 {
		t.Error("errors of two days ago count as now:", v)
	}
	send("?history=true", "new", time.Minute)
	if v := value(); v != 20 {
		t.Error("an import of current errors:", v)
	}
	send("", "late", 3*time.Hour) // held up by an outage
	if v := value(); v != 40 {
		t.Error("late errors:", v)
	}
}

func TestVeryWideBatchIsRefusedWhole(t *testing.T) {
	p := newPayingInstance(t)
	key := p.writeKey(p.owner)
	batch := func(services, hours int) []byte {
		var b strings.Builder
		for s := range services {
			for h := range hours {
				fmt.Fprintf(&b, `{"service":"s%d","timestamp":%q,"message":"x"}`+"\n", s, time.Now().Add(-time.Duration(h)*time.Hour).UTC().Format(time.RFC3339))
			}
		}
		return []byte(b.String())
	}
	if code, body := p.send("/ingest/ndjson?history=true", key, "application/x-ndjson", "wide", batch(50, 21)); code != 413 || !strings.Contains(body, "TOO_WIDE") {
		t.Fatal(code, body)
	}
	if code, body := p.send("/ingest/ndjson", key, "application/x-ndjson", "live", batch(200, 21)); code != 413 {
		t.Error("live logs:", code, body)
	}
	if n := len(p.s.files); n != 0 {
		t.Error("stored part of it:", n)
	}
	if code, body := p.send("/ingest/ndjson?history=true", key, "application/x-ndjson", "ok", batch(20, 5)); code != 200 || !strings.Contains(body, `"accepted":100`) {
		t.Fatal(code, body)
	}
}

func TestTimesAheadAreNoticed(t *testing.T) {
	p := newPayingInstance(t)
	key := p.writeKey(p.owner)
	send := func(ahead time.Duration) {
		t.Helper()
		// Local time without a zone, as east of Greenwich.
		line := fmt.Sprintf(`{"service":"api","timestamp":%q,"message":"m"}`, time.Now().UTC().Add(ahead).Format("2006-01-02 15:04:05"))
		if code, body := p.send("/ingest/ndjson", key, "application/x-ndjson", "", []byte(line)); code != 200 {
			t.Fatal(code, body)
		}
	}
	noticed := func(at time.Time) bool {
		t.Helper()
		items, err := p.s.notices(p.tenant, at)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(asText(items), "times_ahead")
	}
	send(5 * time.Minute)
	if noticed(time.Now()) {
		t.Error("a clock five minutes off is no problem")
	}
	send(8 * time.Hour)
	send(8 * time.Hour)
	if !noticed(time.Now()) {
		t.Error("nothing tells about logs in the future")
	}
	if noticed(time.Now().Add(25 * time.Hour)) {
		t.Error("still shown a day after the last one")
	}
}
