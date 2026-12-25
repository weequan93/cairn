package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// The newest catalog snapshot replaces the one before, damage and mistakes
// included. So the first snapshot of every hour and of every day is also kept
// under a name that comes round again: the last 24 hours and 14 days. Nothing
// has to be deleted, and a closed organisation is gone from all of them well
// within the 30 days it is promised.
const (
	historyPrefix = "_cairn/catalog-history/"
	historyDays   = 14
)

var historyName = regexp.MustCompile(`^(hour-([01][0-9]|2[0-3])|day-(0[0-9]|1[0-3]))$`)

func historyKey(name string) string { return historyPrefix + name + ".sqlite" }

// historySlots are the two copies a moment belongs to, each with its period.
func historySlots(now time.Time) map[string]string {
	now = now.UTC()
	return map[string]string{
		historyKey("hour-" + now.Format("15")):                            now.Format("2006010215"),
		historyKey(fmt.Sprintf("day-%02d", now.Unix()/86400%historyDays)): now.Format("20060102"),
	}
}

// keepHistory stores a snapshot in the slots still open. The newest snapshot is
// already safe, so a failure here only waits for the next one.
func (s *store) keepHistory(ctx context.Context, f io.ReadSeeker, size int64, now time.Time) {
	s.disk.historyMu.Lock()
	defer s.disk.historyMu.Unlock()
	if s.disk.history == nil {
		// After a restart the first copy of the hour and the day still stand.
		found := map[string]string{}
		err := s.disk.remote.listUnder(ctx, historyPrefix, func(key string, item minio.ObjectInfo) error {
			if period := historySlots(item.LastModified)[key]; period != "" {
				found[key] = period
			}
			return nil
		})
		if err != nil {
			slog.Warn("earlier catalog copies not listed", "error", err)
			return
		}
		s.disk.history = found
	}
	for key, period := range historySlots(now) {
		if s.disk.history[key] == period {
			continue
		}
		_, err := f.Seek(0, io.SeekStart)
		if err == nil {
			err = s.disk.remote.put(ctx, key, f, size)
		}
		if err != nil {
			slog.Warn("catalog copy not kept", "copy", key, "error", err)
			continue
		}
		s.disk.history[key] = period
	}
}

// listCopies prints what restore -copy can use, newest first.
func listCopies(ctx context.Context, b archive, out io.Writer) error {
	if b == nil {
		return errors.New("restore requires the configured object bucket")
	}
	type copied struct {
		name string
		at   time.Time
		size int64
	}
	var all []copied
	err := b.listUnder(ctx, historyPrefix, func(key string, item minio.ObjectInfo) error {
		name := strings.TrimSuffix(strings.TrimPrefix(key, historyPrefix), ".sqlite")
		if historyName.MatchString(name) && key == historyKey(name) {
			all = append(all, copied{name, item.LastModified, item.Size})
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(all, func(x, y copied) int { return y.at.Compare(x.at) })
	for _, c := range all {
		if _, err := fmt.Fprintf(out, "%-8s  %s  %d bytes\n", c.name, c.at.UTC().Format(time.RFC3339), c.size); err != nil {
			return err
		}
	}
	if len(all) == 0 {
		_, err = fmt.Fprintln(out, "No earlier copies.")
	}
	return err
}

// matchObjects fits an earlier catalog to the bucket as it is now. Files merged
// or deleted since then are gone, so the catalog must not name them. Files
// written since then are added; the names of any that cannot be go to out.
func matchObjects(ctx context.Context, path string, b archive, out io.Writer) error {
	present := map[string]minio.ObjectInfo{}
	if err := b.listUnder(ctx, "", func(key string, item minio.ObjectInfo) error {
		present[key] = item
		return nil
	}); err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, "SELECT path,segment,metadata,retired_at FROM files")
	if err != nil {
		return err
	}
	defer rows.Close()
	known := map[string]bool{}
	var missing []string
	kept, lost := 0, 0
	for rows.Next() {
		var name, segment, raw string
		var retired int64
		var p part
		if err := rows.Scan(&name, &segment, &raw, &retired); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if err := validatePart(segment, p); err != nil {
			return err
		}
		whole := true
		for _, obj := range p.objects() {
			known[obj.key] = true
			item, ok := present[obj.key]
			whole = whole && ok && item.Size == obj.size
		}
		if retired != 0 {
			continue
		}
		if whole {
			kept++
		} else {
			missing = append(missing, name)
			lost += p.Rows
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if err := inTx(db, func(tx *sql.Tx) error {
		for _, name := range missing {
			if err := forgetFile(tx, name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var newer []string
	for key := range present {
		if _, err := recoveryPath(key, true); err == nil && !known[key] {
			newer = append(newer, key)
		}
	}
	added, found, left, err := adoptObjects(ctx, db, filepath.Dir(path), b, present, newer, out)
	if err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Restored an earlier catalog: kept %d data files, left out %d that no longer exist (%d rows), added %d newer ones (%d rows).\n", kept, len(missing), lost, added, found)
	if left > 0 {
		fmt.Fprintf(os.Stderr, "%d newer files could not be added and are listed.\n", left)
	}
	fmt.Fprintln(os.Stderr, "Everyone has to sign in again. Repeat what was done since this copy: log deletions, organisation closures, revoked keys, removed members and banned accounts.")
	return nil
}
