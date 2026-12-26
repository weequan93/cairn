package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type parserDraft struct {
	Name    string   `json:"name"`
	Service string   `json:"service,omitempty"`
	Source  string   `json:"source_id,omitempty"`
	Rule    ruleSpec `json:"rule"`
}

type parserItem struct {
	parserDraft
	Count       int64     `json:"per24h"`
	Failed      int64     `json:"failed24h"`
	FailureRate float64   `json:"parse_fail"`
	ID          string    `json:"id"`
	Version     int       `json:"version"`
	Active      int       `json:"active_version"`
	Updated     time.Time `json:"updated_at"`
	Tested      int       `json:"tested"`
	Passed      int       `json:"passed"`
	CanActivate bool      `json:"can_activate"`
}
type sampleInput struct {
	Rule  ruleSpec `json:"rule"`
	Lines []string `json:"lines"`
}

func (in sampleInput) validate() error {
	if len(in.Lines) < 1 || len(in.Lines) > 20 {
		return invalid("Provide between 1 and 20 sample lines")
	}
	for _, line := range in.Lines {
		if len(line) > 32768 {
			return invalid("Use samples up to 32 KiB per line")
		}
	}
	return nil
}

func (a *application) parserDetect(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in sampleInput
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if err := in.validate(); err != nil {
		return nil, err
	}
	kind, confidence := detect(in.Lines)
	return map[string]any{"kind": kind, "confidence": confidence}, nil
}

func (a *application) parserPreview(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in sampleInput
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if err := in.validate(); err != nil {
		return nil, err
	}
	rule, err := compileRule(in.Rule)
	if err != nil {
		return nil, err
	}
	results := []any{}
	passed := 0
	for _, line := range in.Lines {
		if err = r.Context().Err(); err != nil {
			return nil, err
		}
		fields, e := rule.parse(line)
		out := map[string]any{"ok": e == nil, "raw": line}
		if e != nil {
			out["error"] = e.Error()
		} else {
			out["fields"] = fields
			passed++
		}
		results = append(results, out)
	}
	return map[string]any{"items": results, "passed": passed, "total": len(in.Lines)}, nil
}

const parserFields = `SELECT p.id,p.name,p.service,p.source_id,p.current_version,p.active_version,p.updated_at,v.spec,v.tested,v.passed,
 COALESCE((SELECT SUM(accepted) FROM parser_traffic WHERE parser_id=p.id AND tenant_id=p.tenant_id AND minute>unixepoch()/60-1440),0),
 COALESCE((SELECT SUM(failed) FROM parser_traffic WHERE parser_id=p.id AND tenant_id=p.tenant_id AND minute>unixepoch()/60-1440),0)
 FROM parsers p JOIN parser_versions v ON v.parser_id=p.id AND v.tenant_id=p.tenant_id AND v.version=p.current_version `

func parserPassed(tested, passed int) bool { return tested > 0 && passed*100 >= 95*tested }
func scanParser(row scanner) (parserItem, error) {
	var item parserItem
	var raw string
	var updated int64
	err := row.Scan(&item.ID, &item.Name, &item.Service, &item.Source, &item.Version, &item.Active, &updated, &raw, &item.Tested, &item.Passed, &item.Count, &item.Failed)
	if err != nil {
		return item, err
	}
	item.Updated = time.UnixMilli(updated).UTC()
	if item.Count > 0 {
		item.FailureRate = float64(item.Failed) / float64(item.Count)
	}
	item.CanActivate = parserPassed(item.Tested, item.Passed)
	return item, json.Unmarshal([]byte(raw), &item.Rule)
}

