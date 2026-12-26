package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/time/rate"
)

const (
	sessionCookie   = "cairn_session"
	idleLifetime    = 30 * time.Minute
	sessionLifetime = 12 * time.Hour
)

type appOptions struct {
	Assistant                       assistantConfig
	MetricsHash                     string
	Project, Environment, PublicURL string
	TermsURL, PrivacyURL            string
	TermsVersion                    string // recorded for each person who signs in
	Contact                         string // mailto: or web address of the operator
	AdminPassword, ViewerPassword   string
	WriteToken, ReadToken           string
	SecureCookies                   bool
	OIDC                            oidcConfig
	Stripe                          stripeConfig
	Mail                            mailConfig
	Proxies                         []netip.Prefix
	AdminTOTP                       []byte // needed besides the admin password when set
	AdminTOTPFile                   string
}

type application struct {
	modelTransport http.RoundTripper
	inference      chan struct{}
	confirmKey     []byte
	*store
	options   appOptions
	passwords map[string]string
	bootstrap map[string]principal
	sessionMu sync.Mutex
	sessions  map[string]*session
	// adminCodeStep is the last sign-in code used, guarded by sessionMu.
	adminCodeStep int64
	limiters      quotas
	// visitors limits callers known only by address. Anyone can fill it, so it
	// is kept apart from the limits on accounts and keys.
	visitors    quotas
	keyGuard    keyGuard
	adminCodes  quotas
	writing     chan struct{}
	smallWrites chan struct{}
	writeTurns  tenantSlots
	smallTurns  tenantSlots
	bodies      bodyBudget
	streams     streamPlaces
	// unknownProxy forwards requests although it is not in trusted_proxies.
	unknownProxy atomic.Pointer[string]
	alertMu      sync.Mutex
	alertSearch  sync.Mutex // one search for an alert rule at a time
	started      time.Time
	alertBusy    sync.Map // what the alert worker is still doing
	alertClient  *http.Client
	// oidcTransport replaces the default connection to the identity provider.
	oidcTransport http.RoundTripper
	// publicAlertClient serves tenants other than the operator's own.
	publicAlertClient *http.Client
	// stripeBase and stripeTransport replace the connection to Stripe.
	stripeBase      string
	stripeTransport http.RoundTripper
	billingMu       sync.Mutex // applies payment events one at a time
	checkoutBusy    sync.Map   // tenants whose payment page is being replaced
	exports         exportSlots
	downloads       sync.Map   // tenants that are downloading search results
	collectionMu    sync.Mutex // changes payment collection one at a time
	ready           readyCheck
}

func newApplication(s *store, o appOptions) *application {
	// Alert destinations are configured by a tenant administrator and receive
	// signed tenant data. Do not follow redirects because a redirect can move a
	// signed request to an unreviewed host or downgrade its transport.
	a := &application{started: time.Now(), modelTransport: &http.Transport{DisableKeepAlives: true}, alertClient: &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect}, publicAlertClient: publicClient(), inference: make(chan struct{}, 1), confirmKey: []byte(randomText(32)), store: s, passwords: map[string]string{}, bootstrap: map[string]principal{}, sessions: map[string]*session{}, writing: make(chan struct{}, 2)}
	if o.Project == "" {
		o.Project = "Cairn"
	}
	a.smallWrites = make(chan struct{}, maxSmallWriters)
	a.exports.reading = make(chan struct{}, 1)
	if o.Environment == "" {
		o.Environment = "local"
	}
	for role, pwd := range map[string]string{"admin": o.AdminPassword, "viewer": o.ViewerPassword} {
		if pwd != "" {
			a.passwords[role] = digest(pwd)
		}
	}
	for kind, key := range map[string]string{"write": o.WriteToken, "ai_read": o.ReadToken} {
		if key != "" {
			a.bootstrap[digest(key)] = principal{ID: "env_" + kind, Type: kind, TenantID: "tenant_default", Rate: 6000}
		}
	}
	o.AdminPassword, o.ViewerPassword, o.ReadToken, o.WriteToken = "", "", "", ""
	a.options = o
	if err := a.loadSessions(); err != nil {
		slog.Warn("earlier sessions not restored", "error", err)
	}
	if err := a.loadGoodKeys(); err != nil {
		slog.Warn("keys in use not read", "error", err)
	}
	return a
}

