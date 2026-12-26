package main

import (
	"regexp"
	"strings"
)

// Only these well-defined forms are available in WHERE. Client strings
// (including paths and IN members) are always separate query parameters.
type predicateColumn struct {
	name, expr string
	args       []any
}

// levelName is a level as it is stored, for one written in another way.
func levelName(value string) string {
	upper := strings.ToUpper(strings.TrimSpace(value))
	if name := levels[upper]; name != "" {
		return name
	}
	if upper == "UNKNOWN" {
		return upper
	}
	return value
}

func (p *parser) literal() string {
	tok := p.pop()
	if len(tok) < 2 || tok[0] != '\'' {
		p.fail(invalidSQL)
		return ""
	}
	return strings.ReplaceAll(tok[1:len(tok)-1], "''", "'")
}

var simpleJSONPath = regexp.MustCompile(`^\$\.[a-zA-Z0-9_:-]+(\.[a-zA-Z0-9_:-]+|\[[0-9]+\])*$`)

func (p *parser) jsonPath() string {
	p.need("json_extract_string")
	p.need("(")
	p.need("attributes")
	p.columns["attributes"] = true
	p.need(",")
	path := p.literal()
	p.need(")")
	if len(path) > 1024 || strings.IndexByte(path, 0) >= 0 || (!strings.HasPrefix(path, "/") && !simpleJSONPath.MatchString(path)) {
		p.fail(&problem{"INVALID_PATH", "Unsupported attribute path", "Use a JSON Pointer such as '/request/id' or a simple path like '$.items[0].id'."})
	}
	return path
}

func (p *parser) predicateColumn() predicateColumn {
	if p.dottedAttribute() {
		return attributeColumn(p.attributeName())
	}
	switch p.peek() {
	case "json_extract_string":
		return predicateColumn{"attributes", "json_extract_string(attributes, ?)", []any{p.jsonPath()}}
	case "coalesce":
		// The console checks a literal dotted key before traversing objects.
		p.pop()
		p.need("(")
		first := p.jsonPath()
		p.need(",")
		second := p.jsonPath()
		p.need(")")
		return predicateColumn{"attributes", "coalesce(json_extract_string(attributes, ?), json_extract_string(attributes, ?))", []any{first, second}}
	}
	return predicateColumn{p.peek(), p.column(), nil}
}

func (c predicateColumn) target(plan *searchPlan) *condition {
	if c.name == "attributes" || c.name == "message" {
		return &plan.dynamic
	}
	return &plan.fixed
}

// Take the longest required literal for trigram pruning. '%' and '_' only
// have wildcard meaning for LIKE and ILIKE.
func (plan *searchPlan) keyword(op, value string) {
	if op == "like" || op == "ilike" {
		for _, s := range strings.FieldsFunc(value, func(r rune) bool { return r == '%' || r == '_' }) {
			plan.keyword("=", s)
		}
	} else if (op == "=" || op == "contains") && len(value) > len(plan.sel.keyword) {
		plan.sel.keyword = value
	}
}

func (p *parser) membership(q *searchPlan, col predicateColumn) bool {
	if col.name == "timestamp" || col.name == "has_payload" || len(col.args) > 0 {
		p.fail(invalidSQL)
		return false
	}
	p.need("(")
	var values []string
	scoped := col.name == "service"
	for {
		value := p.literal()
		if col.name == "level" {
			value = levelName(value)
		}
		if value == "" {
			scoped = false
		}
		if p.err != nil || len(values) >= 64 {
			p.fail(invalidSQL)
			return false
		}
		values = append(values, value)
		if !p.eat(",") {
			break
		}
	}
	p.need(")")
	bound := make([]any, len(values))
	for i, value := range values {
		bound[i] = value
	}
	if issue := q.compare(col, "in", bound...); issue != nil {
		p.fail(issue)
	}
	// Keep every bound restriction in SQL even when several predicates
	// on the same field are supplied. Pruning can use any one of them.
	if col.name == "service" {
		q.sel.services = values
	}
	return scoped
}

