package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// maxDownload is how many logs one download of search results holds.
const maxDownload = 5000

type downloadRequest struct {
	searchRequest
	Format string `json:"format"`
}

// downloadLogs sends the newest logs a search finds as a file. They go through
// a private file, so the query is over before a slow download begins.
func (a *application) downloadLogs(w http.ResponseWriter, r *http.Request) (any, error) {
	started, actor := time.Now(), identity(r.Context())
	var in downloadRequest
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	media := map[string]string{"ndjson": "application/x-ndjson", "csv": "text/csv; charset=utf-8"}[in.Format]
	if media == "" {
		return nil, invalid("Choose ndjson or csv")
	}
	tenant := tenantOrDefault(actor.TenantID)
	if _, busy := a.downloads.LoadOrStore(tenant, true); busy {
		return nil, failure(429, "DOWNLOAD_RUNNING", "This organisation is already downloading results", "Wait for it to finish.")
	}
	defer a.downloads.Delete(tenant)
	if err := a.countQuery(actor.TenantID, "console"); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(a.root, ".results-*")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := os.Remove(file.Name()); err != nil {
		return nil, err
	}
	count, sc, err := a.writeResults(r.Context(), in, file)
	status := "OK"
	if err != nil {
		status = internalError.Code
		var api *apiError
		if errors.As(err, &api) {
			status = api.body.Code
		}
	}
	entry := map[string]any{"ts": started.UTC(), "actor": actor.ID, "source_ip": actor.IP, "caller": "console", "tool": "download_logs",
		"status": status, "scanned_bytes": sc.bytes, "rows": count, "took_ms": time.Since(started).Milliseconds(), "filter_count": len(in.Filters)}
	if status == "OK" {
		entry["input"] = window{in.From, in.To}
	}
	if auditErr := a.auditQuery(actor, entry); auditErr != nil {
		return nil, auditErr
	}
	if err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(sendTime))
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Disposition", `attachment; filename="cairn-logs.`+in.Format+`"`)
	if _, err := io.Copy(w, file); err != nil {
		panic(http.ErrAbortHandler) // a partial file must not look complete
	}
	return nil, nil
}

// sendTime is how long a finished file may take to reach a slow reader. It
// takes disk space until then, so this has an end.
const sendTime = 5 * time.Minute

func (s *store) writeResults(ctx context.Context, in downloadRequest, file io.Writer) (count int, sc scan, err error) {
	in.Limit, in.Cursor = 0, ""
	p, err := buildSearch(in.searchRequest, identity(ctx))
	if err != nil {
		return 0, sc, err
	}
	release, ok := s.acquireQuery(ctx, identity(ctx).TenantID)
	if !ok {
		return 0, sc, limited()
	}
	defer release()
	s.pins.RLock()
	defer s.pins.RUnlock()
	sc, issue := s.snapshot(p.sel)
	if issue != nil {
		return 0, sc, queryError(issue)
	}
	p.useIndexes(sc.files)
	sc.project(map[string]bool{"log_id": true, "record_ref": true, "level": true, "trace_id": true, "service": true, "message": true, "msg_preview": true,
		"has_payload": true, "attributes": true, "user_id": len(p.userIDs) > 0}, p.dynamic.sql != "")
	if p.dynamic.sql != "" {
		sc.includeSidecars()
	}
	if issue = sc.budget(); issue != nil {
		return 0, sc, queryError(issue)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, done, issue := s.beginRead(ctx, sc)
	if issue != nil {
		return 0, sc, queryError(issue)
	}
	defer done()
	where, err := s.searchCondition(ctx, c, sc, p)
	if err != nil {
		return 0, sc, err
	}
	src, args := sc.source()
	rows, err := c.QueryContext(ctx, src+`SELECT log_id,timestamp,service,level,trace_id,CASE WHEN has_payload THEN msg_preview ELSE message END,
 CASE WHEN has_payload THEN NULL ELSE attributes END,has_payload FROM logs WHERE `+where.sql+" ORDER BY timestamp DESC, log_id DESC, record_ref DESC LIMIT ?",
		append(append(args, where.args...), maxDownload)...)
	if err != nil {
		return 0, sc, queryError(dbError(ctx, err))
	}
	defer rows.Close()
	out := bufio.NewWriter(file)
	write, finish := resultWriter(in.Format, out)
	for rows.Next() {
		var row downloadRow
		var at time.Time
		var message, attributes *string
		if err := rows.Scan(&row.ID, &at, &row.Service, &row.Level, &row.Trace, &message, &attributes, &row.Truncated); err != nil {
			return count, sc, err
		}
		row.Time = at.UTC().Format(time.RFC3339Nano)
		if message != nil {
			row.Message = *message
		}
		if attributes != nil {
			row.Attributes = json.RawMessage(*attributes)
		}
		if err := write(row); err != nil {
			return count, sc, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return count, sc, queryError(dbError(ctx, err))
	}
	return count, sc, errors.Join(finish(), out.Flush())
}

type downloadRow struct {
	ID         string          `json:"log_id"`
	Time       string          `json:"timestamp"`
	Service    string          `json:"service"`
	Level      string          `json:"level"`
	Trace      string          `json:"trace_id"`
	Message    string          `json:"message"`
	Attributes json.RawMessage `json:"attributes"`
	// Large logs are kept apart; only their preview is here.
	Truncated bool `json:"truncated,omitempty"`
}

func resultWriter(format string, out *bufio.Writer) (write func(downloadRow) error, finish func() error) {
	if format == "ndjson" {
		lines := json.NewEncoder(out)
		lines.SetEscapeHTML(false)
		return func(row downloadRow) error { return lines.Encode(row) }, func() error { return nil }
	}
	out.WriteString("\ufeff") // or Excel guesses the encoding
	table := csv.NewWriter(out)
	table.Write([]string{"timestamp", "level", "service", "trace_id", "message", "attributes", "log_id", "truncated"})
	return func(row downloadRow) error {
			truncated := ""
			if row.Truncated {
				truncated = "true"
			}
			cells := []string{row.Time, row.Level, row.Service, row.Trace, row.Message, string(row.Attributes), row.ID, truncated}
			for i, cell := range cells {
				cells[i] = plainCell(cell)
			}
			return table.Write(cells)
		}, func() error {
			table.Flush()
			return table.Error()
		}
}

// plainCell keeps a spreadsheet from running text that a log carries as a formula.
func plainCell(text string) string {
	if text != "" && strings.ContainsRune("=+-@\t\r", rune(text[0])) {
		return "'" + text
	}
	return text
}
