package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type detailInput struct {
	Ref       string `json:"record_ref,omitempty"`
	ID        string `json:"log_id"`
	Timestamp string `json:"timestamp,omitempty"`
	Service   string `json:"service,omitempty"`
}
type searchFilter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}
type searchRequest struct {
	From     string         `json:"from"`
	To       string         `json:"to"`
	Q        string         `json:"q"`
	Levels   []string       `json:"levels,omitempty"`
	Services []string       `json:"services,omitempty"`
	Filters  []searchFilter `json:"filters"`
	Limit    int            `json:"limit"`
	Cursor   string         `json:"cursor"`
}
type logRow struct {
	Ref       string    `json:"record_ref"`
	ID        string    `json:"log_id"`
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Service   string    `json:"service"`
	Trace     string    `json:"trace_id"`
	Message   string    `json:"message"`
	Payload   bool      `json:"has_payload"`
	Truncated bool      `json:"truncated"`
}
type bar struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Count  int64     `json:"count"`
	Errors int64     `json:"errors"`
}
type searchResult struct {
	cacheHit  bool
	Rows      []logRow `json:"rows"`
	Histogram []bar    `json:"histogram"`
	Total     int64    `json:"total"`
	Scanned   int64    `json:"scanned_bytes"`
	Files     int      `json:"file_count"`
	Took      int64    `json:"took_ms"`
	SQL       string   `json:"sql"`
	Truncated bool     `json:"truncated"`
	Cursor    string   `json:"next_cursor"`
}
type cursorPoint struct {
	Time time.Time
	ID   string
	Ref  string
}
type condition struct {
	sql  string
	args []any
}

func (c *condition) add(text string, args ...any) {
	if c.sql != "" {
		c.sql += " AND "
	}
	c.sql += text
	c.args = append(c.args, args...)
}

// Only for the console's copyable SQL. The executed query always uses
// placeholders, and never feeds the display string back to DuckDB.
func (c condition) display() string {
	parts := strings.Split(c.sql, "?")
	var b strings.Builder
	b.WriteString(parts[0])
	for i, arg := range c.args {
		b.WriteString(quote(fmt.Sprint(arg)))
		b.WriteString(parts[i+1])
	}
	return b.String()
}

type searchPlan struct {
	sel            selection
	fixed, dynamic condition
	userIDs        []searchFilter
	cursor         *cursorPoint
	limit          int
	hide           *redactor // set when an AI asks: see compare
}

func attrPointer(k string) string {
	return "/" + strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
}

func attributeColumn(name string) predicateColumn {
	var path strings.Builder
	for _, piece := range pathSegments(name) {
		path.WriteString(attrPointer(piece))
	}
	literal := attrPointer(name)
	// The dotted source tag is assigned by Cairn. A user-provided nested
	// object named cairn must never impersonate a source.
	if path.String() == literal || name == "cairn.source_id" {
		return predicateColumn{"attributes", "json_extract_string(attributes, ?)", []any{literal}}
	}
	return predicateColumn{"attributes", "coalesce(json_extract_string(attributes, ?), json_extract_string(attributes, ?))", []any{literal, path.String()}}
}

func (p *searchPlan) attribute(name string, f searchFilter) {
	c := attributeColumn(name)
	p.dynamic.field(c.expr, f, c.args...)
}

func (p *searchPlan) useIndexes(files []part) {
	if len(p.userIDs) == 0 {
		return
	}
	// Rows written before promotion can still have an out-of-line user ID.
	legacy := slices.ContainsFunc(files, func(f part) bool { return !f.promoted() })
	for _, f := range p.userIDs {
		if legacy {
			p.attribute("user_id", f)
		} else {
			p.fixed.field("user_id", f)
		}
	}
}
func (c *condition) field(name string, f searchFilter, args ...any) {
	if f.Op == "!=" && len(args) > 0 {
		// An attribute that a log does not have is not equal to anything.
		c.add(name+" IS DISTINCT FROM ?", append(args, f.Value)...)
	} else if f.Op == "contains" {
		c.add("contains(lower("+name+"), lower(?))", append(args, f.Value)...)
	} else {
		c.add(name+" "+f.Op+" ?", append(args, f.Value)...)
	}
}

