package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/go-logfmt/logfmt"
)

type ruleSpec struct {
	Kind     string            `json:"kind"`
	Spec     string            `json:"spec"`
	Mapping  map[string]string `json:"mapping,omitempty"` // output field -> input field or JSON path
	Timezone string            `json:"timezone,omitempty"`
}
type compiledRule struct {
	ruleSpec
	id      string
	version int
	rx      *regexp.Regexp
	zone    *time.Location
}

var (
	nginxLine    = regexp.MustCompile(`^(?P<ip>\S+) \S+ (?P<user>\S+) \[(?P<time>[^\]]+)\] "(?P<method>\S+) (?P<path>\S+)(?: HTTP/(?P<protocol>[^"]+))?" (?P<status>\d{3}) (?P<bytes>\d+|-)(?: "(?P<referrer>[^"]*)" "(?P<agent>[^"]*)")?`)
	bsdLine      = regexp.MustCompile(`^(?:<(?P<priority>\d{1,3})>)?(?P<time>[A-Z][a-z]{2}\s+\d{1,2} \d\d:\d\d:\d\d) (?P<host>\S+) (?P<app>[^\s:\[]+)(?:\[(?P<pid>\d+)\])?:\s*(?P<body>.*)$`)
	rfcLine      = regexp.MustCompile(`^<(?P<priority>\d{1,3})>1 (?P<time>\S+) (?P<host>\S+) (?P<app>\S+) (?P<pid>\S+) (?P<msgid>\S+) (?P<structured>-|(?:\[(?:[^\]\\]|\\.)*\])+)(?: (?P<body>.*))?$`)
	log4jLine    = regexp.MustCompile(`^(?P<timestamp>\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(?:[.,]\d+)?)\s+(?:\[(?P<thread>[^\]]+)\]\s+)?(?P<level>TRACE|DEBUG|INFO|WARN|ERROR|FATAL)\s+(?P<logger>[\w.$-]+)\s*[-:]\s*(?P<body>.*)$`)
	grokToken    = regexp.MustCompile(`%\{([A-Z0-9_]+)(?::([a-zA-Z_][a-zA-Z0-9_]*))?(?::(int|float|string))?\}`)
	grokPatterns = map[string]string{
		"WORD": `\b\w+\b`, "NOTSPACE": `\S+`, "SPACE": `\s*`, "DATA": `.*?`, "GREEDYDATA": `.*`,
		"USERNAME": `[a-zA-Z0-9_.-]+`, "USER": `[a-zA-Z0-9_.-]+`, "NUMBER": `[-+]?\d+(?:\.\d+)?`,
		"INT": `[-+]?\d+`, "POSINT": `[1-9]\d*`, "BASE10NUM": `[-+]?\d+(?:\.\d+)?`,
		"IP":   `(?:[0-9]{1,3}\.){3}[0-9]{1,3}|[A-Fa-f0-9:]+:[A-Fa-f0-9:]+`,
		"IPV4": `(?:[0-9]{1,3}\.){3}[0-9]{1,3}`, "HOSTNAME": `[a-zA-Z0-9_.-]+`,
		"IPORHOST": `[a-zA-Z0-9_.:-]+`, "HTTPDATE": `\d{2}/\w{3}/\d{4}:\d\d:\d\d:\d\d [+-]\d{4}`,
		"TIMESTAMP_ISO8601": `\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d(?:[.,]\d+)?(?:Z|[+-]\d\d:?\d\d)?`,
		"LOGLEVEL":          `(?i:trace|debug|info|warn(?:ing)?|err(?:or)?|fatal|critical)`,
		"UUID":              `[0-9a-fA-F-]{36}`, "URIPATHPARAM": `/\S*`, "QS": `"(?:[^"\\]|\\.)*"`,
	}
)

func expandGrok(pattern string) (string, error) {
	var problem error
	expanded := grokToken.ReplaceAllStringFunc(pattern, func(raw string) string {
		parts := grokToken.FindStringSubmatch(raw)
		token, ok := grokPatterns[parts[1]]
		if !ok {
			problem = fmt.Errorf("unknown grok pattern %s", parts[1])
			return ""
		}
		if parts[2] == "" {
			return "(?:" + token + ")"
		}
		return "(?P<" + parts[2] + ">" + token + ")"
	})
	if problem != nil {
		return "", problem
	}
	if strings.Contains(expanded, "%{") {
		return "", errors.New("invalid grok placeholder")
	}
	return expanded, nil
}

func location(name string) (*time.Location, error) {
	if name == "" || name == "UTC" {
		return time.UTC, nil
	}
	if validName(name, 128) && name != "Local" {
		if zone, err := time.LoadLocation(name); err == nil {
			return zone, nil
		}
	}
	return nil, invalid("Use an IANA time zone such as Asia/Singapore")
}

