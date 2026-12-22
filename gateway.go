package main

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Only post-policy, bounded responses enter the cache. Hashing the caller,
// scope, query and catalog generation keeps keys independent across readers.
type cacheEntry struct {
	at   time.Time
	data any
}
type resultCache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
}

func (c *resultCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}
func resultKey(sc scan, p principal, method string, input any) string {
	raw, _ := json.Marshal([]any{sc.revision, tenantOrDefault(p.TenantID), p.ID, p.Type, p.Services, p.Since, method, input})
	return digest(string(raw))
}
func (s *store) cached(key string) (any, bool) {
	c := &s.results
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.entries[key]; ok && time.Since(item.at) < 10*time.Second {
		s.stats.cacheHits.Add(1)
		return item.data, true
	}
	s.stats.cacheMisses.Add(1)
	return nil, false
}
func (s *store) remember(sc scan, key string, data any) {
	body, err := json.Marshal(data)
	if err != nil || len(body) > 128<<10 {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.revision != sc.revision {
		return
	}
	c := &s.results
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cacheEntry{}
	}
	if len(c.entries) >= 64 {
		oldest := time.Now()
		var remove string
		for k, v := range c.entries {
			if v.at.Before(oldest) {
				oldest = v.at
				remove = k
			}
		}
		delete(c.entries, remove)
	}
	c.entries[key] = cacheEntry{at: time.Now(), data: data}
}

type redactor struct{ patterns []*regexp.Regexp }

var defaults = []string{
	`(?i)\b[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}\b`,
	`(?i)\bbearer\s+[^\s"'<>,]+`,
	`(?i)\b(cairn_[wrbh]_|sk-)[a-z0-9_.-]{8,}`,
	`(?i)\b(access[_-]?key|api[_-]?key|password|passwd|(?:access[_-]?|refresh[_-]?|id[_-]?)?token|(?:client[_-]?)?secret|authorization|cookie|phone(?:[_-]?number)?|mobile|e[_-]?mail)["']?\s*[=:]\s*("[^"]*"|'[^']*'|[^\s,}]+)`,
	`\b1[3-9]\d{9}\b|\+\d{1,3}[-. ]?(\d[-. ]?){7,13}\d\b`,
}

func newRedactor(extra []string) (redactor, error) {
	var r redactor
	for _, rule := range append(slices.Clone(defaults), extra...) {
		re, err := regexp.Compile(rule)
		if err != nil {
			return r, err
		}
		r.patterns = append(r.patterns, re)
	}
	return r, nil
}

func (r redactor) text(s string) string {
	for _, pattern := range r.patterns {
		s = pattern.ReplaceAllString(s, "[redacted]")
	}
	return s
}

var secretField = regexp.MustCompile(`(?i)(access[_-]?key|api[_-]?key|private[_-]?key|password|passwd|token|secret|authorization|cookie|phone(?:[_-]?number)?|mobile|e[_-]?mail)$`)

// Keep the statement shape for troubleshooting without duplicating search
// text or attribute values in either audit sink. Match escaped quotes and
// incomplete literals as well, since rejected statements are also audited.
var auditLiteral = regexp.MustCompile(`'(?:[^']|'')*('|$)`)

func (r redactor) auditSQL(statement string, console bool) string {
	if console || attributeSQL.MatchString(statement) {
		statement = auditLiteral.ReplaceAllString(statement, "'[redacted]'")
	}
	return r.text(statement)
}

func (r redactor) clean(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, val := range v {
			if secretField.MatchString(key) {
				v[key] = "[redacted]"
			} else {
				v[key] = r.clean(val)
			}
		}
	case []any:
		for i, val := range v {
			v[i] = r.clean(val)
		}
	case string:
		return r.text(v)
	case json.Number:
		if masked := r.text(v.String()); masked != v.String() {
			return masked
		}
	}
	return value
}

func (r redactor) mask(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil {
			return asText(r.clean(v))
		}
	}
	return r.text(s)
}

