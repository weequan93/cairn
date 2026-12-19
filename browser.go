package main

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const browserBytes = 128 << 10

var crossOrigin = http.NewCrossOriginProtection()

func validOrigin(origin string) bool {
	if !validName(origin, 300) || origin != strings.ToLower(origin) || strings.ContainsAny(origin, "*%?#\\") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Opaque != "" || u.Hostname() == "" || u.Path != "" || strings.HasSuffix(u.Host, ":") || u.String() != origin {
		return false
	}
	host := u.Hostname()
	if u.Scheme != "https" && (u.Scheme != "http" || host != "localhost" && !net.ParseIP(host).IsLoopback()) {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port || u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80 {
			return false
		}
	}
	if net.ParseIP(host) == nil {
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return false
			}
			for _, ch := range label {
				if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
					return false
				}
			}
		}
	}
	return true
}

func browserEndpoint(r *http.Request) bool {
	return (r.Method == "POST" || r.Method == "OPTIONS") && (r.URL.Path == "/ingest/ndjson" || r.URL.Path == "/v1/logs")
}

func allowOrigin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
	w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
	w.Header().Add("Vary", "Origin")
}

func (a *application) preflight(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if err := a.limiters.check("cors:"+ipOf(r.RemoteAddr), 120); err != nil {
		writeFailure(w, err)
		return
	}
	if len(r.Header.Values("Origin")) != 1 || !validOrigin(origin) || r.Header.Get("Access-Control-Request-Method") != "POST" || r.URL.RawQuery != "" {
		writeFailure(w, forbidden())
		return
	}
	for h := range strings.SplitSeq(strings.ToLower(r.Header.Get("Access-Control-Request-Headers")), ",") {
		if !slices.Contains([]string{"authorization", "content-type", "idempotency-key"}, strings.TrimSpace(h)) {
			writeFailure(w, forbidden())
			return
		}
	}
	now := time.Now().UnixMilli()
	var ok bool
	err := a.catalog.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM api_keys k,json_each(k.origins) o
      WHERE k.type='write' AND k.revoked_at=0 AND (k.expires_at=0 OR k.expires_at>?) AND (k.grace_until=0 OR k.grace_until>?) AND o.value=?)`, now, now, origin).Scan(&ok)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if !ok {
		writeFailure(w, forbidden())
		return
	}
	allowOrigin(w, r)
	w.Header().Set("Access-Control-Allow-Methods", "POST")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
	w.Header().Set("Access-Control-Max-Age", "300")
	w.Header().Add("Vary", "Access-Control-Request-Headers, Access-Control-Request-Method")
	w.WriteHeader(http.StatusNoContent)
}

// All cookie and read endpoints retain Go's cross-origin request protection.
// Only Bearer-authenticated ingestion can opt in, per key. Never grant cookies.
func (a *application) protect(mux, ingest http.Handler) http.Handler {
	protected := crossOrigin.Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if browserEndpoint(r) && r.Header.Get("Origin") != "" {
			if r.Method == "OPTIONS" {
				a.preflight(w, r)
			} else {
				ingest.ServeHTTP(w, r)
			}
			return
		}
		protected.ServeHTTP(w, r)
	})
}
