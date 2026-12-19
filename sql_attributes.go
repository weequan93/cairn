package main

import (
	"context"
	"regexp"
	"strconv"
	"strings"
)

var attributeSQL = regexp.MustCompile(`(?i)\b(json_extract_string|attributes\s*\.)`)
var attributeSegment = regexp.MustCompile(`^[A-Za-z_0-9]+$`)
var attributeOrder = &problem{"ATTRIBUTE_PROJECTION", "Dynamic values are selected after filtering and ordering", "Group or sort by a log column such as service, timestamp or user_id. Use attributes.key in SELECT and WHERE."}

type attributeProjection struct {
	slot   int
	label  string
	dotted string
	path   []string
}

func (p *parser) dottedAttribute() bool {
	return p.peek() == "attributes" && len(p.tokens) > 1 && p.tokens[1] == "."
}

func (p *parser) attributeName() string {
	p.need("attributes")
	p.columns["attributes"] = true
	var parts []string
	for p.eat(".") {
		part := p.pop()
		if !attributeSegment.MatchString(part) {
			p.fail(invalidSQL)
			return ""
		}
		parts = append(parts, part)
	}
	name := strings.Join(parts, ".")
	if len(name) == 0 || len(name) > 256 {
		p.fail(invalidSQL)
	}
	return name
}

// Dotted selectors honor the console's literal-key-first lookup. JSON
// pointers and simple JSONPath expressions explicitly request traversal.
func (p *parser) attributeProjection(slot int) attributeProjection {
	col := attributeProjection{slot: slot}
	if p.dottedAttribute() {
		col.dotted = p.attributeName()
		col.label = "attributes." + col.dotted
		return col
	}
	path := p.jsonPath()
	col.label = "field_" + strconv.Itoa(slot+1)
	if strings.HasPrefix(path, "/") {
		col.path = strings.Split(path[1:], "/")
		for i, part := range col.path {
			col.path[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		}
	} else {
		col.path = pathSegments(path)
	}
	return col
}

func (projection attributeProjection) value(attrs map[string]any) any {
	var v any
	if projection.dotted == "cairn.source_id" {
		// Source identity is always a literal key owned by the server.
		v = attrs[projection.dotted]
	} else if projection.dotted != "" {
		v, _ = pathValue(attrs, projection.dotted)
	} else {
		v, _ = nestedValue(attrs, projection.path)
	}
	if v == nil {
		return nil
	}
	return asText(v)
}

// One sidecar lookup per returned row regardless of the number of keys.
// Decode and mask the parent before selecting children. A user-provided
// alias must never hide the original key from the redaction policy.
func (s *store) projectAttributes(ctx context.Context, sc scan, projections []attributeProjection, row []any, logColumn int, ai bool) *problem {
	if len(row) < 3 || logColumn < 0 || logColumn >= len(row)-2 {
		return internalError
	}
	id, ok := row[logColumn].(string)
	raw, valid := row[len(row)-2].(string)
	ref, _ := row[len(row)-1].(string)
	if !ok || !valid {
		return internalError
	}
	if raw == payloadAttributes && ref != "" {
		body, err := s.fullBody(ctx, sc.files, ref, id)
		if err != nil {
			return archiveProblem(err)
		}
		raw = body["attributes"]
	}
	attrs := decodeObject(raw)
	if ai {
		s.redact.clean(attrs)
	}
	for _, col := range projections {
		row[col.slot] = col.value(attrs)
	}
	return nil
}
