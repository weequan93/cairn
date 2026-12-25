package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A historical reparse produces a derived data set. It never replaces
// the source of truth or changes the parser applied to future ingestion.
type reparseRequest struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Version int    `json:"version"`
}
type reparseExample struct {
	ID      string    `json:"log_id"`
	Time    time.Time `json:"timestamp"`
	Message string    `json:"message"`
	Fields  string    `json:"fields_json,omitempty"`
	Error   string    `json:"error,omitempty"`
}
type reparseReport struct {
	reparseRequest
	Rows    int              `json:"total"`
	Passed  int              `json:"passed"`
	Bytes   int64            `json:"scanned_bytes"`
	Output  int64            `json:"output_bytes"`
	Samples []reparseExample `json:"items"`
}
type parsedRecord struct {
	ID      string          `json:"log_id"`
	Time    time.Time       `json:"timestamp"`
	Service string          `json:"service"`
	Parser  string          `json:"parser_id"`
	Version int             `json:"parser_version"`
	Message string          `json:"message"`
	Fields  json.RawMessage `json:"fields,omitempty"`
	Error   string          `json:"parse_error,omitempty"`
}

func (a *application) reparse(w http.ResponseWriter, r *http.Request) (any, error) {
	var in reparseRequest
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	format := r.URL.Query().Get("format")
	if in.Version < 1 || (format != "" && format != "ndjson") {
		return nil, invalid("Choose a parser version and JSON preview or NDJSON output")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var spec ruleSpec
	var service, source, raw string
	id := r.PathValue("id")
	err := a.catalog.QueryRowContext(ctx, `SELECT p.service,p.source_id,v.spec FROM parsers p
		JOIN parser_versions v ON v.parser_id=p.id AND v.tenant_id=p.tenant_id WHERE p.id=? AND p.tenant_id=? AND v.version=?`, id, identity(ctx).TenantID, in.Version).Scan(&service, &source, &raw)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &spec); err != nil {
		return nil, err
	}
	rule, err := compileRule(spec)
	if err != nil {
		return nil, err
	}
	actor := identity(ctx)
	if err := a.countQuery(actor.TenantID, "console"); err != nil {
		return nil, err
	}
	release, ok := a.acquireQuery(ctx, actor.TenantID)
	if !ok {
		return nil, limited()
	}
	a.pins.RLock()
	done := sync.OnceFunc(func() {
		a.pins.RUnlock()
		release()
	})
	defer done()
	sc, issue := a.snapshot(selection{access: actor, window: &window{in.From, in.To}, service: service, sourceID: source})
	if issue != nil {
		return nil, queryError(issue)
	}
	sc.includeSidecars()
	if issue := sc.budget(); issue != nil {
		return nil, queryError(issue)
	}
	// Spool to an unlinked private file. This avoids holding an entire export
	// in memory or sending partial success if the scan fails midway.
	var output *os.File
	var sink io.Writer = io.Discard
	if format == "ndjson" {
		output, err = os.CreateTemp(a.root, ".reparse-*")
		if err != nil {
			return nil, err
		}
		defer output.Close()
		if err = os.Remove(output.Name()); err != nil {
			return nil, err
		}
		sink = output
	}
	buf := bufio.NewWriter(sink)
	report := reparseReport{reparseRequest: in, Bytes: sc.bytes, Samples: []reparseExample{}}
	slices.SortStableFunc(sc.files, func(a, b part) int { return b.End.Compare(a.End) })
	for _, file := range sc.files {
		err = a.walkEvents(ctx, file, true, true, func(e event) error {
			if e.Timestamp.Before(sc.from) || !e.Timestamp.Before(sc.to) {
				return nil
			}
			if source != "" && decodeObject(e.Attributes)["cairn.source_id"] != source {
				return nil
			}
			row := parsedRecord{ID: e.ID, Time: e.Timestamp, Service: e.Service, Message: e.Message, Parser: id, Version: in.Version}
			fields, parseErr := rule.parse(e.Message)
			if parseErr != nil {
				row.Error = preview(parseErr.Error(), 256)
			} else {
				if a.redactOnIngest {
					a.redact.clean(fields)
				}
				encoded, err := json.Marshal(fields)
				if err != nil {
					return err
				}
				if len(encoded) > maxField {
					row.Error = "parsed fields exceeded the size limit"
				} else {
					row.Fields = encoded
					report.Passed++
				}
			}
			data, err := json.Marshal(row)
			if err != nil {
				return err
			}
			report.Rows++
			report.Output += int64(len(data) + 1)
			if report.Rows > 100000 || report.Output > maxScan {
				return failure(422, "SCAN_BUDGET_EXCEEDED", "Reparse output exceeds 100000 rows or 64 MiB", "Choose a smaller time range.")
			}
			if len(report.Samples) < 10 {
				report.Samples = append(report.Samples, reparseExample{e.ID, e.Timestamp, strings.Clone(preview(e.Message, 512)), strings.Clone(preview(string(row.Fields), 1024)), row.Error})
			}
			_, err = buf.Write(append(data, '\n'))
			return err
		})
		if err != nil {
			var api *apiError
			if errors.As(err, &api) {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, queryError(dbError(ctx, err))
			}
			return nil, queryError(archiveProblem(err))
		}
	}
	if err = buf.Flush(); err != nil {
		return nil, err
	}
	action := "parser_reparse"
	if output != nil {
		action = "parser_export"
	}
	detail := fmt.Sprintf("v%d · %s to %s · %d/%d · %d bytes scanned", in.Version, in.From, in.To, report.Passed, report.Rows, report.Bytes)
	if err = logAction(a.catalog, actor, action, id, detail); err != nil {
		return nil, err
	}
	if output == nil {
		return report, nil
	}
	// The rest depends on the reader's connection, so it holds nothing up.
	done()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(sendTime))
	if _, err = output.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="cairn-reparse-v%d.ndjson"`, in.Version))
	w.Header().Set("Content-Length", strconv.FormatInt(report.Output, 10))
	if _, err = io.Copy(w, output); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil, nil
}
