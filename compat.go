package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang/snappy"
	"google.golang.org/protobuf/encoding/protowire"
)

type bulkResponse struct {
	Took   int64      `json:"took"`
	Errors bool       `json:"errors"`
	Items  []bulkItem `json:"items"`
}

// bulkItem is small because a request can have very many.
type bulkItem struct{ action, index, id, reason string }

func (i bulkItem) MarshalJSON() ([]byte, error) {
	out := map[string]any{"_index": i.index, "_id": i.id, "status": 201}
	if i.reason == "" {
		out["result"] = "created"
	} else {
		out["status"] = 400
		out["error"] = map[string]string{"type": "invalid_document", "reason": i.reason}
	}
	return json.Marshal(map[string]any{i.action: out})
}

func bulkBatch(raw []byte, index string, now time.Time, zone *time.Location) (batch, *bulkResponse, error) {
	var b batch
	resp := &bulkResponse{Items: []bulkItem{}}
	var action string
	var meta map[string]any
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if len(resp.Items) >= maxEntries {
			return b, nil, errManyRecords
		}
		m := decodeObject(string(line))
		if action == "" {
			if len(m) != 1 {
				return b, nil, errors.New("expected a bulk action line")
			}
			for key, v := range m {
				action = key
				meta, _ = v.(map[string]any)
			}
			if meta == nil || action == "" {
				return b, nil, errors.New("invalid bulk metadata")
			}
			if action != "delete" {
				continue
			}
		}
		name := asText(meta["_index"])
		if name == "" {
			name = index
		}
		id := asText(meta["_id"])
		reason := ""
		switch {
		case action != "create" && action != "index":
			reason = "only index and create are supported"
		case m == nil || !utf8.Valid(line):
			reason = "expected a UTF-8 JSON document"
		default:
			if id != "" && m["log_id"] == nil {
				m["log_id"] = "bulk-" + digest(name+"\x00"+id)
			}
			if name != "" {
				put(m, "es_index", name)
			}
			if firstField(m, "message", "msg", "log") == nil {
				m["message"] = string(line)
			}
			e := normalizeIn(m, "elasticsearch", now, zone)
			before := b.Rejected
			if err := b.add(e, len(resp.Items)+1); err != nil {
				return b, nil, err
			}
			if b.Rejected != before {
				reason = "document exceeds size limits"
			}
		}
		if reason != "" {
			if reason != "document exceeds size limits" {
				b.reject(len(resp.Items)+1, reason)
			}
			resp.Errors = true
		}
		resp.Items = append(resp.Items, bulkItem{action, name, id, reason})
		action = ""
	}
	if action != "" || len(resp.Items) == 0 {
		return b, nil, errors.New("missing bulk document")
	}
	return b, resp, nil
}

func textBatch(raw []byte, service, format string, now time.Time, history bool, zone *time.Location) (batch, error) {
	b := batch{history: history}
	if format == "" {
		format = "auto"
	}
	var rule compiledRule
	if format != "auto" && format != "text" {
		var err error
		rule, err = compileRule(ruleSpec{Kind: format})
		if err != nil {
			return b, err
		}
	}
	line := 0
	for data := range bytes.SplitSeq(raw, []byte{'\n'}) {
		data = bytes.TrimSuffix(data, []byte{'\r'})
		if len(data) == 0 {
			continue
		}
		line++
		if line > maxEntries {
			return b, errManyRecords
		}
		if !utf8.Valid(data) {
			b.reject(line, "expected UTF-8")
			continue
		}
		m := map[string]any{"message": string(data), "service": service}
		e := normalize(m, "text", now)
		parser := rule
		if format == "auto" {
			kind, _ := detect([]string{e.Message})
			if kind != "unknown" {
				parser, _ = compileRule(ruleSpec{Kind: kind})
			}
		}
		if parser.Kind != "" {
			if zone != nil {
				parser.zone = zone
			}
			attrs := decodeObject(e.Attributes)
			parser.apply(&e, attrs, now)
			if history {
				t := parser.parsedTime(firstField(attrs, "timestamp", "ts", "time", "date", "@timestamp"), now)
				if !t.IsZero() && t.Year() > 0 && t.Before(now.Add(24*time.Hour)) {
					e.Timestamp = t.UTC().Truncate(time.Microsecond)
					delete(attrs, "timestamp_fallback")
				}
			}
			e.Attributes = asText(attrs)
		}
		if err := b.add(e, line); err != nil {
			return b, err
		}
	}
	return b, nil
}

var badPush = errors.New("invalid Loki push envelope")

type lokiStream struct {
	Stream map[string]string   `json:"stream"`
	Values [][]json.RawMessage `json:"values"`
}

// Collectors never send a refused push again, so one odd entry must not cost
// the others: what cannot be used as it is, is corrected here. The labels and
// metadata keep the original.
func lokiService(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if strings.ContainsRune("\x00\r\n\t", r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(name, "\uFFFD")))
	if len(name) > 128 {
		name = strings.TrimSpace(strings.ToValidUTF8(name[:128], ""))
	}
	return name
}

