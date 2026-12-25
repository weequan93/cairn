package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type keySpec struct {
	Origins   []string   `json:"origins,omitempty"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Services  []string   `json:"services"`
	Since     *time.Time `json:"since,omitempty"`
	SinceDays int        `json:"since_days"`
	Rate      int        `json:"rate_limit"`
	Expires   *time.Time `json:"expires_at,omitempty"`
	TenantID  string     `json:"-"`
	Creator   string     `json:"-"`
}

type apiKey struct {
	keySpec
	ID          string     `json:"id"`
	TenantID    string     `json:"tenant_id"`
	Prefix      string     `json:"prefix"`
	Last4       string     `json:"last4"`
	SourceID    string     `json:"source_id,omitempty"`
	RotatedFrom string     `json:"rotated_from,omitempty"`
	Created     time.Time  `json:"created_at"`
	LastUsed    *time.Time `json:"last_used_at,omitempty"`
	Grace       *time.Time `json:"grace_until,omitempty"`
	LastIP      string     `json:"last_ip"`
	Uses        int64      `json:"uses24h"`
	Status      string     `json:"status"`
	// Who last saw the secret: the person who created or rotated the key.
	// Empty for keys older than this record. Gone means no longer a member.
	CreatedBy   string `json:"created_by,omitempty"`
	CreatorMail string `json:"created_by_email,omitempty"`
	CreatorGone bool   `json:"created_by_gone,omitempty"`
}

func timestamp(ms int64) *time.Time {
	if ms == 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}
func millis(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

func (in *keySpec) validate() error {
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name, 100) {
		return invalid("Enter a key name of up to 100 bytes")
	}
	if in.Type != "write" && in.Type != "ai_read" && in.Type != "human_read" {
		return invalid("Choose write, ai_read or human_read")
	}
	if in.Type == "write" && (in.Since != nil || in.SinceDays != 0) {
		return invalid("Read windows only apply to read keys")
	}
	if in.SinceDays < 0 || in.SinceDays > 36500 {
		return invalid("Invalid read window")
	}
	if in.Since != nil {
		if in.Since.UnixMilli() <= 0 {
			return invalid("The earliest timestamp must be after 1970")
		}
		utc := in.Since.UTC().Add(time.Millisecond - time.Nanosecond).Truncate(time.Millisecond)
		in.Since = &utc
	}
	if in.Expires != nil && (!in.Expires.After(time.Now()) || in.Since != nil && !in.Expires.After(*in.Since)) {
		return invalid("Choose a future expiration after the start of the read window")
	}
	if in.Rate == 0 {
		in.Rate = 60
		if in.Type == "write" && len(in.Origins) == 0 {
			in.Rate = 1000
		}
	}
	if in.Rate < 1 || in.Rate > 1000000 {
		return invalid("Use a rate between 1 and 1000000 requests per minute")
	}
	if len(in.Services) > 128 {
		return invalid("Select at most 128 services")
	}
	if in.Services == nil {
		in.Services = []string{}
	}
	for _, v := range in.Services {
		if !validName(v, 128) {
			return invalid("Invalid service scope")
		}
	}
	slices.Sort(in.Services)
	in.Services = slices.Compact(in.Services)
	if len(in.Origins) > 0 {
		if in.Type != "write" || len(in.Services) != 1 || in.Rate > 120 || len(in.Origins) > 10 {
			return invalid("Browser keys require one write service, at most 10 exact origins and at most 120 requests per minute")
		}
		for _, origin := range in.Origins {
			if !validOrigin(origin) {
				return invalid("Use exact HTTPS origins or loopback HTTP origins without paths or wildcards")
			}
		}
		slices.Sort(in.Origins)
		in.Origins = slices.Compact(in.Origins)
	}
	return nil
}

const keyFields = `id,tenant_id,name,type,prefix,last4,services,since,since_days,rate_limit,created_at,expires_at,source_id,revoked_at,rotated_from,grace_until,last_used_at,last_ip,origins,
 COALESCE((SELECT SUM(calls) FROM key_usage WHERE key_id=api_keys.id AND minute>unixepoch()/60-1440),0),
 created_by,COALESCE((SELECT email FROM users WHERE subject=created_by),''),
 created_by<>'' AND NOT EXISTS(SELECT 1 FROM tenant_memberships m WHERE m.tenant_id=api_keys.tenant_id AND m.subject=created_by)`

type scanner interface{ Scan(...any) error }

func scanKey(row scanner) (apiKey, error) {
	var k apiKey
	var services, origins string
	var since, created, expires, revoked, grace, used int64
	if err := row.Scan(&k.ID, &k.TenantID, &k.Name, &k.Type, &k.Prefix, &k.Last4, &services, &since, &k.SinceDays, &k.Rate, &created, &expires, &k.SourceID, &revoked, &k.RotatedFrom, &grace, &used, &k.LastIP, &origins, &k.Uses, &k.CreatedBy, &k.CreatorMail, &k.CreatorGone); err != nil {
		return k, err
	}
	if err := json.Unmarshal([]byte(origins), &k.Origins); err != nil {
		return k, err
	}
	if err := json.Unmarshal([]byte(services), &k.Services); err != nil {
		return k, err
	}
	k.Created = time.UnixMilli(created).UTC()
	k.Expires = timestamp(expires)
	k.Since = timestamp(since)
	k.Grace = timestamp(grace)
	k.LastUsed = timestamp(used)
	now := time.Now().UnixMilli()
	switch {
	case revoked != 0:
		k.Status = "revoked"
	case expires != 0 && expires <= now || grace != 0 && grace <= now:
		k.Status = "expired"
	case grace > 0:
		k.Status = "grace"
	default:
		k.Status = "active"
	}
	return k, nil
}

func (a *application) keyBy(field, value string, tenant ...string) (apiKey, error) {
	if field != "id" && field != "hash" {
		return apiKey{}, errors.New("unsupported key lookup")
	}
	if field == "id" && len(tenant) > 0 && tenant[0] != "" {
		return scanKey(a.catalog.QueryRow("SELECT "+keyFields+" FROM api_keys WHERE "+field+"=? AND tenant_id=?", value, tenant[0]))
	}
	return scanKey(a.catalog.QueryRow("SELECT "+keyFields+" FROM api_keys WHERE "+field+"=?", value))
}

// What one customer organisation may hold. Each of these costs every request
// something, on storage that all organisations share.
const (
	maxParsers = 100
	// The oldest versions of a rule go, except the one in use.
	maxParserVersions = 50
	maxSources        = 200
	maxKeys           = 500
)

// roomFor refuses one more item than an organisation may have. The operator's
// own organisation, the only one of a self-hosted instance, has no limit.
func roomFor(tx *sql.Tx, tenant, count string, limit int, code, what string) error {
	if ownTenant(tenant) {
		return nil
	}
	var n int
	if err := tx.QueryRow(count, tenant).Scan(&n); err != nil {
		return err
	}
	if n >= limit {
		return failure(409, code, fmt.Sprintf("An organisation can have at most %d %s", limit, what), "Remove one that is no longer used first.")
	}
	return nil
}

func issueKey(tx *sql.Tx, in keySpec, source, old string) (apiKey, string, error) {
	if err := in.validate(); err != nil {
		return apiKey{}, "", err
	}
	if limit := rateLimit(in.TenantID); in.Rate > limit {
		if old == "" {
			return apiKey{}, "", invalid(fmt.Sprintf("Use a rate of at most %d requests per minute", limit))
		}
		in.Rate = limit // the key it replaces is from before this limit
	}
	prefix := "cairn_w_"
	if len(in.Origins) > 0 {
		prefix = "cairn_b_"
	} else if in.Type == "ai_read" {
		prefix = "cairn_r_"
	} else if in.Type == "human_read" {
		prefix = "cairn_h_"
	}
	secret := prefix + randomText(32)
	if in.TenantID == "" {
		in.TenantID = "tenant_default"
	}
	if err := roomFor(tx, in.TenantID, `SELECT count(*) FROM api_keys WHERE tenant_id=? AND revoked_at=0
 AND (expires_at=0 OR expires_at>unixepoch()*1000) AND (grace_until=0 OR grace_until>unixepoch()*1000)`, maxKeys, "KEY_LIMIT", "usable keys"); err != nil {
		return apiKey{}, "", err
	}
	k := apiKey{keySpec: in, ID: newID("key"), TenantID: in.TenantID, Prefix: secret[:12], Last4: secret[len(secret)-4:], SourceID: source, RotatedFrom: old, CreatedBy: in.Creator, Status: "active", Created: time.Now().UTC()}
	services, err := json.Marshal(k.Services)
	if err != nil {
		return apiKey{}, "", err
	}
	_, err = tx.Exec(`INSERT INTO api_keys(id,tenant_id,name,type,prefix,last4,hash,services,since,since_days,rate_limit,created_at,expires_at,source_id,rotated_from,origins,created_by)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, k.ID, k.TenantID, k.Name, k.Type, k.Prefix, k.Last4, digest(secret), string(services), millis(k.Since), k.SinceDays, k.Rate, k.Created.UnixMilli(), millis(k.Expires), source, old, asText(append([]string{}, k.Origins...)), in.Creator)
	return k, secret, err
}

