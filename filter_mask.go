package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/duckdb/duckdb-go/v2"
)

// An AI must not find out a hidden value by filtering for it: a filter that
// matches the stored text answers "does the password start with h?". So its
// filters see the text with secrets taken out.
//
// People do ask an AI for the logs of one customer. Contact details are
// therefore replaced by a code that is the same for the same address or number:
// a complete one still matches, and a part of one does not.
//
// Both use characters that are not in any log (Unicode noncharacters), so no
// filter can match them by chance.
const (
	hiddenMark  = "\uFDD0"
	contactCode = 0xFDD1 // the first of 16
	maskSQL     = "cairn_mask"
)

func newFilterMask(r redactor) redactor {
	key := []byte(randomText(32))
	r.mark = hiddenMark
	r.contact = func(value string) string {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(sameContact(value)))
		var out strings.Builder
		for _, c := range hex.EncodeToString(h.Sum(nil)[:8]) {
			out.WriteRune(contactCode + rune(strings.IndexRune("0123456789abcdef", c)))
		}
		return out.String()
	}
	return r
}

// sameContact drops what differs between two ways to write a contact.
func sameContact(value string) string {
	value = strings.ToLower(value)
	digits := strings.Map(func(c rune) rune {
		switch {
		case c >= '0' && c <= '9' || c == 'x':
			return c
		case strings.ContainsRune(" -.+", c):
			return -1
		}
		return '?'
	}, value)
	if strings.Contains(digits, "?") {
		return value
	}
	if len(digits) > 10 && len(digits) < 15 { // a phone number, maybe with the country
		return digits[len(digits)-10:]
	}
	return digits
}

// filtered is the text an AI's filter is compared with. What holds nothing to
// hide is returned as it is.
func (r redactor) filtered(s string) string {
	if r.nothingIn(s) {
		return s
	}
	if out := r.mask(s); strings.ContainsFunc(out, func(c rune) bool { return c >= 0xFDD0 && c <= 0xFDEF }) {
		return out
	}
	return s
}

// nothingIn is a quick check that spares most texts the patterns.
func (r redactor) nothingIn(s string) bool {
	if strings.Contains(s, `\u`) {
		return false
	}
	lower, digits := strings.ToLower(s), longestNumber(s)
	for _, part := range []string{"credential", "x-auth", `"pass"`} {
		if strings.Contains(lower, part) {
			return false
		}
	}
	return !slices.ContainsFunc(r.rules, func(rule maskRule) bool { return rule.mayMatch(lower, digits) })
}

var contactField = regexp.MustCompile(`(?i)(?:phone(?:[_-]?number)?|mobile|e[_-]?mail)$`)

// wanted turns the contacts in the value of a filter into the same codes.
func (r redactor) wanted(value, op string, contact bool) string {
	parts := []string{value}
	if op == "like" || op == "ilike" {
		parts = strings.Split(value, "%")
	}
	for i, part := range parts {
		if contact {
			parts[i] = r.contactValue(part)
		} else {
			parts[i] = r.contacts(part)
		}
	}
	return strings.Join(parts, "%")
}

// contacts replaces only the contact details.
func (r redactor) contacts(s string) string {
	for _, rule := range r.rules {
		if rule.contact {
			s = r.apply(rule, s)
		}
	}
	return s
}

// contactValue is for a value that is a contact by the name of its field.
func (r redactor) contactValue(s string) string {
	if s == "" {
		return s
	}
	if out := r.contacts(s); out != s {
		return out
	}
	return r.contact(s)
}

// secretPath reports whether an attribute holds a secret by its name.
func secretPath(path string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(path, func(c rune) bool { return strings.ContainsRune("/.[]$", c) }), func(name string) bool {
		// The word "pass" is also a test result, and "tokens" a count.
		return !strings.EqualFold(name, "pass") && !contactField.MatchString(name) && hiddenField(name, "1")
	})
}

var maskedFilter = &problem{"FIELD_MASKED", "The value of this field is hidden from AI, so it cannot be used as a filter", "Filter by another field. IS NOT NULL finds the logs that have this one."}

// needsWhole reports whether what hides an attribute can be outside of it: a
// header is logged as {"name":"Authorization","value":"..."} or as a list, and
// {"tokens":{"input":12}} is a count while {"tokens":{"a":"x"}} is not.
func needsWhole(path string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(path, func(c rune) bool { return strings.ContainsRune("/.[]$", c) }), func(name string) bool {
		_, err := strconv.Atoi(name)
		return err == nil || name == "value" || strings.EqualFold(name, "pass") || secretField.MatchString(name)
	})
}

