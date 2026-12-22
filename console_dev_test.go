package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleDevReadsFromDisk(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "console"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "console", "live.css")
	t.Setenv("CAIRN_CONSOLE_DEV", dir)
	for _, want := range []string{"/* first */", "/* second */"} {
		if err := os.WriteFile(file, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		serveConsole(w, httptest.NewRequest("GET", "/console/live.css", nil))
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal("served a stale file", w.Code, w.Body.String())
		}
	}
}
