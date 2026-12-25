package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"golang.org/x/sys/unix"
)

// Rebuild from the open data files when neither a catalog nor a snapshot
// survives. SQLite-only settings, identities and deletion masks cannot be
// inferred from a Parquet footer. Only operator-selected objects are admitted,
// into a fresh local directory. Never modify the source or its bucket.
var archivedName = regexp.MustCompile(`^([a-zA-Z0-9_-]+)-[0-9a-f]{16}\.parquet$`)

func (b *s3Bucket) list(ctx context.Context, visit func(string, int64, string) error) error {
	return b.listUnder(ctx, "", func(key string, item minio.ObjectInfo) error { return visit(key, item.Size, item.ETag) })
}

func (b *s3Bucket) listUnder(ctx context.Context, under string, visit func(string, minio.ObjectInfo) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	prefix := b.config.Prefix
	if prefix != "" {
		prefix += "/"
	}
	for item := range b.client.ListObjectsIter(ctx, b.config.Bucket, minio.ListObjectsOptions{Prefix: prefix + under, Recursive: true}) {
		if item.Err != nil {
			return item.Err
		}
		key, ok := strings.CutPrefix(item.Key, prefix)
		if !ok {
			return errors.New("object outside the requested prefix")
		}
		if strings.HasSuffix(key, "/") {
			continue
		}
		if !filepath.IsLocal(key) || filepath.Clean(key) != key || key == "." || strings.ContainsAny(key, "\x00\r\n") {
			return errors.New("invalid object path")
		}
		if err := visit(key, item); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func download(ctx context.Context, remote archive, key, dst string, size int64) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return errors.Join(readRanges(ctx, remote, key, size, f), f.Sync(), f.Close())
}

func recoveryPath(key string, remote bool) (string, error) {
	if !filepath.IsLocal(key) || filepath.Clean(key) != key || strings.ContainsAny(key, "*?[]\r\n\x00") || !strings.HasSuffix(key, ".parquet") {
		return "", errors.New("invalid recovery path")
	}
	if remote {
		match := archivedName.FindStringSubmatch(filepath.Base(key))
		_, rest, err := splitTenant(key)
		if err != nil || match == nil || !strings.HasPrefix(rest, "service=") {
			return "", errors.New("unexpected archive filename")
		}
		return filepath.Join("segments", match[1], key), nil
	}
	path := strings.SplitN(key, "/", 3)
	if len(path) != 3 || path[0] != "segments" {
		return "", errors.New("expected a Cairn partition path")
	}
	if _, rest, err := splitTenant(path[2]); err != nil || !strings.HasPrefix(rest, "service=") {
		return "", errors.New("expected a Cairn partition path")
	}
	return key, nil
}

func inventory(ctx context.Context, root string, b *s3Bucket, out io.Writer) error {
	if b != nil {
		return b.list(ctx, func(key string, _ int64, _ string) error {
			if _, err := recoveryPath(key, true); err != nil {
				return nil
			}
			_, err := fmt.Fprintln(out, key)
			return err
		})
	}
	return filepath.WalkDir(filepath.Join(root, "segments"), func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if !e.Type().IsRegular() || !strings.HasSuffix(path, ".parquet") {
			return nil
		}
		key, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if _, err = recoveryPath(key, false); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, key)
		return err
	})
}

// Fetch each packed object once even when it contains thousands of frames.
func (s *store) recoverBlob(p *part, name string, fetch func(string, string) error) error {
	obj := p.blob(sidecar{Name: name})
	if fetch != nil {
		if err := fetch(obj.key, obj.rel); err != nil {
			return err
		}
	}
	stat, err := os.Lstat(s.path(obj.rel))
	if err != nil {
		return err
	}
	limit := int64(2 * maxBatch)
	if strings.HasSuffix(name, packSuffix) {
		limit = maxPackedBytes
	}
	if !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > limit {
		return errors.New("invalid sidecar")
	}
	hash, err := checksum(s.path(obj.rel))
	if err != nil {
		return err
	}
	p.Blobs = append(p.Blobs, sidecar{Name: name, SHA256: hash, Bytes: stat.Size()})
	return nil
}