// Choices in one group form a union. Different groups, the caller's scope
// and any user-defined conditions all intersect.
func (c *condition) choices(field string, choices []string) {
	if len(choices) == 0 {
		return
	}
	args := make([]any, len(choices))
	for i, value := range choices {
		args[i] = value
	}
	c.add(field+" IN ("+strings.Repeat("?,", len(choices)-1)+"?)", args...)
}

func buildSearch(in searchRequest, actor principal) (searchPlan, error) {
	p := searchPlan{sel: selection{window: &window{in.From, in.To}, access: actor, keyword: in.Q}, limit: in.Limit}
	if _, _, issue := parseWindow(p.sel.window); issue != nil {
		return p, &apiError{422, *issue}
	}
	if len(in.Q) > 512 || len(in.Filters) > 16 || p.limit < 0 {
		return p, invalid("Use at most 16 filters and a search term up to 512 bytes")
	}
	if len(in.Levels) > 7 || len(in.Services) > 64 {
		return p, invalid("Use at most 7 levels and 64 services")
	}
	for _, v := range in.Levels {
		if v != "UNKNOWN" && (v == "" || levels[v] != v) {
			return p, invalid("Use a normalized log level")
		}
	}
	for _, v := range in.Services {
		if !validName(v, 256) {
			return p, invalid("Invalid service name")
		}
	}
	p.sel.services = in.Services
	p.fixed.choices("service", in.Services)
	p.fixed.choices("level", in.Levels)
	if p.limit == 0 || p.limit > maxRows {
		p.limit = maxRows
	}
	if in.Cursor != "" {
		var cp cursorPoint
		data, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || len(data) > 2048 || json.Unmarshal(data, &cp) != nil || cp.Time.IsZero() || !validLogID(cp.ID) || cp.Ref != "" && !validRecordRef(cp.Ref) {
			return p, invalid("Invalid search cursor")
		}
		p.cursor = &cp
	}
	filters := slices.Clone(in.Filters)
	if in.Q != "" {
		filters = append(filters, searchFilter{"message", "contains", in.Q})
	}
	for _, f := range filters {
		if !validName(f.Field, 256) || len(f.Value) > 4096 {
			return p, invalid("Invalid filter field or value")
		}
		if f.Op == "" {
			f.Op = "="
		}
		if f.Op != "=" && f.Op != "!=" && f.Op != "contains" {
			return p, invalid("Use =, != or contains")
		}
		switch f.Field {
		case "service", "level", "log_id", "trace_id":
			if f.Field == "level" && f.Op != "contains" {
				f.Value = levelName(f.Value)
			}
			p.fixed.field(f.Field, f)
			if f.Op == "=" {
				switch f.Field {
				case "service":
					p.sel.service = f.Value
				case "trace_id":
					p.sel.trace = f.Value
				case "log_id":
					p.sel.logID = f.Value
				}
			}
		case "message":
			p.dynamic.field("message", f)
			if f.Op != "!=" && len(f.Value) > len(p.sel.keyword) {
				p.sel.keyword = f.Value
			}
		default:
			if !strings.HasPrefix(f.Field, "attributes.") || f.Field == "attributes." {
				return p, &apiError{422, problem{"FIELD_NOT_FOUND", "Unsupported filter field", "Use service, level, trace_id, log_id, message or attributes.<name>."}}
			}
			name := strings.TrimPrefix(f.Field, "attributes.")
			if name == "cairn.source_id" && f.Op == "=" && f.Value != "" {
				p.sel.sourceID = f.Value
			}
			if name == "user_id" && f.Op == "=" {
				p.sel.userID = f.Value
				p.userIDs = append(p.userIDs, f)
				continue
			}
			p.attribute(name, f)
		}
	}
	return p, nil
}

