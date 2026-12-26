package main

import (
	"strings"
	"testing"
)

// People name things in Chinese, where a character takes three bytes. The
// limits of the forms count characters, and so must the server.
func TestNamesAreLimitedByCharacters(t *testing.T) {
	_, c := adminApp(t, testStore(t, t.TempDir()))
	for path, form := range map[string]struct {
		most int
		body map[string]any
	}{
		"keys":    {100, map[string]any{"type": "write"}},
		"sources": {90, map[string]any{"scenario": "http", "service": "api", "env": "prod"}},
		"alerts":  {100, map[string]any{"metric": "error_logs", "severity": "warning", "window_minutes": 5, "threshold": 1}},
		"tenants": {200, map[string]any{"id": "org_names", "status": "active"}},
	} {
		form.body["name"] = strings.Repeat("名", form.most)
		c.call("POST", path, form.body, 200)
		for _, name := range []string{strings.Repeat("名", form.most+1), "", "a\nb"} {
			form.body["name"] = name
			if out := c.call("POST", path, form.body, 422).Body.String(); !strings.Contains(out, "INVALID_NAME") {
				t.Error(path, len(name), out)
			}
		}
	}
}
