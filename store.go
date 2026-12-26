package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

const (
	largeField    = 4096
	maxPartitions = wideBatch // each is a file, and other writes wait for one commit
	recentLimit   = 50000
)

type segment struct {
	Keys                    []string `json:",omitempty"`
	ID, Key, Source, Tenant string
	ReceivedAt, ReceivedTo  int64
	Rewriting               bool
	Events                  []event
}

type sidecar struct {
	Name   string
	SHA256 string
	Bytes  int64
}

type part struct {
	RecordRefs                                   bool           `json:",omitempty"`
	Groups                                       []groupSummary `json:",omitempty"`
	selected                                     []int          // query-private group selection, never persisted
	IDTimePruning                                bool           `json:",omitempty"`
	Blocks                                       []columnBlock  `json:",omitempty"`
	Summary                                      fileSummary
	ReceivedAt, ReceivedTo, UploadedAt, RawBytes int64
	Rows                                         int
	SHA256                                       string
	Trigrams, Traces, Logs, Users                bloom
	Blobs                                        []sidecar
	Path, Service, Tenant                        string
	Start, End                                   time.Time
	Bytes                                        int64
}

type parserCounts struct{ Accepted, Failed int }

func tenantFromParts(files []part) string {
	if len(files) == 0 {
		return ""
	}
	return files[0].Tenant
}

type manifest struct {
	Parsers                 map[string]parserCounts `json:",omitempty"`
	ReceivedAt              int64
	Source, FirstID, Tenant string
	Count, Errors, Failed   int
	Raw, Compressed         int64
	Files                   []part
	Keys                    []string
}

type store struct {
	batches        batchBuffer
	mirror         *walMirror
	lateWindow     time.Duration
	longWrites     longWrites
	services       knownServices
	ahead          sync.Map // tenant ID -> day of the last note of times ahead
	results        resultCache
	querySlots     tenantSlots
	redact         redactor
	redactOnIngest bool
	filterMask     redactor // for the filters of an AI
	stats          counters
	disk           storage
	catalog        *sql.DB
	revision       uint64
	hidden         map[string][]string
	pins           sync.RWMutex
	maintenanceMu  sync.Mutex
	removing       sync.Map // tenant IDs with a deletion in progress
	rules          ruleCache
	root           string
	lock, audit    *os.File
	auditMu        sync.Mutex // replaces or writes audit.ndjson
	auditDays      int        // age at which audit records go; 0 keeps them
	writerLease    leaseToken
	lease          leaseStore
	writer, reader *sql.DB
	encoder        *zstd.Encoder
	decoder        *zstd.Decoder
	writeMu        sync.Mutex
	mu             sync.RWMutex
	files          []part
	recent         recentArrivals // guarded by writeMu
	troubleMu      sync.Mutex
	troubles       map[string]*fileTrouble // by path
	rounds         roundState
	waiting        atomic.Int32 // changes that wait for maintenanceMu
	queries        chan struct{}
	quotaLocks     sync.Map // tenant ID -> *sync.Mutex
	unbilled       unbilled
}

