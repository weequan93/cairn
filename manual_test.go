package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The manual is served without a session, so it must hold only what a
// customer may read.
func TestManualHoldsOnlyCustomerPages(t *testing.T) {
	entries, err := fs.ReadDir(assets, "console/guide")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".html")
		if name != "10-collectors" && name != "12-api" && !strings.HasPrefix(name, "connect-") {
			t.Error("internal page embedded:", e.Name())
		}
	}
	for path, want := range map[string]int{
		"/console/guide/12-api.html":                   200,
		"/console/guide/09-operations.html":            404,
		"/console/guide/18-saas-technical-design.html": 404,
	} {
		w := httptest.NewRecorder()
		serveConsole(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Error(path, w.Code)
		}
	}
}