type principal struct {
	Zone                                        *time.Location
	Browser                                     bool
	ID, Type, IP, CSRF, SourceID, Env, TenantID string
	Services                                    []string
	Since                                       time.Time
	Rate                                        int
	PlatformAdmin                               bool
}

func (p principal) allows(service string) bool {
	return len(p.Services) == 0 || slices.Contains(p.Services, service)
}

type session struct {
	role, csrf   string
	tenant       string
	subject      string
	platform     bool
	issued, used time.Time
	saved        time.Time // used, as last written to the catalog
	device, ip   string    // what signed in, shown to the account itself
}

func (s session) expired(now time.Time) bool {
	return now.Sub(s.used) >= idleLifetime || now.Sub(s.issued) >= sessionLifetime
}

type principalKey struct{}

func identity(ctx context.Context) principal {
	p, _ := ctx.Value(principalKey{}).(principal)
	return p
}
func asPrincipal(ctx context.Context, p principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func (a *application) requireActiveTenant(p principal) error {
	if p.TenantID == "" || p.PlatformAdmin {
		return nil
	}
	var status string
	if err := a.catalog.QueryRow("SELECT status FROM tenants WHERE id=?", p.TenantID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return failure(403, "TENANT_NOT_FOUND", "Tenant is unavailable", "Choose an active tenant.")
		}
		return err
	}
	if status == "closing" || status == "closed" {
		return failure(403, "ORGANISATION_CLOSED", "This organisation has been closed", "An owner can undo this within the grace period.")
	}
	if status != "active" {
		return failure(403, "TENANT_SUSPENDED", "Tenant is suspended", "Contact a tenant administrator.")
	}
	return nil
}
func randomText(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func newID(prefix string) string { return prefix + "_" + randomText(12) }
func ipOf(remote string) string {
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}
	return remote
}
func validName(s string, n int) bool {
	return s != "" && s == strings.TrimSpace(s) && len(s) <= n && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n\t")
}

type quota struct {
	l    *rate.Limiter
	last time.Time
	rpm  int
}
type quotas struct {
	mu      sync.Mutex
	entries map[string]*quota
}

const maxQuotas = 8192

// dropOldest makes room by forgetting the least recently used of a few entries.
// Refusing instead would let whoever fills the table turn everyone else away.
func (q *quotas) dropOldest() {
	var oldest string
	var last time.Time
	seen := 0
	for id, entry := range q.entries { // starts at a random place
		if seen == 0 || entry.last.Before(last) {
			oldest, last = id, entry.last
		}
		if seen++; seen == 16 {
			break
		}
	}
	delete(q.entries, oldest)
}

