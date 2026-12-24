package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// unpack returns what a customer's tar or zip would write, and the file modes.
func unpack(t *testing.T, name string, data []byte) (map[string]string, map[string]int64) {
	t.Helper()
	files, modes := map[string]string{}, map[string]int64{}
	if strings.HasSuffix(name, ".zip") {
		r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range r.File {
			body, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			files[f.Name], modes[f.Name] = string(raw), int64(f.Mode().Perm())
		}
		return files, modes
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(gz); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return files, modes
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name], modes[h.Name] = string(raw), h.Mode
	}
}

func TestCollectorsCanBeDownloadedWithoutSigningIn(t *testing.T) {
	a := newApplication(testStore(t, t.TempDir()), appOptions{})
	h := a.routes()
	get := func(name string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/console/downloads/"+name, nil))
		return w
	}
	want := map[string]map[string]string{
		"cairn-vector.tar.gz": {"cairn-vector/install.sh": "deploy/vector/install.sh", "cairn-vector/start.sh": "deploy/vector/start.sh", "cairn-vector/compose.yaml": "deploy/vector/compose.yaml",
			"cairn-vector/docker.yaml": "deploy/vector/docker.yaml", "cairn-vector/file.yaml": "deploy/vector/file.yaml", "cairn-vector/http.yaml": "deploy/vector/http.yaml", "cairn-vector/cairn-vector.service": "deploy/vector/cairn-vector.service"},
		"cairn-agent.tgz": {"cairn-agent/Chart.yaml": "deploy/cairn-agent/Chart.yaml", "cairn-agent/values.yaml": "deploy/cairn-agent/values.yaml", "cairn-agent/templates/_helpers.tpl": "deploy/cairn-agent/templates/_helpers.tpl",
			"cairn-agent/templates/daemonset.yaml": "deploy/cairn-agent/templates/daemonset.yaml", "cairn-agent/templates/configmap.yaml": "deploy/cairn-agent/templates/configmap.yaml", "cairn-agent/templates/rbac.yaml": "deploy/cairn-agent/templates/rbac.yaml"},
		"cairn-cloudwatch.zip": {"aws.mjs": "deploy/cloud/aws.mjs", "forward.mjs": "deploy/cloud/forward.mjs"},
		"cairn-worker.tar.gz":  {"cairn-worker/cloudflare.mjs": "deploy/cloud/cloudflare.mjs", "cairn-worker/forward.mjs": "deploy/cloud/forward.mjs"},
		"cairn-browser.tgz":    {"package/package.json": "sdk/browser/package.json", "package/index.js": "sdk/browser/index.js", "package/index.d.ts": "sdk/browser/index.d.ts"},
	}
	if len(want) != len(downloads) {
		t.Error("a download is not covered here")
	}
	for name, contents := range want {
		w := get(name)
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Disposition"), name) {
			t.Fatal(name, w.Code, w.Header())
		}
		files, modes := unpack(t, name, w.Body.Bytes())
		if len(files) != len(contents) {
			t.Error(name, "holds", len(files), "files")
		}
		for inside, source := range contents {
			raw, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			if files[inside] != string(raw) {
				t.Error(name, "lacks", inside)
			}
			if executable := modes[inside]&0111 != 0; executable != strings.HasSuffix(inside, ".sh") {
				t.Errorf("%s: %s has mode %o", name, inside, modes[inside])
			}
		}
	}
	for _, name := range []string{"", "nothing.zip", "..%2f..%2fdeploy%2fconfig.example.json"} {
		if w := get(name); w.Code == 200 {
			t.Error("served", name)
		}
	}
}
