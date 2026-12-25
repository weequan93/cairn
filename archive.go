package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Only operator configuration selects a bucket. The API never accepts an
// endpoint, an object name, credentials or a filesystem path from a query.
type archiveConfig struct {
	Type       string `json:"type"`
	Endpoint   string `json:"endpoint"`
	Bucket     string `json:"bucket"`
	Region     string `json:"region"`
	Prefix     string `json:"prefix"`
	HotMinutes int    `json:"hot_minutes"`
	CacheMB    int    `json:"cache_mb"`
	AllowHTTP  bool   `json:"allow_http,omitempty"`
	// Credentials is empty for access keys, or "role" for the temporary
	// credentials AWS gives the instance, task or pod.
	Credentials string `json:"credentials,omitempty"`
}

type archive interface {
	bind(context.Context, string, bool) error
	put(context.Context, string, io.Reader, int64) error
	get(context.Context, string, int64, int64) (io.ReadCloser, error)
	size(context.Context, string) (int64, error)
	remove(context.Context, string) error
	check(context.Context) error
	// listUnder lists what is stored below a prefix.
	listUnder(context.Context, string, func(string, minio.ObjectInfo) error) error
}

type s3Bucket struct {
	client *minio.Client
	config archiveConfig
}

func newBucket(cfg archiveConfig, access, secret, session string) (*s3Bucket, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("S3 bucket is required")
	}
	if cfg.Type == "" {
		cfg.Type = "s3"
	}
	if !slices.Contains([]string{"s3", "minio", "r2"}, cfg.Type) {
		return nil, errors.New("archive type must be s3, minio or r2")
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://s3.amazonaws.com"
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
		if cfg.Type == "r2" {
			cfg.Region = "auto"
		}
	}
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.Path != "" && endpoint.Path != "/" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, errors.New("S3 endpoint must contain only a scheme, host and optional port")
	}
	if endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !cfg.AllowHTTP && !net.ParseIP(endpoint.Hostname()).IsLoopback() && endpoint.Hostname() != "localhost") {
		return nil, errors.New("use HTTPS for object storage or explicitly enable S3 HTTP")
	}
	cfg.Prefix = strings.Trim(cfg.Prefix, "/")
	if cfg.Prefix != "" && (!filepath.IsLocal(cfg.Prefix) || path.Clean(cfg.Prefix) != cfg.Prefix || cfg.Prefix == ".") {
		return nil, errors.New("invalid S3 prefix")
	}
	if cfg.HotMinutes < 0 || cfg.CacheMB < 0 {
		return nil, errors.New("cache and hot storage sizes must be nonnegative")
	}
	creds, err := bucketCredentials(cfg, endpoint.Hostname(), access, secret, session)
	if err != nil {
		return nil, err
	}
	lookup := minio.BucketLookupAuto
	if cfg.Type != "s3" {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(endpoint.Host, &minio.Options{
		Creds: creds, Region: cfg.Region, Secure: endpoint.Scheme == "https", BucketLookup: lookup, MaxRetries: 2,
	})
	if err != nil {
		return nil, err
	}
	return &s3Bucket{client: client, config: cfg}, nil
}

func bucketCredentials(cfg archiveConfig, host, access, secret, session string) (*credentials.Credentials, error) {
	switch cfg.Credentials {
	case "":
		if access == "" || secret == "" {
			return nil, errors.New("S3 access key and secret key are required, or set the credentials to role")
		}
		return credentials.NewStaticV4(access, secret, session), nil
	case "role":
		if access != "" || secret != "" || session != "" {
			return nil, errors.New("role credentials cannot be combined with S3 access keys")
		}
		// A role's session token travels with every request, so it only goes to AWS.
		if cfg.Type != "s3" || !strings.HasSuffix(host, ".amazonaws.com") && !strings.HasSuffix(host, ".amazonaws.com.cn") {
			return nil, errors.New("role credentials require type s3 and an amazonaws.com endpoint")
		}
		return roleCredentials(""), nil
	}
	return nil, errors.New("S3 credentials must be empty or role")
}