func (s *store) lockQuota(tenant string) func() {
	if tenant == "" {
		return func() {}
	}
	value, _ := s.quotaLocks.LoadOrStore(tenant, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *store) lockQueryQuota(tenant string) func() {
	if tenant == "" {
		return func() {}
	}
	q, err := s.quotaFor(tenant)
	if err != nil || q.QueriesMonthly == 0 {
		return func() {}
	}
	return s.lockQuota(tenant)
}

func openStore(dir string) (*store, error) { return openUsing(dir, archiveConfig{}, nil) }
func openUsing(dir string, cfg archiveConfig, remote archive) (*store, error) {
	return openWithMirror(dir, cfg, remote, "")
}
func openWithMirror(dir string, cfg archiveConfig, remote archive, mirror string) (*store, error) {
	return openWithLease(dir, cfg, remote, mirror, "")
}
func openWithLease(dir string, cfg archiveConfig, remote archive, mirror, leasePath string) (*store, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(root, "*?[]") {
		return nil, errors.New("data path cannot contain glob characters")
	}
	s := &store{root: root, lateWindow: time.Hour, longWrites: longWrites{turn: make(chan struct{}, 1)}, queries: make(chan struct{}, 2)}
	if leasePath != "" {
		s.lease = fileLeaseStore{path: leasePath}
	}
	if err := s.setRedactor(nil); err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			s.close()
		}
	}()
	if err = os.MkdirAll(s.path("segments"), 0700); err != nil {
		return nil, err
	}
	s.lock, err = os.OpenFile(s.path(".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(s.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	s.audit, err = os.OpenFile(s.path("audit.ndjson"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	s.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	s.decoder, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, err
	}
	s.writer, err = sql.Open("duckdb", "?threads=1&memory_limit=128MB&max_temp_directory_size=0B")
	if err != nil {
		return nil, err
	}
	s.writer.SetMaxOpenConns(1)
	if err = s.writer.Ping(); err != nil {
		return nil, err
	}
	// Separate in-memory engine. Only Cairn's published data directory is readable.
	s.reader, err = sql.Open("duckdb", "?threads=1&memory_limit=256MB&max_temp_directory_size=0B")
	if err != nil {
		return nil, err
	}
	s.reader.SetMaxOpenConns(cap(s.queries))
	_, err = s.reader.Exec("SET TimeZone='UTC'; SET allowed_directories=[" + quote(s.path("segments")+"/") + "]; SET enable_external_access=false; SET lock_configuration=true")
	if err != nil {
		return nil, err
	}
	conn, err := s.reader.Conn(context.Background())
	if err != nil {
		return nil, err
	}
	err = s.registerMask(conn)
	conn.Close()
	if err != nil {
		return nil, err
	}
	if _, err = os.Stat(s.path(".incomplete-rebuild")); !os.IsNotExist(err) {
		return nil, errors.New("incomplete recovery directory: start over in a fresh location")
	}
	if err = s.openCatalog(); err != nil {
		return nil, fmt.Errorf("open catalog: %w", err)
	}
	if err = s.acquireWriterLease(); err != nil {
		return nil, fmt.Errorf("acquire writer lease: %w", err)
	}
	if err = s.configureStorage(cfg, remote); err != nil {
		return nil, err
	}
	if err = s.attachMirror(mirror); err != nil {
		return nil, fmt.Errorf("open WAL mirror: %w", err)
	}
	if err = s.cleanupInterrupted(); err != nil {
		return nil, err
	}
	if err = s.recoverWAL(); err != nil {
		return nil, fmt.Errorf("recover WAL: %w", err)
	}
	if err = s.checkLocalFiles(); err != nil {
		return nil, fmt.Errorf("committed data unavailable, check storage or restore backup: %w", err)
	}
	ready = true
	return s, nil
}

func (s *store) acquireWriterLease() error {
	// The data-directory flock was acquired before opening the catalog. A
	// takeover here therefore means the previous local process has exited and
	// released its lock. A future distributed lease backend must provide the
	// equivalent ownership proof before enabling the same recovery behavior.
	if s.lease == nil {
		s.lease = sqliteLeaseStore{db: s.catalog, allowActive: true}
	}
	token, err := s.lease.Acquire()
	s.writerLease = token
	return err
}

func (s *store) assertWriterLease() error {
	return s.lease.Heartbeat(s.writerLease)
}

func (s *store) close() {
	if s.writerLease.Owner != "" && s.catalog != nil {
		_ = s.lease.Release(s.writerLease)
	}
	if s.mirror != nil {
		s.mirror.lock.Close()
	}
	if s.catalog != nil {
		s.catalog.Close()
	}
	if s.writer != nil {
		s.writer.Close()
	}
	if s.reader != nil {
		s.reader.Close()
	}
	if s.encoder != nil {
		s.encoder.Close()
	}
	if s.decoder != nil {
		s.decoder.Close()
	}
	if s.audit != nil {
		s.audit.Close()
	}
	if s.lock != nil {
		s.lock.Close()
	}
}

