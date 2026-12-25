package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

type uploader struct {
	endpoint, token, importID string
	client                    *http.Client
	media                     string
	total                     receipt
}

func retryDelay(header string, attempt int, now time.Time) time.Duration {
	// Respect both Retry-After forms, with bounded waits for an unattended import.
	const ceiling = 30 * time.Second
	if seconds, err := strconv.ParseUint(strings.TrimSpace(header), 10, 64); err == nil && seconds > 0 {
		return time.Duration(min(seconds, uint64(30))) * time.Second
	}
	if until, err := http.ParseTime(header); err == nil && until.After(now) {
		return min(until.Sub(now), ceiling)
	}
	return time.Second << attempt
}

func (u *uploader) send(ctx context.Context, offset int, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	count := bytes.Count(body, []byte{'\n'})
	if body[len(body)-1] != '\n' {
		count++
	}
	key := fmt.Sprintf("upload-%s-%d-%s", u.importID, offset, digest(string(body)))
	const attempts = 5
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		var retry string
		req, err := http.NewRequestWithContext(ctx, "POST", u.endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+u.token)
		req.Header.Set("Content-Type", u.media)
		req.Header.Set("Idempotency-Key", key)
		resp, err := u.client.Do(req)
		if err == nil {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 65536))
			resp.Body.Close()
			retry = resp.Header.Get("Retry-After")
			switch {
			case readErr != nil:
				// A lost/truncated response might have followed a durable commit.
			case resp.StatusCode == http.StatusOK:
				var rec receipt
				if err = json.Unmarshal(raw, &rec); err != nil {
					// The endpoint may have committed before its connection
					// to the proxy broke. Keep the request key and boundaries.
					break
				}
				if rec.Accepted < 0 || rec.Rejected < 0 || rec.Truncated < 0 || rec.Truncated > rec.Accepted ||
					rec.Duplicates < 0 || rec.Accepted > count || rec.Rejected > count || rec.Duplicates > count ||
					rec.Expired < 0 || rec.Expired > rec.Rejected || rec.Accepted+rec.Rejected+rec.Duplicates != count {
					return fmt.Errorf("incomplete upload acknowledgement at record %d, retry with the same import ID", offset)
				}
				u.total.Accepted += rec.Accepted
				u.total.Truncated += rec.Truncated
				u.total.Rejected += rec.Rejected
				u.total.Duplicates += rec.Duplicates
				u.total.Expired += rec.Expired
				// Logs past retention are skipped. Anything else needs a look.
				if rec.Rejected > rec.Expired {
					return fmt.Errorf("batch at record %d had %d rejected records: %v", offset, rec.Rejected, rec.Errors)
				}
				return nil
			case resp.StatusCode == http.StatusRequestEntityTooLarge:
				split := bytes.IndexByte(body[len(body)/2:], '\n')
				if split >= 0 {
					split += len(body)/2 + 1
				}
				if split <= 0 || split == len(body) {
					split = bytes.LastIndexByte(body[:len(body)-1], '\n') + 1
				}
				if split <= 0 {
					return fmt.Errorf("record %d is too large", offset)
				}
				if err = u.send(ctx, offset, body[:split]); err != nil {
					return err
				}
				return u.send(ctx, offset+bytes.Count(body[:split], []byte{'\n'}), body[split:])
			case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
			default:
				return fmt.Errorf("upload at record %d failed with HTTP %d: %s", offset, resp.StatusCode, preview(string(raw), 512))
			}
		}
		if attempt+1 == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelay(retry, attempt, time.Now())):
		}
	}
	return fmt.Errorf("upload unavailable at record %d, retry with the same import ID", offset)
}

func streamParquet(ctx context.Context, path string, emit func([]byte) error) error {
	if strings.ContainsAny(path, "*?[]") {
		return errors.New("supply one local Parquet file")
	}
	full, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(full)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("Parquet input must be a regular local file")
	}
	db, err := sql.Open("duckdb", "?threads=1&memory_limit=128MB&max_temp_directory_size=0B")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "SET allowed_paths=["+quote(full)+"]; SET enable_external_access=false; SET lock_configuration=true"); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT to_json(record)::VARCHAR FROM read_parquet(?,hive_partitioning=false) AS record", full)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return err
		}
		fields := decodeObject(raw)
		if fields == nil {
			return errors.New("invalid Parquet record")
		}
		if fields["has_payload"] == true && fields["blob_ref"] != nil {
			return errors.New("Cairn sidecars detected: use catalog backup/restore to preserve full payloads")
		}
		if attrs, ok := fields["attributes"].(string); ok {
			if parsed := decodeObject(attrs); parsed != nil {
				fields["attributes"] = parsed
			}
		}
		if err = emit([]byte(asText(fields))); err != nil {
			return err
		}
	}
	return rows.Err()
}