// roleCredentials reads and renews the role's temporary keys from the source
// AWS announces to the process: web identity, container or instance metadata.
// An empty endpoint means the standard one.
func roleCredentials(endpoint string) *credentials.Credentials {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(r *http.Request) (*url.URL, error) {
		// Metadata addresses are only reachable from this host.
		if ip := net.ParseIP(r.URL.Hostname()); ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
			return nil, nil
		}
		return http.ProxyFromEnvironment(r)
	}
	return credentials.New(&credentials.IAM{Endpoint: endpoint, Client: &http.Client{Transport: transport, Timeout: 10 * time.Second}})
}

func (b *s3Bucket) key(key string) string {
	// Object names are derived from catalog values and remote listings. Keep
	// every generated name below the configured prefix even if a malformed
	// value contains an absolute path or parent-directory components.
	rel := strings.TrimPrefix(path.Clean("/"+key), "/")
	if b.config.Prefix == "" {
		return rel
	}
	return path.Join(b.config.Prefix, rel)
}
func (b *s3Bucket) check(ctx context.Context) error {
	ok, err := b.client.BucketExists(ctx, b.config.Bucket)
	if err != nil {
		return err
	}
	if !ok {
		return minio.ErrorResponse{Code: "NoSuchBucket", Message: "No such bucket"}
	}
	return nil
}
func (b *s3Bucket) put(ctx context.Context, key string, body io.Reader, size int64) error {
	info, err := b.client.PutObject(ctx, b.config.Bucket, b.key(key), body, size, minio.PutObjectOptions{ContentType: "application/octet-stream", DisableMultipart: size < 64<<20, SendContentMd5: true, NumThreads: 1})
	if err != nil {
		return err
	}
	if info.Size != size {
		return errors.New("incomplete object upload")
	}
	return nil
}
func (b *s3Bucket) get(ctx context.Context, key string, offset, n int64) (io.ReadCloser, error) {
	var opts minio.GetObjectOptions
	if err := opts.SetRange(offset, offset+n-1); err != nil {
		return nil, err
	}
	body, _, _, err := (minio.Core{Client: b.client}).GetObject(ctx, b.config.Bucket, b.key(key), opts)
	return body, err
}
func (b *s3Bucket) size(ctx context.Context, key string) (int64, error) {
	info, err := b.client.StatObject(ctx, b.config.Bucket, b.key(key), minio.StatObjectOptions{})
	return info.Size, err
}
func (b *s3Bucket) remove(ctx context.Context, key string) error {
	return b.client.RemoveObject(ctx, b.config.Bucket, b.key(key), minio.RemoveObjectOptions{})
}

func archiveProblem(err error) *problem {
	// Range reads and failed uploads may wrap the S3 response with context.
	var response minio.ErrorResponse
	var ptr *minio.ErrorResponse
	if !errors.As(err, &response) && errors.As(err, &ptr) && ptr != nil {
		response = *ptr
	}
	switch response.Code {
	case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken":
		return &problem{"ACCESS_DENIED", "Object storage denied access", "Check the bucket policy and credentials."}
	case "NoSuchBucket":
		return &problem{"NO_SUCH_BUCKET", "The configured bucket is missing", "Check the bucket name and region."}
	case "RequestTimeTooSkewed", "RequestExpired":
		return &problem{"CLOCK_SKEW", "The storage clock differs from the local clock", "Synchronize the host clock."}
	case "NoSuchKey":
		return &problem{"OBJECT_MISSING", "A catalog object is missing", "Check the bucket prefix and restore the missing object."}
	default:
		return &problem{"NETWORK", "Could not reach or verify object storage", "Check the endpoint, region, network and local storage."}
	}
}

type storage struct {
	lastBackup               atomic.Int64
	historyMu                sync.Mutex
	history                  map[string]string // period of each earlier catalog copy, nil until listed
	remote                   archive
	config                   archiveConfig
	cacheMu                  sync.Mutex
	touched                  map[string]time.Time
	downloads                [16]sync.Mutex
	uploaded                 atomic.Int64
	failures                 atomic.Uint64
	hits, misses, downloaded atomic.Uint64
	remoteOK                 atomic.Bool
}