func (s *store) path(parts ...string) string { return filepath.Join(s.root, filepath.Join(parts...)) }
func quote(x string) string                  { return "'" + strings.ReplaceAll(x, "'", "''") + "'" }
func digest(x string) string                 { return fmt.Sprintf("%x", sha256.Sum256([]byte(x))) }

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func persist(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(body); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (s *store) register(m manifest) {
	s.files = append(s.files, m.Files...)
	s.rememberArrivals(m.Tenant, m.Keys)
}

// One outstanding WAL segment. Publication is a single directory rename,
// including every hour partition, sidecar and the deduplication keys.
func (s *store) saveWAL(seg segment) error {
	raw, err := json.Marshal(seg)
	if err != nil {
		return err
	}
	tmp := s.path("wal.tmp")
	compressed := s.encoder.EncodeAll(raw, nil)
	if err = persist(tmp, compressed); err != nil {
		return err
	}
	if err = os.Rename(tmp, s.path("wal.zst")); err != nil {
		return err
	}
	if err = syncPath(s.root); err != nil {
		return err
	}
	return s.duplicateWAL(seg.ID, compressed)
}

func (s *store) recoverWAL() error {
	raw, err := s.walBytes()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	seg, err := s.decodeWAL(raw, "")
	if err != nil {
		return err
	}
	if err = s.duplicateWAL(seg.ID, raw); err != nil {
		return err
	}
	return s.publish(seg)
}

// Files of every tenant but the default one carry the tenant in their path, so
// that a rebuild without a catalog can still tell whose they are.
func tenantPartition(tenant string, e event) string {
	if tenantOrDefault(tenant) == "tenant_default" {
		return partition(e)
	}
	dir := "tenant=" + url.QueryEscape(tenant)
	if len(dir) > 240 {
		dir = "tenant64=" + base64.RawURLEncoding.EncodeToString([]byte(tenant))
	}
	return filepath.Join(dir, partition(e))
}

// splitTenant separates the tenant directory, if any, from the rest of a path
// inside a segment.
func splitTenant(key string) (tenant, rest string, err error) {
	first, tail, _ := strings.Cut(key, "/")
	if value, ok := strings.CutPrefix(first, "tenant="); ok {
		tenant, err = url.QueryUnescape(value)
	} else if value, ok := strings.CutPrefix(first, "tenant64="); ok {
		var raw []byte
		raw, err = base64.RawURLEncoding.DecodeString(value)
		tenant = string(raw)
	} else {
		return "", key, nil
	}
	if err == nil && !validName(tenant, 100) {
		err = errors.New("invalid tenant in path")
	}
	return tenant, tail, err
}

func partition(e event) string {
	service := url.QueryEscape(e.Service)
	// Leave space for the Hive prefix on filesystems with a 255-byte limit.
	if len(service) > 240 {
		service = "sha256-" + digest(e.Service)
	}
	return "service=" + service + e.Timestamp.Format("/year=2006/month=01/day=02/hour=15")
}

var errPartitions = errors.New("too many service/hour partitions in one request")

func (s *store) publish(seg segment) error {
	var installed bool
	if err := s.catalog.QueryRow("SELECT EXISTS(SELECT 1 FROM segments WHERE id=?)", seg.ID).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		m, err := s.prepare(seg)
		if err != nil {
			return err
		}
		if err = s.install(seg.ID, m, nil); err != nil {
			return err
		}
	}
	if err := s.clearHead(seg.ID); err != nil {
		return err
	}
	if s.disk.remote != nil {
		if err := os.Rename(s.path("wal.zst"), s.path("pending", seg.ID+".zst")); err != nil {
			return err
		}
		if err := syncPath(s.path("pending")); err != nil {
			return err
		}
	} else if err := os.Remove(s.path("wal.zst")); err != nil {
		return err
	}
	return syncPath(s.root)
}

// Retry the same segment after a crash between directory rename and catalog commit.
func (s *store) prepare(seg segment) (manifest, error) {
	dest := s.path("segments", seg.ID)
	raw, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	if err == nil {
		var m manifest
		if err = json.Unmarshal(raw, &m); err != nil {
			return m, err
		}
		return m, syncPath(s.path("segments"))
	}
	if !os.IsNotExist(err) {
		return manifest{}, err
	}
	m, err := s.stage(seg)
	if err != nil {
		return m, err
	}
	if err = os.Rename(s.path(".stage-"+seg.ID), dest); err != nil {
		return m, err
	}
	return m, syncPath(s.path("segments"))
}

