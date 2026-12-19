package main

import (
	"net/http/httptest"
	"testing"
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
