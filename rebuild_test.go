package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRebuildAndLegacy(t *testing.T) {
	src := t.TempDir()
	s := testStore(t, src)
	seg := crashSegment()
	if _, err := s.ingest(batch{events: seg.Events}, "batch"); err != nil {
		t.Fatal(err)
	}
	c := configuration{Data: src}
	var list bytes.Buffer
	if err := rebuild(t.Context(), c, nil, &list); err == nil {
		t.Fatal("accessed a live writer")
	}
	s.close()
	if err := rebuild(t.Context(), c, nil, &list); err != nil || strings.Count(list.String(), ".parquet") != 2 {
		t.Fatal(err, list.String())
	}
	c.Selection = filepath.Join(t.TempDir(), "reviewed.txt")
	if err := persist(c.Selection, list.Bytes()); err != nil {
		t.Fatal(err)
	}
	c.Output = t.TempDir()
	if err := rebuild(t.Context(), c, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	recovered := testStore(t, c.Output)
	if len(recovered.files) != 2 {
		t.Fatal(len(recovered.files))
	}
	assertRecoveredPayload(t, recovered, seg.Events[0])
	// Compose a pre-catalog data directory containing only manifests and
	// data, as produced by the initial release.
	legacy := t.TempDir()
	for _, p := range s.files {
		for _, o := range p.objects() {
			if err := copyFile(s.path(o.rel), filepath.Join(legacy, o.rel)); err != nil {
				t.Fatal(err)
			}
		}
	}
	manifestPath := filepath.Join("segments", s.files[0].segmentID(), "manifest.json")
	if err := persist(filepath.Join(legacy, manifestPath), []byte(asText(manifest{Files: s.files}))); err != nil {
		t.Fatal(err)
	}
	if err := existingStore(t.Context(), legacy, false); err != nil {
		t.Fatal("legacy input not recognized", err)
	}
	older := testStore(t, legacy)
	assertRecoveredPayload(t, older, seg.Events[0])
	if err := older.backupLocal(t.Context(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// Reject traversal and prevent serving partially rebuilt objects.
	c.Output = t.TempDir()
	if err := persist(c.Selection, append(list.Bytes(), []byte("../x.parquet\n")...)); err != nil {
		t.Fatal(err)
	}
	if err := rebuild(t.Context(), c, nil, io.Discard); err == nil {
		t.Fatal("accepted traversal")
	}
	if x, err := openStore(c.Output); err == nil {
		x.close()
		t.Fatal("served a partial directory")
	}
	if _, err := os.Stat(filepath.Join(c.Output, ".incomplete-rebuild")); err != nil {
		t.Fatal(err)
	}
}

func assertRecoveredPayload(t *testing.T, s *store, e event) {
	t.Helper()
	var n int
	for _, p := range s.files {
		n += len(p.Blobs)
		if p.SHA256 == "" || p.Rows == 0 {
			t.Fatal("missing metadata")
		}
	}
	if n == 0 {
		t.Fatal("missing sidecar metadata")
	}
	data, issue := s.run(t.Context(), "test", payloadInput{ID: e.ID})
	if issue != nil || data.(map[string]string)["message"] != e.Message {
		t.Fatal("missing restored payload", issue)
	}
}

func TestRebuildKeepsTenants(t *testing.T) {
	src := t.TempDir()
	s := testStore(t, src)
	// An operator-chosen ID need not be a safe file name.
	tenants := []string{"", "org_a", "团队/../b", strings.Repeat("长", 33)}
	now := time.Date(2026, 1, 3, 5, 0, 0, 0, time.UTC)
	for _, tenant := range tenants {
		if tenant != "" {
			if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,created_at) VALUES(?,?,1); INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,1)", tenant, tenant, tenant); err != nil {
				t.Fatal(err)
			}
		}
		events := []event{{ID: "same-id", Service: "api", Message: "from " + tenant, Attributes: "{}", Timestamp: now}}
		if _, err := s.ingest(batch{events: events, tenantID: tenant}, "batch"+tenant); err != nil {
			t.Fatal(tenant, err)
		}
	}
	s.close()
	c := configuration{Data: src}
	var list bytes.Buffer
	if err := rebuild(t.Context(), c, nil, &list); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Fields(list.String()) {
		// The archive uses the part after the segment as its object key.
		key := strings.SplitN(line, "/", 3)[2]
		if _, err := recoveryPath(key, true); err != nil {
			t.Fatal("not recoverable from the archive:", key, err)
		}
	}
	c.Selection = filepath.Join(t.TempDir(), "reviewed.txt")
	if err := persist(c.Selection, list.Bytes()); err != nil {
		t.Fatal(err)
	}
	c.Output = t.TempDir()
	if err := rebuild(t.Context(), c, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	recovered := testStore(t, c.Output)
	got := map[string]int{}
	for _, p := range recovered.files {
		got[tenantOrDefault(p.Tenant)]++
	}
	for _, tenant := range tenants {
		if got[tenantOrDefault(tenant)] != 1 {
			t.Fatal("files changed owner:", got)
		}
		var n int
		if err := recovered.catalog.QueryRow("SELECT count(*) FROM tenants WHERE id=?", tenantOrDefault(tenant)).Scan(&n); err != nil || n != 1 {
			t.Fatal("organisation not restored", tenant, n, err)
		}
	}
}
