package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

type sourceSpec struct {
	Origin   string `json:"origin,omitempty"`
	Name     string `json:"name"`
	Scenario string `json:"scenario"`
	Service  string `json:"service"`
	Env      string `json:"env"`
	Timezone string `json:"timezone"`
}
type source struct {
	sourceSpec
	ID          string     `json:"id"`
	Token       string     `json:"token_id"`
	Created     time.Time  `json:"created_at"`
	Seen        *time.Time `json:"last_seen_at"`
	Count       int64      `json:"per24h"`
	Failed      int64      `json:"failed24h"`
	FailureRate float64    `json:"parse_fail"`
	Status      string     `json:"status"`
	TokenStatus string     `json:"token_status"`
}

var safeIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$`)

func conflict(err error, noun string) error {
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
		return failure(409, "ALREADY_EXISTS", noun+" already exists", "Choose a different name.")
	}
	return err
}

func (a *application) createSource(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in sourceSpec
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	if _, err := location(in.Timezone); err != nil {
		return nil, err
	}
	if !validTitle(in.Name, 90) {
		return nil, badTitle(90)
	}
	if !safeIdentifier.MatchString(in.Service) || !safeIdentifier.MatchString(in.Env) {
		return nil, invalid("Use letters, digits, dot, dash or underscore for service and environment")
	}
	if !slices.Contains([]string{"http", "server", "docker", "k8s", "otel", "loki", "bulk", "syslog", "file", "cloudwatch", "worker", "browser"}, in.Scenario) {
		return nil, invalid("Choose a supported source scenario")
	}
	var origins []string
	if in.Scenario == "browser" {
		if !validOrigin(in.Origin) {
			return nil, invalid("Use one HTTPS origin for browser events")
		}
		origins = []string{in.Origin}
	} else if in.Origin != "" {
		return nil, invalid("Origins only apply to browser sources")
	}
	src := source{sourceSpec: in, ID: newID("src"), Created: time.Now().UTC(), Status: "silent", TokenStatus: "active"}
	var token string
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		if err := roomFor(tx, identity(r.Context()).TenantID, "SELECT count(*) FROM sources WHERE tenant_id=?", maxSources, "SOURCE_LIMIT", "sources"); err != nil {
			return err
		}
		k, secret, err := issueKey(tx, keySpec{Name: src.Name + " write", Type: "write", Services: []string{in.Service}, Origins: origins, TenantID: identity(r.Context()).TenantID, Creator: identity(r.Context()).ID}, src.ID, "")
		if err != nil {
			return err
		}
		src.Token = k.ID
		token = secret
		if _, err = tx.Exec("INSERT INTO sources(id,tenant_id,name,scenario,service,env,token_id,created_at,timezone) VALUES(?,?,?,?,?,?,?,?,?)", src.ID, identity(r.Context()).TenantID, in.Name, in.Scenario, in.Service, in.Env, k.ID, src.Created.UnixMilli(), in.Timezone); err != nil {
			return conflict(err, "Source")
		}
		p := identity(r.Context())
		if err = logAction(tx, p, "key_create", k.ID, "Source "+src.ID); err != nil {
			return err
		}
		return logAction(tx, p, "source_create", src.ID, src.Name+" · "+in.Service+" · "+in.Timezone)
	})
	return map[string]any{"source": src, "token": token}, err
}

func (a *application) sourceZone(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Previous string `json:"previous"`
		Timezone string `json:"timezone"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.Previous == "" || in.Timezone == "" {
		return nil, invalid("Specify the previous and new timezone")
	}
	if _, err := location(in.Timezone); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	tenant := identity(r.Context()).TenantID
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE sources SET timezone=? WHERE id=? AND tenant_id=? AND timezone=?", in.Timezone, id, tenant, in.Previous)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return failure(409, "SOURCE_CHANGED", "The source has changed", "Refresh the list before editing.")
		}
		return logAction(tx, identity(r.Context()), "source_timezone", id, in.Previous+" → "+in.Timezone)
	})
	return map[string]string{"timezone": in.Timezone}, err
}

// A revoked token must stay revoked. Recreate only the current source's
// write grant, with the same origin, service and quota, in one transaction.
func (a *application) reissueSource(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	tenant := identity(r.Context()).TenantID
	var out any
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var token, service, scenario string
		if err := tx.QueryRow("SELECT token_id,service,scenario FROM sources WHERE id=? AND tenant_id=?", id, tenant).Scan(&token, &service, &scenario); err != nil {
			return err
		}
		old, err := scanKey(tx.QueryRow("SELECT "+keyFields+" FROM api_keys WHERE id=? AND tenant_id=?", token, tenant))
		if err != nil {
			return err
		}
		if old.SourceID != id || old.Type != "write" || !slices.Equal(old.Services, []string{service}) || (scenario == "browser") != (len(old.Origins) > 0) {
			return forbidden()
		}
		if old.Status != "revoked" && old.Status != "expired" {
			return failure(409, "KEY_ACTIVE", "This source already has an active token", "Rotate the active token from Keys.")
		}
		old.Expires, old.Creator = nil, identity(r.Context()).ID
		newKey, secret, err := issueKey(tx, old.keySpec, id, old.ID)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE sources SET token_id=? WHERE id=? AND tenant_id=?", newKey.ID, id, tenant); err != nil {
			return err
		}
		out = map[string]any{"key": newKey, "secret": secret}
		return logAction(tx, identity(r.Context()), "key_create", newKey.ID, "Reconnected "+id+" after "+old.ID)
	})
	return out, err
}