var varying = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f-]{27,36}\b|\b[0-9a-f]{12,}\b|[0-9]+`)

// Collapse the bounded sample only. Exact counts over all records are
// available through GROUP BY, independently of this presentation option.
func cluster(res result) (result, *problem) {
	idx := slices.Index(res.Columns, "message")
	if idx < 0 {
		idx = slices.Index(res.Columns, "msg_preview")
	}
	if idx < 0 {
		return result{}, &problem{"FIELD_REQUIRED", "Clustering requires message or msg_preview", "Select log_id, message and set cluster=true."}
	}
	id := slices.Index(res.Columns, "log_id")
	byPattern := map[string]int{}
	rows := [][]any{}
	for _, row := range res.Rows {
		msg, _ := row[idx].(string)
		pattern := preview(varying.ReplaceAllString(msg, "<*>"), 1024)
		n, ok := byPattern[pattern]
		if !ok {
			n = len(rows)
			rows = append(rows, []any{pattern, 0, []string{}})
			byPattern[pattern] = n
		}
		rows[n][1] = rows[n][1].(int) + 1
		examples := rows[n][2].([]string)
		if len(examples) < 3 {
			sample := preview(msg, 300)
			if id >= 0 {
				sample, _ = row[id].(string)
			}
			rows[n][2] = append(examples, preview(sample, 300))
		}
	}
	res.Hints = append(res.Hints, "Counts cover the returned sample only. Use GROUP BY for exact totals.")
	res.Columns = []string{"pattern", "sample_count", "examples"}
	res.Rows = rows
	res.Count = len(rows)
	return res, nil
}

// Check each path component. A harmless-looking leaf must not expose the
// name of a secret parent, even if a dotted key was stored literally.
func suggestibleAttribute(path string) bool {
	if !safeIdentifier.MatchString(path) {
		return false
	}
	for _, segment := range strings.Split(path, ".") {
		if segment == "" || secretField.MatchString(segment) {
			return false
		}
	}
	return true
}

// A textual projection alone cannot distinguish a status flag from a
// string, or tell whether fetching the nested message would read a different
// literal key. The metadata only describes the selected masked record.
func (s *store) describePayloadField(out map[string]string, attrs map[string]any, key string, item any) {
	switch item.(type) {
	case map[string]any:
		out["value_type"] = "object"
	case []any:
		out["value_type"] = "array"
	case json.Number:
		out["value_type"] = "number"
	case bool:
		out["value_type"] = "boolean"
	case nil:
		out["value_type"] = "null"
	}
	switch key {
	case "exception", "error", "err":
		if _, exists := attrs[key+".message"]; exists {
			out["literal_message_field"] = s.redact.text("attributes." + key + ".message")
		}
	}
}

// Only offer keys from the one authorized record just read. Never place
// arbitrary key text, matching values or unrelated users' keys in an error.
func (s *store) missingAttribute(raw, requested string) *problem {
	root := decodeObject(raw)
	fields := root
	parent, leaf := "", requested
	if pos := strings.LastIndexByte(requested, '.'); pos > 0 {
		if container, found := pathValue(fields, requested[:pos]); found {
			if nested, ok := container.(map[string]any); ok {
				parent, leaf, fields = requested[:pos+1], requested[pos+1:], nested
			}
		}
	}
	var keys []string
	for key := range fields {
		path := parent + key
		if !suggestibleAttribute(path) {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	// Prefer spelling variants and close prefixes for misspelled keys.
	best, score := -1, 2
	leaf = strings.ToLower(leaf)
	for i, key := range keys {
		similar := 0
		lower := strings.ToLower(key)
		for similar < len(lower) && similar < len(leaf) && lower[similar] == leaf[similar] {
			similar++
		}
		if lower == leaf {
			best = i
			break
		}
		if similar > score {
			best, score = i, similar
		}
	}
	if best > 0 {
		keys[0], keys[best] = keys[best], keys[0]
	}
	// Surface actionable leaf paths for e.g. exception.message without
	// enumerating an arbitrary tree or returning the payload on a miss.
	const suggestionLimit = 8
	var suggestions []string
	offer := func(path string) {
		field := "attributes." + path
		if len(suggestions) < suggestionLimit && !slices.Contains(suggestions, field) && s.redact.text(field) == field {
			suggestions = append(suggestions, field)
		}
	}
	for _, key := range keys[:min(16, len(keys))] {
		path := parent + key
		if object, ok := fields[key].(map[string]any); ok {
			var subkeys []string
			for child := range object {
				if !strings.Contains(child, ".") && suggestibleAttribute(path+"."+child) {
					subkeys = append(subkeys, child)
				}
			}
			slices.Sort(subkeys)
			for _, child := range subkeys[:min(3, len(subkeys))] {
				offer(path + "." + child)
			}
			if len(subkeys) > 0 {
				continue
			}
		}
		offer(path)
	}
	// Collector metadata can fill all eight slots before an exception key.
	// Resolve the same literal or nested path the next lookup would read.
	// Preserve the normal ordering when the field is already on the list.
	switch strings.ToLower(requested) {
	case "error", "err", "exception", "message", "error.message", "err.message", "exception.message":
		for _, path := range []string{"exception.message", "error.message", "error", "err.message", "err"} {
			// Use the same literal-key priority as a whole-record read,
			// including when the literal field is null or masked.
			if _, literal := root[path+".message"]; (path == "error" || path == "err") && literal {
				continue
			}
			item, _ := pathValue(root, path)
			value, ok := item.(string)
			field := "attributes." + path
			if !ok || strings.TrimSpace(value) == "" || value == "[redacted]" || s.redact.text(field) != field {
				continue
			}
			if !slices.Contains(suggestions, field) {
				suggestions = append(suggestions[:min(len(suggestions), suggestionLimit-1)], field)
			}
			return &problem{"FIELD_NOT_FOUND", "Attribute is missing",
				"Retry fetch_full_payload for this log_id with field=" + field + " for the structured error. Available fields: " + strings.Join(suggestions, ", ") + "."}
		}
	}
	hint := "This event has no suggested attribute fields. Retry fetch_full_payload with field=message for the original log text."
	if len(suggestions) > 0 {
		available := strings.Join(suggestions, ", ")
		hint = "Retry fetch_full_payload with a field present on this event: " + available + ". Use field=message for the original log text."
	}
	return &problem{"FIELD_NOT_FOUND", "Attribute is missing", hint}
}
