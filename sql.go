package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

var (
	invalidSQL    = &problem{"INVALID_SQL", "Unsupported SQL", "Use SELECT service, count(*) AS n FROM logs GROUP BY service ORDER BY n DESC"}
	missingGroup  = &problem{"INVALID_SQL", "Aggregate and individual columns require GROUP BY", "Keep the filters and time_range. GROUP BY each non-aggregate column. To rank groups, ORDER BY the aggregate alias DESC."}
	badRange      = &problem{"TIME_RANGE_REQUIRED", "A valid time_range is required", "Provide RFC 3339 from and to, with from earlier than to"}
	internalError = &problem{"INTERNAL", "Could not complete the request", "Check the local service log"}
)

const fields = "log_id, timestamp, service, level, trace_id, message, msg_preview, attributes, has_payload, user_id, record_ref"

var names = strings.Split(fields, ", ")

const maxRows = 50

type plan struct {
	aggregate    bool
	projections  []attributeProjection
	attributes   []int
	columns      map[string]bool
	sql          string
	args         []any
	limit        int
	filter       searchPlan
	checkPayload bool
	addLogID     bool
}

// Compile a small SELECT grammar into trusted SQL. No input expression,
// table name, function or literal is ever executed as supplied by a client.
var token = regexp.MustCompile(`^('([^']|'')*'|[a-zA-Z_][a-zA-Z_0-9]*|[0-9]+|<>|!=|>=|<=|[().,*=<>;])`)

type parser struct {
	width     int
	projected map[string]bool
	columns   map[string]bool
	tokens    []string
	aliases   map[string]bool
	err       *problem
}

func (p *parser) peek() string {
	if len(p.tokens) == 0 {
		return ""
	}
	return p.tokens[0]
}
func (p *parser) pop() string {
	t := p.peek()
	if t != "" {
		p.tokens = p.tokens[1:]
	} else {
		p.fail(invalidSQL)
	}
	return t
}
func (p *parser) eat(t string) bool {
	if p.peek() != t {
		return false
	}
	p.pop()
	return true
}
func (p *parser) fail(e *problem) {
	if p.err == nil {
		p.err = e
	}
}
func (p *parser) need(t string) {
	if !p.eat(t) {
		p.fail(invalidSQL)
	}
}

func (p *parser) column() string {
	name := p.pop()
	if !slices.Contains(names, name) {
		p.fail(&problem{"FIELD_NOT_FOUND", "Unknown log column", "Available fields: " + fields})
		return ""
	}
	p.columns[name] = true
	return `"` + name + `"`
}
func (p *parser) expression() string {
	switch p.peek() {
	case "date_trunc":
		p.pop()
		p.need("(")
		unit := strings.ToLower(p.literal())
		if !slices.Contains([]string{"second", "minute", "hour", "day", "week", "month", "quarter", "year"}, unit) {
			p.fail(invalidSQL)
			return ""
		}
		p.need(",")
		p.need("timestamp")
		p.need(")")
		p.columns["timestamp"] = true
		return "date_trunc(" + quote(unit) + ", timestamp)"
	case "count", "max", "min":
		fn := p.pop()
		p.need("(")
		arg := "*"
		if fn == "count" && p.eat("distinct") {
			arg = "DISTINCT " + p.column()
		} else if fn != "count" || !p.eat("*") {
			arg = p.column()
		}
		p.need(")")
		return fn + "(" + arg + ")"
	}
	return p.column()
}

func (p *parser) list(order bool) string {
	var list []string
	for {
		var v string
		if p.projected[p.peek()] {
			p.fail(attributeOrder)
		}
		if i, err := strconv.Atoi(p.peek()); err == nil && i > 0 && i <= 16 {
			if i > p.width {
				p.fail(invalidSQL)
			}
			if p.projected[strconv.Itoa(i)] {
				p.fail(attributeOrder)
			}
			v = p.pop()
		} else if p.aliases[p.peek()] {
			v = `"` + p.pop() + `"`
		} else {
			v = p.expression()
		}
		if order && (p.peek() == "desc" || p.peek() == "asc") {
			v += " " + p.pop()
		}
		list = append(list, v)
		if !p.eat(",") {
			break
		}
	}
	return strings.Join(list, ", ")
}

func compileSQL(input string, limit int) (plan, *problem) { return compileFor(input, limit, nil) }