// visitor names the network a caller comes from. One IPv6 customer holds at
// least a /64, so its addresses count as one.
func visitor(remote string) string {
	host := ipOf(remote)
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if ip = ip.Unmap().WithZone(""); ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

func (q *quotas) check(id string, rpm int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.entries == nil {
		q.entries = map[string]*quota{}
	}
	now := time.Now()
	current := q.entries[id]
	if current == nil || current.rpm != rpm {
		if current == nil && len(q.entries) >= maxQuotas {
			q.dropOldest()
		}
		current = &quota{l: rate.NewLimiter(rate.Limit(rpm)/60, min(500, rpm)), rpm: rpm}
		q.entries[id] = current
	}
	current.last = now
	if current.l.AllowN(now, 1) {
		return nil
	}
	// An early retry must not consume a future token. Report the time
	// until the bucket can admit the next request, rounded up in seconds.
	wait := (1 - current.l.TokensAt(now)) * 60 / float64(rpm)
	return &quotaError{limited(), max(1, int(math.Ceil(wait)))}
}

type quotaError struct {
	error
	seconds int
}

func (q *quotaError) Unwrap() error { return q.error }

type apiError struct {
	status int
	body   problem
}

func (e *apiError) Error() string { return e.body.Code + ": " + e.body.Message }
func failure(status int, code, message, hint string) error {
	return &apiError{status, problem{code, message, hint}}
}

// validTitle is for names people write, so it counts characters: a Chinese one
// takes three bytes.
func validTitle(s string, n int) bool {
	return validName(s, 4*n) && utf8.RuneCountInString(s) <= n
}

func badTitle(n int) error {
	return failure(422, "INVALID_NAME", fmt.Sprintf("Enter a name of 1 to %d characters on one line", n), "Shorten the name or fill it in.")
}

func invalid(message string) error {
	return failure(422, "VALIDATION", message, "Check the supplied fields and retry.")
}
func missing() error {
	return failure(404, "NOT_FOUND", "The requested item does not exist", "Refresh the list.")
}
func limited() error {
	return failure(429, "RATE_LIMIT", "Too many requests", "Retry after the indicated delay.")
}
func forbidden() error { return failure(403, "FORBIDDEN", "Access denied", "Check the role or scope.") }
func writeFailure(w http.ResponseWriter, err error) {
	var e *apiError
	if errors.Is(err, sql.ErrNoRows) {
		err = missing()
	}
	if !errors.As(err, &e) {
		slog.Error("request failed", "error", err)
		send(w, 500, internalError)
		return
	}
	if e.status == 429 {
		seconds := 1
		var q *quotaError
		if errors.As(err, &q) {
			seconds = q.seconds
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	send(w, e.status, e.body)
}

func bodyJSON(r *http.Request, dest any) error {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		return failure(415, "CONTENT_TYPE", "Expected application/json", "Send a JSON request.")
	}
	return decodeRequest(r.Body, dest)
}

func decodeRequest(body io.Reader, dest any) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			return failure(413, "TOO_LARGE", "Request too large", "Reduce the request size.")
		}
		return failure(400, "INVALID_REQUEST", "Could not read the request", "Retry the request.")
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
		return failure(400, "INVALID_REQUEST", "Expected a UTF-8 JSON object", "Send one JSON object.")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return failure(400, "INVALID_REQUEST", "Invalid request body", "Send a single JSON object with supported fields.")
	}
	if dec.Decode(new(any)) != io.EOF {
		return invalid("Expected one JSON object")
	}
	return nil
}

// endSessions signs a member out, so a changed or removed role takes effect at once.
func (a *application) endSessions(tenant, subject string) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	for key, s := range a.sessions {
		if s.subject == subject && tenantOrDefault(s.tenant) == tenantOrDefault(tenant) {
			a.dropSession(key)
		}
	}
}