func compileRule(spec ruleSpec) (compiledRule, error) {
	r := compiledRule{ruleSpec: spec, zone: time.UTC}
	if len(spec.Spec) > 2048 || len(spec.Mapping) > 32 {
		return r, invalid("A pattern can have up to 2048 bytes and 32 mappings")
	}
	for k, v := range spec.Mapping {
		if !validName(k, 128) || !validName(v, 256) || strings.HasPrefix(k, "cairn.") {
			return r, invalid("Invalid output field or input path")
		}
	}
	if spec.Timezone != "" {
		zone, err := location(spec.Timezone)
		if err != nil {
			return r, err
		}
		r.zone = zone
	}
	switch spec.Kind {
	case "json", "logfmt", "nginx", "syslog", "log4j":
	case "jsonpath":
		if len(spec.Mapping) == 0 {
			return r, invalid("Add at least one JSON path mapping")
		}
	case "grok", "regex":
		pattern := spec.Spec
		var err error
		if spec.Kind == "grok" {
			if pattern, err = expandGrok(pattern); err != nil {
				return r, invalid(err.Error())
			}
		}
		if len(pattern) > 8192 {
			return r, invalid("Expanded pattern too long")
		}
		r.rx, err = regexp.Compile(pattern)
		if err != nil {
			return r, invalid(err.Error())
		}
		named := map[string]bool{}
		for _, name := range r.rx.SubexpNames() {
			if name == "" {
				continue
			}
			if named[name] {
				return r, invalid("Each capture needs a unique name")
			}
			named[name] = true
		}
		if len(named) == 0 || r.rx.NumSubexp() > 32 {
			return r, invalid("Use named groups and at most 32 captures")
		}
	default:
		return r, invalid("Unsupported parser format")
	}
	return r, nil
}

func capture(rx *regexp.Regexp, raw string) map[string]any {
	m := rx.FindStringSubmatchIndex(raw)
	if m == nil {
		return nil
	}
	out := map[string]any{}
	for i, n := range rx.SubexpNames() {
		if n != "" && m[2*i] >= 0 {
			out[n] = raw[m[2*i]:m[2*i+1]]
		}
	}
	return out
}

func decodeObject(raw string) map[string]any {
	var fields map[string]any
	if !json.Valid([]byte(raw)) {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&fields) != nil {
		return nil
	}
	return fields
}

func pathSegments(path string) []string {
	path = strings.TrimPrefix(path, "$.")
	path = strings.ReplaceAll(strings.ReplaceAll(path, "[", "."), "]", "")
	return strings.Split(path, ".")
}

func pathValue(fields map[string]any, path string) (any, bool) {
	if val, ok := fields[path]; ok {
		return val, true
	}
	return nestedValue(fields, pathSegments(path))
}

func nestedValue(fields map[string]any, segments []string) (any, bool) {
	var value any = fields
	for _, segment := range segments {
		switch v := value.(type) {
		case map[string]any:
			item, ok := v[segment]
			if !ok {
				return nil, false
			}
			value = item
		case []any:
			i, err := strconv.Atoi(segment)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			value = v[i]
		default:
			return nil, false
		}
	}
	return value, true
}

func (r compiledRule) parse(line string) (map[string]any, error) {
	var fields map[string]any
	switch r.Kind {
	case "json", "jsonpath":
		fields = decodeObject(line)
	case "nginx":
		fields = capture(nginxLine, line)
	case "log4j":
		fields = capture(log4jLine, line)
	case "syslog":
		fields = capture(rfcLine, line)
		if fields == nil {
			fields = capture(bsdLine, line)
		}
		if pri, err := strconv.Atoi(asText(fields["priority"])); err == nil && pri >= 0 && pri <= 191 {
			fields["facility"] = pri / 8
			fields["level"] = []string{"FATAL", "FATAL", "FATAL", "ERROR", "WARN", "INFO", "INFO", "DEBUG"}[pri%8]
		}
	case "logfmt":
		dec := logfmt.NewDecoderSize(strings.NewReader(line), maxField+1)
		fields = map[string]any{}
		if dec.ScanRecord() {
			for dec.ScanKeyval() {
				if dec.Value() == nil {
					return nil, errors.New("expected key=value")
				}
				fields[string(dec.Key())] = string(dec.Value())
			}
		}
		if dec.Err() != nil || dec.ScanRecord() {
			return nil, errors.New("invalid logfmt line")
		}
	case "regex", "grok":
		fields = capture(r.rx, line)
		if r.Kind == "grok" {
			for _, m := range grokToken.FindAllStringSubmatch(r.Spec, -1) {
				if m[2] == "" || fields[m[2]] == nil {
					continue
				}
				text := asText(fields[m[2]])
				switch m[3] {
				case "int":
					v, err := strconv.ParseInt(text, 10, 64)
					if err != nil {
						return nil, err
					}
					fields[m[2]] = v
				case "float":
					v, err := strconv.ParseFloat(text, 64)
					if err != nil {
						return nil, err
					}
					fields[m[2]] = v
				}
			}
		}
	}
	if len(fields) == 0 {
		return nil, errors.New("no matching fields")
	}
	mapped := map[string]any{}
	for dest, path := range r.Mapping {
		v, ok := pathValue(fields, path)
		if !ok {
			return nil, fmt.Errorf("missing field %s", path)
		}
		mapped[dest] = v
	}
	if r.Kind == "jsonpath" {
		return mapped, nil
	}
	for k, v := range mapped {
		fields[k] = v
	}
	return fields, nil
}