func (s *store) stage(seg segment) (manifest, error) {
	m := manifest{ReceivedAt: seg.ReceivedAt, Source: seg.Source, Tenant: seg.Tenant}
	if m.ReceivedAt == 0 {
		m.ReceivedAt = time.Now().UnixMilli()
	}
	if !seg.Rewriting {
		m.FirstID = seg.Events[0].ID
	}
	tmp := s.path(".stage-" + seg.ID)
	if err := os.RemoveAll(tmp); err != nil {
		return m, err
	}
	groups := map[string][]event{}
	if seg.Key != "" {
		m.Keys = append(m.Keys, seg.Key)
	}
	m.Keys = append(m.Keys, seg.Keys...)
	for _, e := range seg.Events {
		dir := tenantPartition(seg.Tenant, e)
		groups[dir] = append(groups[dir], e)
		if !seg.Rewriting {
			// An ID made here is new by construction. Only what a client may
			// send again takes a place in the window.
			if !strings.HasPrefix(e.ID, seg.ID+"-") {
				m.Keys = append(m.Keys, idFingerprint(seg.Tenant, e.ID))
			}
			m.Count++
			// Errors that an import brings from the past are not happening now.
			old := e.Timestamp.UnixMilli() < m.ReceivedAt-s.lateWindow.Milliseconds() && strings.Contains(e.Attributes, `"historical_import":true`)
			if (e.Level == "ERROR" || e.Level == "FATAL") && !old {
				m.Errors++
			}
			if e.ParseError {
				m.Failed++
			}
			if e.ParserID != "" {
				if m.Parsers == nil {
					m.Parsers = map[string]parserCounts{}
				}
				stat := m.Parsers[e.ParserID]
				stat.Accepted++
				if e.ParseError {
					stat.Failed++
				}
				m.Parsers[e.ParserID] = stat
			}
		}
	}
	for dir, events := range groups {
		if err := os.MkdirAll(filepath.Join(tmp, dir), 0700); err != nil {
			return m, err
		}
		// Avoid filename collisions for case-distinct services on macOS.
		rel := filepath.Join(dir, seg.ID+"-"+digest(events[0].Service)[:16]+".parquet")
		file := filepath.Join(tmp, rel)
		p := part{Path: filepath.Join("segments", seg.ID, rel), Service: events[0].Service, Tenant: seg.Tenant, Start: events[0].Timestamp, End: events[0].Timestamp}
		p.ReceivedAt = m.ReceivedAt
		p.ReceivedTo = max(seg.ReceivedTo, p.ReceivedAt)
		p.summarize(events)
		if err := s.copyGroup(file, events, &p); err != nil {
			return m, err
		}
		if err := syncPath(file); err != nil {
			return m, err
		}
		info, err := os.Stat(file)
		if err != nil {
			return m, err
		}
		p.Bytes = info.Size()
		p.SHA256, err = checksum(file)
		if err != nil {
			return m, err
		}
		if err = s.describeLayout(context.Background(), file, &p); err != nil {
			return m, err
		}
		m.Raw += p.RawBytes
		m.Compressed += p.totalBytes()
		m.Files = append(m.Files, p)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	if err = persist(filepath.Join(tmp, "manifest.json"), data); err != nil {
		return m, err
	}
	err = filepath.WalkDir(tmp, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return syncPath(path)
		}
		return nil
	})
	return m, err
}

const columnDefs = `log_id VARCHAR, timestamp TIMESTAMP, service VARCHAR, level VARCHAR,
 trace_id VARCHAR, message VARCHAR, msg_preview VARCHAR, attributes VARCHAR, has_payload BOOLEAN, user_id VARCHAR, record_ref VARCHAR`

// A log ID is unique inside one committed batch, but can reappear after
// the retry window. An opaque batch reference makes (log_id, record_ref)
// stable across rewrites, including identical event times.
func batchReference(segmentID string) string { return digest(segmentID)[:24] }
func validRecordRef(ref string) bool {
	if len(ref) != 24 {
		return false
	}
	for _, ch := range ref {
		if (ch < 'a' || ch > 'f') && (ch < '0' || ch > '9') {
			return false
		}
	}
	return true
}

func nullableUserID(id *string) any {
	if id == nil {
		return nil
	}
	return *id
}

func (s *store) copyGroup(path string, events []event, p *part) error {
	var payloads payloadWriter
	err := s.copyRows(context.Background(), path, events, p, &payloads)
	return errors.Join(err, payloads.finish(p))
}

