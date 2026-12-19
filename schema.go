package main

import (
	"context"
	"slices"
	"strings"
	"time"
)

const payloadAttributes = `{"payload_in_sidecar":true}`

// File statistics are safe to use only for files wholly inside the reader's
// scope with no deletion masks. An unbounded schema request must never walk
// an entire remote bucket to guess a handful of common attribute names.
type fileSummary struct {
	Levels   map[string]int
	Keys     map[string]int
	Bindings bloom `json:",omitempty"`
}

func (f *fileSummary) observe(e event, sample bool) {
	if f.Levels == nil {
		f.Levels = map[string]int{}
		f.Keys = map[string]int{}
		f.Bindings = newBloom(128)
	}
	f.Levels[e.Level]++
	if !sample && !strings.Contains(e.Attributes, "cairn.source_id") && !strings.Contains(e.Attributes, "parse_error") && !strings.Contains(e.Attributes, `\u`) {
		return
	}
	attrs := decodeObject(e.Attributes)
	source, _ := attrs["cairn.source_id"].(string)
	if source != "" {
		f.Bindings.add("source:" + source)
	}
	if attrs["parse_error"] == true {
		f.Bindings.add("failed:" + source)
		if id, ok := attrs["cairn.parser_id"].(string); ok {
			f.Bindings.add("parser:" + id)
		}
	}
	if sample {
		for k := range attrs {
			if len(k) <= 256 && (len(f.Keys) < 64 || f.Keys[k] != 0) {
				f.Keys[k]++
			}
		}
	}
}

func (f fileSummary) maySample(source, parser string, backtest bool) bool {
	if source != "" {
		prefix := "failed:"
		if backtest {
			prefix = "source:"
		}
		if !f.Bindings.mayHave(prefix + source) {
			return false
		}
	}
	return parser == "" || f.Bindings.mayHave("parser:"+parser)
}

func commonNames(freq map[string]int, limit int) []string {
	result := make([]string, 0, len(freq))
	for k := range freq {
		result = append(result, k)
	}
	slices.SortFunc(result, func(a, b string) int {
		if freq[a] != freq[b] {
			return freq[b] - freq[a]
		}
		return strings.Compare(a, b)
	})
	return result[:min(limit, len(result))]
}

type schemaFacts struct {
	fileSummary
	services         map[string]int
	earliest, latest time.Time
	truncated        bool
}

func (f *schemaFacts) include(service string, n int, start, end time.Time, stats fileSummary) {
	if n == 0 {
		return
	}
	if f.earliest.IsZero() || start.Before(f.earliest) {
		f.earliest = start
	}
	if end.After(f.latest) {
		f.latest = end
	}
	if len(f.services) < 8192 || f.services[service] > 0 {
		f.services[service] += n
	} else {
		f.truncated = true
	}
	for k, v := range stats.Levels {
		f.Levels[k] += v
	}
	for k, v := range stats.Keys {
		if len(f.Keys) < 4096 || f.Keys[k] > 0 {
			f.Keys[k] += v
		}
	}
}

