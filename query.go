package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const maxScan = 64 << 20
const maxFiles = 2048

// Count the authorized trace in one scan. Keep up to 25 events at each
// end and the eight latest failures, even if cleanup buried them. Never
// rank the full set of decompressed messages. Only these bounded candidates
// enter the window. Keep both endpoints, prefer failures, then alternate
// from each end. Restore chronological order for the public preview.
const mcpTraceSQL = `SELECT ev.*, n, promoted FROM (
    SELECT *, slot > edges AS promoted FROM (
        SELECT n, side, edges, unnest(items) AS ev, generate_subscripts(items, 1) AS slot
        FROM (
            SELECT n, len(head) AS side, least(n, len(head) + len(tail)) AS edges,
                   list_concat(head, list_slice(tail, 1, greatest(n - len(head), 0)), failures) AS items
            FROM (
                SELECT count(*) AS n,
                       arg_min(e, (timestamp, log_id, record_ref), ?) AS head,
                       arg_max(e, (timestamp, log_id, record_ref), ?) AS tail,
                       arg_max(e, (timestamp, log_id, record_ref), 8)
                           FILTER (WHERE level IN ('ERROR', 'FATAL')) AS failures
                FROM (SELECT ` + fields + ` FROM logs WHERE trace_id = ?) AS e
            )
        )
    )
    QUALIFY row_number() OVER (PARTITION BY ev.timestamp, ev.log_id, ev.record_ref ORDER BY slot) = 1
    ORDER BY slot IN (1, side + 1) DESC, promoted DESC, ev.level IN ('ERROR', 'FATAL') DESC,
             (slot - 1) % side, slot LIMIT ?
) ORDER BY ev.timestamp, ev.log_id, ev.record_ref`

type window struct {
	From string `json:"from" jsonschema:"Inclusive RFC 3339 timestamp"`
	To   string `json:"to" jsonschema:"Exclusive RFC 3339 timestamp"`
}
type queryInput struct {
	Cluster bool   `json:"cluster,omitempty"`
	SQL     string `json:"sql"`
	Range   window `json:"time_range" jsonschema:"Required. Use the exact from and to values returned by get_log_schema or a narrower interval."`
	Limit   int    `json:"limit,omitempty"`
	Dry     bool   `json:"dry_run,omitempty"`
}
type schemaInput struct {
	Service string `json:"service,omitempty"`
}
type traceInput struct {
	Trace string  `json:"trace_id"`
	Range *window `json:"time_range,omitempty"`
}
type payloadInput struct {
	Ref       string `json:"record_ref,omitempty"`
	ID        string `json:"log_id"`
	Field     string `json:"field,omitempty" jsonschema:"Prefer one attribute path such as attributes.error or attributes.http.status. Use message or attributes to retrieve an entire field."`
	Timestamp string `json:"timestamp,omitempty"`
	Service   string `json:"service,omitempty"`
}

type result struct {
	TraceOmitted         int64    `json:"trace_omitted,omitempty"`
	ScopeLimited         bool     `json:"scope_limited,omitempty"`
	Columns              []string `json:"columns"`
	Rows                 [][]any  `json:"rows"`
	Count                int      `json:"row_count"`
	Truncated            bool     `json:"truncated"`
	MessageOnlyPreview   bool     `json:"message_only_preview,omitempty"`
	AttributePreviewRows []int    `json:"attribute_preview_rows,omitempty"`
	Bytes                int64    `json:"scanned_bytes"`
	Files                int      `json:"file_count"`
	Hints                []string `json:"hints"`
	PayloadIDs           []string `json:"payload_log_ids,omitempty"`
	LogIDs               []string `json:"log_ids,omitempty"`
}

