package main

import (
	"context"
	"testing"
	"time"
)

// Merging and rewriting files must leave every event with its own tenant.
func TestRewritesKeepTenants(t *testing.T) {
	for name, run := range map[string]func(*store) error{
		"small merge": func(s *store) error { _, err := s.compact(context.Background(), 2); return err },
		"large merge": func(s *store) error {
			s.mu.RLock()
			var mine []part
			for _, f := range s.files {
				if f.Tenant == otherTenant {
					mine = append(mine, f)
				}
			}
			s.mu.RUnlock()
			return s.rewriteLarge(context.Background(), mine, archiveGroupBytes)
		},
		"one file": func(s *store) error {
			s.mu.RLock()
			var file part
			for _, f := range s.files {
				if f.Tenant == otherTenant {
					file = f
				}
			}
			s.mu.RUnlock()
			if file.Path == "" {
				return nil // the assertion below reports where it went
			}
			return s.rewrite(context.Background(), []part{file})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t, t.TempDir())
			addOtherTenant(t, s)
			at := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
			for i, id := range []string{"a1", "b1", "a2", "b2"} {
				tenant := []string{"tenant_default", otherTenant}[i%2]
				if _, err := s.ingest(tenantBatch(tenant, id, at), ""); err != nil {
					t.Fatal(err)
				}
			}
			for range 4 {
				if err := run(s); err != nil {
					t.Fatal(err)
				}
			}
			s.mu.RLock()
			defer s.mu.RUnlock()
			rows := map[string]int{}
			for _, f := range s.files {
				rows[tenantOrDefault(f.Tenant)] += f.Rows
			}
			if rows["tenant_default"] != 2 || rows[otherTenant] != 2 {
				t.Fatal("events moved between tenants:", rows)
			}
		})
	}
}