func (p *parser) beforeCursor(q *searchPlan) {
	p.need("timestamp")
	p.need(",")
	p.need("log_id")
	withRef := p.eat(",")
	if withRef {
		p.need("record_ref")
	}
	p.need(")")
	p.need("<")
	p.need("(")
	ts := p.literal()
	p.need(",")
	id := p.literal()
	var ref string
	if withRef {
		p.need(",")
		ref = p.literal()
	}
	p.need(")")
	p.columns["timestamp"] = true
	p.columns["log_id"] = true
	if withRef {
		p.columns["record_ref"] = true
		q.fixed.add("(timestamp, log_id, record_ref) < (CAST(? AS TIMESTAMP), ?, ?)", ts, id, ref)
		return
	}
	q.fixed.add("(timestamp, log_id) < (CAST(? AS TIMESTAMP), ?)", ts, id)
}

func (p *parser) predicates(q *searchPlan) *problem {
	fuzzy, scoped := false, false
	for {
		if p.eat("(") {
			p.beforeCursor(q)
		} else if p.eat("contains") {
			p.need("(")
			p.need("lower")
			p.need("(")
			col := p.predicateColumn()
			p.need(")")
			p.need(",")
			p.need("lower")
			p.need("(")
			val := p.literal()
			p.need(")")
			p.need(")")
			if col.name == "has_payload" || col.name == "timestamp" {
				return invalidSQL
			}
			if p.err != nil {
				return p.err
			}
			if issue := q.compare(col, "contains", val); issue != nil {
				return issue
			}
			if col.name == "message" {
				q.keyword("contains", val)
			}
			fuzzy = true
		} else {
			col := p.predicateColumn()
			if p.err != nil {
				return p.err
			}
			op := p.pop()
			switch op {
			case "in":
				if p.membership(q, col) {
					scoped = true
				}
			case "is":
				if p.eat("distinct") {
					p.need("from")
					value := p.literal()
					if p.err != nil {
						return p.err
					}
					if issue := q.compare(col, "IS DISTINCT FROM", value); issue != nil {
						return issue
					}
					break
				}
				suffix := " IS NULL"
				if p.eat("not") {
					suffix = " IS NOT NULL"
				}
				p.need("null")
				col.target(q).add(col.expr+suffix, col.args...)
			case "=", "!=", "<>", "<", ">", "<=", ">=", "like", "ilike":
				if op == "like" || op == "ilike" {
					if col.name == "has_payload" || col.name == "timestamp" {
						return invalidSQL
					}
					fuzzy = true
				}
				var bound any
				if col.name == "has_payload" {
					tok := p.pop()
					if tok != "true" && tok != "false" {
						return invalidSQL
					}
					bound = tok == "true"
				} else {
					val := p.literal()
					if col.name == "level" && (op == "=" || op == "!=" || op == "<>") {
						val = levelName(val)
					}
					bound = val
					if op == "=" && val != "" {
						switch col.name {
						case "service":
							q.sel.service = val
							scoped = true
						case "trace_id":
							q.sel.trace = val
							scoped = true
						case "log_id":
							q.sel.logID = val
							scoped = true
						case "user_id":
							q.sel.userID = val
							scoped = true
						}
					}
					if col.name == "message" {
						q.keyword(op, val)
					}
				}
				if col.name == "user_id" && op == "=" {
					q.userIDs = append(q.userIDs, searchFilter{Field: col.name, Op: op, Value: bound.(string)})
				} else if p.err != nil {
					return p.err
				} else if issue := q.compare(col, op, bound); issue != nil {
					return issue
				}
			default:
				return invalidSQL
			}
		}
		if p.err != nil {
			return p.err
		}
		if !p.eat("and") {
			break
		}
	}
	if fuzzy && !scoped {
		return &problem{"FILTER_REQUIRED", "Pattern search needs an exact service, trace_id, user_id or log_id", "Add service = 'api' AND message ILIKE '%timeout%'"}
	}
	return nil
}
