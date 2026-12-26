package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// maxExpanded bounds a request after parsing, when attributes that all its logs
// share are repeated in each. What is too much for one commit is split.
const maxExpanded = 32 << 20

var (
	errExpandedBatch = errors.New("normalized batch exceeds 32 MiB")
	errManyRecords   = fmt.Errorf("a request can hold at most %d records", maxEntries)
)

func tooLarge(err error) bool {
	return errors.Is(err, errExpandedBatch) || errors.Is(err, errManyRecords)
}

// Apply the single-field policy only after parsing, source attribution and
// optional redaction. The marker reports original encoded sizes without
// copying the discarded suffix into metadata or the WAL.
func (e *event) boundContent(attrs map[string]any) {
	sizes := map[string]int{}
	if n := len(e.Message); n > maxField {
		sizes["message"] = n
		e.Message = preview(e.Message, maxField)
		attrs["cairn.truncated"] = sizes
	}
	e.Attributes = asText(attrs)
	if n := len(e.Attributes); n > maxField {
		sizes["attributes"] = n
		delete(attrs, "cairn.truncated")
		e.Attributes = trimObject(attrs, sizes)
	}
	e.truncated = len(sizes) > 0
}

// Keep JSON valid. Give attribution, parser status and indexed fields
// priority, then preserve complete small values ahead of larger ones.
// Use any remaining space for a string prefix on a UTF-8 boundary.
func trimObject(attrs map[string]any, sizes map[string]int) string {
	type item struct {
		key      string
		size     int
		priority bool
	}
	items := make([]item, 0, len(attrs))
	for k, v := range attrs {
		name, _ := json.Marshal(k)
		value, _ := json.Marshal(v)
		important := strings.HasPrefix(k, "cairn.") || k == "source" || k == "parse_error" || k == "timestamp_fallback" || k == "user_id" || k == "historical_import"
		items = append(items, item{k, len(name) + len(value) + 2, important})
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.priority != b.priority {
			if a.priority {
				return -1
			}
			return 1
		}
		if a.size != b.size {
			return a.size - b.size
		}
		return strings.Compare(a.key, b.key)
	})
	kept := map[string]any{"cairn.truncated": sizes}
	left := maxField - len(asText(kept))
	var prefixKey string
	for _, v := range items {
		if v.size <= left {
			kept[v.key] = attrs[v.key]
			left -= v.size
		} else if str, ok := attrs[v.key].(string); ok && len(str) > 0 && prefixKey == "" {
			prefixKey = v.key
		}
	}
	if prefixKey != "" {
		k, _ := json.Marshal(prefixKey)
		remaining := left - len(k) - 2
		if remaining > 2 {
			text := attrs[prefixKey].(string)
			candidate := preview(text, min(len(text), remaining-2))
			// Escaping may expand a value. Drop at least 1/8 on each
			// unsuccessful retry, keeping work linear in the retained data.
			for candidate != "" {
				encoded, _ := json.Marshal(candidate)
				if len(encoded) <= remaining {
					kept[prefixKey] = candidate
					break
				}
				candidate = preview(candidate, len(candidate)*7/8)
			}
		}
	}
	return asText(kept)
}