func (p searchPlan) equivalent(sc scan) string {
	var cond condition
	cond.add("timestamp >= ? AND timestamp < ?", sc.from.Format("2006-01-02 15:04:05.000000"), sc.to.Format("2006-01-02 15:04:05.000000"))
	if p.fixed.sql != "" {
		cond.add(p.fixed.sql, p.fixed.args...)
	}
	if p.dynamic.sql != "" {
		cond.add(p.dynamic.sql, p.dynamic.args...)
	}
	if p.cursor != nil {
		ts := p.cursor.Time.UTC().Format("2006-01-02 15:04:05.000000")
		if p.cursor.Ref != "" {
			cond.add("(timestamp, log_id, record_ref) < (?, ?, ?)", ts, p.cursor.ID, p.cursor.Ref)
		} else {
			cond.add("(timestamp, log_id) < (?, ?)", ts, p.cursor.ID)
		}
	}
	return "SELECT log_id, timestamp, level, service, trace_id, msg_preview, has_payload, record_ref\nFROM logs\nWHERE " + cond.display() + "\nORDER BY timestamp DESC, log_id DESC, record_ref DESC\nLIMIT " + strconv.Itoa(p.limit)
}

func queryError(issue *problem) error {
	if issue == nil {
		return nil
	}
	status := 422
	switch issue.Code {
	case "BUSY":
		status = 429
	case "NOT_FOUND":
		status = 404
	case "TIMEOUT":
		status = 504
	case "INTERNAL":
		status = 500
	case "NETWORK", "OBJECT_MISSING", "ACCESS_DENIED":
		status = 503
	}
	return &apiError{status, *issue}
}

func (s *store) beginRead(ctx context.Context, sc scan) (*sql.Conn, func(), *problem) {
	release, err := s.prepareRead(ctx, sc)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, dbError(ctx, err)
		}
		return nil, nil, archiveProblem(err)
	}
	tx, err := s.reader.Conn(ctx)
	if err != nil {
		release()
		return nil, nil, dbError(ctx, err)
	}
	if _, err = tx.ExecContext(ctx, "BEGIN TRANSACTION READ ONLY"); err != nil {
		tx.Close()
		release()
		return nil, nil, dbError(ctx, err)
	}
	return tx, func() { tx.ExecContext(context.Background(), "ROLLBACK"); tx.Close(); release() }, nil
}