func (a *application) createKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in keySpec
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if err := allowKey(identity(r.Context()), in.Type); err != nil {
		return nil, err
	}
	in.TenantID, in.Creator = identity(r.Context()).TenantID, identity(r.Context()).ID
	var out any
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		k, secret, err := issueKey(tx, in, "", "")
		if err != nil {
			return err
		}
		out = map[string]any{"key": k, "secret": secret}
		return logAction(tx, identity(r.Context()), "key_create", k.ID, k.Name+" · "+k.Type+" · "+strings.Join(k.Services, ", ")+" · "+strings.Join(k.Origins, ", "))
	})
	return out, err
}

func (a *application) rotateKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Grace   *int `json:"grace_hours"`
		Confirm bool `json:"confirm"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	hours := 24
	if in.Grace != nil {
		hours = *in.Grace
	}
	if !in.Confirm || hours < 0 || hours > 720 {
		return nil, invalid("Confirm rotation and choose 0 to 720 grace hours")
	}
	id := r.PathValue("id")
	tenant := identity(r.Context()).TenantID
	var out any
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		k, err := scanKey(tx.QueryRow("SELECT "+keyFields+" FROM api_keys WHERE id=? AND tenant_id=?", id, tenant))
		if err != nil {
			return err
		}
		if err := allowKey(identity(r.Context()), k.Type); err != nil {
			return err
		}
		if k.Status != "active" {
			return invalid("Only active keys can be rotated")
		}
		k.keySpec.TenantID, k.keySpec.Creator = k.TenantID, identity(r.Context()).ID
		replacement, secret, err := issueKey(tx, k.keySpec, k.SourceID, k.ID)
		if err != nil {
			return err
		}
		until := time.Now().UTC().Add(time.Duration(hours) * time.Hour)
		if k.Expires != nil && k.Expires.Before(until) {
			until = *k.Expires
		}
		if _, err = tx.Exec("UPDATE api_keys SET grace_until=? WHERE id=? AND tenant_id=?", until.UnixMilli(), id, tenant); err != nil {
			return err
		}
		if k.SourceID != "" {
			if _, err = tx.Exec("UPDATE sources SET token_id=? WHERE id=? AND tenant_id=?", replacement.ID, k.SourceID, tenant); err != nil {
				return err
			}
		}
		out = map[string]any{"key": replacement, "secret": secret, "grace_until": until}
		return logAction(tx, identity(r.Context()), "key_rotate", k.ID, fmt.Sprintf("Replacement %s, grace until %s", replacement.ID, until.Format(time.RFC3339)))
	})
	return out, err
}

func confirm(r *http.Request) error {
	var in struct {
		Confirm bool `json:"confirm"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return err
	}
	if !in.Confirm {
		return invalid("Explicit confirmation is required")
	}
	return nil
}