func streamLines(path string, emit func([]byte) error) error {
	var input io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		input = f
	}
	switch filepath.Ext(path) {
	case ".gz":
		r, err := gzip.NewReader(input)
		if err != nil {
			return err
		}
		defer r.Close()
		input = r
	case ".zst", ".zstd":
		r, err := zstd.NewReader(input, zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return err
		}
		defer r.Close()
		input = r
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, maxBatch)
	for scanner.Scan() {
		if err := emit(scanner.Bytes()); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func uploadCommand(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("cairn upload", flag.ContinueOnError)
	base := flags.String("url", env("URL", "http://127.0.0.1:4318"), "Cairn HTTP(S) origin")
	service := flags.String("service", "", "default service name")
	format := flags.String("format", "auto", "auto, ndjson, text or parquet")
	id := flags.String("id", "", "stable import ID for retries (defaults to the filename)")
	endpointS3 := flags.String("s3-endpoint", env("S3_ENDPOINT", ""), "input bucket HTTP(S) endpoint")
	region := flags.String("s3-region", env("S3_REGION", ""), "input bucket region")
	kind := flags.String("s3-type", env("S3_TYPE", "s3"), "s3, minio or r2")
	dry := flags.Bool("dry-run", false, "inspect a remote import prefix without writing")
	plain := flags.Bool("allow-http", false, "permit sending over non-loopback HTTP")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("supply a file path, - for stdin, or s3://bucket/import-prefix/")
	}
	path := flags.Arg(0)
	if strings.HasPrefix(path, "s3://") {
		ref, err := url.Parse(path)
		if err != nil || ref.Host == "" || ref.User != nil || ref.RawQuery != "" || ref.Fragment != "" || strings.Trim(ref.Path, "/") == "" || !strings.HasSuffix(ref.Path, "/") {
			return errors.New("use s3://bucket/import-prefix/ with a dedicated nonempty prefix")
		}
		c := configuration{Archive: archiveConfig{Type: *kind, Bucket: ref.Host, Prefix: ref.Path, Endpoint: *endpointS3, Region: *region}}
		_, remote, err := c.bucket()
		if err != nil {
			return err
		}
		return uploadPrefix(ctx, remote.(*s3Bucket), *base, *service, *format, *id, *plain, *dry)
	}
	if *dry {
		return errors.New("-dry-run requires an S3 prefix")
	}
	return uploadOne(ctx, path, *base, *service, *format, *id, *plain)
}

func uploadOne(ctx context.Context, path, base, service, format, id string, plain bool) error {
	if format == "auto" {
		bare := path
		if ext := filepath.Ext(path); ext == ".gz" || ext == ".zst" || ext == ".zstd" {
			bare = strings.TrimSuffix(path, ext)
		}
		switch filepath.Ext(bare) {
		case ".parquet":
			format = "parquet"
		case ".log", ".txt":
			format = "text"
		default:
			format = "ndjson"
		}
	}
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.User != nil || endpoint.Hostname() == "" || (endpoint.Path != "" && endpoint.Path != "/") || endpoint.Scheme != "http" && endpoint.Scheme != "https" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return errors.New("supply a valid HTTP(S) origin")
	}
	if endpoint.Scheme != "https" && !plain && !net.ParseIP(endpoint.Hostname()).IsLoopback() && endpoint.Hostname() != "localhost" {
		return errors.New("use HTTPS or explicitly set -allow-http")
	}
	media := "application/x-ndjson"
	switch format {
	case "ndjson", "parquet":
		endpoint.Path = "/ingest/ndjson"
	case "text":
		endpoint.Path = "/ingest/text"
		media = "text/plain; charset=utf-8"
	default:
		return errors.New("unknown input format")
	}
	q := url.Values{"history": {"true"}}
	if service != "" {
		q.Set("service", service)
	}
	endpoint.RawQuery = q.Encode()
	token, err := secret("WRITE_TOKEN")
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("set CAIRN_WRITE_TOKEN or CAIRN_WRITE_TOKEN_FILE")
	}
	if id == "" {
		id = path
	}
	u := uploader{endpoint: endpoint.String(), token: token, media: media, importID: digest(id + "|" + service),
		client: &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	var buf bytes.Buffer
	lines, offset := 0, 1
	flush := func() error {
		if lines == 0 {
			return nil
		}
		if err := u.send(ctx, offset, buf.Bytes()); err != nil {
			return err
		}
		offset += lines
		lines = 0
		buf.Reset()
		return nil
	}
	emit := func(raw []byte) error {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		if lines >= 500 || buf.Len()+len(raw) > 1<<20 {
			if err := flush(); err != nil {
				return err
			}
		}
		buf.Write(raw)
		buf.WriteByte('\n')
		lines++
		return nil
	}
	if format == "parquet" {
		err = streamParquet(ctx, path, emit)
	} else {
		err = streamLines(path, emit)
	}
	if err == nil {
		err = flush()
	}
	if err != nil {
		return err
	}
	if u.total.Expired > 0 {
		fmt.Fprintf(os.Stderr, "%d records are older than the retention period and were not imported\n", u.total.Expired)
	}
	return json.NewEncoder(os.Stdout).Encode(u.total)
}