func (s *store) configureStorage(cfg archiveConfig, remote archive) error {
	s.disk.config = cfg
	s.disk.remote = remote
	s.disk.touched = make(map[string]time.Time)
	var target string
	if err := s.setting("archive_target", &target); err != nil {
		return err
	}
	if remote == nil {
		if target != "" {
			return errors.New("this catalog belongs to object storage: supply the original bucket configuration")
		}
		s.disk.config = archiveConfig{Type: "local"}
		s.disk.remoteOK.Store(true)
		return nil
	}
	expected := strings.Join([]string{cfg.Type, cfg.Endpoint, cfg.Bucket, cfg.Prefix}, "|")
	if target != "" && target != expected {
		return errors.New("bucket location differs from catalog: restore the original archive configuration")
	}
	if err := os.MkdirAll(s.path("pending"), 0700); err != nil {
		return err
	}
	// An existing catalog must be able to reopen during a storage outage.
	// First attachment requires an exclusive namespace. Persist the nonce
	// before PUT so retries after a lost acknowledgement remain idempotent.
	var owner string
	if err := s.setting("archive_owner", &owner); err != nil {
		return err
	}
	if target == "" || owner == "" {
		if err := s.setting("pending_archive_owner", &owner); err != nil {
			return err
		}
		if owner == "" {
			owner = randomText(24)
			if err := setSetting(s.catalog, "pending_archive_owner", owner); err != nil {
				return err
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := remote.bind(ctx, owner, target != ""); err != nil {
			return fmt.Errorf("bind archive: %w", err)
		}
		if err := inTx(s.catalog, func(tx *sql.Tx) error {
			if err := setSetting(tx, "archive_owner", owner); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM settings WHERE name='pending_archive_owner'"); err != nil {
				return err
			}
			return setSetting(tx, "archive_target", expected)
		}); err != nil {
			return err
		}
	}
	var last int64
	if err := s.catalog.QueryRow("SELECT coalesce(max(uploaded_at),0) FROM files").Scan(&last); err != nil {
		return err
	}
	s.disk.uploaded.Store(last)
	return nil
}

type object struct {
	rel, key, hash string
	size           int64
}

func (p part) parquet() object {
	return object{p.Path, strings.TrimPrefix(p.Path, "segments/"+p.segmentID()+"/"), p.SHA256, p.Bytes}
}
func (p part) blob(b sidecar) object {
	rel := path.Join(p.segmentID(), b.Name)
	return object{path.Join("segments", rel), path.Join("_cairn/blobs", rel), b.SHA256, b.Bytes}
}
func (p part) objects() []object {
	result := make([]object, 0, len(p.Blobs)+1)
	for _, b := range p.Blobs {
		result = append(result, p.blob(b))
	}
	return append(result, p.parquet())
}

func (s *store) uploadPart(ctx context.Context, p part) error {
	for _, obj := range p.objects() {
		f, err := os.Open(s.path(obj.rel))
		if err != nil {
			return err
		}
		if err = verifyContent(f, obj); err == nil {
			if _, err = f.Seek(0, io.SeekStart); err == nil {
				put, cancel := context.WithTimeout(ctx, 45*time.Second+transferTime(obj.size))
				err = s.disk.remote.put(put, obj.key, f, obj.size)
				cancel()
			}
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Upload all sidecars first. A lost acknowledgement is safe to retry because
// object names derive from the persisted segment ID. Local WAL retirement
// requires every active partition in the batch to have been acknowledged.
func (s *store) uploadPending(ctx context.Context, limit int) error {
	if s.disk.remote == nil {
		return nil
	}
	if err := s.finishReplacement(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	lost := s.lostFiles()
	var queue []part
	for _, f := range s.files {
		if f.UploadedAt == 0 && !(lost[f.Path] && s.paused(f.Path)) {
			queue = append(queue, f)
			if len(queue) == limit {
				break
			}
		}
	}
	s.mu.RUnlock()
	started := time.Now()
	for _, p := range queue {
		if limit > 0 && s.yield(started) {
			return nil // the rest follows in the next round
		}
		err := s.uploadPart(ctx, p)
		if err != nil && ctx.Err() == nil {
			repaired, damage := s.repairPending(p)
			if damage != nil {
				// Not the bucket's fault, so the other files can go on.
				s.setAside([]part{p}, damage, true)
				continue
			}
			if repaired {
				err = s.uploadPart(ctx, p)
			}
		}
		if err != nil {
			s.disk.failures.Add(1)
			s.disk.remoteOK.Store(false)
			return err
		}
		s.resolved(p.Path)
		now := time.Now().UnixMilli()
		s.mu.Lock()
		_, err = s.catalog.Exec("UPDATE files SET uploaded_at=? WHERE path=? AND tenant_id=? AND retired_at=0", now, p.Path, tenantOrDefault(p.Tenant))
		if err == nil {
			for i := range s.files {
				if s.files[i].Path == p.Path {
					s.files[i].UploadedAt = now
					break
				}
			}
			s.disk.uploaded.Store(now)
			s.disk.remoteOK.Store(true)
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return s.cleanPending()
}

// repairPending checks a file that could not be uploaded, and restores what the
// kept WAL can still produce. An error means that it cannot be uploaded from here.
func (s *store) repairPending(p part) (repaired bool, err error) {
	var damaged []object
	var reason error
	for _, obj := range p.objects() {
		if err := verifyLocalFile(s.path(obj.rel), obj); err != nil {
			damaged = append(damaged, obj)
			reason = errors.Join(reason, err)
		}
	}
	if len(damaged) == 0 {
		return false, nil
	}
	if !mirroredSegment.MatchString(p.segmentID()) {
		return false, reason
	}
	if err := s.rebuildPendingObjects(p, damaged); err != nil {
		return false, errors.Join(reason, err)
	}
	return true, nil
}

func (s *store) cleanPending() error {
	entries, err := os.ReadDir(s.path("pending"))
	if err != nil {
		return err
	}
	s.mu.RLock()
	outstanding := map[string]bool{}
	for _, p := range s.files {
		if p.UploadedAt == 0 {
			outstanding[p.segmentID()] = true
		}
	}
	s.mu.RUnlock()
	rows, err := s.catalog.Query("SELECT DISTINCT segment FROM files WHERE retired_at>0")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seg string
		if err = rows.Scan(&seg); err != nil {
			return err
		}
		outstanding[seg] = true
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, d := range entries {
		id, ok := strings.CutSuffix(d.Name(), ".zst")
		if !ok || outstanding[id] {
			continue
		}
		if err = s.retirePending(id); err != nil {
			return err
		}
	}
	return nil
}

const rangeSize int64 = 4 << 20

func readRanges(ctx context.Context, bucket archive, key string, size int64, out io.Writer) error {
	return readRangesAt(ctx, bucket, key, 0, size, out)
}

func readRangesAt(ctx context.Context, bucket archive, key string, offset, size int64, out io.Writer) error {
	for start := int64(0); start < size; start += rangeSize {
		n := min(rangeSize, size-start)
		r, err := bucket.get(ctx, key, start+offset, n)
		if err != nil {
			return err
		}
		written, err := io.Copy(out, io.LimitReader(r, n+1))
		closeErr := r.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if written != n {
			return fmt.Errorf("expected %d bytes, received %d", n, written)
		}
	}
	return nil
}

// A cache entry becomes readable only after every range and checksum agree.
func (s *store) ensureObject(ctx context.Context, obj object, uploaded bool) error {
	return s.ensureRange(ctx, obj, uploaded, 0, false)
}

func (s *store) ensureRange(ctx context.Context, obj object, uploaded bool, offset int64, refresh bool) error {
	if s.disk.remote == nil {
		return nil
	}
	stripe := &s.disk.downloads[sha256.Sum256([]byte(obj.rel))[0]%16]
	stripe.Lock()
	defer stripe.Unlock()
	full := s.path(obj.rel)
	s.disk.cacheMu.Lock()
	s.disk.touched[obj.rel] = time.Now()
	s.disk.cacheMu.Unlock()
	info, err := os.Stat(full)
	if !refresh && err == nil && info.Size() == obj.size {
		s.disk.hits.Add(1)
		return nil
	}
	if !uploaded {
		return errors.New("missing hot file before upload")
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	s.disk.misses.Add(1)
	if err = os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		return err
	}
	// Keep scratch files at a single level so crash cleanup need not
	// traverse every service, hour and row group in the local cache.
	tmp, err := os.CreateTemp(s.path("segments"), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	err = readRangesAt(ctx, s.disk.remote, obj.key, offset, obj.size, io.MultiWriter(tmp, hash))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if obj.hash != "" && obj.hash != hex.EncodeToString(hash.Sum(nil)) {
		return errors.New("archive checksum mismatch")
	}
	s.disk.downloaded.Add(uint64(obj.size))
	return os.Rename(tmp.Name(), full)
}

func (s *store) evictCold(now time.Time) error {
	if s.disk.remote == nil || !s.pins.TryLock() {
		return nil
	}
	defer s.pins.Unlock()
	s.mu.RLock()
	files := slices.Clone(s.files)
	s.mu.RUnlock()
	cutoff := now.Add(-time.Duration(s.disk.config.HotMinutes) * time.Minute)
	type cached struct {
		obj  object
		last time.Time
	}
	var cold []cached
	var size int64
	s.disk.cacheMu.Lock()
	defer s.disk.cacheMu.Unlock()
	for _, p := range files {
		if p.UploadedAt == 0 || p.End.After(cutoff) {
			continue
		}
		for _, obj := range p.localObjects() {
			if _, err := os.Stat(s.path(obj.rel)); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			last, ok := s.disk.touched[obj.rel]
			if !ok {
				last = time.UnixMilli(p.UploadedAt)
			}
			cold = append(cold, cached{obj, last})
			size += obj.size
		}
	}
	slices.SortFunc(cold, func(a, b cached) int { return a.last.Compare(b.last) })
	for _, c := range cold {
		if size <= int64(s.disk.config.CacheMB)<<20 {
			break
		}
		if err := os.Remove(s.path(c.obj.rel)); err != nil && !os.IsNotExist(err) {
			return err
		}
		delete(s.disk.touched, c.obj.rel)
		size -= c.obj.size
	}
	return nil
}

// Resolve a reference exclusively within files in the authorized snapshot.
func (s *store) ensureSidecar(ctx context.Context, files []part, ref string) error {
	id, name, ok := strings.Cut(ref, "/")
	if !ok || name == "" || filepath.Base(name) != name {
		return errors.New("invalid sidecar reference")
	}
	for _, p := range files {
		if p.segmentID() != id {
			continue
		}
		for _, blob := range p.Blobs {
			if blob.Name == name {
				return s.ensureObject(ctx, p.blob(blob), p.UploadedAt != 0)
			}
		}
		// v0 files did not carry a list of sidecars. They can be read locally.
		if p.SHA256 == "" {
			return nil
		}
	}
	return errors.New("unregistered sidecar")
}

const ownerKey = "_cairn/owner"

var errArchiveInUse = errors.New("archive prefix already belongs to a catalog: restore its snapshot in a fresh directory or use a different prefix")

func objectMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist) || minio.ToErrorResponse(err).Code == "NoSuchKey"
}

// A conditional create also protects the interval before the first snapshot.
// Older, already-bound catalogs can upgrade their own prefix. Never claim a
// pre-existing snapshot on behalf of an empty or unrelated local catalog.
func (b *s3Bucket) bind(ctx context.Context, owner string, upgrade bool) error {
	if !upgrade {
		if _, err := b.size(ctx, snapshotKey); err == nil {
			return errArchiveInUse
		} else if !objectMissing(err) {
			return err
		}
	}
	options := minio.PutObjectOptions{DisableMultipart: true, ContentType: "text/plain", SendContentMd5: true}
	options.SetMatchETagExcept("*")
	if _, err := b.client.PutObject(ctx, b.config.Bucket, b.key(ownerKey), strings.NewReader(owner), int64(len(owner)), options); err != nil {
		switch minio.ToErrorResponse(err).Code {
		case "PreconditionFailed", "ConditionalRequestConflict":
		default:
			return err
		}
	}
	n, err := b.size(ctx, ownerKey)
	if err != nil {
		return err
	}
	if n != int64(len(owner)) {
		return errArchiveInUse
	}
	var got strings.Builder
	if err = readRanges(ctx, b, ownerKey, n, &got); err != nil {
		return err
	}
	if got.String() != owner {
		return errArchiveInUse
	}
	return nil
}

func verifyContent(r io.Reader, obj object) error {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return err
	}
	if n != obj.size || obj.hash != "" && hex.EncodeToString(h.Sum(nil)) != obj.hash {
		return fmt.Errorf("object size or checksum mismatch: %s", obj.rel)
	}
	return nil
}
