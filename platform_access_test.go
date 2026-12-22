package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlatformOnly(t *testing.T) {
	calls := 0
	next := platformOnly(func(http.ResponseWriter, *http.Request) (any, error) { calls++; return nil, nil })
	request := func(p principal) *http.Request {
		r := httptest.NewRequest("GET", "/api/v1/storage", nil)
		return r.WithContext(asPrincipal(r.Context(), p))
	}
	if _, err := next(nil, request(principal{Type: "admin", TenantID: "other"})); err == nil || calls != 0 {
		t.Fatal("a tenant administrator reached a platform endpoint", err)
	}
	if _, err := next(nil, request(principal{Type: "admin", PlatformAdmin: true})); err != nil || calls != 1 {
		t.Fatal("the platform administrator was refused", err)
	}
}