func (a *application) sessionInfo(p principal) map[string]any {
	// An account with no organisation yet has no role and no tenant.
	tenant := p.TenantID
	if tenant == "" && p.Type != "" {
		tenant = "tenant_default"
	}
	email, err := a.accountEmail(p.ID)
	if err != nil {
		slog.Warn("account email not read", "error", err)
	}
	status, err := a.organisationStatus(tenant)
	if err != nil {
		slog.Warn("organisation status not read", "error", err)
	}
	return map[string]any{"organisation_status": status, "role": p.Type, "tenant_id": tenant, "email": email, "csrf": p.CSRF, "project": a.options.Project, "environment": a.options.Environment, "public_url": a.options.PublicURL, "contact": a.options.Contact, "local_model": a.options.Assistant.Model != "", "platform_admin": p.PlatformAdmin, "can": append([]capability{}, p.capabilities()...)}
}
func (a *application) cookie(r *http.Request, id string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: sessionCookie, Value: id, Path: "/api/v1/", HttpOnly: true, Secure: a.options.SecureCookies || r.TLS != nil, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

func (a *application) login(w http.ResponseWriter, r *http.Request) (any, error) {
	ip := ipOf(r.RemoteAddr)
	if err := a.visitors.check("login:"+visitor(r.RemoteAddr), 12); err != nil {
		return nil, err
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	want, ok := a.passwords[in.Username]
	if !ok || subtle.ConstantTimeCompare([]byte(want), []byte(digest(in.Password))) != 1 {
		return nil, failure(401, "INVALID_LOGIN", "Incorrect username or password", "Check your local account settings.")
	}
	now := time.Now()
	if in.Username == "admin" && a.options.AdminTOTP != nil {
		// Shared by all addresses: the password is known at this point.
		if err := a.adminCodes.check("admin", 10); err != nil {
			return nil, err
		}
		if !a.adminCode(in.Code, now) {
			slog.Warn("administrator password accepted but sign-in code refused", "ip", ip)
			if err := logAction(a.catalog, principal{ID: "admin", TenantID: "tenant_default", IP: ip}, "login_code_refused", "admin", "Correct password, wrong or missing code"); err != nil {
				return nil, err
			}
			return nil, failure(401, "INVALID_LOGIN", "Incorrect username or password", "Check your local account settings.")
		}
	}
	sid := randomText(32)
	p := principal{ID: in.Username, Type: in.Username, TenantID: "tenant_default", CSRF: randomText(32), IP: ip, PlatformAdmin: in.Username == "admin"}
	if err := logAction(a.catalog, p, "login", p.ID, "Signed in"); err != nil {
		return nil, err
	}
	if err := a.openSession(w, r, sid, p, now); err != nil {
		return nil, err
	}
	return a.sessionInfo(p), nil
}

func (a *application) openSession(w http.ResponseWriter, r *http.Request, sid string, p principal, now time.Time) error {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	for key, s := range a.sessions {
		if s.expired(now) {
			a.dropSession(key)
		}
	}
	// One account must not fill the table and lock everyone else out.
	if !localAccount(p) {
		if err := a.refuseBanned(p.ID); err != nil {
			return err
		}
		a.trimSessions(p.ID, maxSessionsPerAccount-1)
	}
	if previous, err := r.Cookie(sessionCookie); err == nil {
		a.dropSession(digest(previous.Value))
	}
	if len(a.sessions) >= maxSessions && !a.makeRoom() {
		return limited()
	}
	created := &session{subject: p.ID, role: p.Type, tenant: p.TenantID, platform: p.PlatformAdmin, csrf: p.CSRF, issued: now, used: now, device: deviceName(r), ip: ipOf(r.RemoteAddr)}
	a.sessions[digest(sid)] = created
	a.saveSession(digest(sid), created)
	http.SetCookie(w, a.cookie(r, sid, int(sessionLifetime.Seconds())))
	return nil
}

func (a *application) logout(w http.ResponseWriter, r *http.Request) (any, error) {
	c, _ := r.Cookie(sessionCookie)
	a.sessionMu.Lock()
	a.dropSession(digest(c.Value))
	a.sessionMu.Unlock()
	http.SetCookie(w, a.cookie(r, "", -1))
	p := identity(r.Context())
	out := map[string]any{"ok": true}
	// Signing out here alone would leave the provider signed in.
	if !localAccount(p) && a.options.OIDC.LogoutURL != "" {
		out["redirect"] = a.options.OIDC.LogoutURL
	}
	return out, logAction(a.catalog, p, "logout", "session", "Signed out")
}

func (a *application) checkSession(r *http.Request, need capability) (principal, error) {
	errLogin := failure(401, "LOGIN_REQUIRED", "Session expired", "Sign in again.")
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return principal{}, errLogin
	}
	key := digest(c.Value)
	now := time.Now()
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	sess := a.sessions[key]
	// Anyone can send an unknown cookie, so that must not reach the catalog.
	if sess == nil {
		return principal{}, errLogin
	}
	if sess.expired(now) {
		a.dropSession(key)
		return principal{}, errLogin
	}
	if !(principal{Type: sess.role, PlatformAdmin: sess.platform}).can(need) {
		return principal{}, forbidden()
	}
	if r.Method != "GET" && r.Method != "HEAD" && subtle.ConstantTimeCompare([]byte(sess.csrf), []byte(r.Header.Get("X-Cairn-CSRF"))) != 1 {
		return principal{}, failure(403, "CSRF", "Request verification failed", "Reload the console before retrying.")
	}
	if err := a.limiters.check("web:"+key, 300); err != nil {
		return principal{}, err
	}
	sess.used = now
	if now.Sub(sess.saved) >= sessionWrite {
		a.saveSession(key, sess)
	}
	tenant := sess.tenant
	if tenant == "" && sess.role != "" {
		tenant = "tenant_default"
	}
	p := principal{ID: cmp.Or(sess.subject, sess.role), Type: sess.role, TenantID: tenant, IP: ipOf(r.RemoteAddr), CSRF: sess.csrf, PlatformAdmin: sess.platform}
	// Signing out or moving elsewhere must work when the organisation is suspended.
	if need != capAccount {
		// So must taking the data out and closing it.
		if err := a.requireActiveTenant(p); err != nil && !(need == capOrgClose && isSuspended(err)) {
			return principal{}, err
		}
	}
	return p, nil
}

type endpoint func(http.ResponseWriter, *http.Request) (any, error)

func (a *application) api(mux *http.ServeMux, pattern string, need capability, handler endpoint) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if pattern != "POST /api/v1/login" && pattern != "GET /api/v1/login/oidc" && pattern != "GET /api/v1/login/oidc/callback" && pattern != "GET /api/v1/login/options" {
			p, err := a.checkSession(r, need)
			if err != nil {
				writeFailure(w, err)
				return
			}
			r = r.WithContext(asPrincipal(r.Context(), p))
		}
		out, err := handler(w, r)
		if err != nil {
			writeFailure(w, err)
			return
		}
		if out != nil {
			send(w, 200, out)
		}
	})
}