func (a *application) parsers(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant := identity(r.Context()).TenantID
	id := r.PathValue("id")
	if id != "" {
		current, err := scanParser(a.catalog.QueryRow(parserFields+" WHERE p.id=? AND p.tenant_id=?", id, tenant))
		if err != nil {
			return nil, err
		}
		rows, err := a.catalog.Query("SELECT v.version,v.spec,v.created_at,v.tested,v.passed FROM parser_versions v JOIN parsers p ON p.id=v.parser_id WHERE v.parser_id=? AND p.tenant_id=? ORDER BY v.version DESC", id, tenant)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		history := []any{}
		for rows.Next() {
			var version, tested, passed int
			var ms int64
			var raw string
			if err = rows.Scan(&version, &raw, &ms, &tested, &passed); err != nil {
				return nil, err
			}
			history = append(history, map[string]any{"version": version, "rule": json.RawMessage(raw), "created_at": timestamp(ms), "tested": tested, "passed": passed, "can_activate": parserPassed(tested, passed)})
		}
		return map[string]any{"parser": current, "versions": history}, rows.Err()
	}
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	rows, err := a.catalog.Query(parserFields+" WHERE p.tenant_id=? ORDER BY p.updated_at DESC,p.id LIMIT ? OFFSET ?", tenant, limit+1, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []parserItem
	for rows.Next() {
		item, err := scanParser(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return page(items, limit, offset), rows.Err()
}

func (a *application) saveParser(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in parserDraft
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validTitle(in.Name, 100) {
		return nil, badTitle(100)
	}
	if !validName(in.Service, 128) && in.Source == "" {
		return nil, invalid("Bind to a source or service")
	}
	if _, err := compileRule(in.Rule); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(in.Rule)
	if err != nil {
		return nil, err
	}
	actor := identity(r.Context())
	item := parserItem{parserDraft: in, ID: r.PathValue("id"), Version: 1, Updated: time.Now().UTC()}
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		if item.Source != "" {
			if err := tx.QueryRow("SELECT service FROM sources WHERE id=? AND tenant_id=?", item.Source, actor.TenantID).Scan(&item.Service); err != nil {
				return err
			}
		}
		if item.ID == "" {
			if err := roomFor(tx, actor.TenantID, "SELECT count(*) FROM parsers WHERE tenant_id=?", maxParsers, "PARSER_LIMIT", "parsers"); err != nil {
				return err
			}
			item.ID = newID("par")
			if _, err := tx.Exec("INSERT INTO parsers(id,tenant_id,name,service,source_id,current_version,updated_at) VALUES(?,?,?,?,?,1,?)", item.ID, actor.TenantID, item.Name, item.Service, item.Source, item.Updated.UnixMilli()); err != nil {
				return conflict(err, "Parser")
			}
		} else {
			var service, source string
			if err := tx.QueryRow("SELECT service,source_id,current_version,active_version FROM parsers WHERE id=? AND tenant_id=?", item.ID, actor.TenantID).Scan(&service, &source, &item.Version, &item.Active); err != nil {
				return err
			}
			if item.Service != service || item.Source != source {
				return invalid("Create a separate parser for another binding")
			}
			item.Version++
			if _, err := tx.Exec("UPDATE parsers SET current_version=?,name=?,updated_at=? WHERE id=? AND tenant_id=?", item.Version, item.Name, item.Updated.UnixMilli(), item.ID, actor.TenantID); err != nil {
				return conflict(err, "Parser")
			}
		}
		if _, err := tx.Exec("INSERT INTO parser_versions(parser_id,tenant_id,version,spec,created_at) VALUES(?,?,?,?,?)", item.ID, actor.TenantID, item.Version, string(raw), item.Updated.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM parser_versions WHERE parser_id=? AND tenant_id=? AND version<=? AND version<>?", item.ID, actor.TenantID, item.Version-maxParserVersions, item.Active); err != nil {
			return err
		}
		return logAction(tx, actor, "parser_save", item.ID, fmt.Sprintf("%s v%d", item.Name, item.Version))
	})
	return item, err
}

func (a *application) removeParser(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := confirm(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	return map[string]any{"deleted": true}, inTx(a.catalog, func(tx *sql.Tx) error {
		result, err := tx.Exec("DELETE FROM parsers WHERE id=? AND tenant_id=?", id, identity(r.Context()).TenantID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return missing()
		}
		return logAction(tx, identity(r.Context()), "parser_delete", id, "Deleted parser and its versions")
	})
}

func (a *application) backtest(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	item, err := scanParser(a.catalog.QueryRow(parserFields+"WHERE p.id=? AND p.tenant_id=?", id, identity(r.Context()).TenantID))
	if err != nil {
		return nil, err
	}
	rule, err := compileRule(item.Rule)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	samples, err := a.recentSamples(ctx, item.Service, item.Source, "", &rule)
	if err != nil {
		return nil, err
	}
	total, passed := len(samples), 0
	failures := []parserSample{}
	for _, sample := range samples {
		if sample.Error == "" {
			passed++
		} else if len(failures) < 5 {
			failures = append(failures, sample)
		}
	}
	if total == 0 {
		return nil, failure(422, "NO_SAMPLES", "No eligible stored events for this binding", "Send sample events to the selected source and retry.")
	}
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE parser_versions SET tested=?,passed=? WHERE parser_id=? AND version=? AND tenant_id=?", total, passed, id, item.Version, identity(ctx).TenantID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return missing()
		}
		return logAction(tx, identity(ctx), "parser_backtest", id, fmt.Sprintf("v%d %d/%d", item.Version, passed, total))
	})
	return map[string]any{"version": item.Version, "tested": total, "passed": passed, "can_activate": parserPassed(total, passed), "failures": failures}, err
}

