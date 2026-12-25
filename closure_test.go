package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fill writes one record for the organisation and returns a write key for it.
func (p *payingInstance) fill(owner *webClient, message string) string {
	p.t.Helper()
	key := owner.request("POST", "keys", keySpec{Name: "w-" + message, Type: "write", Services: []string{"api"}})["secret"].(string)
	post(p.t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"`+message+`"}`), 200)
	return key
}

func dataFiles(t *testing.T, s *store, tenant string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(s.path("segments"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(path, "tenant="+tenant) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestClosingStopsAccessAndCanBeUndone(t *testing.T) {
	p := newPayingInstance(t)
	p.stripe.set("sub_1", p.tenant, "price_team", "active")
	p.announce("sub_1")
	key := p.fill(p.owner, "keep me")
	p.owner.call("POST", "invitations", map[string]string{"email": "sam@example.test", "role": "viewer"}, 200)

	p.owner.call("POST", "organization/close", map[string]string{"confirm": "acme"}, 422)
	out := p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	if out["role"] != "" {
		t.Fatal("still inside the closed organisation", out)
	}
	if got := p.stripe.forms[len(p.stripe.forms)-1]; got != "/v1/subscriptions/sub_1 cancel_at_period_end=true" {
		t.Error("renewal not stopped:", got)
	}
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"late"}`), 403)
	p.owner.call("GET", "overview", nil, 403)
	p.owner.call("POST", "organizations/"+p.tenant+"/session", nil, 403)
	items := p.owner.request("GET", "organizations", nil)["items"].([]any)
	if o := items[0].(map[string]any); o["status"] != "closing" || o["purge_after"] == nil {
		t.Fatal(o)
	}
	var invited int
	p.s.catalog.QueryRow("SELECT count(*) FROM invitations WHERE tenant_id=? AND revoked_at=0", p.tenant).Scan(&invited)
	if invited != 0 {
		t.Error("invitations still open")
	}

	// Nothing is removed during the grace period.
	if err := p.a.purgeClosed(t.Context(), time.Now().Add(closureGrace-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(dataFiles(t, p.s, p.tenant)) == 0 {
		t.Fatal("removed within the grace period")
	}

	other, _ := p.signIn("lee-sub", "lee@example.test")
	other.call("POST", "organizations/"+p.tenant+"/restore", nil, 403)

	if back := p.owner.follow("POST", "organizations/"+p.tenant+"/restore", nil); back["role"] != "owner" || back["tenant_id"] != p.tenant {
		t.Fatal(back)
	}
	post(t, p.h, "/ingest/ndjson", key, "application/x-ndjson", "", "", []byte(`{"service":"api","message":"again"}`), 200)
	if got := p.stripe.forms[len(p.stripe.forms)-1]; got != "/v1/subscriptions/sub_1 cancel_at_period_end=false" {
		t.Error("renewal not resumed:", got)
	}
	if err := p.a.purgeClosed(t.Context(), time.Now().Add(30*day)); err != nil || len(dataFiles(t, p.s, p.tenant)) == 0 {
		t.Fatal("an undone closure was carried out", err)
	}
}

func TestPurgeRemovesOneOrganisationOnly(t *testing.T) {
	p := newPayingInstance(t)
	neighbour, _ := p.signIn("lee-sub", "lee@example.test")
	other := neighbour.follow("POST", "organizations", map[string]string{"name": "Other"})["tenant_id"].(string)
	p.fill(p.owner, "secret-of-acme")
	p.fill(neighbour, "secret-of-other")
	p.join(p.owner, "sam", "sam@example.test", "viewer")

	p.owner.follow("POST", "organization/close", map[string]string{"confirm": "Acme"})
	later := time.Now().Add(closureGrace + time.Hour)
	for range 2 { // running again changes nothing
		if err := p.a.purgeClosed(t.Context(), later); err != nil {
			t.Fatal(err)
		}
	}
	if left := dataFiles(t, p.s, p.tenant); len(left) != 0 {
		t.Fatal("files remain:", left)
	}
	if len(dataFiles(t, p.s, other)) == 0 {
		t.Fatal("removed a neighbour's files")
	}
	for _, table := range append([]string{"files"}, closedTables...) {
		var n int
		if err := p.s.catalog.QueryRow("SELECT count(*) FROM "+table+" WHERE tenant_id=?", p.tenant).Scan(&n); err != nil || n != 0 {
			t.Error(table, "keeps rows:", n, err)
		}
	}
	var members, kept int
	p.s.catalog.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=?", p.tenant).Scan(&members)
	p.s.catalog.QueryRow("SELECT count(*) FROM api_keys WHERE tenant_id=?", other).Scan(&kept)
	if members != 1 || kept != 1 {
		t.Error("members left", members, "neighbour keys", kept)
	}
	record := p.owner.request("GET", "organizations", nil)["items"].([]any)[0].(map[string]any)
	if record["status"] != "closed" || record["purged_at"] == nil || record["removed_files"].(float64) < 1 {
		t.Fatal("no completion record", record)
	}
	p.owner.call("POST", "organizations/"+p.tenant+"/restore", nil, 403)
	// A removed organisation no longer counts against the owner's limit.
	for _, name := range []string{"B", "C", "D"} {
		p.owner.follow("POST", "organizations", map[string]string{"name": name})
	}
	admin := &webClient{t: t, h: p.h}
	admin.login("admin")
	admin.call("PUT", "tenants/"+p.tenant, map[string]string{"status": "active"}, 409)
}

func TestExportHoldsOnlyOwnVisibleRecords(t *testing.T) {
	p := newPayingInstance(t)
	neighbour, _ := p.signIn("lee-sub", "lee@example.test")
	neighbour.follow("POST", "organizations", map[string]string{"name": "Other"})
	p.fill(p.owner, "secret-of-acme")
	p.fill(neighbour, "secret-of-other")
	w := p.owner.call("GET", "organization/export", nil, 200)
	if w.Header().Get("Content-Disposition") == "" {
		t.Error("not offered as a file")
	}
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	var record map[string]any
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &record) != nil || record["message"] != "secret-of-acme" || record["service"] != "api" {
		t.Fatal(w.Body.String())
	}
}