func (a *application) verify(token, kind, ip string) (principal, error) {
	return a.verifyRequest(token, kind, ip, nil)
}

func (a *application) verifyRequest(token, kind, ip string, request *http.Request) (principal, error) {
	denied := failure(401, "UNAUTHORIZED", "Invalid or expired token", "Use a Bearer token for this endpoint.")
	if token == "" || len(token) > 512 {
		return principal{}, denied
	}
	hash := digest(token)
	// A refusal is only repeated for the same use: another website, for example,
	// must not get the answer meant for one the key allows.
	held := hash + kind
	if request != nil {
		held += strconv.FormatBool(browserEndpoint(request)) + strings.Join(request.Header.Values("Origin"), "\n")
	}
	p, bootstrap := a.bootstrap[hash]
	if !bootstrap {
		now, stranger := time.Now(), "key:"+visitor(ip)
		known, unusable, pause := a.keyGuard.before(hash, held, now)
		if unusable {
			return principal{}, denied
		}
		if pause != nil {
			a.stats.throttled.Add(1)
			pause.p.IP = ip
			return pause.p, pause.err
		}
		if !known {
			if err := a.visitors.spent(stranger); err != nil {
				a.stats.throttled.Add(1)
				return principal{}, err
			}
		}
		k, err := a.keyBy("hash", hash)
		if errors.Is(err, sql.ErrNoRows) {
			a.keyGuard.failed(hash, now)
			_ = a.visitors.check(stranger, badKeysPerMinute)
			return principal{}, denied
		}
		if err != nil {
			return principal{}, err
		}
		if status := k.Status; status != "active" && status != "grace" {
			a.keyGuard.failed(hash, now)
			return principal{}, denied
		}
		p = principal{ID: k.ID, Type: k.Type, TenantID: k.TenantID, SourceID: k.SourceID, Services: k.Services, Rate: k.Rate}
		if len(k.Origins) > 0 {
			if request == nil || !browserEndpoint(request) || len(request.Header.Values("Origin")) != 1 || !slices.Contains(k.Origins, request.Header.Get("Origin")) {
				return principal{}, forbidden()
			}
			p.Browser = true
		}
		if k.Since != nil {
			p.Since = *k.Since
		}
		if k.SinceDays > 0 {
			cutoff := time.Now().UTC().AddDate(0, 0, -k.SinceDays)
			if cutoff.After(p.Since) {
				p.Since = cutoff
			}
		}
		if p.SourceID != "" {
			var tz string
			if err = a.catalog.QueryRow("SELECT env,timezone FROM sources WHERE id=? AND tenant_id=?", p.SourceID, p.TenantID).Scan(&p.Env, &tz); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return principal{}, denied
				}
				return principal{}, err
			}
			if p.Zone, err = location(tz); err != nil {
				return principal{}, err
			}
		}
	}
	if p.Type != kind && !(kind == "query" && (p.Type == "ai_read" || p.Type == "human_read")) {
		return principal{}, denied
	}
	if !p.Browser && request != nil && crossOrigin.Check(request) != nil {
		return principal{}, forbidden()
	}
	p.IP = ip
	if err := a.checkKeyRate(p); err != nil {
		a.stats.throttled.Add(1)
		if !bootstrap {
			a.keyGuard.pause(held, p, err, time.Now())
		}
		// Origin and token are already verified. The browser needs the
		// response headers to honor the exact retry delay.
		return p, err
	}
	// After the limit: collectors of a suspended organisation keep trying.
	if err := a.requireActiveTenant(p); err != nil {
		return principal{}, err
	}
	if !bootstrap {
		now := time.Now().UnixMilli()
		err := inTx(a.catalog, func(tx *sql.Tx) error {
			res, err := tx.Exec(`UPDATE api_keys SET last_used_at=?,last_ip=? WHERE id=? AND tenant_id=? AND revoked_at=0 AND (grace_until=0 OR grace_until>?) AND (expires_at=0 OR expires_at>?)`, now, ip, p.ID, p.TenantID, now, now)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return denied
			}
			return countCall(tx, p, ip, time.UnixMilli(now))
		})
		if err != nil {
			return principal{}, err
		}
		a.keyGuard.worked(hash)
	}
	return p, nil
}