func (a *application) deleteSource(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	p := identity(r.Context())
	tenant := p.TenantID
	return map[string]bool{"removed": true}, inTx(a.catalog, func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM sources WHERE id=? AND tenant_id=?", id, tenant)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return missing()
		}
		rows, err := tx.Query("SELECT id FROM api_keys WHERE source_id=? AND tenant_id=? AND revoked_at=0", id, tenant)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var key string
			if err = rows.Scan(&key); err != nil {
				return err
			}
			ids = append(ids, key)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if _, err = tx.Exec("UPDATE api_keys SET revoked_at=? WHERE source_id=? AND tenant_id=? AND revoked_at=0", time.Now().UnixMilli(), id, tenant); err != nil {
			return err
		}
		for _, key := range ids {
			if err = logAction(tx, p, "key_revoke", key, "Source removed"); err != nil {
				return err
			}
		}
		if _, err = tx.Exec("UPDATE parsers SET active_version=0 WHERE source_id=? AND tenant_id=?", id, tenant); err != nil {
			return err
		}
		return logAction(tx, p, "source_delete", id, "Removed source and revoked all bound keys")
	})
}

func (a *application) sourcePage(tenant string, limit, offset int) ([]source, error) {
	rows, err := a.catalog.Query(`SELECT s.id,s.name,s.scenario,s.service,s.env,s.token_id,s.created_at,s.last_seen_at,COALESCE(sum(t.accepted),0),COALESCE(sum(t.failed),0),
 s.timezone,CASE WHEN k.id IS NULL OR k.revoked_at!=0 THEN 'revoked' WHEN k.expires_at>0 AND k.expires_at<=? THEN 'expired' ELSE 'active' END,
 coalesce(json_extract(k.origins,'$[0]'),'')
 FROM sources s LEFT JOIN api_keys k ON k.id=s.token_id AND k.tenant_id=s.tenant_id LEFT JOIN traffic t ON t.source_id=s.id AND t.tenant_id=s.tenant_id AND t.minute>?
 WHERE s.tenant_id=? GROUP BY s.id ORDER BY s.created_at DESC,s.id LIMIT ? OFFSET ?`, time.Now().UnixMilli(), time.Now().Unix()/60-1440, tenant, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []source{}
	for rows.Next() {
		var src source
		var created, seen int64
		if err = rows.Scan(&src.ID, &src.Name, &src.Scenario, &src.Service, &src.Env, &src.Token, &created, &seen, &src.Count, &src.Failed, &src.Timezone, &src.TokenStatus, &src.Origin); err != nil {
			return nil, err
		}
		src.Created = time.UnixMilli(created).UTC()
		src.Seen = timestamp(seen)
		if src.Count > 0 {
			src.FailureRate = float64(src.Failed) / float64(src.Count)
		}
		src.Status = "ok"
		if src.Seen == nil || time.Since(*src.Seen) > 15*time.Minute {
			src.Status = "silent"
		} else if src.FailureRate > 0.01 {
			src.Status = "warning"
		}
		items = append(items, src)
	}
	return items, rows.Err()
}

func (a *application) sources(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	items, err := a.sourcePage(identity(r.Context()).TenantID, limit+1, offset)
	return page(items, limit, offset), err
}

func (a *application) firstLog(_ http.ResponseWriter, r *http.Request) (any, error) {
	var first int64
	var logID, service string
	if err := a.catalog.QueryRow("SELECT first_at, first_log,service FROM sources WHERE id=? AND tenant_id=?", r.PathValue("id"), identity(r.Context()).TenantID).Scan(&first, &logID, &service); err != nil {
		return nil, err
	}
	result := map[string]any{"received": first > 0, "received_at": timestamp(first)}
	if logID != "" {
		p := identity(r.Context())
		p.Services = []string{service}
		data, issue := a.run(asPrincipal(r.Context(), p), "console", payloadInput{ID: logID})
		if issue == nil {
			payload := data.(map[string]string)
			var attrs map[string]any
			if json.Unmarshal([]byte(payload["attributes"]), &attrs) == nil && attrs["cairn.source_id"] == r.PathValue("id") {
				result["sample"] = map[string]string{"log_id": logID, "message": preview(payload["message"], 1024), "service": service, "timestamp": payload["timestamp"]}
			}
		}
	}
	return result, nil
}