// Large data is out of line. Test only the sidecars surviving the time and
// indexed column predicates, then bind matched references into the same
// filter used by both the result page and its full-range histogram.
func (s *store) searchCondition(ctx context.Context, c *sql.Conn, sc scan, p searchPlan) (condition, error) {
	where := condition{sql: "true"}
	if p.fixed.sql != "" {
		where.add(p.fixed.sql, p.fixed.args...)
	}
	if p.dynamic.sql == "" {
		return where, nil
	}
	src, args := sc.source()
	rows, err := c.QueryContext(ctx, src+"SELECT log_id,blob_ref FROM logs WHERE has_payload AND "+where.sql, append(args, where.args...)...)
	if err != nil {
		return where, queryError(dbError(ctx, err))
	}
	defer rows.Close()
	type reference struct{ id, ref string }
	var candidates []reference
	packs := map[string]int{}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			return where, queryError(dbError(ctx, err))
		}
		var r reference
		if err = rows.Scan(&r.id, &r.ref); err != nil {
			return where, err
		}
		if len(candidates) >= 65536 {
			return where, failure(422, "SCAN_BUDGET_EXCEEDED", "Too many payloads for a single scan", "Reduce the time range or add a service filter.")
		}
		if path, _, ok := strings.Cut(r.ref, "#"); ok {
			packs[path]++
		}
		candidates = append(candidates, r)
	}
	if err = rows.Err(); err != nil {
		return where, queryError(dbError(ctx, err))
	}
	rows.Close()

	if len(packs) > 0 {
		if err := s.prefetchPacks(ctx, sc.files, packs); err != nil {
			return where, queryError(archiveProblem(err))
		}
	}
	// Evaluate out-of-line bodies using the same DuckDB operators as inline
	// values. This keeps Unicode, JSON Pointer, NULLs and LIKE wildcards
	// identical on both sides of the 4 KiB boundary. Keep each batch small.
	var refs []string
	for len(candidates) > 0 {
		var names, messages, attrs []string
		raw := 0
		for len(candidates) > 0 && raw < 3<<20 && len(names) < 512 {
			if err = ctx.Err(); err != nil {
				return where, queryError(dbError(ctx, err))
			}
			r := candidates[0]
			candidates = candidates[1:]
			body, err := s.fullBody(ctx, sc.files, r.ref, r.id)
			if err != nil {
				return where, queryError(archiveProblem(err))
			}
			names = append(names, r.ref)
			messages = append(messages, body["message"])
			attrs = append(attrs, body["attributes"])
			raw += len(body["message"]) + len(body["attributes"])
		}
		query := `SELECT blob_ref FROM (SELECT unnest(?::VARCHAR[]) AS blob_ref, unnest(?::VARCHAR[]) AS message,
          unnest(?::VARCHAR[]) AS attributes) AS payloads WHERE ` + p.dynamic.sql
		matches, err := c.QueryContext(ctx, query, append([]any{names, messages, attrs}, p.dynamic.args...)...)
		if err != nil {
			return where, queryError(dbError(ctx, err))
		}
		for matches.Next() {
			var ref string
			if err = matches.Scan(&ref); err != nil {
				matches.Close()
				return where, err
			}
			refs = append(refs, ref)
		}
		if err = matches.Err(); err != nil {
			matches.Close()
			return where, queryError(dbError(ctx, err))
		}
		matches.Close()
	}
	if len(refs) == 0 {
		where.add("(NOT has_payload AND "+p.dynamic.sql+")", p.dynamic.args...)
	} else {
		where.add("((NOT has_payload AND "+p.dynamic.sql+") OR blob_ref IN (SELECT unnest(?::VARCHAR[])))", append(slices.Clone(p.dynamic.args), refs)...)
	}
	return where, nil
}

func histogram(ctx context.Context, c *sql.Conn, sc scan, where condition) ([]bar, int64, error) {
	start, end := sc.from.UnixMicro(), sc.to.UnixMicro()
	if start >= end {
		return []bar{}, 0, nil
	}
	width := (end - start + 39) / 40
	bins := make([]bar, 0, 40)
	for t := start; t < end; t += width {
		bins = append(bins, bar{From: time.UnixMicro(t).UTC(), To: time.UnixMicro(min(t+width, end)).UTC()})
	}
	src, args := sc.source()
	args = append(args, start, width)
	query := src + `SELECT (epoch_us(timestamp)-?::BIGINT)//?::BIGINT AS bucket, count(*),
 count(*) FILTER(WHERE level IN ('ERROR','FATAL')) FROM logs WHERE ` + where.sql + " GROUP BY 1"
	rows, err := c.QueryContext(ctx, query, append(args, where.args...)...)
	if err != nil {
		return nil, 0, queryError(dbError(ctx, err))
	}
	defer rows.Close()
	var total int64
	for rows.Next() {
		var i int
		var n, errs int64
		if err = rows.Scan(&i, &n, &errs); err != nil {
			return nil, 0, err
		}
		if i < 0 || i >= len(bins) {
			return nil, 0, fmt.Errorf("invalid histogram bucket %d", i)
		}
		bins[i].Count, bins[i].Errors = n, errs
		total += n
	}
	return bins, total, rows.Err()
}