func countCall(tx *sql.Tx, p principal, ip string, now time.Time) error {
	_, err := tx.Exec(`INSERT INTO key_usage(key_id,tenant_id,minute,source_ip,calls) VALUES(?,?,?,?,1)
	   ON CONFLICT(key_id,tenant_id,minute,source_ip) DO UPDATE SET calls=calls+1`, p.ID, p.TenantID, now.UnixMilli()/60000, ip)
	return err
}

func (a *application) authorize(kind string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if len(r.Header.Values("Authorization")) != 1 || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			token = ""
		}
		p, err := a.verifyRequest(token, kind, ipOf(r.RemoteAddr), r)
		if err != nil {
			if p.Browser {
				allowOrigin(w, r)
			}
			var auth *apiError
			if errors.As(err, &auth) && auth.status == 401 {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeFailure(w, err)
			return
		}
		if p.Browser {
			allowOrigin(w, r)
			if r.URL.RawQuery != "" || r.Header.Get("Content-Encoding") != "" {
				writeFailure(w, invalid("Browser requests cannot set query parameters or content encoding"))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, browserBytes)
		}
		h.ServeHTTP(w, r.WithContext(asPrincipal(r.Context(), p)))
	})
}

func logAction(db executor, p principal, action, obj, detail string) error {
	if p.ID == "" {
		p.ID = "system"
	}
	tenant := p.TenantID
	if tenant == "" {
		tenant = "tenant_default"
	}
	_, err := db.Exec("INSERT INTO audit_log(tenant_id,ts,actor,action,object,detail,source_ip) VALUES(?,?,?,?,?,?,?)", tenant, time.Now().UnixMilli(), p.ID, action, obj, detail, p.IP)
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// platformOnly limits an endpoint to the operator of this instance, not tenant administrators.
func platformOnly(next endpoint) endpoint {
	return func(w http.ResponseWriter, r *http.Request) (any, error) {
		if !identity(r.Context()).PlatformAdmin {
			return nil, failure(403, "FORBIDDEN", "Platform administrator required", "Ask the operator of this Cairn instance.")
		}
		return next(w, r)
	}
}

// managedTenant is the tenant a request is about: the caller's own, or, for the
// platform administrator only, the one named by the tenant query parameter.
func (a *application) managedTenant(r *http.Request) (string, error) {
	p := identity(r.Context())
	name := r.URL.Query().Get("tenant")
	if name == "" || name == tenantOrDefault(p.TenantID) {
		return tenantOrDefault(p.TenantID), nil
	}
	if !p.PlatformAdmin {
		return "", failure(403, "FORBIDDEN", "Platform administrator required", "Ask the operator of this Cairn instance.")
	}
	var id string
	err := a.catalog.QueryRow("SELECT id FROM tenants WHERE id=?", name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", failure(404, "TENANT_NOT_FOUND", "Tenant not found", "Check the tenant ID.")
	}
	return id, err
}