func (a *application) revokeKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	tenant := identity(r.Context()).TenantID
	return map[string]bool{"revoked": true}, inTx(a.catalog, func(tx *sql.Tx) error {
		var kind string
		if err := tx.QueryRow("SELECT type FROM api_keys WHERE id=? AND tenant_id=?", id, tenant).Scan(&kind); err != nil {
			return err
		}
		if err := allowKey(identity(r.Context()), kind); err != nil {
			return err
		}
		res, err := tx.Exec("UPDATE api_keys SET revoked_at=? WHERE id=? AND tenant_id=? AND revoked_at=0", time.Now().UnixMilli(), id, tenant)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return missing()
		}
		return logAction(tx, identity(r.Context()), "key_revoke", id, "Revoked")
	})
}

// allowKey reports whether p may see or change a key of this type. Query keys
// take data out of the console, so they need more than write keys do.
func allowKey(p principal, kind string) error {
	if (kind == "ai_read" || kind == "human_read") && !p.can(capReadKeys) {
		return forbidden()
	}
	return nil
}

func pagination(r *http.Request) (int, int, error) {
	q := r.URL.Query()
	limit, offset := 50, 0
	var err error
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 200 {
		return 0, 0, invalid("Choose a page size from 1 to 200")
	}
	if q.Get("cursor") != "" {
		offset, err = strconv.Atoi(q.Get("cursor"))
	}
	if err != nil || offset < 0 || offset > 100000000 {
		return 0, 0, invalid("Invalid cursor")
	}
	return limit, offset, nil
}