func addLoki(b *batch, labels map[string]string, ts, msg string, metadata map[string]string, now time.Time) error {
	if len(b.events) >= maxEntries {
		return errManyRecords
	}
	msg = strings.ToValidUTF8(msg, "\uFFFD")
	attrs := map[string]any{}
	for k, v := range labels {
		attrs[k] = v
	}
	for k, v := range metadata {
		put(attrs, k, v)
	}
	trace := strings.TrimSpace(asText(firstField(attrs, "trace_id", "traceId")))
	if !validLogID(trace) {
		trace = ""
	}
	m := map[string]any{"message": msg, "timestamp": ts, "attributes": attrs,
		"level": firstField(attrs, "level", "severity", "lvl"), "trace_id": trace,
		"service": lokiService(asText(firstField(attrs, "service", "service_name", "service.name", "app", "job")))}
	if err := b.add(normalize(m, "loki", now), 1); err != nil {
		return err
	}
	if b.Rejected != 0 {
		return errors.New("Loki entry exceeds size limits")
	}
	return nil
}

func lokiBatch(raw []byte, isJSON bool, now time.Time) (batch, error) {
	var b batch
	if isJSON {
		var req struct {
			Streams []lokiStream `json:"streams"`
		}
		if !utf8.Valid(raw) || json.Unmarshal(raw, &req) != nil {
			return b, badPush
		}
		for _, stream := range req.Streams {
			for _, values := range stream.Values {
				var ts, msg string
				var metadata map[string]string
				if len(values) < 2 || len(values) > 3 || json.Unmarshal(values[0], &ts) != nil || json.Unmarshal(values[1], &msg) != nil {
					return b, badPush
				}
				if len(values) == 3 && json.Unmarshal(values[2], &metadata) != nil {
					return b, badPush
				}
				if err := addLoki(&b, stream.Stream, ts, msg, metadata, now); err != nil {
					return b, err
				}
			}
		}
	} else {
		n, err := snappy.DecodedLen(raw)
		if err != nil || n > maxBatch {
			return b, badPush
		}
		plain, err := snappy.Decode(nil, raw)
		if err != nil {
			return b, badPush
		}
		err = wireEach(plain, func(field int, val []byte, number uint64) error {
			if field != 1 {
				return nil
			}
			return lokiWireStream(&b, val, now)
		})
		if err != nil {
			return b, err
		}
	}
	if len(b.events) == 0 {
		return b, badPush
	}
	return b, nil
}

// PushRequest needs only the StreamAdapter, EntryAdapter, Timestamp and
// LabelPair wire fields. Skip unknown fields for forward compatibility.
func wireEach(raw []byte, visit func(int, []byte, uint64) error) error {
	for len(raw) > 0 {
		key, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return badPush
		}
		raw = raw[n:]
		var data []byte
		var number uint64
		switch kind {
		case protowire.BytesType:
			data, n = protowire.ConsumeBytes(raw)
		case protowire.VarintType:
			number, n = protowire.ConsumeVarint(raw)
		default:
			n = protowire.ConsumeFieldValue(key, kind, raw)
		}
		if n < 0 {
			return badPush
		}
		if err := visit(int(key), data, number); err != nil {
			return err
		}
		raw = raw[n:]
	}
	return nil
}

var labelPair = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*("(?:[^"\\]|\\.)*")\s*(?:,|$)`)

func parseLabels(value string) (map[string]string, error) {
	labels := map[string]string{}
	if !strings.HasPrefix(value, "{") || !strings.HasSuffix(value, "}") {
		return nil, badPush
	}
	rest := strings.TrimSpace(value[1 : len(value)-1])
	for rest != "" {
		match := labelPair.FindStringSubmatch(rest)
		if match == nil {
			return nil, badPush
		}
		val, err := strconv.Unquote(match[2])
		if err != nil {
			return nil, badPush
		}
		labels[match[1]] = val
		rest = strings.TrimSpace(rest[len(match[0]):])
	}
	return labels, nil
}

func lokiWireStream(b *batch, raw []byte, now time.Time) error {
	var labels map[string]string
	var entries [][]byte
	err := wireEach(raw, func(field int, val []byte, _ uint64) error {
		switch field {
		case 1:
			var err error
			labels, err = parseLabels(string(val))
			return err
		case 2:
			if len(entries) >= maxEntries {
				return errManyRecords
			}
			entries = append(entries, val)
		}
		return nil
	})
	if tooLarge(err) {
		return err
	}
	if err != nil || labels == nil {
		return badPush
	}
	for _, entry := range entries {
		var msg, ts string
		metadata := map[string]string{}
		err = wireEach(entry, func(field int, val []byte, _ uint64) error {
			switch field {
			case 1:
				var sec, nanos int64
				if err := wireEach(val, func(i int, _ []byte, v uint64) error {
					if i == 1 {
						sec = int64(v)
					} else if i == 2 {
						nanos = int64(v)
					}
					return nil
				}); err != nil {
					return err
				}
				if nanos < 0 || nanos >= 1e9 {
					return badPush
				}
				ts = fmt.Sprint(time.Unix(sec, nanos).UnixNano())
			case 2:
				msg = string(val)
			case 3:
				var key, value string
				if err := wireEach(val, func(i int, d []byte, _ uint64) error {
					if i == 1 {
						key = string(d)
					} else if i == 2 {
						value = string(d)
					}
					return nil
				}); err != nil {
					return err
				}
				if key != "" {
					metadata[key] = value
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err = addLoki(b, labels, ts, msg, metadata, now); err != nil {
			return err
		}
	}
	return nil
}