func (s *store) run(ctx context.Context, caller string, input any) (data any, issue *problem) {
	started := time.Now()
	actor := identity(ctx)
	if actor.ID == "" && (caller == "mcp" || caller == "http") {
		return nil, &problem{"UNAUTHORIZED", "Missing request identity", "Check the Bearer token"}
	}
	if err := s.countQuery(actor.TenantID, caller); err != nil {
		var refused *apiError
		if errors.As(err, &refused) {
			return nil, &refused.body
		}
		return nil, internalError
	}
	s.pins.RLock()
	defer s.pins.RUnlock()
	var tool, statement, logID, trace string
	var sc scan
	var cacheHit bool
	defer func() {
		if cause := recover(); cause != nil {
			s.panicked("query", cause)
			data, issue = nil, internalError
		}
		s.stats.queries.Add(1)
		s.stats.queryNanos.Add(uint64(time.Since(started)))
		s.stats.queryBytes.Add(uint64(sc.bytes))
		code := "OK"
		if issue != nil {
			s.stats.queryFailures.Add(1)
			code = issue.Code
		}
		err := s.auditQuery(actor, map[string]any{
			"ts": started.UTC(), "actor": actor.ID, "source_ip": actor.IP, "caller": caller, "tool": tool, "sql": statement, "status": code,
			"cache_hit": cacheHit, "scanned_bytes": sc.bytes, "took_ms": time.Since(started).Milliseconds(), "input": input,
		})
		if err != nil {
			data = nil
			issue = internalError
		}
	}()
	var q plan
	var w *window
	var eventTime, reference string
	var dry, group bool
	switch in := input.(type) {
	case queryInput:
		tool = "query_logs"
		statement = in.SQL
		group = in.Cluster
		if in.Range.From == "" || in.Range.To == "" {
			return nil, badRange
		}
		w, dry = &in.Range, in.Dry
		if caller == "mcp" || actor.Type == "ai_read" {
			q, issue = compileFor(in.SQL, in.Limit, &s.filterMask)
		} else {
			q, issue = compileSQL(in.SQL, in.Limit)
		}
		if issue != nil {
			return nil, issue
		}
	case traceInput:
		tool = "get_trace_detail"
		trace = in.Trace
		if strings.TrimSpace(in.Trace) == "" || len(in.Trace) > 256 {
			return nil, &problem{"TRACE_REQUIRED", "A trace_id is required", "Select a trace_id from query_logs"}
		}
		w = in.Range
		q = plan{sql: "SELECT " + fields + " FROM logs WHERE trace_id = ? ORDER BY timestamp, log_id, record_ref LIMIT 51", args: []any{in.Trace}, limit: maxRows}
		if caller == "mcp" {
			q.sql = mcpTraceSQL
			q.args = []any{maxRows / 2, maxRows - maxRows/2, in.Trace, maxRows}
		}
	case schemaInput:
		tool = "get_log_schema"
		q.filter.sel.service = in.Service
		q.sql = "get_log_schema"
	case detailInput:
		tool = "log_detail"
		logID = in.ID
		q.sql = "SELECT " + fields
		eventTime, q.filter.sel.service, reference = in.Timestamp, in.Service, in.Ref
	case payloadInput:
		tool = "fetch_full_payload"
		logID = in.ID
		key, subfield := strings.CutPrefix(in.Field, "attributes.")
		if !validLogID(in.ID) || (in.Field != "" && in.Field != "message" && in.Field != "attributes" && (!subfield || !validName(key, 256))) {
			return nil, &problem{"INVALID_PAYLOAD", "Specify log_id and an optional field", "Use message, attributes or attributes.<key>"}
		}
		q.sql = "SELECT message, attributes, blob_ref, timestamp, service, record_ref"
		q.columns = map[string]bool{"log_id": true, "record_ref": true, "service": true, "message": true, "attributes": true, "blob_ref": true}
		eventTime, q.filter.sel.service, reference = in.Timestamp, in.Service, in.Ref
	default:
		return nil, internalError
	}
	if tool == "log_detail" || tool == "fetch_full_payload" {
		q.sql += " FROM logs WHERE log_id = ?"
		q.args, q.limit = []any{logID}, 1
		if reference != "" {
			if !validRecordRef(reference) {
				return nil, &problem{"INVALID_REFERENCE", "Invalid record_ref", "Use the record_ref from the matching row."}
			}
			q.sql += " AND record_ref = ?"
			q.args = append(q.args, reference)
		}
		if caller == "mcp" && tool == "fetch_full_payload" && reference == "" {
			// A log ID can outlive the replay window. Check for a second
			// authorized match before opening either event's sidecar.
			q.sql += " LIMIT 2"
		} else {
			q.sql += " ORDER BY timestamp DESC, record_ref DESC LIMIT 1"
		}
	}
	if statement == "" {
		statement = q.sql
	}
	// Client-supplied IDs can be reused after the deduplication window.
	// Pin an opened search row to its original event even after later writes.
	if eventTime != "" {
		t, err := time.Parse(time.RFC3339Nano, eventTime)
		if err != nil || t.Nanosecond()%1000 != 0 {
			return nil, badRange
		}
		w = &window{From: eventTime, To: t.Add(time.Microsecond).Format(time.RFC3339Nano)}
	}
	release, ok := s.acquireQuery(ctx, actor.TenantID)
	if !ok {
		return nil, &problem{"BUSY", "Query concurrency limit reached", "Retry shortly"}
	}
	defer release()
	sel := q.filter.sel
	sel.window, sel.access = w, actor
	sel.tenant = actor.TenantID
	if logID != "" {
		sel.logID = logID
	}
	if trace != "" {
		sel.trace = trace
	}
	sc, issue = s.snapshot(sel)
	if issue != nil {
		return nil, issue
	}
	if tool == "get_log_schema" {
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return s.schemaLookup(deadline, &sc, caller == "mcp" || actor.Type == "ai_read")
	}
	q.filter.useIndexes(sc.files)
	readPayloads := q.filter.dynamic.sql != "" || len(q.projections) > 0
	sc.project(q.columns, readPayloads)
	if readPayloads {
		sc.includeSidecars()
	}
	res := result{Rows: [][]any{}, Columns: []string{}, Hints: []string{}, Bytes: sc.bytes, Files: len(sc.paths)}
	budget := sc.budget()
	if q.filter.hide != nil && sel.keyword != "" {
		// Files without the letters searched for are skipped. How many that are
		// would tell an AI about text it cannot see, so it gets the number before.
		sel.keyword = ""
		if all, problem := s.snapshot(sel); problem == nil {
			all.project(q.columns, readPayloads)
			if readPayloads {
				all.includeSidecars()
			}
			res.Bytes, res.Files = all.bytes, len(all.paths)
			if budget != nil {
				budget = all.budget()
			}
		}
	}
	if dry {
		if budget != nil {
			res.Hints = append(res.Hints, "Over budget. Reduce the time range or filter by service.")
		}
		return res, nil
	}
	if budget != nil {
		return nil, budget
	}
	cacheable := tool == "query_logs" || tool == "get_trace_detail"
	var cacheKey string
	if cacheable {
		cacheKey = resultKey(sc, actor, caller+"."+tool, input)
		if value, ok := s.cached(cacheKey); ok {
			cacheHit = true
			return value, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, done, issue := s.beginRead(ctx, sc)
	if issue != nil {
		return nil, issue
	}
	defer done()
	src, args := sc.source()
	switch in := input.(type) {
	case payloadInput:
		body, issue := s.payload(ctx, sc, tx, src+q.sql, append(args, q.args...), in, caller == "mcp")
		if issue != nil {
			return nil, issue
		}
		if caller == "mcp" || actor.Type == "ai_read" {
			for k, v := range body {
				if k != "timestamp" && k != "source_truncated" {
					body[k] = s.redact.mask(v)
				}
			}
		}
		// Select after redaction. Requesting an individual key must not
		// bypass masking of sensitive field names in the parent object.
		if key, ok := strings.CutPrefix(in.Field, "attributes."); ok {
			raw := body["attributes"]
			attrs := decodeObject(raw)
			item, found := pathValue(attrs, key)
			if !found {
				return nil, s.missingAttribute(raw, key)
			}
			field := in.Field
			if caller == "mcp" || actor.Type == "ai_read" {
				field = s.redact.text(field)
			}
			out := map[string]string{"log_id": body["log_id"], "field": field, "value": asText(item)}
			// Keep the wire value as text. Preserve the original JSON type
			// and the field to read when a literal message key takes priority.
			if caller == "mcp" {
				out["service"], out["record_ref"] = body["service"], body["record_ref"]
				if body["source_truncated"] != "" {
					out["source_truncated"] = body["source_truncated"]
				}
				s.describePayloadField(out, attrs, key, item)
			}
			return out, nil
		}
		return body, nil
	}
	if strings.Contains(q.sql, "@filters@") {
		where, err := s.searchCondition(ctx, tx, sc, q.filter)
		if err != nil {
			var api *apiError
			if errors.As(err, &api) {
				return nil, &api.body
			}
			return nil, dbError(ctx, err)
		}
		q.sql = strings.Replace(q.sql, "@filters@", where.sql, 1)
		q.args = where.args
	}
	rows, err := tx.QueryContext(ctx, src+q.sql, append(args, q.args...)...)
	if err != nil {
		return nil, dbError(ctx, err)
	}
	defer rows.Close()
	res.Columns, err = rows.Columns()
	if err != nil {
		return nil, dbError(ctx, err)
	}
	width := len(res.Columns)
	tracePreview := caller == "mcp" && tool == "get_trace_detail"
	if tracePreview {
		res.Columns = res.Columns[: width-2 : width-2]
		// Describe the reader's permissions independently of whether the
		// requested trace has events outside those permissions.
		if len(actor.Services) > 0 || !actor.Since.IsZero() {
			res.ScopeLimited = true
			hint := "The read key limits trace visibility."
			if len(actor.Services) == 1 {
				hint = "The read key limits trace visibility to one service. Other services cannot be inspected with this key."
			}
			res.Hints = append(res.Hints, hint+" A caller's symptom cannot identify an unseen dependency or its error.")
		}
	}
	if len(q.projections) > 0 {
		res.Columns = res.Columns[:width-2]
		for _, col := range q.projections {
			res.Columns[col.slot] = col.label
		}
	}
	logColumn := slices.Index(res.Columns, "log_id")
	payloadColumn := slices.Index(res.Columns, "has_payload")
	if q.columns == nil {
		if slot := slices.Index(res.Columns, "attributes"); slot >= 0 {
			q.attributes = []int{slot}
		}
	}
	// MCP presents a named log_id on every ordinary row. HTTP clients
	// depend on SQL projection order and get an aligned ID array instead.
	separateIDs := q.addLogID && caller != "mcp" && !group
	moreRows, promotedError := false, false
	// A trace includes both message and attributes. With a partial SQL
	// projection we cannot infer which field triggered the sidecar flag.
	messageOnly := tracePreview
	for rows.Next() {
		if res.Count >= q.limit {
			res.Truncated = true
			moreRows = true
			break
		}
		row := make([]any, width)
		ptrs := make([]any, len(row))
		for i := range row {
			ptrs[i] = &row[i]
		}
		var total int64
		var promoted bool
		if tracePreview {
			ptrs[width-2], ptrs[width-1] = &total, &promoted
		}
		if err = rows.Scan(ptrs...); err != nil {
			return nil, dbError(ctx, err)
		}
		if tracePreview {
			row = row[: width-2 : width-2]
			promotedError = promotedError || promoted
			if total > maxRows {
				res.TraceOmitted = total - maxRows
				res.Truncated = true
				moreRows = true
			}
		}
		if len(q.projections) > 0 {
			if issue = s.projectAttributes(ctx, sc, q.projections, row, logColumn, caller == "mcp" || actor.Type == "ai_read"); issue != nil {
				return nil, issue
			}
			clear(row[len(res.Columns):])
			row = row[:len(res.Columns):len(res.Columns)]
		}
		// A storage marker is not an event attribute. Use the existing
		// payload flags instead of suggesting a fictional key to the model.
		if (caller == "mcp" || actor.Type == "ai_read") && payloadColumn >= 0 && row[payloadColumn] == true {
			for _, slot := range q.attributes {
				if row[slot] == payloadAttributes {
					messageOnly = false
					row[slot] = nil
				}
			}
		}
		shortened := false
		for i, v := range row {
			if val, ok := v.(string); ok {
				if caller == "mcp" || actor.Type == "ai_read" {
					val = s.redact.mask(val)
					row[i] = val
				}
				if len(val) > 1024 {
					row[i] = preview(val, 1024)
					res.Truncated = true
					shortened = true
					if tracePreview && res.Columns[i] == "attributes" {
						// Identify the visible row even when its log ID is reused.
						// A 1–4 KiB object is inline on disk but incomplete here.
						res.AttributePreviewRows = append(res.AttributePreviewRows, res.Count)
					}
					if res.Columns[i] != "message" && res.Columns[i] != "msg_preview" {
						messageOnly = false
					}
				}
			}
			if res.Columns[i] == "has_payload" && v == true {
				res.Truncated = true
			}
		}
		// Compact rows are deliberately positional. Name the visible IDs
		// that have sidecars to avoid a second lookup on an adjacent event.
		if logColumn >= 0 {
			if id, ok := row[logColumn].(string); ok {
				if shortened || payloadColumn >= 0 && row[payloadColumn] == true {
					res.PayloadIDs = append(res.PayloadIDs, id)
				}
				if separateIDs {
					res.LogIDs = append(res.LogIDs, id)
				}
			}
		}
		if q.checkPayload {
			row = row[:len(row)-1]
		}
		if separateIDs {
			row = row[:len(row)-1]
		}
		res.Rows = append(res.Rows, row)
		res.Count++
	}
	if q.checkPayload {
		res.Columns = res.Columns[:len(res.Columns)-1]
	}
	if separateIDs {
		res.Columns = res.Columns[:len(res.Columns)-1]
	}
	if err = rows.Err(); err != nil {
		return nil, dbError(ctx, err)
	}
	if caller == "mcp" && tool == "query_logs" && !group && res.Count > 0 && slices.Contains(res.Columns, "trace_id") {
		res.Hints = append(res.Hints, "Use get_trace_detail with a non-empty trace_id from a matching row to inspect related events.")
	}
	if moreRows {
		if promotedError {
			res.Hints = append(res.Hints, "The preview includes recent failures and events from both ends. Use query_logs with this trace_id and a narrower time range to inspect omitted events.")
		} else if tracePreview {
			res.Hints = append(res.Hints, "The first and last 25 events are shown. Use query_logs with this trace_id and a narrower time range to inspect omitted events.")
		} else if q.aggregate {
			res.Hints = append(res.Hints, "More groups exist. Each returned aggregate covers all matching events in its group.")
		} else {
			res.Hints = append(res.Hints, "More rows matched than the requested limit. Refine the filters or use an aggregate for exact totals.")
		}
	}
	visibleFailures := 0
	// The preview is sorted by time, then by identifiers. A tie breaker
	// does not show which event occurred first. Check only authorized rows.
	tied := false
	if stamp := slices.Index(res.Columns, "timestamp"); tracePreview && stamp >= 0 {
		for i := 1; i < len(res.Rows); i++ {
			if res.Rows[i][stamp] == res.Rows[i-1][stamp] {
				tied = true
				res.Hints = append(res.Hints, "Some events have the same timestamp. Their row order cannot establish which occurred first. Match the service and message.")
				break
			}
		}
	}
	if tracePreview && len(res.PayloadIDs) > 0 && logColumn >= 0 {
		// A referenced ID may also belong to a visible inline event.
		// Count matches across all authorized rows in the preview.
		counts := make(map[string]int, len(res.Rows))
		level := slices.Index(res.Columns, "level")
		for _, row := range res.Rows {
			if level >= 0 && (row[level] == "ERROR" || row[level] == "FATAL") {
				visibleFailures++
			}
			if id, ok := row[logColumn].(string); ok {
				counts[id]++
			}
		}
		hint := ""
		if len(res.PayloadIDs) > 1 && !tied {
			hint = "The payload_log_ids follow the events from earliest to latest. Different attempts can have different failures. Match the requested event before reading its payload."
		}
		for _, id := range res.PayloadIDs {
			if counts[id] > 1 {
				hint = "Events share a log_id. They are shown from earliest to latest. Include record_ref from the requested row in fetch_full_payload."
				if tied {
					hint = "Events share a log_id. Include record_ref from the requested row in fetch_full_payload."
				}
				break
			}
		}
		if hint != "" {
			res.Hints = append(res.Hints, hint)
		}
	}
	if messageOnly && len(res.PayloadIDs) > 0 {
		// This flag describes the query preview only. It does not override
		// a separate ingestion marker on an oversized message or attribute.
		res.MessageOnlyPreview = true
		res.Hints = append(res.Hints, "Only message text was shortened. Use fetch_full_payload with field=message and a log_id in payload_log_ids to read the full message.")
	} else if visibleFailures > 1 {
		// A recovery failure may be inline even if the earlier error needs a separate read.
		res.Hints = append(res.Hints, "Each failure has its own details. Use the visible attributes of the requested event. Call fetch_full_payload only for a missing field on that event.")
	} else if caller == "mcp" && len(res.PayloadIDs) > 0 {
		res.Hints = append(res.Hints, "Use fetch_full_payload for a log_id in payload_log_ids. Request a single field, e.g. attributes.error for an exception, or message for the complete text.")
	} else if res.Truncated && !moreRows {
		res.Hints = append(res.Hints, "Narrow the query or use fetch_full_payload with log_id.")
	}
	if res.Count == 0 && caller == "mcp" && tool == "get_trace_detail" {
		// Describe only the filter supplied by the caller. Never probe for
		// events beyond the requested interval or outside the key's scope.
		if w != nil {
			res.Hints = append(res.Hints, "No events are visible for this trace_id in that time window. If no interval was requested, retry the same trace_id without time_range. The read key still limits visibility.")
		} else {
			res.Hints = append(res.Hints, "No events are visible for this trace_id in the requested scope and time range. Other traces cannot establish its cause.")
		}
	} else if res.Count == 0 {
		if caller == "mcp" && tool == "query_logs" && strings.Contains(q.filter.dynamic.sql, "attributes") {
			res.Hints = append(res.Hints, "Attribute keys vary by event. Try the known event filters without attribute conditions, select trace_id and follow a matching request.")
		}
		if len(sc.services) > 0 {
			hint := strings.Join(sc.services, ", ")
			if caller == "mcp" || actor.Type == "ai_read" {
				hint = s.redact.mask(hint)
			}
			res.Hints = append(res.Hints, "Candidate services: "+preview(hint, 960))
		}
		if !sc.start.IsZero() {
			res.Hints = append(res.Hints, "File timestamps: "+sc.start.Format(time.RFC3339Nano)+" to "+sc.end.Format(time.RFC3339Nano))
		}
		if len(res.Hints) == 0 {
			res.Hints = append(res.Hints, "Check get_log_schema for available timestamps.")
		}
	}
	if group {
		res, issue = cluster(res)
		if issue != nil {
			return nil, issue
		}
	}
	if cacheable {
		s.remember(sc, cacheKey, res)
	}
	return res, nil
}

func dbError(ctx context.Context, err error) *problem {
	if ctx.Err() != nil {
		return &problem{"TIMEOUT", "Query timed out", "Narrow the time range"}
	}
	slog.Warn("DuckDB query failed", "error", err)
	return &problem{"QUERY_FAILED", "The query could not be executed", "Check column types and GROUP BY expressions or narrow the time range"}
}

func (s *store) payload(ctx context.Context, sc scan, c *sql.Conn, statement string, args []any, in payloadInput, identify bool) (map[string]string, *problem) {
	var message, attrs, ref, service, recordRef string
	var eventTime time.Time
	rows, err := c.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(ctx, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, dbError(ctx, err)
		}
		return nil, &problem{"NOT_FOUND", "No matching log_id", "Use an ID from query_logs"}
	}
	if err := rows.Scan(&message, &attrs, &ref, &eventTime, &service, &recordRef); err != nil {
		return nil, dbError(ctx, err)
	}
	if rows.Next() {
		return nil, &problem{"AMBIGUOUS_LOG_ID", "Multiple visible events match this log_id",
			"Retry fetch_full_payload with the record_ref from the requested event. Use get_trace_detail or select log_id, record_ref with query_logs to find it."}
	}
	if err := rows.Err(); err != nil {
		return nil, dbError(ctx, err)
	}
	body := map[string]string{"message": message, "attributes": attrs}
	if ref != "" {
		body, err = s.fullBody(ctx, sc.files, ref, in.ID)
		if err != nil {
			return nil, archiveProblem(err)
		}
	}
	// A stored prefix is not a complete message, even when it fits in a
	// single MCP result. Check the reserved ingestion marker before a field
	// projection can discard it. Do not forward raw sizes or log contents.
	truncated := false
	if identify && strings.Contains(body["attributes"], `"cairn.truncated"`) {
		sizes, _ := decodeObject(body["attributes"])["cairn.truncated"].(map[string]any)
		truncated = (in.Field == "" || in.Field == "message") && sizes["message"] != nil ||
			in.Field != "message" && sizes["attributes"] != nil
	}
	if strings.HasPrefix(in.Field, "attributes.") {
		body = map[string]string{"attributes": body["attributes"]}
	} else if in.Field != "" {
		body = map[string]string{in.Field: body[in.Field]}
	} else {
		body["timestamp"] = eventTime.UTC().Format(time.RFC3339Nano)
	}
	body["log_id"] = in.ID
	if identify {
		// Use the selected, authorized row even when reading its sidecar.
		// Payload contents and caller-supplied selectors cannot supply identity.
		body["service"], body["record_ref"] = service, recordRef
		if truncated {
			body["source_truncated"] = "true"
		}
	}
	return body, nil
}
