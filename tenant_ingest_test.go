package main

import (
	"testing"
	"time"
)

func TestNonDefaultTenantIngestPersistsCatalogScope(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_ingest','Ingest tenant','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_ingest',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	b := batch{events: []event{{ID: "tenant-event", Service: "api", Message: "tenant scoped", Attributes: "{}", Timestamp: time.Now().UTC()}}, size: 64}
	if _, err := s.accept(b, principal{ID: "ingest-key", Type: "write", TenantID: "tenant_ingest", Rate: 6000}, ""); err != nil {
		t.Fatal("ingest:", err)
	}
	for _, table := range []string{"segments", "files", "traffic", "usage_events"} {
		var n int
		if err := s.catalog.QueryRow("SELECT count(*) FROM " + table + " WHERE tenant_id='tenant_ingest'").Scan(&n); err != nil || n == 0 {
			t.Fatalf("%s tenant rows: %d %v", table, n, err)
		}
	}
	var n int
	if err := s.catalog.QueryRow("SELECT count(*) FROM files WHERE tenant_id='tenant_default'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("default file leakage: %d %v", n, err)
	}
}
