package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type predicate struct {
	Field   string `json:"field"`
	Op      string `json:"op"`
	Value   string `json:"value"`
	From    string `json:"from"`
	To      string `json:"to"`
	Service string `json:"service,omitempty"`
}

type removalEstimate struct {
	selection  selection
	candidates []string
	Files      int    `json:"matched_files"`
	Bytes      int64  `json:"matched_bytes"`
	Rows       int    `json:"matched_rows"`
	Scanned    int64  `json:"scanned_bytes"`
	Indexed    bool   `json:"indexed"`
	Token      string `json:"estimate_token,omitempty"`
}

type deletion struct {
	ID        string     `json:"id"`
	Predicate predicate  `json:"predicate"`
	Status    string     `json:"status"`
	Actor     string     `json:"created_by"`
	ActorName string     `json:"created_by_email,omitempty"`
	Created   time.Time  `json:"created_at"`
	Hidden    *time.Time `json:"hidden_at"`
	Completed *time.Time `json:"completed_at"`
	Files     int        `json:"matched_files"`
	Bytes     int64      `json:"matched_bytes"`
	Rows      int        `json:"matched_rows"`
}

// A confirmation covers the precise predicate and impact shown by the
// preview, the operator and the current session. Recompute it on submission.
func (a *application) consent(p principal, action string, details ...any) string {
	mac := hmac.New(sha256.New, a.confirmKey)
	enc := json.NewEncoder(mac)
	enc.Encode([]string{p.ID, p.CSRF, action})
	for _, v := range details {
		enc.Encode(v)
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func needPreview() error {
	return failure(409, "ESTIMATE_CHANGED", "The selection or its impact changed", "Preview again and confirm the new impact.")
}

// Match literal attribute names first (including dotted OTel keys), then a
// nested path. Preserve numeric text instead of converting IDs to floats.
func attribute(raw, key string) (string, bool) {
	var attrs map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&attrs) != nil {
		return "", false
	}
	v, ok := pathValue(attrs, key)
	return asText(v), ok
}

func eventField(e event, field string) (string, bool) {
	switch field {
	case "log_id":
		return e.ID, true
	case "service":
		return e.Service, true
	case "trace_id":
		return e.Trace, true
	case "level":
		return e.Level, true
	case "message":
		return e.Message, true
	default:
		return attribute(e.Attributes, strings.TrimPrefix(field, "attributes."))
	}
}

func (s *store) estimateRemoval(ctx context.Context, p predicate) (removalEstimate, map[string][]string, error) {
	var result removalEstimate
	if p.Op != "=" || !validName(p.Field, 256) || p.Field == "attributes." || len(p.Value) == 0 || len(p.Value) > 4096 {
		return result, nil, invalid("Supply an exact non-empty field value and the = operator")
	}
	w := window{p.From, p.To}
	sel := selection{window: &w, service: p.Service, tenant: tenantOrDefault(identity(ctx).TenantID)}
	switch p.Field {
	case "service":
		if sel.service != "" && sel.service != p.Value {
			return result, nil, invalid("Conflicting service filters")
		}
		sel.service = p.Value
		result.Indexed = true
	case "log_id":
		sel.logID = p.Value
		result.Indexed = true
	case "attributes.user_id", "user_id":
		sel.userID = p.Value
		result.Indexed = true
	case "trace_id":
		sel.trace = p.Value
		result.Indexed = true
	case "message":
		sel.keyword = p.Value
		result.Indexed = len(p.Value) >= 3
	}
	sc, issue := s.snapshot(sel)
	if issue != nil {
		return result, nil, &apiError{422, *issue}
	}
	result.selection = sel
	result.candidates = sc.paths
	for _, part := range sc.files {
		result.Scanned += part.projectionBytes(nil) + part.payloadBytes()
	}
	if result.Scanned > 256<<20 || len(sc.files) > 8192 {
		return result, nil, failure(422, "SCAN_BUDGET_EXCEEDED", fmt.Sprintf("Estimated %d bytes across %d files", result.Scanned, len(sc.files)), "Split the request by service or time range.")
	}
	found := map[string][]string{}
	for _, part := range sc.files {
		err := s.eachEvent(ctx, part, !result.Indexed || p.Field == "message" || sel.userID != "", func(e event) error {
			if e.Timestamp.Before(sc.from) || !e.Timestamp.Before(sc.to) {
				return nil
			}
			if value, ok := eventField(e, p.Field); !ok || value != p.Value {
				return nil
			}
			found[part.Path] = append(found[part.Path], e.ID)
			result.Rows++
			if result.Rows > 100000 {
				return invalid("Split large removals into groups of up to 100000 matching events")
			}
			return nil
		})
		if err != nil {
			return result, nil, err
		}
		if len(found[part.Path]) > 0 {
			result.Files++
			result.Bytes += part.totalBytes()
		}
	}
	return result, found, nil
}

// scanRemoval reads like any other query: it takes one of the organisation's
// query slots and pins the files, but holds no lock that others wait for.
func (a *application) scanRemoval(ctx context.Context, p predicate) (removalEstimate, map[string][]string, error) {
	release, ok := a.acquireQuery(ctx, identity(ctx).TenantID)
	if !ok {
		return removalEstimate{}, nil, limited()
	}
	defer release()
	a.pins.RLock()
	defer a.pins.RUnlock()
	return a.estimateRemoval(ctx, p)
}

func (a *application) estimateDeletion(_ http.ResponseWriter, r *http.Request) (any, error) {
	var p predicate
	if err := bodyJSON(r, &p); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	// Counted, but never refused for the monthly limit: removing one's own data
	// must stay possible. The removal itself is not counted again.
	if err := a.recordUsage(identity(ctx).TenantID, "query_calls", 1, "console"); err != nil {
		return nil, err
	}
	estimate, found, err := a.scanRemoval(ctx, p)
	if err != nil {
		return nil, err
	}
	estimate.Token = a.consent(identity(ctx), "delete", p, found)
	return estimate, nil
}

// lockMaintenance waits for storage maintenance to finish. Hold it only for
// changes to the catalog, never while reading log files: every organisation
// shares it.
func (s *store) lockMaintenance(ctx context.Context) bool {
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	for !s.maintenanceMu.TryLock() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	return true
}

func busyMaintenance() error {
	return failure(503, "MAINTENANCE_BUSY", "A storage operation is in progress", "Retry in a few seconds.")
}

func (a *application) createDeletion(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Predicate predicate `json:"predicate"`
		Token     string    `json:"estimate_token"`
		Confirm   bool      `json:"confirm"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !in.Confirm || in.Token == "" {
		return nil, needPreview()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	actor := identity(ctx)
	// Two removals at once could both hide the same records, which are counted.
	tenant := tenantOrDefault(actor.TenantID)
	if _, running := a.removing.LoadOrStore(tenant, true); running {
		return nil, busyMaintenance()
	}
	defer a.removing.Delete(tenant)
	est, found, err := a.scanRemoval(ctx, in.Predicate)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(in.Token), []byte(a.consent(actor, "delete", in.Predicate, found))) {
		return nil, needPreview()
	}
	if est.Rows == 0 {
		return nil, invalid("No matching records")
	}
	// Ingestion can continue during the (potentially remote) preflight.
	// Recheck candidates at the publication barrier, so that a matching
	// late arrival cannot slip between validation and masking.
	// The maintenance lock excludes retention and rewrites; one that finished
	// since the scan has changed the paths.
	if !a.lockMaintenance(ctx) {
		return nil, busyMaintenance()
	}
	defer a.maintenanceMu.Unlock()
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	current, issue := a.snapshot(est.selection)
	if issue != nil || !slices.Equal(current.paths, est.candidates) {
		return nil, needPreview()
	}
	if err := ctx.Err(); err != nil {
		return nil, queryError(dbError(ctx, err))
	}
	now := time.Now().UTC()
	d := deletion{ID: newID("del"), Predicate: in.Predicate, Actor: actor.ID, Created: now, Hidden: &now, Status: "hidden", Files: est.Files, Rows: est.Rows, Bytes: est.Bytes}
	raw, err := json.Marshal(d.Predicate)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO deletions(id,tenant_id,predicate,status,created_by,created_at,hidden_at,matched_files,matched_bytes,matched_rows)
	VALUES(?,?,?,'registered',?,?,?,?,?,?)`, d.ID, actor.TenantID, string(raw), d.Actor, now.UnixMilli(), now.UnixMilli(), d.Files, d.Bytes, d.Rows); err != nil {
			return err
		}
		if err := logAction(tx, actor, "deletion_register", d.ID, string(raw)); err != nil {
			return err
		}
		for path, ids := range found {
			data, err := json.Marshal(ids)
			if err != nil {
				return err
			}
			if _, err = tx.Exec("INSERT INTO deletion_files(deletion_id,tenant_id,path,hidden_ids) VALUES(?,?,?,?)", d.ID, actor.TenantID, path, string(data)); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE sources SET first_log='' WHERE tenant_id=? AND first_log IN (SELECT value FROM json_each(?))", actor.TenantID, string(data)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE deletions SET status='hidden' WHERE id=? AND tenant_id=?", d.ID, actor.TenantID); err != nil {
			return err
		}
		return logAction(tx, actor, "deletion_hide", d.ID, "Hidden from new queries")
	})
	if err != nil {
		return nil, err
	}
	for path, ids := range found {
		a.hidden[path] = append(append([]string(nil), a.hidden[path]...), ids...)
	}
	a.revision++
	a.results.clear()
	return d, nil
}

func (a *application) deletions(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	rows, err := a.catalog.Query(`SELECT id,predicate,status,created_by,created_at,hidden_at,completed_at,matched_files,matched_bytes,matched_rows,
 COALESCE((SELECT email FROM users WHERE subject=created_by),'')
 FROM deletions WHERE tenant_id=? AND (?='' OR id=?) ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, identity(r.Context()).TenantID, id, id, limit+1, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []deletion
	for rows.Next() {
		var d deletion
		var created, hidden, completed int64
		var raw string
		if err = rows.Scan(&d.ID, &raw, &d.Status, &d.Actor, &created, &hidden, &completed, &d.Files, &d.Bytes, &d.Rows, &d.ActorName); err != nil {
			return nil, err
		}
		d.Created = time.UnixMilli(created).UTC()
		d.Hidden = timestamp(hidden)
		d.Completed = timestamp(completed)
		if err = json.Unmarshal([]byte(raw), &d.Predicate); err != nil {
			return nil, err
		}
		items = append(items, d)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if id != "" {
		if len(items) == 0 {
			return nil, missing()
		}
		return items[0], nil
	}
	return page(items, limit, offset), nil
}