func detect(lines []string) (string, float64) {
	best, score := "unknown", 0
	for _, kind := range []string{"json", "nginx", "syslog", "log4j", "logfmt"} {
		rule, _ := compileRule(ruleSpec{Kind: kind})
		n := 0
		for _, line := range lines {
			if _, err := rule.parse(line); err == nil {
				n++
			}
		}
		if n > score {
			best = kind
			score = n
		}
	}
	if len(lines) == 0 {
		return best, 0
	}
	return best, float64(score) / float64(len(lines))
}

func (r compiledRule) parsedTime(value any, now time.Time) time.Time {
	text := asText(value)
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "02/Jan/2006:15:04:05 -0700"} {
		if t, err := time.ParseInLocation(layout, text, r.zone); err == nil {
			return t
		}
	}
	if r.Kind == "syslog" {
		if t, err := time.ParseInLocation("2006 Jan 2 15:04:05", strconv.Itoa(now.In(r.zone).Year())+" "+text, r.zone); err == nil {
			if t.After(now.Add(24 * time.Hour)) {
				t = t.AddDate(-1, 0, 0)
			}
			return t
		}
	}
	return parseTimeIn(value, r.zone)
}

func firstField(m map[string]any, names ...string) any {
	for _, name := range names {
		if v, ok := m[name]; ok {
			return v
		}
	}
	return nil
}

// Preserve the raw message and the transport's trusted service. Parsed
// values supplement missing columns and remain inspectable as attributes.
func (r compiledRule) apply(e *event, attrs map[string]any, now time.Time) {
	fields, err := r.parse(e.Message)
	if r.id != "" {
		put(attrs, "cairn.parser_id", r.id)
		put(attrs, "cairn.parser_version", r.version)
	}
	if err != nil {
		e.ParseError = true
		put(attrs, "parse_error", true)
		put(attrs, "parse_reason", preview(err.Error(), 160))
		return
	}
	if e.Level == "UNKNOWN" || e.Level == "" {
		rawLevel := asText(firstField(fields, "level", "severity", "lvl"))
		level := strings.ToUpper(strings.TrimSpace(rawLevel))
		if normalized := levels[level]; normalized != "" {
			e.Level = normalized
		} else if rawLevel != "" && attrs["level_raw"] == nil {
			put(attrs, "level_raw", rawLevel)
		}
	}
	if e.Trace == "" {
		if trace := asText(firstField(fields, "trace_id", "traceId")); validLogID(trace) {
			e.Trace = trace
		}
	}
	if e.Service == "unknown" {
		if service := asText(firstField(fields, "service", "service.name", "app")); validName(service, 128) {
			e.Service = service
		}
	}
	if attrs["timestamp_fallback"] == true {
		raw := firstField(fields, "timestamp", "time", "ts", "@timestamp", "date")
		ts := r.parsedTime(raw, now)
		if !ts.IsZero() && ts.Year() >= 1 && !ts.After(now.Add(24*time.Hour)) {
			e.rawTimestamp = raw
			e.Timestamp = ts.UTC().Truncate(time.Microsecond)
			delete(attrs, "timestamp_fallback")
		} else if raw != nil && attrs["ts_raw"] == nil {
			put(attrs, "ts_raw", raw)
		}
	}
	for k, v := range fields {
		if _, exists := attrs[k]; exists || strings.HasPrefix(k, "cairn.") || k == "parse_error" || k == "parse_reason" || k == "timestamp_fallback" || k == "ts_raw" || k == "historical_import" {
			k = "parsed." + k
		}
		put(attrs, k, v)
	}
}
