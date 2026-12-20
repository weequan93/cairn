package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOIDCStartRequiresConfiguredProvider(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	r := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc", nil)
	w := httptest.NewRecorder()
	_, err := a.oidcStart(w, r)
	if err == nil {
		t.Fatal("unconfigured OIDC accepted")
	}
}

func TestOIDCCallbackRejectsMissingAndTamperedState(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	check := func(name string, request *http.Request, code string) {
		t.Helper()
		w := httptest.NewRecorder()
		_, err := a.oidcCallback(w, request)
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.status != 400 || apiErr.body.Code != code {
			t.Fatalf("%s: status=%v err=%v", name, apiErr, err)
		}
	}
	check("missing cookie", httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc/callback?state=x&code=y", nil), "OIDC_STATE")
	request := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc/callback?state=state&code=y", nil)
	request.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: "tampered|value|nonce"})
	check("tampered cookie", request, "OIDC_STATE")
	stateValue := "state-value"
	nonce := "nonce-value"
	state := signOIDCState(a.confirmKey, stateValue, time.Now().UTC())
	request = httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc/callback?state=wrong&code=y", nil)
	request.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: state + "|" + stateValue + "|" + nonce})
	check("state mismatch", request, "OIDC_STATE")
	request = httptest.NewRequest("GET", "http://127.0.0.1/api/v1/login/oidc/callback?state="+state, nil)
	request.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: state + "|" + stateValue + "|" + nonce})
	check("missing code", request, "OIDC_CODE")
}

func TestOIDCMembershipRoleRequiresActiveTenantAndMembership(t *testing.T) {
	s := testStore(t, t.TempDir())
	a := newApplication(s, appOptions{})
	if _, err := s.catalog.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES('tenant_oidc','OIDC tenant','active',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_oidc','alice','viewer',?)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	role, err := a.oidcMembershipRole("tenant_oidc", "alice")
	if err != nil || role != "viewer" {
		t.Fatalf("active member role=%q err=%v", role, err)
	}
	if _, err := a.oidcMembershipRole("tenant_oidc", "unknown"); err == nil {
		t.Fatal("unmapped OIDC subject accepted")
	}
	if _, err := s.catalog.Exec("UPDATE tenants SET status='suspended' WHERE id='tenant_oidc'"); err != nil {
		t.Fatal(err)
	}
	var apiErr *apiError
	if _, err := a.oidcMembershipRole("tenant_oidc", "alice"); !errors.As(err, &apiErr) || apiErr.body.Code != "TENANT_SUSPENDED" {
		t.Fatalf("suspended tenant error=%v", err)
	}
	if _, err := a.oidcMembershipRole("tenant_missing", "alice"); !errors.As(err, &apiErr) || apiErr.body.Code != "TENANT_NOT_FOUND" {
		t.Fatalf("missing tenant error=%v", err)
	}
	for _, role := range []string{"platform", "", "root"} {
		if validOIDCRole(role) {
			t.Fatalf("unknown OIDC membership role accepted: %q", role)
		}
	}
	if _, err := a.oidcMembershipRole("tenant oidc", "alice"); err == nil {
		t.Fatal("invalid tenant claim accepted")
	}
}
