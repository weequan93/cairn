package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestConcurrentHundredTenantUsageIsolation(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	now := time.Now().UnixMilli()
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("tenant_%03d", i)
		if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES(?,?, 'active',?)", id, "Tenant "+id, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,?)", id, now); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("tenant_%03d", i)
			if err := s.recordUsage(id, "ingest_events", int64(i+1), "scale-test"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("tenant_%03d", i)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/billing?month="+time.Now().UTC().Format("2006-01"), nil)
		req = req.WithContext(asPrincipal(context.Background(), principal{ID: id, Type: "owner", TenantID: id}))
		lines, _, total, err := a.billingLines(req)
		if err != nil || len(lines) != 1 || lines[0].Quantity != int64(i+1) || total != 0 {
			t.Fatalf("tenant %s leaked or lost usage: lines=%+v total=%v err=%v", id, lines, total, err)
		}
	}
}

func TestConcurrentHundredTenantIngestAndQueryIsolation(t *testing.T) {
	s := testStore(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("tenant_%03d", i)
		if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES(?,?, 'active',?)", id, "Tenant "+id, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,?)", id, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("tenant_%03d", i)
			b := batch{events: []event{{ID: "event-" + id, Service: "svc-" + id, Trace: "trace-" + id, Message: "tenant scoped", Attributes: "{}", Timestamp: now}}, size: 64, tenantID: id}
			if _, err := s.accept(b, principal{ID: "writer-" + id, Type: "write", TenantID: id, Rate: 6000}, "key-"+id); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	from := now.Add(-time.Second).Format(time.RFC3339Nano)
	to := now.Add(time.Second).Format(time.RFC3339Nano)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("tenant_%03d", i)
		data, issue := s.run(asPrincipal(t.Context(), principal{ID: "reader-" + id, Type: "ai_read", TenantID: id}), "http", queryInput{SQL: "SELECT log_id, service FROM logs", Range: window{From: from, To: to}})
		if issue != nil {
			t.Fatalf("tenant %s query failed: %s", id, issue)
		}
		out, ok := data.(result)
		if !ok || out.Count != 1 || len(out.Rows) != 1 || out.Rows[0][0] != "event-"+id || out.Rows[0][1] != "svc-"+id {
			t.Fatalf("tenant %s leaked or lost rows: %#v", id, data)
		}
	}
}