// Upgrade and validation callers have no on-disk recovery index. Online
// rebuild uses SQLite instead, so even a long selection has bounded memory.
func (s *store) inspectPart(ctx context.Context, rel string, fetch func(string, string) error) (part, []string, error) {
	seen := map[string]struct{}{}
	return s.inspectPartWithIDs(ctx, rel, fetch, func(hash string) error {
		if _, ok := seen[hash]; ok {
			return errors.New("repeated log ID")
		}
		seen[hash] = struct{}{}
		return nil
	})
}

func (s *store) recoveryGroups(ctx context.Context, path string) ([]int, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT row_group_id, max(row_group_num_rows), sum(total_uncompressed_size)
        FROM parquet_metadata(?) GROUP BY 1 ORDER BY 1`, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var counts []int
	var total int
	for rows.Next() {
		var id, n int
		var size int64
		if err := rows.Scan(&id, &n, &size); err != nil {
			return nil, err
		}
		if id != len(counts) || n <= 0 || n > maxRewriteRows || total+n > maxArchiveRows || size <= 0 || size > 64<<20 || id >= 1024 {
			return nil, errors.New("invalid recovery row group")
		}
		counts = append(counts, n)
		total += n
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(counts) == 0 {
		return nil, errors.New("empty recovery part")
	}
	return counts, nil
}

// Read one physical group at a time, rebuilding lookup indexes from original
// values. Validate all referenced pack frames before admitting any rows.
func (s *store) inspectPartWithIDs(ctx context.Context, rel string, fetch func(string, string) error, recordID func(string) error) (part, []string, error) {
	p := part{Path: rel}
	if parts := strings.SplitN(filepath.ToSlash(rel), "/", 3); len(parts) == 3 {
		var err error
		if p.Tenant, _, err = splitTenant(parts[2]); err != nil {
			return p, nil, err
		}
	}
	path := s.path(rel)
	info, err := os.Stat(path)
	if err != nil {
		return p, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxArchiveBytes {
		return p, nil, errors.New("invalid Parquet object size")
	}
	p.Bytes, p.ReceivedAt = info.Size(), info.ModTime().UnixMilli()
	rows, err := s.reader.QueryContext(ctx, "SELECT * FROM read_parquet(?, hive_partitioning=false) LIMIT 0", path)
	if err != nil {
		return p, nil, err
	}
	cols, err := rows.Columns()
	rows.Close()
	if err != nil {
		return p, nil, err
	}
	promoted := slices.Contains(cols, "user_id")
	p.RecordRefs = slices.Contains(cols, "record_ref")
	counts, err := s.recoveryGroups(ctx, path)
	if err != nil {
		return p, nil, err
	}
	if len(counts) > 1 && !promoted {
		return p, nil, errors.New("unsupported legacy file with multiple row groups")
	}
	if len(counts) > 1 || p.Bytes >= rangeThreshold {
		if err = s.indexBlocks(ctx, path, &p); err != nil {
			return p, nil, err
		}
	}
	var packedEnd int64
	var hashes []string
	pos := 0
	remember := func(id string) error {
		hash := idFingerprint(p.Tenant, id)
		if err := recordID(hash); err != nil {
			return err
		}
		if len(hashes) < recentLimit {
			hashes = append(hashes, hash)
		} else {
			hashes[pos] = hash
			pos = (pos + 1) % recentLimit
		}
		return nil
	}
	for i, n := range counts {
		before := packedEnd
		file := path
		if len(counts) > 1 {
			view := p
			view.Groups = make([]groupSummary, len(counts))
			view.selected = []int{i}
			if file, err = s.assemble(ctx, view, nil); err != nil {
				return p, nil, err
			}
		}
		events, err := s.recoverGroup(ctx, file, &p, n, fetch, &packedEnd, remember)
		if file != path {
			os.Remove(file)
		}
		if err != nil {
			return p, nil, err
		}
		if len(counts) == 1 {
			p.summarize(events)
			if !promoted {
				p.Users = nil
			}
		} else {
			group := part{Start: events[0].Timestamp, End: events[0].Timestamp}
			group.summarize(events)
			if err = p.addGroup(group, packedEnd-before); err != nil {
				return p, nil, err
			}
		}
		if p.RawBytes > maxArchiveRaw {
			return p, nil, errLargeArchive
		}
	}
	if packedEnd > 0 && packedEnd != p.Blobs[0].Bytes {
		return p, nil, errors.New("unreferenced payload bytes")
	}
	if pos != 0 {
		// Restore chronological order in the bounded ring of recent hashes.
		slices.Reverse(hashes[:pos])
		slices.Reverse(hashes[pos:])
		slices.Reverse(hashes)
	}
	p.SHA256, err = checksum(path)
	if err != nil {
		return p, nil, err
	}
	return p, hashes, validatePart(p.segmentID(), p)
}

func (s *store) recoverGroup(ctx context.Context, file string, p *part, count int, fetch func(string, string) error, packedEnd *int64, remember func(string) error) ([]event, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT log_id,timestamp,service,level,trace_id,message,attributes,has_payload,blob_ref FROM read_parquet(?,hive_partitioning=false)`, file)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]event, 0, count)
	var size int64
	seg := p.segmentID()
	for rows.Next() {
		var e event
		var ref string
		var has bool
		if err = rows.Scan(&e.ID, &e.Timestamp, &e.Service, &e.Level, &e.Trace, &e.Message, &e.Attributes, &has, &ref); err != nil {
			return nil, err
		}
		if p.Service == "" {
			p.Service = e.Service
			p.Start = e.Timestamp
			p.End = e.Timestamp
		}
		if e.ID == "" || e.Service == "" || e.Service != p.Service || !e.Timestamp.Truncate(time.Hour).Equal(p.Start.Truncate(time.Hour)) || has != (ref != "") {
			return nil, errors.New("invalid partition, payload flag or log ID")
		}
		if err = remember(e.ID); err != nil {
			return nil, err
		}
		if has {
			if strings.Contains(ref, "#") {
				frame, err := parseFrame(ref)
				name := digest(p.Path) + packSuffix
				if err != nil || frame.path != seg+"/"+name || frame.start != *packedEnd {
					return nil, errPayloadRef
				}
				if *packedEnd == 0 {
					if len(p.Blobs) != 0 {
						return nil, errPayloadRef
					}
					if err := s.recoverBlob(p, name, fetch); err != nil {
						return nil, err
					}
				}
				*packedEnd += frame.size
			} else {
				name := digest(e.ID) + ".json.zst"
				if ref != seg+"/"+name || *packedEnd > 0 {
					return nil, errPayloadRef
				}
				if err := s.recoverBlob(p, name, fetch); err != nil {
					return nil, err
				}
			}
			body, err := s.fullBody(ctx, []part{*p}, ref, e.ID)
			if err != nil {
				return nil, err
			}
			e.Message, e.Attributes = body["message"], body["attributes"]
		}
		size += e.rawSize()
		if size > maxRewriteBytes || len(e.Message) > maxField || len(e.Attributes) > maxField || decodeObject(e.Attributes) == nil {
			return nil, errors.New("invalid attributes or oversized recovery group")
		}
		events = append(events, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(events) != count {
		return nil, errors.New("recovered row count differs from footer")
	}
	return events, nil
}

func rebuild(ctx context.Context, c configuration, b *s3Bucket, out io.Writer) error {
	if b == nil {
		lock, err := os.OpenFile(filepath.Join(c.Data, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return errors.New("stop the source writer before rebuilding")
		}
	}
	if c.Selection == "" {
		if c.Output != "" {
			return errors.New("run rebuild without -out to list data files, review for retired files and deletion masks, then pass -files LIST -out EMPTY_DIR")
		}
		fmt.Fprintln(os.Stderr, "Recovery candidates only. Exclude retired, duplicate or masked data before using -files. Prefer a catalog snapshot.")
		return inventory(ctx, c.Data, b, out)
	}
	f, err := os.Open(c.Selection)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = freshDirectory(c.Output); err != nil {
		return err
	}
	s, err := openStore(c.Output)
	if err != nil {
		return err
	}
	defer s.close()
	marker := s.path(".incomplete-rebuild")
	if err = persist(marker, []byte("Recovery unfinished\n")); err != nil {
		return err
	}
	if err = syncPath(c.Output); err != nil {
		return err
	}
	fetch := func(key, rel string) error {
		if b == nil {
			src := filepath.Join(c.Data, rel)
			info, err := os.Lstat(src)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errors.New("recovery source must be a regular file")
			}
			real, err := filepath.EvalSymlinks(src)
			if err != nil {
				return err
			}
			root, err := filepath.EvalSymlinks(c.Data)
			if err != nil {
				return err
			}
			if real != filepath.Join(root, rel) {
				return errors.New("refusing symlink in recovery selection")
			}
			return copyFile(src, s.path(rel))
		}
		n, err := b.size(ctx, key)
		if err != nil {
			return err
		}
		limit := int64(maxArchiveBytes)
		if strings.HasSuffix(key, packSuffix) {
			limit = maxPackedBytes
		}
		if n <= 0 || n > limit {
			return errors.New("invalid recovery object size")
		}
		return download(ctx, b, key, s.path(rel), n)
	}
	scanner := bufio.NewScanner(f)
	count, files := 0, 0
	// A temporary, disk-backed unique index catches overlaps even when
	// fragments are more than one deduplication window apart.
	if _, err = s.catalog.Exec("CREATE TABLE recovery_ids(id TEXT PRIMARY KEY)"); err != nil {
		return err
	}
	for scanner.Scan() {
		key := scanner.Text()
		if key == "" {
			continue
		}
		rel, err := recoveryPath(key, b != nil)
		if err != nil {
			return err
		}
		if err = fetch(key, rel); err != nil {
			return err
		}
		var p part
		err = inTx(s.catalog, func(tx *sql.Tx) error {
			stmt, err := tx.Prepare("INSERT INTO recovery_ids(id) VALUES(?)")
			if err != nil {
				return err
			}
			defer stmt.Close()
			var keys []string
			p, keys, err = s.inspectPartWithIDs(ctx, rel, fetch, func(hash string) error {
				if _, err := stmt.ExecContext(ctx, hash); err != nil {
					return fmt.Errorf("overlapping recovery data at %s: %w", key, err)
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			// The organisation comes back without members, keys or a plan.
			if p.Tenant != "" {
				if _, err = tx.Exec("INSERT OR IGNORE INTO tenants(id,name,created_at) VALUES(?,?,?)", p.Tenant, p.Tenant, p.ReceivedAt); err != nil {
					return err
				}
				if _, err = tx.Exec("INSERT OR IGNORE INTO tenant_quotas(tenant_id,updated_at) VALUES(?,?)", p.Tenant, p.ReceivedAt); err != nil {
					return err
				}
			}
			if _, err = tx.Exec("INSERT OR IGNORE INTO segments(id,tenant_id,received_at) VALUES(?,?,?)", p.segmentID(), tenantOrDefault(p.Tenant), p.ReceivedAt); err != nil {
				return err
			}
			return insertParts(tx, p.segmentID(), manifest{ReceivedAt: p.ReceivedAt, Tenant: p.Tenant, Files: []part{p}, Keys: keys})
		})
		if err != nil {
			return err
		}
		count += p.Rows
		files++
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if count == 0 {
		return errors.New("empty recovery selection")
	}
	if _, err = s.catalog.Exec("DROP TABLE recovery_ids"); err != nil {
		return err
	}
	if err = logAction(s.catalog, principal{}, "rebuild", "files", fmt.Sprintf("%d files, %d rows", files, count)); err != nil {
		return err
	}
	if err = os.Remove(marker); err != nil {
		return err
	}
	if err = syncPath(c.Output); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Recovered %d rows in %d files. Reapply access controls, retention and deletion rules before use.\n", count, files)
	return err
}