func (s *store) search(ctx context.Context, in searchRequest) (out searchResult, err error) {
	start := time.Now()
	p, err := buildSearch(in, identity(ctx))
	if err != nil {
		return out, err
	}
	release, ok := s.acquireQuery(ctx, identity(ctx).TenantID)
	if !ok {
		return out, limited()
	}
	defer release()
	s.pins.RLock()
	defer s.pins.RUnlock()
	sc, issue := s.snapshot(p.sel)
	if issue != nil {
		return out, queryError(issue)
	}
	p.useIndexes(sc.files)
	sc.project(map[string]bool{"log_id": true, "record_ref": true, "level": true, "trace_id": true, "service": true, "message": true, "msg_preview": true, "has_payload": true, "attributes": strings.Contains(p.dynamic.sql, "attributes"), "user_id": len(p.userIDs) > 0}, p.dynamic.sql != "")
	if p.dynamic.sql != "" {
		sc.includeSidecars()
	}
	out.Files = len(sc.files)
	out.Scanned = sc.bytes
	out.SQL = p.equivalent(sc)
	out.Rows = []logRow{}
	defer func() {
		elapsed := time.Since(start)
		out.Took = elapsed.Milliseconds()
		s.stats.queries.Add(1)
		s.stats.queryBytes.Add(uint64(sc.bytes))
		s.stats.queryNanos.Add(uint64(elapsed))
		if err != nil {
			s.stats.queryFailures.Add(1)
		}
	}()
	if issue = sc.budget(); issue != nil {
		return out, queryError(issue)
	}
	cacheKey := resultKey(sc, identity(ctx), "console.search", in)
	if v, ok := s.cached(cacheKey); ok {
		out = v.(searchResult)
		out.cacheHit = true
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, done, issue := s.beginRead(ctx, sc)
	if issue != nil {
		return out, queryError(issue)
	}
	defer done()
	where, err := s.searchCondition(ctx, c, sc, p)
	if err != nil {
		return out, err
	}
	out.Histogram, out.Total, err = histogram(ctx, c, sc, where)
	if err != nil {
		return out, err
	}
	if p.cursor != nil && p.cursor.Ref != "" {
		where.add("(timestamp,log_id,record_ref) < (make_timestamp(?),?,?)", p.cursor.Time.UnixMicro(), p.cursor.ID, p.cursor.Ref)
	} else if p.cursor != nil {
		where.add("(timestamp,log_id) < (make_timestamp(?),?)", p.cursor.Time.UnixMicro(), p.cursor.ID)
	}
	src, args := sc.source()
	query := src + "SELECT log_id,timestamp,level,service,trace_id,msg_preview,has_payload,octet_length(encode(message))>1024,record_ref FROM logs WHERE " + where.sql + " ORDER BY timestamp DESC, log_id DESC, record_ref DESC LIMIT ?"
	args = append(args, where.args...)
	rows, err := c.QueryContext(ctx, query, append(args, p.limit+1)...)
	if err != nil {
		return out, queryError(dbError(ctx, err))
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Rows) == p.limit {
			last := out.Rows[p.limit-1]
			cursor, _ := json.Marshal(cursorPoint{last.Timestamp, last.ID, last.Ref})
			out.Cursor = base64.RawURLEncoding.EncodeToString(cursor)
			out.Truncated = true
			break
		}
		var row logRow
		if err = rows.Scan(&row.ID, &row.Timestamp, &row.Level, &row.Service, &row.Trace, &row.Message, &row.Payload, &row.Truncated, &row.Ref); err != nil {
			return out, err
		}
		row.Message = preview(row.Message, 1024)
		row.Truncated = row.Truncated || row.Payload
		out.Truncated = out.Truncated || row.Truncated
		out.Rows = append(out.Rows, row)
	}
	if err = rows.Err(); err != nil {
		return out, queryError(dbError(ctx, err))
	}
	s.remember(sc, cacheKey, out)
	return out, nil
}