func TestOperatorOrganisationCannotBeClosed(t *testing.T) {
	p := newPayingInstance(t)
	owner := signIn(t, p.a, p.h, "tenant_default", "owner")
	owner.call("POST", "organization/close", map[string]string{"confirm": "Default"}, http.StatusConflict)
}

func noDeadline(time.Time) error { return nil }

func TestExportsAreLimited(t *testing.T) {
	p := newPayingInstance(t)
	p.fill(p.owner, "hello")
	refused := func(code string) {
		t.Helper()
		for _, path := range []string{"organization/export?check=true", "organization/export"} {
			if w := p.owner.call("GET", path, nil, 429); !strings.Contains(w.Body.String(), code) {
				t.Fatal(path, w.Body.String())
			}
		}
	}
	own, err := p.a.exports.begin(p.tenant, "someone", maxExports, noDeadline)
	if err != nil {
		t.Fatal(err)
	}
	refused("EXPORT_RUNNING")
	own.finish()
	var others []*export
	for n := range maxExports {
		other, err := p.a.exports.begin(fmt.Sprint("other", n), fmt.Sprint("account", n), maxExports, noDeadline)
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, other)
	}
	refused("EXPORT_BUSY")
	others[0].finish()
	// Asking costs nothing, and a finished export gives its place back.
	for range 5 {
		p.owner.call("GET", "organization/export?check=true", nil, 200)
	}
	p.owner.call("GET", "organization/export", nil, 200)
	if len(p.a.exports.running) != maxExports-1 || len(p.a.exports.reading) != 0 {
		t.Error("a place was not given back", p.a.exports.running)
	}
	// Someone who leaves while waiting for a turn does not keep a place either.
	p.a.exports.reading <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/organization/export", nil).WithContext(ctx)
	r.AddCookie(p.owner.cookie)
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("the export did not stop")
			}
		}()
		p.h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	if len(p.a.exports.running) != maxExports-1 {
		t.Error("an abandoned export kept its place")
	}
}
