package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
		lines, _, total, err := a.billingLines(req, id)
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

func TestConcurrentHundredTenantMCPPayloadTraceAndAuditIsolation(t *testing.T) {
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
		b := batch{events: []event{{ID: "mcp-event-" + id, Service: "svc-" + id, Trace: "mcp-trace-" + id, Message: "private-" + id, Attributes: `{"tenant":"` + id + `"}`, Timestamp: now}}, size: 128, tenantID: id}
		if _, err := s.accept(b, principal{ID: "writer-" + id, Type: "write", TenantID: id, Rate: 6000}, "mcp-key-"+id); err != nil {
			t.Fatal(err)
		}
	}
	from := now.Add(-time.Second).Format(time.RFC3339Nano)
	to := now.Add(time.Second).Format(time.RFC3339Nano)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("tenant_%03d", i)
		ctx := asPrincipal(t.Context(), principal{ID: "reader-" + id, Type: "ai_read", TenantID: id})
		trace, issue := s.run(ctx, "mcp", traceInput{Trace: "mcp-trace-" + id, Range: &window{From: from, To: to}})
		if issue != nil || trace.(result).Count != 1 || trace.(result).Rows[0][0] != "mcp-event-"+id {
			t.Fatalf("tenant %s trace leaked or failed: %#v %v", id, trace, issue)
		}
		payload, issue := s.run(ctx, "mcp", payloadInput{ID: "mcp-event-" + id, Field: "message"})
		if issue != nil || payload.(map[string]string)["message"] != "private-"+id {
			t.Fatalf("tenant %s payload leaked or failed: %#v %v", id, payload, issue)
		}
		other := fmt.Sprintf("tenant_%03d", (i+1)%100)
		if _, issue := s.run(asPrincipal(t.Context(), principal{ID: "reader-" + other, Type: "ai_read", TenantID: other}), "mcp", payloadInput{ID: "mcp-event-" + id}); issue == nil || issue.Code != "NOT_FOUND" {
			t.Fatalf("tenant %s read tenant %s payload: %#v", other, id, issue)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil).WithContext(ctx)
		items, err := s.auditPage(req, 200, 1<<63-1)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Detail != "" && strings.Contains(item.Detail, other) {
				t.Fatalf("tenant %s audit leaked tenant %s", id, other)
			}
		}
	}
}
