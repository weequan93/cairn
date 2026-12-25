package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const snapshotKey = "_cairn/catalog.sqlite"

// VACUUM INTO captures SQLite WAL state in one self-contained file. Exclude
// unacknowledged remote references, since a restore may run on an empty host.
func (s *store) catalogSnapshot(ctx context.Context, file string, remote, catchUp bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var lost []part
	if remote {
		var staging bool
		if err := s.catalog.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM settings WHERE name='pending_rewrite')").Scan(&staging); err != nil {
			return err
		}
		if staging {
			return errUploadsPending
		}
		// New writes may have arrived while uploadPending was running.
		// Give a small tail a bounded opportunity to drain under writeMu,
		// otherwise retry on the next tick. No partial snapshot is published.
		if catchUp {
			var tail int
			if err := s.catalog.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM files WHERE retired_at=0 AND uploaded_at=0 LIMIT 17)").Scan(&tail); err != nil {
				return err
			}
			if tail > 0 && tail <= 16 {
				short, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
				err := s.uploadPending(short, 16)
				cancel()
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					return err
				}
			}
		}
		s.mu.RLock()
		known := s.lostFiles()
		for _, p := range s.files {
			if p.UploadedAt != 0 {
				continue
			}
			if !known[p.Path] {
				s.mu.RUnlock()
				return errUploadsPending
			}
			lost = append(lost, p)
		}
		s.mu.RUnlock()
	}
	if err := privateCatalog(file, true); err != nil {
		return err
	}
	if _, err := s.catalog.ExecContext(ctx, "VACUUM INTO ?", file); err != nil {
		os.Remove(file)
		return err
	}
	if err := errors.Join(finishSnapshot(ctx, file, lost, time.Now()), syncPath(file)); err != nil {
		os.Remove(file)
		return err
	}
	return nil
}

// snapshotTaken is the setting that only a copy of the catalog has: when it was
// taken, in milliseconds. See findSubscriptions.
const snapshotTaken = "snapshot_taken"

// finishSnapshot dates a snapshot and removes files that exist nowhere any
// more. The catalog in use still lists them, so that their loss stays visible.
func finishSnapshot(ctx context.Context, file string, lost []part, now time.Time) error {
	u := url.URL{Scheme: "file", Path: file}
	db, err := sql.Open("sqlite3", u.String()+"?_journal_mode=DELETE")
	if err != nil {
		return err
	}
	defer db.Close()
	for _, p := range lost {
		for _, table := range []string{"deletion_files", "files"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM "+table+" WHERE path=? AND tenant_id=?", p.Path, tenantOrDefault(p.Tenant)); err != nil {
				return err
			}
		}
	}
	if err := setSetting(db, snapshotTaken, now.UnixMilli()); err != nil {
		return err
	}
	return db.Close()
}

var errUploadsPending = errors.New("uploads pending")

func (s *store) backupRemote(ctx context.Context) error { return s.saveRemoteSnapshot(ctx, false) }

func (s *store) saveRemoteSnapshot(ctx context.Context, catchUp bool) error {
	if s.disk.remote == nil {
		return errors.New("object storage is disabled")
	}
	file := s.path(".snapshot-" + randomText(12))
	if err := s.catalogSnapshot(ctx, file, true, catchUp); err != nil {
		return err
	}
	defer os.Remove(file)
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Three copies at most, see keepHistory.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second+3*transferTime(info.Size()))
	defer cancel()
	if err = s.disk.remote.put(ctx, snapshotKey, f, info.Size()); err != nil {
		return err
	}
	now := time.Now()
	s.disk.lastBackup.Store(now.UnixMilli())
	s.keepHistory(ctx, f, info.Size(), now)
	return nil
}