func (s *store) schemaLookup(ctx context.Context, sc *scan, ai bool) (any, *problem) {
	facts := schemaFacts{services: map[string]int{}, fileSummary: fileSummary{Levels: map[string]int{}, Keys: map[string]int{}}}
	masks := map[string][]string{}
	for _, m := range sc.masks {
		masks[m.file] = m.ids
	}
	rest := scan{from: sc.from, to: sc.to}
	for i, p := range sc.files {
		path := sc.paths[i]
		if p.Summary.Levels != nil && len(masks[path]) == 0 && !p.Start.Before(sc.from) && (sc.to.IsZero() || p.End.Before(sc.to)) {
			facts.include(p.Service, p.Rows, p.Start, p.End, p.Summary)
			continue
		}
		if len(p.Groups) > 0 {
			var inspect []int
			for j, g := range p.Groups {
				if len(p.selected) != 0 {
					if _, ok := slices.BinarySearch(p.selected, j); !ok {
						continue
					}
				}
				if g.Summary.Levels != nil && !g.Start.Before(sc.from) && (sc.to.IsZero() || g.End.Before(sc.to)) &&
					!slices.ContainsFunc(masks[path], g.Logs.mayHave) {
					facts.include(p.Service, g.Rows, g.Start, g.End, g.Summary)
				} else {
					inspect = append(inspect, j)
				}
			}
			if len(inspect) == 0 {
				continue
			}
			p.selected = inspect
		}
		if len(rest.files) >= maxFiles || rest.bytes+p.projectionBytes(nil) > maxScan {
			facts.truncated = true
			continue
		}
		rest.files = append(rest.files, p)
		rest.paths = append(rest.paths, path)
		rest.bytes += p.projectionBytes(nil)
		if ids := masks[path]; len(ids) > 0 {
			rest.masks = append(rest.masks, mask{path, ids})
		}
	}
	sc.bytes = rest.bytes
	if len(rest.files) > 0 {
		c, done, issue := s.beginRead(ctx, rest)
		if issue != nil {
			return nil, issue
		}
		defer done()
		src, args := rest.source()
		rows, err := c.QueryContext(ctx, src+`SELECT service,level,min(timestamp),max(timestamp),count(*) FROM logs GROUP BY 1,2 ORDER BY 5 DESC LIMIT 1025`, args...)
		if err != nil {
			return nil, dbError(ctx, err)
		}
		defer rows.Close()
		for i := 0; rows.Next(); i++ {
			if i >= 1024 {
				facts.truncated = true
				break
			}
			var service, level string
			var start, end time.Time
			var n int
			if err = rows.Scan(&service, &level, &start, &end, &n); err != nil {
				return nil, dbError(ctx, err)
			}
			facts.include(service, n, start, end, fileSummary{Levels: map[string]int{level: n}})
		}
		if err = rows.Err(); err != nil {
			return nil, dbError(ctx, err)
		}
		rows.Close()
		// A mask or the key's earliest timestamp makes whole-file
		// statistics unsafe. Recover keys only from sampled, visible rows.
		rows, err = c.QueryContext(ctx, src+"SELECT log_id,attributes,blob_ref FROM logs LIMIT 501", args...)
		if err != nil {
			return nil, dbError(ctx, err)
		}
		defer rows.Close()
		remaining := min(int64(8<<20), maxScan-sc.bytes)
		frames := 0
		for i := 0; rows.Next(); i++ {
			if i >= 500 {
				facts.truncated = true
				break
			}
			var attrs, id, ref string
			if err = rows.Scan(&id, &attrs, &ref); err != nil {
				return nil, dbError(ctx, err)
			}
			if attrs == payloadAttributes && ref != "" {
				// A legacy single-event object fits within the ingest cap.
				size := int64(2 * maxBatch)
				if strings.Contains(ref, "#") {
					frame, err := parseFrame(ref)
					if err != nil {
						return nil, archiveProblem(err)
					}
					size = frame.size
				}
				if frames >= 64 || size > remaining {
					facts.truncated = true
					continue
				}
				frames++
				remaining -= size
				sc.bytes += size
				body, err := s.fullBody(ctx, rest.files, ref, id)
				if err != nil {
					return nil, archiveProblem(err)
				}
				attrs = body["attributes"]
			}
			for k := range decodeObject(attrs) {
				if len(k) <= 256 && (len(facts.Keys) < 4096 || facts.Keys[k] > 0) {
					facts.Keys[k]++
				}
			}
		}
		if err = rows.Err(); err != nil {
			return nil, dbError(ctx, err)
		}
	}
	types := map[string]string{}
	for _, def := range strings.Split(columnDefs, ",") {
		pair := strings.Fields(def)
		types[pair[0]] = pair[1]
	}
	names := func(freq map[string]int, limit int) []string {
		list := commonNames(freq, limit)
		if ai {
			for i, name := range list {
				list[i] = preview(s.redact.mask(name), 1024)
			}
		}
		return list
	}
	out := map[string]any{"table": "logs", "columns": types, "services": names(facts.services, maxRows),
		"levels": names(facts.Levels, maxRows), "attribute_keys": names(facts.Keys, 20),
		"truncated": facts.truncated || len(facts.services) > maxRows || len(facts.Levels) > maxRows || len(facts.Keys) > 20}
	if ai && len(facts.Keys) > 0 {
		out["hints"] = []string{"Start with minimal filters. Use trace_id to correlate events. Attributes are sparse."}
	}
	if !facts.earliest.IsZero() {
		out["time_range"] = window{facts.earliest.Format(time.RFC3339Nano), facts.latest.Add(time.Microsecond).Format(time.RFC3339Nano)}
	}
	return out, nil
}