func (a *application) changeParser(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, action := r.PathValue("id"), r.PathValue("action")
	var in struct {
		Version int `json:"version"`
	}
	if r.ContentLength != 0 {
		if err := bodyJSON(r, &in); err != nil {
			return nil, err
		}
	}
	active := 0
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		p, err := scanParser(tx.QueryRow(parserFields+"WHERE p.id=? AND p.tenant_id=?", id, identity(r.Context()).TenantID))
		if err != nil {
			return err
		}
		switch action {
		case "activate":
			if !p.CanActivate {
				return invalid("Backtest this version with at least 95% success before enabling it")
			}
			if in.Version != 0 && in.Version != p.Version {
				return invalid("A newer version exists. Refresh before activating.")
			}
			active = p.Version
		case "deactivate":
		case "rollback":
			active = in.Version
			if active == 0 {
				if err = tx.QueryRow("SELECT coalesce(max(version),0) FROM parser_versions v JOIN parsers p ON p.id=v.parser_id WHERE v.parser_id=? AND p.tenant_id=? AND v.version<? AND v.tested>0 AND v.passed*100>=95*v.tested", id, identity(r.Context()).TenantID, p.Active).Scan(&active); err != nil {
					return err
				}
			}
			if active < 1 || active >= p.Active {
				return invalid("Choose a previous passing version")
			}
			var tested, passed int
			if err = tx.QueryRow("SELECT v.tested,v.passed FROM parser_versions v JOIN parsers p ON p.id=v.parser_id WHERE v.parser_id=? AND p.tenant_id=? AND v.version=?", id, identity(r.Context()).TenantID, active).Scan(&tested, &passed); err != nil {
				return err
			}
			if !parserPassed(tested, passed) {
				return invalid("This version did not pass a backtest")
			}
		default:
			return missing()
		}
		if active > 0 {
			var busy bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM parsers WHERE id<>? AND tenant_id=? AND active_version<>0 AND source_id=? AND service=?)", id, identity(r.Context()).TenantID, p.Source, p.Service).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return failure(409, "BINDING_IN_USE", "A different parser is active on this binding", "Disable the other parser first.")
			}
			if p.Source != "" {
				var exists bool
				if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sources WHERE id=? AND tenant_id=?)", p.Source, identity(r.Context()).TenantID).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return missing()
				}
			}
		}
		if _, err = tx.Exec("UPDATE parsers SET active_version=?,updated_at=? WHERE id=? AND tenant_id=?", active, time.Now().UnixMilli(), id, identity(r.Context()).TenantID); err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "parser_"+action, id, fmt.Sprintf("active v%d", active))
	})
	return map[string]any{"active_version": active}, err
}

