package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Customers of a hosted instance have no checkout or release package, so the
// collectors that the connection guides use come with the server. They hold no
// secrets and need no sign-in: the machine that fetches them has no session.
//
//go:embed deploy/vector all:deploy/cairn-agent deploy/cloud sdk/browser
var collectors embed.FS

type collectorArchive struct {
	from  string
	files []string // all of them when empty
	into  string   // directory inside the archive
}

var downloads = map[string]collectorArchive{
	"cairn-vector.tar.gz":  {from: "deploy/vector", into: "cairn-vector/"},
	"cairn-agent.tgz":      {from: "deploy/cairn-agent", into: "cairn-agent/"}, // a Helm chart package
	"cairn-worker.tar.gz":  {from: "deploy/cloud", files: []string{"cloudflare.mjs", "forward.mjs"}, into: "cairn-worker/"},
	"cairn-cloudwatch.zip": {from: "deploy/cloud", files: []string{"aws.mjs", "forward.mjs"}}, // a Lambda deployment package
	"cairn-browser.tgz":    {from: "sdk/browser", into: "package/"},                           // an npm package
}

// The same bytes every time, so that a download can be compared or cached.
var packed = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (d collectorArchive) each(add func(name string, mode int64, data []byte) error) error {
	return fs.WalkDir(collectors, d.from, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(name, d.from+"/")
		if len(d.files) > 0 && !slices.Contains(d.files, rel) {
			return nil
		}
		data, err := collectors.ReadFile(name)
		if err != nil {
			return err
		}
		mode := int64(0644)
		if path.Ext(name) == ".sh" { // embedded files lose their mode
			mode = 0755
		}
		return add(d.into+rel, mode, data)
	})
}

func (d collectorArchive) zip(w io.Writer) error {
	out := zip.NewWriter(w)
	if err := d.each(func(name string, mode int64, data []byte) error {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: packed}
		h.SetMode(fs.FileMode(mode))
		f, err := out.CreateHeader(h)
		if err == nil {
			_, err = f.Write(data)
		}
		return err
	}); err != nil {
		return err
	}
	return out.Close()
}

func (d collectorArchive) tar(w io.Writer) error {
	gz := gzip.NewWriter(w)
	out := tar.NewWriter(gz)
	if err := d.each(func(name string, mode int64, data []byte) error {
		err := out.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(len(data)), ModTime: packed})
		if err == nil {
			_, err = out.Write(data)
		}
		return err
	}); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return gz.Close()
}

var archives = sync.OnceValues(func() (map[string][]byte, error) {
	built := map[string][]byte{}
	for name, d := range downloads {
		var b bytes.Buffer
		pack := d.tar
		if path.Ext(name) == ".zip" {
			pack = d.zip
		}
		if err := pack(&b); err != nil {
			return nil, err
		}
		built[name] = b.Bytes()
	}
	return built, nil
})

func serveDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	built, err := archives()
	data, ok := built[name]
	if err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/gzip")
	if path.Ext(name) == ".zip" {
		h.Set("Content-Type", "application/zip")
	}
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-cache")
	h.Set("ETag", `"`+digest(string(data))[:20]+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