// paths are the attributes that are read: none for the whole column, and two
// for the first that exists of both.
func (c predicateColumn) paths() []string {
	var out []string
	for _, arg := range c.args {
		out = append(out, arg.(string))
	}
	return out
}

// masked compares the text of a column as an AI may know it. Masking only the
// value of an attribute is many times faster than masking all of them first.
func (c predicateColumn) masked() string {
	if slices.ContainsFunc(c.paths(), needsWhole) {
		return strings.ReplaceAll(c.expr, "(attributes,", "("+maskSQL+"(attributes),")
	}
	return maskSQL + "(" + c.expr + ")"
}

// needsMask tells which columns can hold something to hide. An identifier can be
// an address too, but whoever asks for a whole one knows it already.
func (c predicateColumn) needsMask(op string) bool {
	switch c.name {
	case "attributes", "message", "msg_preview", "user_id":
		return true
	case "log_id", "trace_id", "service":
		return op != "=" && op != "in"
	}
	return false
}

// compare adds a condition. For an AI it also has to hold for the masked text.
// The stored text goes first where that decides most rows, because it is fast.
func (q *searchPlan) compare(c predicateColumn, op string, values ...any) *problem {
	dest, param := c.target(q), "?"
	if c.name == "timestamp" {
		param = "CAST(? AS TIMESTAMP)"
	}
	form := func(expr string) string {
		switch op {
		case "in":
			return expr + " IN (" + strings.Repeat("?,", len(values)-1) + "?)"
		case "contains":
			return "contains(lower(" + expr + "), lower(?))"
		}
		return expr + " " + op + " " + param
	}
	if q.hide == nil || !c.needsMask(op) {
		dest.add(form(c.expr), slices.Concat(c.args, values)...)
		return nil
	}
	if slices.ContainsFunc(c.paths(), secretPath) {
		return maskedFilter
	}
	contact := slices.ContainsFunc(c.paths(), contactField.MatchString)
	known := make([]any, len(values))
	for i, v := range values {
		known[i] = q.hide.wanted(v.(string), op, contact)
	}
	raw, safe := slices.Concat(c.args, values), slices.Concat(c.args, known)
	switch op {
	case "<", ">", "<=", ">=":
		dest.add(form(c.masked()), safe...)
	case "!=", "<>", "IS DISTINCT FROM":
		dest.add("(CASE WHEN "+c.expr+" = ? THEN "+form(c.masked())+" ELSE "+form(c.expr)+" END)", slices.Concat(raw, safe, raw)...)
	default:
		dest.add("(CASE WHEN "+form(c.expr)+" THEN "+form(c.masked())+" ELSE false END)", slices.Concat(raw, safe)...)
	}
	return nil
}

// before continues after a log the caller has seen. An address in its ID is not
// shown to an AI, so it cannot be compared with one either.
func (q *searchPlan) before(at, id string, ref ...any) {
	column := "log_id"
	if q.hide != nil {
		column, id = maskSQL+"(log_id)", q.hide.wanted(id, "=", false)
	}
	if len(ref) > 0 {
		q.fixed.add("(timestamp, "+column+", record_ref) < (CAST(? AS TIMESTAMP), ?, ?)", at, id, ref[0])
		return
	}
	q.fixed.add("(timestamp, "+column+") < (CAST(? AS TIMESTAMP), ?)", at, id)
}

// maskFunction makes the masking available to DuckDB.
type maskFunction struct {
	s    *store
	text duckdb.TypeInfo
}

func (f *maskFunction) Config() duckdb.ScalarFuncConfig {
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{f.text}, ResultTypeInfo: f.text}
}

func (f *maskFunction) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(values []driver.Value) (out any, err error) {
		// DuckDB calls this from its own threads.
		defer func() {
			if cause := recover(); cause != nil {
				out, err = nil, f.s.panicked("filter mask", cause)
			}
		}()
		text, ok := values[0].(string)
		if !ok {
			return nil, nil
		}
		return f.s.filterMask.filtered(text), nil
	}}
}

func (s *store) registerMask(c *sql.Conn) error {
	text, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		return err
	}
	return duckdb.RegisterScalarUDF(c, maskSQL, &maskFunction{s, text})
}

func (s *store) setRedactor(extra []string) (err error) {
	s.redact, err = newRedactor(extra)
	s.filterMask = newFilterMask(s.redact)
	return err
}