// countLogs is how many records a search would find.
func (s *store) countLogs(ctx context.Context, in searchRequest) (n int64, err error) {
	p, err := buildSearch(in, identity(ctx))
	if err != nil {
		return 0, err
	}
	release, ok := s.acquireQuery(ctx, identity(ctx).TenantID)
	if !ok {
		return 0, limited()
	}
	defer release()
	s.pins.RLock()
	defer s.pins.RUnlock()
	sc, issue := s.snapshot(p.sel)
	if issue != nil {
		return 0, queryError(issue)
	}
	if len(sc.files) == 0 {
		return 0, nil
	}
	sc.project(map[string]bool{"level": true, "service": true, "message": true, "has_payload": true, "log_id": true, "record_ref": true}, p.dynamic.sql != "")
	if p.dynamic.sql != "" {
		sc.includeSidecars()
	}
	if issue = sc.budget(); issue != nil {
		return 0, queryError(issue)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, done, issue := s.beginRead(ctx, sc)
	if issue != nil {
		return 0, queryError(issue)
	}
	defer done()
	where, err := s.searchCondition(ctx, c, sc, p)
	if err != nil {
		return 0, err
	}
	src, args := sc.source()
	if err := c.QueryRowContext(ctx, src+"SELECT count(*) FROM logs WHERE "+where.sql, append(args, where.args...)...).Scan(&n); err != nil {
		return 0, queryError(dbError(ctx, err))
	}
	return n, nil
}

func (a *application) searchLogs(_ http.ResponseWriter, r *http.Request) (any, error) {
	started := time.Now()
	actor := identity(r.Context())
	var in searchRequest
	if err := bodyJSON(r, &in); err != nil {
		if auditErr := a.auditInvalid(actor, "console", "search_logs", "INVALID_REQUEST"); auditErr != nil {
			return nil, auditErr
		}
		return nil, err
	}
	var result searchResult
	err := a.countQuery(actor.TenantID, "console")
	if err == nil {
		result, err = a.search(r.Context(), in)
	}
	status := "OK"
	if err != nil {
		status = internalError.Code
		var api *apiError
		if errors.As(err, &api) {
			status = api.body.Code
		}
	}
	// Do not put raw keywords, cursors or attribute values into the audit.
	entry := map[string]any{
		"ts": started.UTC(), "actor": actor.ID, "source_ip": actor.IP, "caller": "console", "tool": "search_logs",
		"sql": result.SQL, "status": status, "cache_hit": result.cacheHit, "scanned_bytes": result.Scanned,
		"took_ms": time.Since(started).Milliseconds(), "filter_count": len(in.Filters),
	}
	if status == "OK" {
		entry["input"] = window{in.From, in.To}
	}
	if auditErr := a.auditQuery(actor, entry); auditErr != nil {
		return nil, auditErr
	}
	return result, err
}

func (a *application) logPayload(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	out, issue := a.run(r.Context(), "console", payloadInput{ID: r.PathValue("id"), Field: q.Get("field"), Timestamp: q.Get("timestamp"), Service: q.Get("service"), Ref: q.Get("record_ref")})
	return out, queryError(issue)
}
func (a *application) logDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	if id == "" || len(id) > 256 {
		return nil, invalid("Invalid log_id")
	}
	q := r.URL.Query()
	data, issue := a.run(r.Context(), "console", detailInput{ID: id, Timestamp: q.Get("timestamp"), Service: q.Get("service"), Ref: q.Get("record_ref")})
	if issue != nil {
		return nil, queryError(issue)
	}
	res := data.(result)
	if res.Count == 0 {
		return nil, missing()
	}
	out := map[string]any{"truncated": res.Truncated}
	for i, col := range res.Columns {
		out[col] = res.Rows[0][i]
	}
	return out, nil
}
func (a *application) traceDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	in := traceInput{Trace: r.PathValue("id")}
	q := r.URL.Query()
	if q.Has("from") || q.Has("to") {
		in.Range = &window{q.Get("from"), q.Get("to")}
	}
	out, issue := a.run(r.Context(), "console", in)
	return out, queryError(issue)
}
