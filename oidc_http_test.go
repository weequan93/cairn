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
