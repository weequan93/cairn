package main

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// The demo's data adapter and scripts stay outside the executable.
//
//go:embed console site/assets/css/tokens.css site/assets/css/styles.css site/assets/css/app.css site/assets/css/docs.css site/assets/js/main.js
//go:embed site/assets/fonts site/assets/css/fonts.css
var assets embed.FS

// consoleFiles is the embedded console, or the checkout named by CAIRN_CONSOLE_DEV
// so that interface changes appear on refresh without rebuilding.
func consoleFiles() fs.FS {
	if dir := os.Getenv("CAIRN_CONSOLE_DEV"); dir != "" {
		return os.DirFS(dir)
	}
	return assets
}

var consolePages = []string{"index", "sources", "logs", "keys", "parsers", "alerts", "storage", "members", "plan", "compliance", "platform"}

func serveConsole(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/console/")
	switch {
	case name == "" || slices.Contains(consolePages, strings.TrimSuffix(name, ".html")):
		name = "console/index.html"
	case name == "main.js":
		name = "site/assets/js/main.js"
	case name == "css/fonts.css" || strings.HasPrefix(name, "fonts/"):
		name = "site/assets/" + name
	case name == "tokens.css" || name == "styles.css" || name == "app.css" || name == "docs.css":
		name = "site/assets/css/" + name
	default:
		name = "console/" + name
	}
	data, err := fs.ReadFile(consoleFiles(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; connect-src 'self'; font-src 'self'; img-src 'self'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	mediaType := mime.TypeByExtension(path.Ext(name))
	if path.Ext(name) == ".woff2" {
		// Minimal Linux images may have no system MIME database.
		mediaType = "font/woff2"
	}
	h.Set("Content-Type", mediaType)
	h.Set("ETag", `"`+digest(string(data))[:20]+`"`)
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(data))
}

func consoleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /console/", serveConsole)
	mux.HandleFunc("GET /console/downloads/{name}", serveDownload)
}