func page[T any](items []T, limit, offset int) map[string]any {
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = strconv.Itoa(offset + limit)
	}
	if items == nil {
		items = []T{}
	}
	return map[string]any{"items": items, "next_cursor": next}
}

func (a *application) keys(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	kind := r.URL.Query().Get("type")
	tenant := identity(r.Context()).TenantID
	rows, err := a.catalog.Query("SELECT "+keyFields+" FROM api_keys WHERE tenant_id=? AND (?='' OR type=?) AND (? OR type='write') ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?", tenant, kind, kind, identity(r.Context()).can(capReadKeys), limit+1, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []apiKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, k)
	}
	out := page(items, limit, offset)
	out["max_rate"] = rateLimit(tenant)
	return out, rows.Err()
}

func (a *application) keyUsage(_ http.ResponseWriter, r *http.Request) (any, error) {
	k, err := a.keyBy("id", r.PathValue("id"), identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	if err := allowKey(identity(r.Context()), k.Type); err != nil {
		return nil, err
	}
	rows, err := a.catalog.Query(`SELECT source_ip,SUM(calls),max(minute) FROM key_usage WHERE tenant_id=? AND key_id=? AND minute>? GROUP BY source_ip ORDER BY 2 DESC LIMIT 100`, identity(r.Context()).TenantID, k.ID, time.Now().Unix()/60-1440)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ips := []any{}
	for rows.Next() {
		var ip string
		var calls, minute int64
		if err = rows.Scan(&ip, &calls, &minute); err != nil {
			return nil, err
		}
		ips = append(ips, map[string]any{"ip": ip, "calls": calls, "last_used_at": time.Unix(minute*60, 0).UTC()})
	}
	return map[string]any{"key": k, "sources": ips}, rows.Err()
}

func (a *application) keyLimit(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Previous int `json:"previous"`
		Rate     int `json:"rate_limit"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.Rate < 1 || in.Rate > 1000000 || in.Previous <= 0 {
		return nil, invalid("Provide the current limit and a new rate from 1 to 1000000")
	}
	id := r.PathValue("id")
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		k, err := scanKey(tx.QueryRow("SELECT "+keyFields+" FROM api_keys WHERE id=? AND tenant_id=?", id, identity(r.Context()).TenantID))
		if err != nil {
			return err
		}
		if err := allowKey(identity(r.Context()), k.Type); err != nil {
			return err
		}
		if k.Status != "active" || k.Rate != in.Previous {
			return failure(409, "KEY_CHANGED", "The key or current limit changed", "Refresh the key and try again")
		}
		if limit := rateLimit(k.TenantID); in.Rate > limit {
			return invalid(fmt.Sprintf("Use a rate of at most %d requests per minute", limit))
		}
		if len(k.Origins) > 0 && in.Rate > 120 {
			return invalid("Browser keys allow at most 120 requests per minute")
		}
		if _, err = tx.Exec("UPDATE api_keys SET rate_limit=? WHERE id=? AND tenant_id=?", in.Rate, k.ID, identity(r.Context()).TenantID); err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "key_limit", id, fmt.Sprintf("%d to %d requests per minute", k.Rate, in.Rate))
	})
	return map[string]int{"rate_limit": in.Rate}, err
}
