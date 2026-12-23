package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type selection struct {
	sourceID                               string
	window                                 *window
	access                                 principal
	tenant                                 string
	services                               []string
	service, logID, trace, keyword, userID string
}

type mask struct {
	file string
	ids  []string
}

type scan struct {
	columns    map[string]bool
	paths      []string
	files      []part
	masks      []mask
	bytes      int64
	services   []string
	start, end time.Time
	from, to   time.Time
	revision   uint64
}

func parseWindow(w *window) (time.Time, time.Time, *problem) {
	if w == nil {
		return time.Time{}, time.Time{}, badRange
	}
	from, e1 := time.Parse(time.RFC3339Nano, w.From)
	to, e2 := time.Parse(time.RFC3339Nano, w.To)
	if e1 != nil || e2 != nil || !from.Before(to) || from.Year() < 1 {
		return time.Time{}, time.Time{}, badRange
	}
	return ceilMicro(from), ceilMicro(to), nil
}
func ceilMicro(t time.Time) time.Time {
	return t.UTC().Add(time.Microsecond - time.Nanosecond).Truncate(time.Microsecond)
}

// Only authorized files can become scan candidates. Apply the exact time
// bound again to rows, including schema, trace, payload and aggregate queries.
// Snapshots refer to immutable parts. pins keeps retired objects available
// until the last in-flight reader releases its snapshot.
func (s *store) snapshot(sel selection) (scan, *problem) {
	var sc scan
	if sel.tenant == "" {
		sel.tenant = sel.access.TenantID
	}
	// An unnamed tenant means the default one, never all of them.
	sel.tenant = tenantOrDefault(sel.tenant)
	if sel.window != nil {
		var issue *problem
		sc.from, sc.to, issue = parseWindow(sel.window)
		if issue != nil {
			return sc, issue
		}
	}
	if sel.access.Since.After(sc.from) {
		sc.from = ceilMicro(sel.access.Since)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sc.revision = s.revision
	if !sc.to.IsZero() && !sc.from.Before(sc.to) {
		return sc, nil
	}
	received := idMillis(sel.logID)
	for _, p := range s.files {
		if tenantOrDefault(p.Tenant) != sel.tenant || !sel.access.allows(p.Service) || p.End.Before(sc.from) || !sc.to.IsZero() && !p.Start.Before(sc.to) || !p.Summary.maySample(sel.sourceID, "", true) {
			continue
		}
		ids := s.hidden[p.Path]
		if p.Rows > 0 && len(ids) >= p.Rows {
			continue
		}
		if len(sc.services) < 20 && !slices.Contains(sc.services, p.Service) {
			sc.services = append(sc.services, p.Service)
		}
		if sc.start.IsZero() || p.Start.Before(sc.start) {
			sc.start = p.Start
		}
		if sc.end.IsZero() || p.End.After(sc.end) {
			sc.end = p.End
		}
		if sel.service != "" && p.Service != sel.service || len(sel.services) > 0 && !slices.Contains(sel.services, p.Service) ||
			sel.trace != "" && !p.Traces.mayHave(sel.trace) ||
			sel.userID != "" && !p.Users.mayHave(sel.userID) ||
			sel.logID != "" && (received != 0 && p.IDTimePruning && !p.received(received) || !p.Logs.mayHave(sel.logID)) || !p.Trigrams.mayContain(sel.keyword) {
			continue
		}
		if !p.selectGroups(sel, sc.from, sc.to) {
			continue
		}
		path := s.path(p.Path)
		sc.paths = append(sc.paths, path)
		sc.files = append(sc.files, p)
		if len(ids) > 0 {
			sc.masks = append(sc.masks, mask{path, ids})
		}
		sc.bytes += p.projectionBytes(nil)
	}
	if !sc.start.IsZero() && sc.from.After(sc.start) {
		sc.start = sc.from
	}
	if !sc.to.IsZero() && !sc.end.Before(sc.to) {
		sc.end = sc.to.Add(-time.Microsecond)
	}
	return sc, nil
}

func (sc scan) source() (string, []any) {
	if len(sc.paths) == 0 {
		var cols []string
		for _, d := range strings.Split(columnDefs+", blob_ref VARCHAR", ",") {
			pair := strings.Fields(d)
			cols = append(cols, "NULL::"+pair[1]+" AS \""+pair[0]+"\"")
		}
		return "WITH logs AS (SELECT " + strings.Join(cols, ",") + " WHERE false) ", nil
	}
	args := []any{sc.paths}
	conditions := []string{"true"}
	if !sc.from.IsZero() {
		conditions = append(conditions, "timestamp >= make_timestamp(?)")
		args = append(args, sc.from.UnixMicro())
	}
	if !sc.to.IsZero() {
		conditions = append(conditions, "timestamp < make_timestamp(?)")
		args = append(args, sc.to.UnixMicro())
	}
	// Use one anti-join regardless of the number of files awaiting rewrite.
	// The same client ID may exist outside the deduplication window, so the
	// exclusion key must include the file as well as the ID.
	if len(sc.masks) > 0 {
		files := make([]string, len(sc.masks))
		ids := make([][]string, len(sc.masks))
		for i, m := range sc.masks {
			files[i] = m.file
			ids[i] = m.ids
		}
		conditions = append(conditions, `NOT EXISTS (SELECT 1 FROM (
            SELECT masked_file, unnest(masked_ids) AS masked_id FROM (
            SELECT unnest(?::VARCHAR[]) AS masked_file, unnest(?::VARCHAR[][]) AS masked_ids
            )) WHERE masked_file=filename AND masked_id=log_id)`)
		args = append(args, files, ids)
	}
	// Files created before user_id promotion are still readable. Only pay
	// for schema unification when a snapshot actually includes old files.
	opts := ""
	var legacy, promoted, oldRefs, newRefs bool
	for _, p := range sc.files {
		oldRefs = oldRefs || !p.RecordRefs
		newRefs = newRefs || p.RecordRefs
		if !p.promoted() {
			legacy = true
		} else {
			promoted = true
		}
	}
	if legacy && promoted || oldRefs && newRefs {
		opts = ", union_by_name=true"
	}
	// Pre-0.2.1 files do not store record_ref. Match the reader's actual
	// paths (including temporary range projections) to their durable
	// segment identity. Never expose local paths through the SQL surface.
	join := ""
	if oldRefs && (len(sc.columns) == 0 || sc.columns["record_ref"]) {
		var paths, refs []string
		for i, p := range sc.files {
			if !p.RecordRefs {
				paths = append(paths, sc.paths[i])
				refs = append(refs, batchReference(p.segmentID()))
			}
		}
		join = " LEFT JOIN (SELECT unnest(?::VARCHAR[]) AS old_file, unnest(?::VARCHAR[]) AS old_ref) ON filename=old_file"
		args = append([]any{sc.paths, paths, refs}, args[1:]...)
	}
	var cols []string
	for _, name := range append(slices.Clone(names), "blob_ref") {
		if len(sc.columns) > 0 && !sc.columns[name] {
			continue
		}
		switch {
		case name == "record_ref" && oldRefs && newRefs:
			name = "coalesce(record_ref,old_ref) AS record_ref"
		case name == "record_ref" && oldRefs:
			name = "old_ref AS record_ref"
		case name == "msg_preview":
			name = "coalesce(msg_preview,message) AS msg_preview"
		case name == "user_id" && legacy && promoted:
			name = "coalesce(user_id,json_extract_string(attributes, '/user_id')) AS user_id"
		case name == "user_id" && legacy:
			name = "json_extract_string(attributes, '/user_id') AS user_id"
		}
		cols = append(cols, name)
	}
	projection := strings.Join(cols, ",")
	return "WITH logs AS (SELECT " + projection + " FROM read_parquet(?, filename=true, hive_partitioning=false" + opts + ")" + join + " WHERE " + strings.Join(conditions, " AND ") + ") ", args
}

func (sc scan) budget() *problem {
	return scanBudget(sc.bytes, len(sc.paths))
}
func scanBudget(size int64, files int) *problem {
	if size > maxScan || files > maxFiles {
		return &problem{"SCAN_BUDGET_EXCEEDED", fmt.Sprintf("Estimated %d bytes across %d files", size, files), "Narrow the time range or filter by service"}
	}
	return nil
}
func (sc *scan) includeSidecars() {
	sc.bytes = 0
	for _, p := range sc.files {
		sc.bytes += p.projectionBytes(sc.columns) + p.payloadBytes()
	}
}
