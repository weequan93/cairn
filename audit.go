package main

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type auditRecord struct {
	ID    int64     `json:"id"`
	TS    time.Time `json:"ts"`
	Actor string    `json:"actor"`
	// Who or which key the IDs stand for, when still known.
	ActorName  string `json:"actor_name,omitempty"`
	ObjectName string `json:"object_name,omitempty"`
	Type       string `json:"type"`
	Object     string `json:"object"`
	Detail     string `json:"detail"`
	IP         string `json:"source_ip"`
}

// auditName resolves the ID in a column of audit_log to an email address or, for
// the organisation's own keys, sources and alert rules, to a name.
func auditName(column string) string {
	return `COALESCE((SELECT NULLIF(email,'') FROM users WHERE subject=audit_log.` + column + `),
 (SELECT name FROM api_keys WHERE id=audit_log.` + column + ` AND tenant_id=audit_log.tenant_id),
 (SELECT name FROM sources WHERE id=audit_log.` + column + ` AND tenant_id=audit_log.tenant_id),
 (SELECT name FROM alert_rules WHERE id=audit_log.` + column + ` AND tenant_id=audit_log.tenant_id),'')`
}

func (s *store) auditPage(r *http.Request, limit int, before int64) ([]auditRecord, error) {
	tenant := "tenant_default"
	if r != nil {
		tenant = identity(r.Context()).TenantID
	}
	clauses := []string{"tenant_id = ?", "id < ?"}
	args := []any{tenant, before}
	if r != nil {
		q := r.URL.Query()
		for _, field := range []string{"from", "to"} {
			val := q.Get(field)
			if val == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, val)
			if err != nil {
				return nil, invalid("Use RFC 3339 for the audit time range")
			}
			if field == "from" {
				clauses = append(clauses, "ts >= ?")
			} else {
				clauses = append(clauses, "ts < ?")
			}
			args = append(args, t.UnixMilli())
		}
		if actor := q.Get("actor"); actor != "" {
			clauses = append(clauses, "(instr(lower(actor),lower(?))>0 OR actor IN (SELECT subject FROM users WHERE instr(lower(email),lower(?))>0))")
			args = append(args, actor, actor)
		}
		if kind := q.Get("type"); kind != "" {
			clauses = append(clauses, "(action=? OR instr(action,? || '_')=1)")
			args = append(args, kind, kind)
		}
	}
	args = append(args, limit)
	rows, err := s.catalog.Query("SELECT id,ts,actor,action,object,detail,source_ip,"+auditName("actor")+","+auditName("object")+" FROM audit_log WHERE "+strings.Join(clauses, " AND ")+" ORDER BY id DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []auditRecord{}
	for rows.Next() {
		var row auditRecord
		var ms int64
		if err = rows.Scan(&row.ID, &ms, &row.Actor, &row.Type, &row.Object, &row.Detail, &row.IP, &row.ActorName, &row.ObjectName); err != nil {
			return nil, err
		}
		row.TS = time.UnixMilli(ms).UTC()
		records = append(records, row)
	}
	return records, rows.Err()
}

// CSV quoting alone does not keep spreadsheet applications from interpreting
// leading formula characters.
func csvValue(v string) string {
	if t := strings.TrimSpace(v); t != "" && strings.ContainsAny(t[:1], "=+-@") {
		return "'" + v
	}
	return v
}

func (a *application) auditRecords(w http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	limit := 50
	var err error
	if q.Get("limit") != "" {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 200 {
		return nil, invalid("Invalid audit page size")
	}
	before := int64(1<<63 - 1)
	if cur := q.Get("cursor"); cur != "" {
		before, err = strconv.ParseInt(cur, 10, 64)
	}
	if err != nil || before <= 0 {
		return nil, invalid("Invalid audit cursor")
	}
	if q.Get("format") == "csv" {
		if err = logAction(a.catalog, identity(r.Context()), "audit_export", "csv", "Exported audit history"); err != nil {
			return nil, err
		}
		records, err := a.auditPage(r, 100, before)
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="cairn-audit.csv"`)
		writer := csv.NewWriter(w)
		writer.Write([]string{"id", "timestamp", "actor", "action", "object", "detail", "source_ip", "actor_name", "object_name"})
		for {
			for _, e := range records {
				if err = writer.Write([]string{strconv.FormatInt(e.ID, 10), e.TS.Format(time.RFC3339Nano), csvValue(e.Actor), csvValue(e.Type), csvValue(e.Object), csvValue(e.Detail), csvValue(e.IP), csvValue(e.ActorName), csvValue(e.ObjectName)}); err != nil {
					return nil, nil
				}
				before = e.ID
			}
			writer.Flush()
			if len(records) < 100 || writer.Error() != nil || r.Context().Err() != nil {
				break
			}
			if records, err = a.auditPage(r, 100, before); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
		return nil, nil
	}
	records, err := a.auditPage(r, limit+1, before)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(records) > limit {
		records = records[:limit]
		next = strconv.FormatInt(records[limit-1].ID, 10)
	}
	return map[string]any{"items": records, "next_cursor": next}, nil
}