// New targets only. No restore operation may replace a running catalog.
func freshDirectory(dir string) error {
	if dir == "" {
		return errors.New("specify a destination directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("destination must be an empty directory")
	}
	return nil
}

func restoreCatalog(ctx context.Context, dir string, b archive) error {
	return restoreCopy(ctx, dir, b, "", io.Discard)
}

// restoreCopy restores the newest snapshot, or the earlier copy of that name.
func restoreCopy(ctx context.Context, dir string, b archive, name string, out io.Writer) error {
	key := snapshotKey
	if name != "" {
		if !historyName.MatchString(name) {
			return errors.New("choose a copy that restore -list shows")
		}
		key = historyKey(name)
	}
	if b == nil {
		return errors.New("restore requires the configured object bucket")
	}
	if err := freshDirectory(dir); err != nil {
		return err
	}
	n, err := b.size(ctx, key)
	if err != nil {
		return err
	}
	if n < 512 {
		return errors.New("invalid catalog object")
	}
	tmp, err := os.CreateTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = readRanges(ctx, b, key, n, tmp)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: tmp.Name()}
	if !filepath.IsAbs(tmp.Name()) {
		u.Path, err = filepath.Abs(tmp.Name())
		if err != nil {
			return err
		}
	}
	db, err := sql.Open("sqlite3", u.String()+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	var status string
	if err = db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&status); err != nil {
		return err
	}
	if status != "ok" {
		return fmt.Errorf("catalog integrity check: %s", status)
	}
	var pending int
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM files WHERE retired_at=0 AND uploaded_at=0").Scan(&pending); err != nil {
		return err
	}
	if pending > 0 {
		return errUploadsPending
	}
	for _, table := range []string{"tenant_memberships", "tenant_quotas", "billing_prices", "billing_price_versions", "segments", "files", "traffic", "parser_traffic", "sources", "api_keys", "key_usage", "parsers", "parser_versions", "deletions", "deletion_files", "audit_log", "usage_events", "usage_months", "alert_rules", "alert_events", "alert_deliveries", "closures", "notices"} {
		var orphaned int
		query := fmt.Sprintf("SELECT count(*) FROM %s x LEFT JOIN tenants t ON t.id=x.tenant_id WHERE x.tenant_id='' OR t.id IS NULL", table)
		if err = db.QueryRowContext(ctx, query).Scan(&orphaned); err != nil {
			return fmt.Errorf("tenant integrity check for %s: %w", table, err)
		}
		if orphaned != 0 {
			return fmt.Errorf("tenant integrity check for %s found %d orphaned rows", table, orphaned)
		}
	}
	if err = db.Close(); err != nil {
		return err
	}
	if name != "" {
		if err = matchObjects(ctx, tmp.Name(), b, out); err != nil {
			return err
		}
	}
	if err = os.Link(tmp.Name(), filepath.Join(dir, "catalog.sqlite")); err != nil {
		return err
	}
	// A snapshot must not carry the source writer's live lease into the
	// restored directory. The restored process acquires a fresh epoch after it
	// obtains the directory lock.
	if reset, resetErr := sql.Open("sqlite3", filepath.Join(dir, "catalog.sqlite")); resetErr == nil {
		_, resetErr = reset.ExecContext(ctx, "UPDATE writer_leases SET owner='',acquired_at=0,heartbeat_at=0 WHERE id=1")
		if resetErr == nil {
			// Someone who has signed out since must not be signed in again.
			_, resetErr = reset.ExecContext(ctx, "DELETE FROM console_sessions")
			if resetErr != nil && strings.Contains(resetErr.Error(), "no such table") {
				resetErr = nil // from before sessions were stored
			}
		}
		if resetErr == nil {
			// Copies made before they were dated.
			_, resetErr = reset.ExecContext(ctx, "INSERT OR IGNORE INTO settings(name,value) VALUES(?,'0')", snapshotTaken)
		}
		closeErr := reset.Close()
		if resetErr != nil {
			return resetErr
		}
		if closeErr != nil {
			return closeErr
		}
	} else {
		return resetErr
	}
	return syncPath(dir)
}

func copyFile(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	input, err := os.Open(src)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	return errors.Join(err, output.Sync(), output.Close())
}

// Offline local backup includes only committed visible objects. Run with the
// exclusive writer lock. Keep the incomplete marker until the catalog is synced.
func (s *store) backupLocal(ctx context.Context, dest string) error {
	if s.disk.remote != nil {
		return errors.New("use a bucket snapshot for remote stores")
	}
	if err := freshDirectory(dest); err != nil {
		return err
	}
	marker := filepath.Join(dest, ".catalog-v1")
	if err := persist(marker, []byte("Cairn v1\n")); err != nil {
		return err
	}
	for _, p := range s.files {
		for _, obj := range p.objects() {
			if err := ctx.Err(); err != nil {
				return err
			}
			copyPath := filepath.Join(dest, obj.rel)
			if err := copyFile(s.path(obj.rel), copyPath); err != nil {
				return err
			}
			if err := verifyLocalFile(copyPath, obj); err != nil {
				return err
			}
		}
	}
	file := filepath.Join(dest, ".catalog.tmp")
	if err := s.catalogSnapshot(ctx, file, false, false); err != nil {
		return err
	}
	if err := os.Rename(file, filepath.Join(dest, "catalog.sqlite")); err != nil {
		return err
	}
	return syncPath(dest)
}