func (s *store) activeRules(source, tenant string) (map[string]compiledRule, error) {
	rows, err := s.catalog.Query(`SELECT p.id,p.service,p.source_id,p.active_version,v.spec FROM parsers p
 JOIN parser_versions v ON v.parser_id=p.id AND v.version=p.active_version
 WHERE p.tenant_id=? AND (p.source_id='' OR p.source_id=?)`, tenant, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type active struct {
		id, service, raw string
		version          int
	}
	var found []active
	for rows.Next() {
		var r active
		var src string
		if err = rows.Scan(&r.id, &r.service, &src, &r.version, &r.raw); err != nil {
			return nil, err
		}
		if src != "" {
			r.service = ""
		}
		found = append(found, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // compiling must not keep the only catalog connection
	rules := map[string]compiledRule{}
	for _, r := range found {
		rule, err := s.rules.compile(r.raw)
		if err != nil {
			return nil, err
		}
		rule.id, rule.version = r.id, r.version
		rules[r.service] = rule
	}
	return rules, nil
}

// ruleCache keeps compiled rules by their stored text, since every write needs
// those of its organisation.
type ruleCache struct {
	mu    sync.Mutex
	rules map[string]compiledRule
}

const maxCachedRules = 2048

func (c *ruleCache) compile(raw string) (compiledRule, error) {
	c.mu.Lock()
	rule, ok := c.rules[raw]
	c.mu.Unlock()
	if ok {
		return rule, nil
	}
	var spec ruleSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return rule, err
	}
	rule, err := compileRule(spec)
	if err != nil {
		return rule, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rules == nil || len(c.rules) >= maxCachedRules {
		c.rules = map[string]compiledRule{}
	}
	c.rules[raw] = rule
	return rule, nil
}

// Retain counts in the catalog. Resolve examples only against the live
// read set so expiration and deletion immediately affect parser inspection.
type parserSample struct {
	ID        string    `json:"log_id"`
	Raw       string    `json:"raw,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	Error     string    `json:"error,omitempty"`
}

func compareSamples(a, b parserSample) int {
	if c := b.Timestamp.Compare(a.Timestamp); c != 0 {
		return c
	}
	return strings.Compare(b.ID, a.ID)
}

func (a *application) sourceFailures(_ http.ResponseWriter, r *http.Request) (any, error) {
	var service string
	id := r.PathValue("id")
	if err := a.catalog.QueryRow("SELECT service FROM sources WHERE id=? AND tenant_id=?", id, identity(r.Context()).TenantID).Scan(&service); err != nil {
		return nil, err
	}
	samples, err := a.recentSamples(r.Context(), service, id, "", nil)
	return map[string]any{"items": samples}, err
}
func (a *application) parserFailures(_ http.ResponseWriter, r *http.Request) (any, error) {
	item, err := scanParser(a.catalog.QueryRow(parserFields+"WHERE p.id=? AND p.tenant_id=?", r.PathValue("id"), identity(r.Context()).TenantID))
	if err != nil {
		return nil, err
	}
	samples, err := a.recentSamples(r.Context(), item.Service, item.Source, item.ID, nil)
	return map[string]any{"items": samples}, err
}

// Partitions can overlap after late writes. A single descending pass
// over each candidate with a bounded top-k merge avoids picking the oldest
// 200 events of the newest file. Never keep whole payloads in the sample.
func (a *application) recentSamples(parent context.Context, service, source, parser string, rule *compiledRule) ([]parserSample, error) {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	if err := a.countQuery(identity(parent).TenantID, "console"); err != nil {
		return nil, err
	}
	release, ok := a.acquireQuery(ctx, identity(parent).TenantID)
	if !ok {
		return nil, limited()
	}
	defer release()
	a.pins.RLock()
	defer a.pins.RUnlock()
	tenant := tenantOrDefault(identity(parent).TenantID)
	a.mu.RLock()
	// Schedule row groups newest first across all overlapping parts. This
	// keeps a backtest of 200 rows within budget even in a 128 MiB archive.
	var files []part
	for _, f := range a.files {
		if tenantOrDefault(f.Tenant) != tenant || f.Service != service || !f.Summary.maySample(source, parser, rule != nil) {
			continue
		}
		if len(f.Groups) == 0 {
			files = append(files, f)
			continue
		}
		for i, g := range f.Groups {
			if !g.Summary.maySample(source, parser, rule != nil) {
				continue
			}
			view := f
			view.selected = []int{i}
			view.End = g.End
			files = append(files, view)
		}
	}
	a.mu.RUnlock()
	slices.SortStableFunc(files, func(i, j part) int { return j.End.Compare(i.End) })
	limit := 5
	if rule != nil {
		limit = 200
	}
	samples := make([]parserSample, 0, limit+1)
	enough := errors.New("end of sample")
	var scanned int64
	var count int
	for _, f := range files {
		if len(samples) == limit && f.End.Before(samples[limit-1].Timestamp) {
			break
		}
		count++
		scanned += f.projectionBytes(nil) + f.payloadBytes()
		if issue := scanBudget(scanned, count); issue != nil {
			return nil, queryError(issue)
		}
		err := a.walkEvents(ctx, f, true, true, func(e event) error {
			sample := parserSample{ID: e.ID, Timestamp: e.Timestamp}
			if len(samples) == limit && compareSamples(sample, samples[limit-1]) >= 0 {
				return enough
			}
			var attrs map[string]any
			if source != "" || rule == nil {
				attrs = decodeObject(e.Attributes)
				if source != "" && attrs["cairn.source_id"] != source {
					return nil
				}
			}
			if rule == nil {
				if attrs["parse_error"] != true || parser != "" && attrs["cairn.parser_id"] != parser {
					return nil
				}
				sample.Error = preview(asText(attrs["parse_reason"]), 160)
				sample.Raw = strings.Clone(preview(e.Message, 1024))
			} else if _, err := rule.parse(e.Message); err != nil {
				sample.Error = preview(err.Error(), 160)
				sample.Raw = strings.Clone(preview(e.Message, 256))
			}
			i, _ := slices.BinarySearchFunc(samples, sample, compareSamples)
			samples = slices.Insert(samples, i, sample)
			if len(samples) > limit {
				samples = samples[:limit]
			}
			return nil
		})
		if err == enough {
			continue
		}
		if ctx.Err() != nil {
			return nil, queryError(dbError(ctx, ctx.Err()))
		}
		if err != nil {
			return nil, err
		}
	}
	return samples, nil
}
