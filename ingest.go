package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

const (
	maxBatch   = 4 << 20
	maxRecords = 4096 // in one commit
	// Collectors send up to 8192 logs at once by default and never send a
	// refused batch again.
	maxEntries = 16 * maxRecords
	maxField   = 512 << 10
)

type event struct {
	recordRef                                      string // Original write batch, preserved across compaction
	ParserID                                       string `json:",omitempty"`
	truncated                                      bool
	line                                           int     // transient, place in the batch as it was sent
	numbered                                       bool    // transient, the ID was made here and is not the sender's data
	rawTimestamp                                   any     // transient, used when applying per-service retention
	userID                                         *string // derived at flush from the original attributes, never stored twice in the WAL
	ParseError                                     bool
	ID, Service, Level, Trace, Message, Attributes string
	Timestamp                                      time.Time
}

type receipt struct {
	Truncated     int      `json:"truncated,omitempty"`
	Accepted      int      `json:"accepted"`
	Rejected      int      `json:"rejected"`
	Expired       int      `json:"expired,omitempty"` // of Rejected: past retention
	Duplicates    int      `json:"duplicates"`
	Errors        []string `json:"errors,omitempty"`
	acceptedBytes int
}

type batch struct {
	history, late bool
	ahead         bool // holds times in the future
	sourceID      string
	tenantID      string
	events        []event
	size          int
	receipt
}

func (b *batch) add(e event, line int) error {
	if line > maxEntries {
		return errManyRecords
	}
	if len(e.ID) > 256 || len(e.Service) > 128 || len(e.Trace) > 256 {
		b.reject(line, "field exceeds size limit")
		return nil
	}
	if (e.ID != "" && !validLogID(e.ID)) || !validName(e.Service, 128) || (e.Trace != "" && !validLogID(e.Trace)) {
		b.reject(line, "invalid log ID, service name or trace ID")
		return nil
	}
	b.size += len(e.Message) + len(e.Attributes) + len(e.Service) + len(e.Trace) + len(e.ID)
	if b.size > maxExpanded {
		return errExpandedBatch
	}
	b.events = append(b.events, e)
	return nil
}

func (b *batch) reject(line int, reason string) {
	b.Rejected++
	if len(b.Errors) < 5 {
		b.Errors = append(b.Errors, fmt.Sprintf("record %d: %s", line, reason))
	}
}

func take(m map[string]any, names ...string) any {
	for _, n := range names {
		if v, ok := m[n]; ok {
			delete(m, n)
			return v
		}
	}
	return nil
}

func validLogID(id string) bool { return id != "." && id != ".." && validName(id, 256) }

// OTLP/protobuf permits infinities and NaNs. Encode them as named strings
// so one non-JSON number cannot erase the rest of an attribute object.
func jsonSafe(value any) any {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return strconv.FormatFloat(v, 'g', -1, 64)
		}
	case map[string]any:
		for k, x := range v {
			v[k] = jsonSafe(x)
		}
	case []any:
		for i, x := range v {
			v[i] = jsonSafe(x)
		}
	}
	return value
}