func (s *store) copyRows(ctx context.Context, path string, events []event, p *part, payloads *payloadWriter) error {
	p.RecordRefs = true
	refID := batchReference(p.segmentID())
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Repeated DELETE/append cycles retain earlier row groups in DuckDB.
	// Give each partition an independent lifetime, including failed writes.
	if _, err = conn.ExecContext(ctx, "CREATE OR REPLACE TABLE incoming ("+columnDefs+", blob_ref VARCHAR)"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "DROP TABLE IF EXISTS incoming")
	// Sort the in-memory event slice once. A single-threaded table COPY
	// preserves append order without materializing a second sorted row set.
	slices.SortFunc(events, func(x, y event) int {
		if c := x.Timestamp.Compare(y.Timestamp); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	err = conn.Raw(func(c any) (err error) {
		a, err := duckdb.NewAppenderFromConn(c.(driver.Conn), "", "incoming")
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, a.Close()) }()
		for _, e := range events {
			ref := ""
			// Short messages already fit the preview. Store them only once.
			var teaser any
			if len(e.Message) > 1024 {
				teaser = preview(e.Message, 1024)
			}
			if len(e.Message) > largeField || len(e.Attributes) > largeField {
				ref, err = payloads.append(s, p, e)
				if err != nil {
					return err
				}
				if len(e.Message) > largeField {
					e.Message = preview(e.Message, 1024)
				}
				if len(e.Attributes) > largeField {
					e.Attributes = payloadAttributes
				}
			}
			if e.recordRef == "" {
				e.recordRef = refID
			}
			if err = a.AppendRow(e.ID, e.Timestamp, e.Service, e.Level, e.Trace, e.Message, teaser, e.Attributes, ref != "", nullableUserID(e.userID), e.recordRef, ref); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// DuckDB infers REQUIRED for direct table columns when no NULL is
	// observed. A long-message-only fragment must be schema compatible
	// with one containing short messages, likewise for promoted user IDs.
	// V2 delta encodings are particularly effective on ordered event
	// timestamps. Keep the default Zstd level to bound foreground CPU.
	_, err = conn.ExecContext(ctx, `COPY (SELECT * REPLACE (
       CASE WHEN msg_preview IS NULL THEN NULL ELSE msg_preview END AS msg_preview,
       CASE WHEN user_id IS NULL THEN NULL ELSE user_id END AS user_id,
       CASE WHEN record_ref IS NULL THEN NULL ELSE record_ref END AS record_ref
    ) FROM incoming) TO `+quote(path)+" (FORMAT PARQUET, PARQUET_VERSION V2, COMPRESSION ZSTD, ROW_GROUP_SIZE 262144, BLOOM_FILTER_FALSE_POSITIVE_RATIO 0.01)")
	return err
}

func (s *store) auditInvalid(actor principal, caller, tool, status string) error {
	return s.auditQuery(actor, map[string]any{"ts": time.Now().UTC(), "actor": actor.ID, "source_ip": actor.IP, "caller": caller, "tool": tool, "status": status, "scanned_bytes": 0, "took_ms": 0})
}

func (s *store) recordUsage(tenant, metric string, quantity int64, source string) error {
	if tenant == "" || quantity == 0 {
		return nil
	}
	occurred := time.Now().UTC().UnixMilli()
	for i := int64(0); i < 1000; i++ {
		result, err := s.catalog.Exec(`INSERT INTO usage_events(id,tenant_id,occurred_at,metric,quantity,source)
VALUES(?,?,?,?,?,?) ON CONFLICT(tenant_id,occurred_at,metric,source) DO NOTHING`,
			newID("usage"), tenant, occurred+i, metric, quantity, source)
		if err != nil {
			return err
		}
		if rows, _ := result.RowsAffected(); rows == 1 {
			return nil
		}
	}
	return fmt.Errorf("unable to allocate immutable usage event timestamp")
}

func (s *store) auditQuery(actor principal, entry map[string]any) error {
	// A copied token or email in a filter must not survive in either
	// copy of the request (SQL and nested tool input) or either audit sink.
	if statement, ok := entry["sql"].(string); ok {
		entry["sql"] = s.redact.auditSQL(statement, entry["caller"] == "console")
	}
	if input, ok := entry["input"]; ok {
		params := decodeObject(asText(input))
		if sql, ok := params["sql"].(string); ok {
			params["sql"] = s.redact.auditSQL(sql, entry["caller"] == "console")
		}
		entry["input"] = s.redact.clean(params)
	}
	// The file is shared, so each line says whose it is: see removeAudit.
	entry["tenant_id"] = tenantOrDefault(actor.TenantID)
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	action := "ai_query"
	if entry["caller"] == "console" {
		action = "console_query"
	} else if actor.Type == "human_read" {
		action = "human_query"
	}
	if err = logAction(s.catalog, actor, action, fmt.Sprint(entry["tool"]), string(data)); err != nil {
		return err
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	_, err = s.audit.Write(append(data, '\n'))
	if err != nil {
		slog.Error("audit write failed", "error", err)
		return err
	}
	return s.audit.Sync()
}
