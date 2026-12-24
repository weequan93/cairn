package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Opt-in: how much does one busy tenant slow down, or lock out, another?
//
//	CAIRN_TEST_TENANT_LOAD=1 go test -run TenantNoisyNeighbour -v .
func TestTenantNoisyNeighbour(t *testing.T) {
	if os.Getenv("CAIRN_TEST_TENANT_LOAD") != "1" {
		t.Skip("set CAIRN_TEST_TENANT_LOAD=1")
	}
	const busy, quiet = "tenant_default", otherTenant
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	// Creating a tenant through the API also gives it a quota record.
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,0)", otherTenant); err != nil {
		t.Fatal(err)
	}
	a := newApplication(s, appOptions{})
	server := httptest.NewServer(a.routes())
	defer server.Close()

	now := time.Now().UTC()
	seed := func(tenant string, batches, rows int) {
		for i := range batches {
			b := batch{tenantID: tenant}
			at := now.Add(-time.Duration(i%6) * time.Hour)
			for j := range rows {
				message := fmt.Sprintf("request %d-%d finished status=200 path=/api/orders/%d user=u%d took=%dms", i, j, j*7919, j%500, j%900)
				b.events = append(b.events, event{ID: fmt.Sprintf("%s-%d-%d", tenant, i, j), Timestamp: at.Add(-time.Duration(j) * time.Millisecond), Service: "api", Level: "INFO", Message: message, Attributes: `{"env":"prod"}`})
				b.size += len(message) + 64
			}
			if _, err := s.ingest(b, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(busy, 120, 4000)
	seed(quiet, 6, 500)

	keys := map[string]string{}
	err := inTx(s.catalog, func(tx *sql.Tx) error {
		for _, tenant := range []string{busy, quiet} {
			_, secret, err := issueKey(tx, keySpec{Name: tenant, Type: "write", Services: []string{"api"}, Rate: rateLimit(tenant), TenantID: tenant}, "", "")
			if err != nil {
				return err
			}
			keys[tenant] = secret
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var searches atomic.Int64
	search := func(tenant string, hours int) error {
		n := searches.Add(1)
		// A different window each time, so the result cache cannot answer.
		in := searchRequest{From: now.Add(-time.Duration(hours)*time.Hour - time.Duration(n)*time.Millisecond).Format(time.RFC3339Nano),
			To: now.Add(time.Hour).Format(time.RFC3339Nano), Q: "77", Limit: 100}
		_, err := s.search(asPrincipal(context.Background(), principal{ID: "load", Type: "admin", TenantID: tenant}), in)
		return err
	}
	write := func(tenant string, rows int) int {
		var body bytes.Buffer
		for j := range rows {
			fmt.Fprintf(&body, "{\"service\":\"api\",\"level\":\"info\",\"message\":\"live %d-%d\"}\n", searches.Add(1), j)
		}
		r, _ := http.NewRequest("POST", server.URL+"/ingest/ndjson", &body)
		r.Header.Set("Authorization", "Bearer "+keys[tenant])
		r.Header.Set("Content-Type", "application/x-ndjson")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return 0
		}
		defer res.Body.Close()
		reply, _ := io.ReadAll(res.Body)
		// 429 is the limit being measured; anything else is a fault in this test.
		if res.StatusCode != 200 && res.StatusCode != 429 {
			t.Errorf("write: %d %s", res.StatusCode, reply)
		}
		return res.StatusCode
	}

	// The quiet tenant's requests, one at a time, as a person or one collector would.
	probe := func(name string, request func() bool) {
		var took []time.Duration
		refused := 0
		for range 60 {
			start := time.Now()
			if request() {
				took = append(took, time.Since(start))
			} else {
				refused++
			}
			time.Sleep(25 * time.Millisecond)
		}
		slices.Sort(took)
		at := func(p int) time.Duration {
			if len(took) == 0 {
				return 0
			}
			return took[(len(took)-1)*p/100].Round(time.Millisecond)
		}
		t.Logf("%-44s ok=%2d refused=%2d p50=%v p95=%v", name, len(took), refused, at(50), at(95))
	}
	reads := func() bool {
		err := search(quiet, 12)
		if err != nil {
			var known *apiError
			var busy *quotaError
			if !errors.As(err, &known) && !errors.As(err, &busy) {
				t.Log(err)
			}
		}
		return err == nil
	}
	smallWrite := func() bool { return write(quiet, 10) == 200 }
	largeWrite := func() bool { return write(quiet, 1000) == 200 } // over 64 KiB, as a batching collector sends

	// load runs the busy tenant's requests until the measurement ends.
	load := func(workers int, request func(), measure func()) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						request()
					}
				}
			}()
		}
		time.Sleep(200 * time.Millisecond)
		measure()
		close(stop)
		wg.Wait()
	}

	start := time.Now()
	if err := search(busy, 12); err != nil {
		t.Log("busy tenant search:", err)
	}
	t.Logf("one search over the busy tenant's 480000 events took %v", time.Since(start).Round(time.Millisecond))

	probe("search, instance idle", reads)
	probe("small write (10 rows), instance idle", smallWrite)
	probe("large write (1000 rows), instance idle", largeWrite)
	for _, workers := range []int{1, 2, 4} {
		load(workers, func() {
			if search(busy, 12) != nil {
				time.Sleep(10 * time.Millisecond)
			}
		}, func() { probe(fmt.Sprintf("search, other tenant running %d searches", workers), reads) })
	}
	for _, workers := range []int{2, 8} {
		load(workers, func() {
			if write(busy, 2000) != 200 {
				time.Sleep(10 * time.Millisecond)
			}
		}, func() {
			probe(fmt.Sprintf("small write, other tenant %d large writers", workers), smallWrite)
			probe(fmt.Sprintf("large write, other tenant %d large writers", workers), largeWrite)
		})
	}
}