func asText(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func parseTime(v any) time.Time {
	return parseTimeIn(v, time.UTC)
}
func parseTimeIn(v any, zone *time.Location) time.Time {
	if v == nil {
		return time.Time{}
	}
	if zone == nil {
		zone = time.UTC
	}
	s := strings.TrimSpace(asText(v))
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02T15:04:05Z0700", "2006-01-02 15:04:05 -0700", "02/Jan/2006:15:04:05 -0700",
		"2006/01/02 15:04:05", "Mon, 02 Jan 2006 15:04:05 GMT", time.RFC1123Z} {
		if t, err := time.ParseInLocation(layout, s, zone); err == nil {
			return t
		}
	}
	if sec, frac, ok := strings.Cut(s, "."); ok && len(sec) == 10 && len(frac) > 0 && len(frac) <= 9 {
		n, e := strconv.ParseInt(sec, 10, 64)
		ns, fe := strconv.ParseUint(frac+strings.Repeat("0", 9-len(frac)), 10, 32)
		if e == nil && fe == nil {
			return time.Unix(n, int64(ns))
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	switch len(s) {
	case 10:
		return time.Unix(n, 0)
	case 13:
		return time.UnixMilli(n)
	case 16:
		return time.UnixMicro(n)
	case 19:
		return time.Unix(0, n)
	}
	return time.Time{}
}

var levels = map[string]string{
	"TRACE": "TRACE", "DEBUG": "DEBUG", "D": "DEBUG", "INFO": "INFO", "INFORMATION": "INFO", "I": "INFO",
	"W": "WARN", "WARN": "WARN", "WARNING": "WARN", "E": "ERROR", "ERR": "ERROR", "ERROR": "ERROR",
	"CRITICAL": "FATAL", "FATAL": "FATAL", "PANIC": "FATAL",
	"TRC": "TRACE", "DBG": "DEBUG", "INF": "INFO", "WRN": "WARN", "CRIT": "FATAL", "FTL": "FATAL",
}

// nearLevels are names and numbers with a meaning of their own, so the original
// is kept beside the level they are closest to. The numbers are those of Pino
// and Bunyan.
var nearLevels = map[string]string{
	"SILLY": "TRACE", "FINER": "TRACE", "FINEST": "TRACE", "VERBOSE": "DEBUG", "FINE": "DEBUG",
	"NOTICE": "INFO", "CONFIG": "INFO", "SUCCESS": "INFO", "SEVERE": "ERROR",
	"ALERT": "FATAL", "EMERG": "FATAL", "EMERGENCY": "FATAL", "DPANIC": "FATAL",
	"10": "TRACE", "20": "DEBUG", "30": "INFO", "40": "WARN", "50": "ERROR", "60": "FATAL",
}

// Where common libraries put these when they do not use the usual names. They
// stay among the attributes.
var (
	levelAliases = []string{"log.level", "levelname", "level_name", "loglevel", "severity_text", "@l"}
	timeAliases  = []string{"datetime", "asctime", "@t"}
)

// levelOf finds the level of a log. raw is what to keep of the original.
func levelOf(fields map[string]any, value any) (level, raw string) {
	raw = asText(value)
	name := strings.ToUpper(strings.Trim(raw, " \t\r\n[]"))
	if level = levels[name]; level != "" {
		return level, ""
	}
	if level = nearLevels[name]; level != "" {
		return level, raw
	}
	for _, alias := range levelAliases {
		other, _ := pathValue(fields, alias)
		name := strings.ToUpper(strings.TrimSpace(asText(other)))
		if level = levels[name]; level == "" {
			level = nearLevels[name]
		}
		if level != "" {
			return level, raw
		}
	}
	return "", raw
}

// otherTime is the time under one of the less usual names, if it is one.
func otherTime(fields map[string]any, zone *time.Location) (any, time.Time) {
	for _, alias := range timeAliases {
		if v, ok := fields[alias]; ok {
			if t := parseTimeIn(v, zone); !t.IsZero() {
				return v, t
			}
		}
	}
	return nil, time.Time{}
}

// Keep user-provided attributes even when names collide with metadata.
func put(m map[string]any, key string, value any) {
	if old, ok := m[key]; ok {
		k := "original." + key
		for {
			if _, exists := m[k]; !exists {
				break
			}
			k = "original." + k
		}
		m[k] = old
	}
	m[key] = value
}

func normalize(m map[string]any, source string, now time.Time) event {
	return normalizeIn(m, source, now, time.UTC)
}
func normalizeIn(m map[string]any, source string, now time.Time, zone *time.Location) event {
	e := event{
		ID: asText(take(m, "log_id")), Service: asText(take(m, "service", "service.name", "app")),
		Trace: asText(take(m, "trace_id", "traceId")), Message: asText(take(m, "message", "msg", "log")),
	}
	if e.Service == "" {
		e.Service = "unknown"
	}
	raw := take(m, "timestamp", "ts", "time", "@timestamp")
	e.Timestamp = parseTimeIn(raw, zone)
	if raw == nil {
		raw, e.Timestamp = otherTime(m, zone)
	}
	e.rawTimestamp = raw
	var severity string
	e.Level, severity = levelOf(m, take(m, "level", "severity", "lvl"))
	attrs, ok := m["attributes"].(map[string]any)
	if ok {
		delete(m, "attributes")
		for k, v := range m {
			put(attrs, k, v)
		}
	} else {
		attrs = m
	}
	if e.Level == "" {
		e.Level = "UNKNOWN"
	}
	if severity != "" {
		put(attrs, "level_raw", severity)
	}
	for _, k := range []string{"timestamp_fallback", "ts_raw", "historical_import", "parse_error", "parse_reason"} {
		if v, ok := attrs[k]; ok {
			put(attrs, "original."+k, v)
			delete(attrs, k)
		}
	}
	if e.Timestamp.IsZero() || e.Timestamp.Year() < 1 || e.Timestamp.After(now.Add(24*time.Hour)) {
		e.Timestamp = now
		put(attrs, "timestamp_fallback", true)
		if raw != nil {
			put(attrs, "ts_raw", raw)
		}
	}
	e.Timestamp = e.Timestamp.UTC().Truncate(time.Microsecond)
	put(attrs, "source", source)
	e.Attributes = asText(attrs)
	return e
}

func ndjson(raw []byte, now time.Time) (batch, error) {
	return ndjsonInput(raw, now, "", false, time.UTC)
}
func ndjsonInput(raw []byte, now time.Time, service string, history bool, zone *time.Location) (batch, error) {
	b := batch{history: history}
	line := 0
	for data := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		line++
		if line > maxEntries {
			return b, errManyRecords
		}
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if !utf8.Valid(data) || !json.Valid(data) || dec.Decode(&m) != nil || m == nil {
			b.reject(line, "expected one UTF-8 JSON object")
			continue
		}
		if firstField(m, "message", "msg", "log") == nil {
			m["message"] = string(data)
		}
		if service != "" && firstField(m, "service", "service.name", "app") == nil {
			m["service"] = service
		}
		eventTime := firstField(m, "timestamp", "ts", "time", "@timestamp")
		if eventTime == nil {
			eventTime, _ = otherTime(m, zone)
		}
		e := normalizeIn(m, "ndjson", now, zone)
		if history && eventTime != nil {
			ts := parseTimeIn(eventTime, zone)
			if ts.IsZero() || ts.Year() < 1 || ts.After(now.Add(24*time.Hour)) {
				b.reject(line, "invalid historical timestamp")
				continue
			}
			e.Timestamp = ts.UTC().Truncate(time.Microsecond)
			attrs := decodeObject(e.Attributes)
			if attrs["timestamp_fallback"] == true {
				delete(attrs, "timestamp_fallback")
				delete(attrs, "ts_raw")
			}
			attrs["historical_import"] = true
			e.Attributes = asText(attrs)
		}
		if err := b.add(e, line); err != nil {
			return b, err
		}
	}
	return b, nil
}

func otlp(raw []byte, proto bool, now time.Time) (batch, error) {
	var b batch
	req := plogotlp.NewExportRequest()
	var err error
	if proto {
		err = req.UnmarshalProto(raw)
	} else if json.Valid(raw) {
		err = req.UnmarshalJSON(raw)
	} else {
		err = errors.New("invalid JSON")
	}
	if err != nil {
		return b, errors.New("invalid OTLP logs request")
	}
	return fromOTLP(req, now)
}

func fromOTLP(req plogotlp.ExportRequest, now time.Time) (batch, error) {
	var b batch
	if !req.ValidateUTF8() {
		return b, errors.New("invalid OTLP logs request")
	}
	line := 0
	for _, rl := range req.Logs().ResourceLogs().All() {
		resource := jsonSafe(rl.Resource().Attributes().AsRaw()).(map[string]any)
		for _, sl := range rl.ScopeLogs().All() {
			for _, lr := range sl.LogRecords().All() {
				line++
				attrs := jsonSafe(lr.Attributes().AsRaw()).(map[string]any)
				put(attrs, "resource", resource)
				put(attrs, "scope", sl.Scope().Name())
				if span := lr.SpanID(); !span.IsEmpty() {
					put(attrs, "span_id", hex.EncodeToString(span[:]))
				}
				severity := lr.SeverityText()
				if n := lr.SeverityNumber(); n >= 1 && n <= 24 {
					if severity != "" {
						put(attrs, "severity_text", severity)
					}
					severity = []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"}[(n-1)/4]
				}
				m := map[string]any{"message": jsonSafe(lr.Body().AsRaw()), "attributes": attrs, "level": severity, "service": resource["service.name"]}
				if id, ok := attrs["log_id"].(string); ok {
					m["log_id"] = id
				}
				if trace := lr.TraceID(); !trace.IsEmpty() {
					m["trace_id"] = hex.EncodeToString(trace[:])
				}
				ts := lr.Timestamp()
				if ts == 0 {
					ts = lr.ObservedTimestamp()
				}
				if ts != 0 {
					m["timestamp"] = strconv.FormatUint(uint64(ts), 10)
				}
				if err := b.add(normalize(m, "otlp", now), line); err != nil {
					return b, err
				}
			}
		}
	}
	return b, nil
}

func preview(s string, bound int) string {
	if len(s) <= bound {
		return s
	}
	for !utf8.RuneStart(s[bound]) {
		bound--
	}
	return s[:bound]
}