// compileFor takes what to hide from the caller's filters, if anything.
func compileFor(input string, limit int, hide *redactor) (plan, *problem) {
	q := plan{filter: searchPlan{hide: hide}}
	if len(input) > 8192 || limit < 0 {
		return q, invalidSQL
	}
	q.limit = maxRows
	if limit > 0 {
		q.limit = min(q.limit, limit)
	}
	p := parser{columns: map[string]bool{}, aliases: map[string]bool{}, projected: map[string]bool{}}
	for rest := strings.TrimSpace(input); rest != ""; {
		t := token.FindString(rest)
		if t == "" || len(p.tokens) >= 256 {
			return q, invalidSQL
		}
		rest = strings.TrimSpace(rest[len(t):])
		if t[0] != '\'' && (len(p.tokens) == 0 || p.tokens[len(p.tokens)-1] != ".") {
			t = strings.ToLower(t)
		}
		p.tokens = append(p.tokens, t)
	}
	if !p.eat("select") {
		return q, invalidSQL
	}
	cols := []string{}
	var aggregate, individual, projectedPayload, projectedID, payloadFlag bool
	if p.eat("*") {
		cols = append(cols, fields)
		projectedID, payloadFlag = true, true
	} else {
		q.columns = p.columns
		for {
			switch p.peek() {
			case "count", "min", "max":
				aggregate = true
			default:
				individual = true
				if p.peek() == "message" || p.peek() == "attributes" || p.peek() == "msg_preview" {
					projectedPayload = true
				}
			}
			output := p.peek()
			var expr string
			projecting := p.dottedAttribute() || output == "json_extract_string"
			if projecting {
				projectedPayload = true
				col := p.attributeProjection(len(cols))
				if p.err != nil {
					return q, p.err
				}
				q.projections = append(q.projections, col)
				p.projected[strconv.Itoa(len(cols)+1)] = true
				output, expr = col.label, "NULL::VARCHAR"
			} else {
				if output == "attributes" {
					q.attributes = append(q.attributes, len(cols))
				}
				expr = p.expression()
			}
			if p.eat("as") {
				a := p.pop()
				if len(a) == 0 || len(a) > 64 || a[0] < 'a' || a[0] > 'z' || p.aliases[a] {
					return q, invalidSQL
				}
				// An alias must never impersonate the row identity or
				// the physical sidecar marker.
				if (a == "log_id" || a == "has_payload" || a == "record_ref") && a != output {
					return q, invalidSQL
				}
				output = a
				p.aliases[a] = true
				expr += ` AS "` + a + `"`
				if projecting {
					q.projections[len(q.projections)-1].label = a
					p.projected[a] = true
				}
			}
			projectedID = projectedID || output == "log_id"
			payloadFlag = payloadFlag || output == "has_payload"
			cols = append(cols, expr)
			if len(cols) > 16 {
				return q, invalidSQL
			}
			if !p.eat(",") {
				break
			}
		}
	}
	p.need("from")
	p.need("logs")
	p.width = len(cols)
	if len(cols) == 1 && cols[0] == fields {
		p.width = len(names)
	}
	if p.err != nil {
		return q, p.err
	}
	q.sql = " FROM logs"
	if p.eat("where") {
		if problem := p.predicates(&q.filter); problem != nil {
			return q, problem
		}
		q.sql += " WHERE @filters@"
	}
	grouped := p.eat("group")
	if grouped {
		aggregate = true
		p.need("by")
		q.sql += " GROUP BY " + p.list(false)
	}
	if p.eat("order") {
		p.need("by")
		q.sql += " ORDER BY " + p.list(true)
	}
	if p.eat("limit") {
		n, err := strconv.Atoi(p.pop())
		if err != nil || n < 1 {
			return q, invalidSQL
		}
		q.limit = min(n, q.limit)
	}
	p.eat(";")
	if p.err != nil {
		return q, p.err
	}
	if len(p.tokens) > 0 {
		return q, invalidSQL
	}
	q.aggregate = aggregate
	if len(q.projections) > 0 && aggregate {
		return q, attributeOrder
	}
	if aggregate && individual && !grouped {
		return q, missingGroup
	}
	// Keep sidecar truncation visible even for SELECT message AS detail.
	if !aggregate && !projectedID {
		q.addLogID = true
		cols = append(cols, "log_id")
		q.columns["log_id"] = true
	}
	if projectedPayload && !aggregate && !payloadFlag {
		cols = append(cols, "has_payload")
		q.checkPayload = true
		q.columns["has_payload"] = true
	}
	if len(q.projections) > 0 {
		// Only fetch values for rows inside the time, scope and LIMIT.
		// Both backing columns are stripped before any result is returned.
		cols = append(cols, "attributes", "blob_ref")
		q.columns["attributes"], q.columns["blob_ref"] = true, true
	}
	q.sql = "SELECT " + strings.Join(cols, ", ") + q.sql
	q.sql += fmt.Sprintf(" LIMIT %d", q.limit+1)
	return q, nil
}
