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

func TestNonDefaultTenantRewritePreservesScope(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_rewrite','Rewrite tenant','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_rewrite',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		b := batch{events: []event{{ID: "rewrite-event-" + string(rune('a'+i)), Service: "api", Message: "tenant rewrite", Attributes: "{}", Timestamp: time.Now().UTC().Add(time.Duration(i) * time.Second)}}, size: 64}
		if _, err := s.accept(b, principal{ID: "rewrite-key", Type: "write", TenantID: "tenant_rewrite", Rate: 6000}, ""); err != nil {
			t.Fatal(err)
		}
	}
	before := append([]part(nil), s.files...)
	if err := s.rewriteLarge(t.Context(), before, 1<<20); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.catalog.QueryRow("SELECT count(*) FROM files WHERE tenant_id='tenant_rewrite'").Scan(&n); err != nil || n == 0 {
		t.Fatalf("rewritten tenant files: %d %v", n, err)
	}
	if err := s.catalog.QueryRow("SELECT count(*) FROM files WHERE tenant_id='tenant_default'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rewritten default leakage: %d %v", n, err)
	}
}
