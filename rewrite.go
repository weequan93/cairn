package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxRewriteBytes = 16 << 20
const maxRewriteRows = 65536

func (s *store) fullBody(ctx context.Context, files []part, ref, id string) (map[string]string, error) {
	if strings.Contains(ref, "#") {
		return s.packedBody(ctx, files, ref, id)
	}
	// A catalog upgraded from v4 may still reference individual JSON files.
	if !filepath.IsLocal(ref) || filepath.Base(ref) != digest(id)+".json.zst" {
		return nil, errors.New("invalid payload reference")
	}
	if err := s.ensureSidecar(ctx, files, ref); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(s.path("segments", ref))
	if err != nil {
		return nil, err
	}
	data, err := s.decoder.DecodeAll(raw, nil)
	if err != nil {
		return nil, err
	}
	var body map[string]string
	if err = json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	return body, nil
}

// Internal readers use a trusted projection and never execute user SQL.
// Only one partition is decoded at a time and hidden records are skipped
// before fetching a sidecar. The maintenance lock pins these input files.
func (s *store) eachEvent(ctx context.Context, p part, includePayload bool, visit func(event) error) error {
	return s.walkEvents(ctx, p, includePayload, false, visit)
}
func (s *store) walkEvents(ctx context.Context, p part, includePayload, newestFirst bool, visit func(event) error) error {
	// Limit DuckDB result materialization to a single group even on an
	// offline full rewrite of a large archive.
	if len(p.Groups) > 0 {
		selected := p.selected
		if len(selected) == 0 {
			selected = make([]int, len(p.Groups))
			for i := range selected {
				selected[i] = i
			}
			if err := s.ensureObject(ctx, p.parquet(), p.UploadedAt != 0); err != nil {
				return err
			}
			if includePayload {
				if err := s.prefetchPacks(ctx, []part{p}, nil); err != nil {
					return err
				}
			}
		}
		for i := range selected {
			g := i
			if newestFirst {
				g = len(selected) - 1 - i
			}
			p.selected = selected[g : g+1]
			if err := s.walkGroup(ctx, p, includePayload, newestFirst, visit); err != nil {
				return err
			}
		}
		return nil
	}
	return s.walkGroup(ctx, p, includePayload, newestFirst, visit)
}

func (s *store) walkGroup(ctx context.Context, p part, includePayload, newestFirst bool, visit func(event) error) error {
	s.mu.RLock()
	ids := s.hidden[p.Path]
	s.mu.RUnlock()
	hidden := make(map[string]bool, len(ids))
	for _, id := range ids {
		hidden[id] = true
	}
	if p.Rows > 0 && len(hidden) == p.Rows {
		return nil
	}
	if includePayload && len(p.selected) == 0 {
		if err := s.prefetchPacks(ctx, []part{p}, nil); err != nil {
			return err
		}
	}
	path := s.path(p.Path)
	if len(p.selected) > 0 {
		var err error
		path, err = s.assemble(ctx, p, nil)
		if err != nil {
			return err
		}
		defer os.Remove(path)
	} else if err := s.ensureObject(ctx, p.parquet(), p.UploadedAt != 0); err != nil {
		return err
	}
	identity := quote(batchReference(p.segmentID()))
	if p.RecordRefs {
		identity = "record_ref"
	}
	query := `SELECT log_id,timestamp,service,level,trace_id,message,attributes,blob_ref,` + identity + `
 FROM read_parquet(?,hive_partitioning=false)`
	if newestFirst {
		query += " ORDER BY timestamp DESC,log_id DESC"
	}
	rows, err := s.reader.QueryContext(ctx, query, path)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			return err
		}
		var e event
		var ref string
		if err = rows.Scan(&e.ID, &e.Timestamp, &e.Service, &e.Level, &e.Trace, &e.Message, &e.Attributes, &ref, &e.recordRef); err != nil {
			return err
		}
		if hidden[e.ID] {
			continue
		}
		if includePayload && ref != "" {
			body, err := s.fullBody(ctx, []part{p}, ref, e.ID)
			if err != nil {
				return err
			}
			e.Message = body["message"]
			e.Attributes = body["attributes"]
		}
		if err = visit(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *store) rewrite(ctx context.Context, files []part) error {
	// One output file belongs to one tenant; merging across them would hand
	// one tenant's events to another.
	for _, p := range files {
		if tenantOrDefault(p.Tenant) != tenantOrDefault(files[0].Tenant) {
			return errors.New("mixed tenants in rewrite")
		}
	}
	if len(files) == 1 && (len(files[0].Groups) > 0 || files[0].RawBytes > maxRewriteBytes || files[0].Rows > maxRewriteRows) {
		return s.rewriteLarge(ctx, files, archiveGroupBytes)
	}
	var events []event
	ids := map[string]bool{}
	var size int64
	var selected []part
	for _, p := range files {
		start, previous := len(events), size
		err := s.eachEvent(ctx, p, true, func(e event) error {
			if ids[e.ID] {
				// SDK IDs can reappear after the bounded idempotency window.
				// Never coalesce distinct records onto the same payload reference.
				return errRepeatedID
			}
			ids[e.ID] = true
			size += e.rawSize()
			if size > maxRewriteBytes {
				return errors.New("rewrite exceeds memory budget")
			}
			events = append(events, e)
			return nil
		})
		if errors.Is(err, errRepeatedID) && len(files) > 1 {
			// A repeated client ID must remain in a separate file. Leave
			// just the colliding file out and merge compatible neighbours.
			for _, e := range events[start:] {
				delete(ids, e.ID)
			}
			clear(events[start:])
			events = events[:start]
			size = previous
			continue
		}
		if err != nil {
			return &fileError{p, err}
		}
		selected = append(selected, p)
	}
	if len(files) > 1 && len(selected) < 2 {
		return errRepeatedID
	}
	files = selected
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(events) == 0 {
		return s.install("", manifest{}, files)
	}
	seg := segment{ID: newID("rewrite"), Rewriting: true, Events: events, Tenant: files[0].Tenant, ReceivedAt: files[0].ReceivedAt}
	for _, p := range files {
		seg.ReceivedAt = min(seg.ReceivedAt, p.ReceivedAt)
		seg.ReceivedTo = max(seg.ReceivedTo, p.ReceivedAt, p.ReceivedTo)
	}
	m, err := s.prepare(seg)
	if err != nil {
		return err
	}
	if s.disk.remote != nil {
		return s.stageReplacement(seg.ID, m, files)
	}
	return s.install(seg.ID, m, files)
}

var errRepeatedID = errors.New("same log ID in different files")

// Bound the number and raw size of fragments in one merge so compaction
// yields to the foreground writer between partitions.
func (s *store) compact(ctx context.Context, minimum int) (bool, error) {
	if err := s.finishReplacement(ctx); err != nil {
		return false, err
	}
	if minimum < 16 {
		if merged, err := s.compactLarge(ctx, minimum); merged || err != nil {
			return merged, err
		}
	}
	s.mu.RLock()
	type candidate struct {
		files []part
		size  int64
		rows  int
	}
	groups := map[string]*candidate{}
	var order []*candidate
	for _, p := range s.files {
		if s.paused(p.Path) || p.RawBytes == 0 || p.RawBytes > maxRewriteBytes/2 || len(p.Groups) > 0 || len(s.hidden[p.Path]) != 0 || s.disk.remote != nil && p.UploadedAt == 0 && strings.HasPrefix(p.segmentID(), "rewrite_") || minimum >= 16 && (p.Rows > 4096 || strings.HasPrefix(p.segmentID(), "rewrite_")) {
			continue
		}
		key := tenantOrDefault(p.Tenant) + "\x00" + p.Service + "\x00" + p.Start.UTC().Format("2006010215")
		group := groups[key]
		if group == nil || group.size+p.RawBytes > maxRewriteBytes || group.rows+p.Rows > maxRewriteRows || len(group.files) >= 64 {
			group = &candidate{}
			groups[key] = group
			order = append(order, group)
		}
		group.size += p.RawBytes
		group.rows += p.Rows
		group.files = append(group.files, p)
	}
	s.mu.RUnlock()
	failed := 0
	for _, group := range order {
		if failed >= troubleLimit || s.waiting.Load() > 0 {
			break
		}
		if len(group.files) < max(2, minimum) {
			continue
		}
		err := s.rewriteTimed(ctx, group.files)
		if errors.Is(err, errRepeatedID) {
			continue
		}
		if err == nil {
			err = s.finishReplacement(ctx)
			return err == nil, err
		}
		if ctx.Err() != nil {
			return false, err
		}
		s.setAside(group.files, err, false)
		failed++
	}
	return false, nil
}

func (s *store) rewriteHidden(ctx context.Context, limit int) error {
	if err := s.finishReplacement(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	var parts []part
	for _, p := range s.files {
		if len(s.hidden[p.Path]) > 0 && !s.paused(p.Path) {
			parts = append(parts, p)
			if len(parts) == limit {
				break
			}
		}
	}
	s.mu.RUnlock()
	if len(parts) == 0 {
		return nil
	}
	if _, err := s.catalog.Exec("UPDATE deletions SET status='rewriting' WHERE status='hidden'"); err != nil {
		return err
	}
	started, failed := time.Now(), 0
	for i, p := range parts {
		if limit > 0 && (failed >= troubleLimit || i > 0 && s.yield(started)) {
			break
		}
		if i > 0 {
			if err := s.finishReplacement(ctx); err != nil {
				return err
			}
		}
		if err := s.rewriteTimed(ctx, []part{p}); err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.setAside([]part{p}, err, false)
			failed++
		}
	}
	return nil
}

// Retired catalog records are the durable garbage queue. This barrier drains
// readers of the previous snapshot. New readers cannot see the retired paths,
// so object deletion can proceed without blocking them on remote requests.
func (s *store) collectRetired(ctx context.Context) error {
	query := `SELECT segment,metadata FROM files f WHERE f.retired_at>0`
	if s.disk.remote != nil {
		query += ` AND NOT EXISTS(SELECT 1 FROM files x WHERE x.segment=f.replacement AND x.uploaded_at=0)
    AND NOT EXISTS(SELECT 1 FROM files x WHERE x.segment=f.segment AND x.retired_at=0 AND x.uploaded_at=0)`
	}
	rows, err := s.catalog.Query(query + " ORDER BY retired_at LIMIT 128")
	if err != nil {
		return err
	}
	defer rows.Close()
	var retired []part
	for rows.Next() {
		var seg, raw string
		if err = rows.Scan(&seg, &raw); err != nil {
			return err
		}
		var p part
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if err = validatePart(seg, p); err != nil {
			return err
		}
		retired = append(retired, p)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(retired) > 0 {
		// A failure between catalog commit and retirement of wal.zst can
		// leave a published segment in the replay slot. Keep its catalog
		// record until that slot is clear or a restart could resurrect it.
		err = func() error {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			return s.recoverWAL()
		}()
		if err != nil {
			return err
		}
		s.pins.Lock()
		s.pins.Unlock()
	}
	for _, p := range retired {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = s.removeRetired(ctx, p); err != nil {
			return err
		}
	}
	return s.finishDeletions()
}

func (s *store) removeRetired(ctx context.Context, p part) error {
	for i, obj := range p.localObjects() {
		if s.disk.remote != nil && i <= len(p.Blobs) {
			if err := s.disk.remote.remove(ctx, obj.key); err != nil {
				return err
			}
		}
		if err := os.Remove(s.path(obj.rel)); err != nil && !os.IsNotExist(err) {
			return err
		}
		s.disk.cacheMu.Lock()
		delete(s.disk.touched, obj.rel)
		s.disk.cacheMu.Unlock()
	}
	seg := p.segmentID()
	var remaining int
	if err := s.catalog.QueryRow("SELECT count(*) FROM files WHERE segment=? AND path<>?", seg, p.Path).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		// No active reader, partition or pending upload references this directory.
		if err := os.RemoveAll(s.path("segments", seg)); err != nil {
			return err
		}
	}
	if err := s.retirePending(seg); err != nil {
		return err
	}
	return inTx(s.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM deletion_files WHERE path=? AND EXISTS (SELECT 1 FROM files f WHERE f.path=deletion_files.path AND f.tenant_id=deletion_files.tenant_id)", p.Path); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM files WHERE path=? AND tenant_id=? AND retired_at>0", p.Path, tenantOrDefault(p.Tenant)); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := tx.Exec("DELETE FROM segments WHERE id=? AND tenant_id=?", seg, tenantOrDefault(p.Tenant)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) finishDeletions() error {
	return inTx(s.catalog, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id,tenant_id FROM deletions d WHERE status!='completed'
	   AND NOT EXISTS (SELECT 1 FROM deletion_files f WHERE f.deletion_id=d.id AND f.tenant_id=d.tenant_id)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		type completedDeletion struct{ id, tenant string }
		var ids []completedDeletion
		for rows.Next() {
			var item completedDeletion
			if err = rows.Scan(&item.id, &item.tenant); err != nil {
				return err
			}
			ids = append(ids, item)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		rows.Close()
		for _, item := range ids {
			if _, err = tx.Exec("UPDATE deletions SET status='completed', completed_at=? WHERE id=? AND tenant_id=?", time.Now().UnixMilli(), item.id, item.tenant); err != nil {
				return err
			}
			if err = logAction(tx, principal{TenantID: item.tenant}, "deletion_complete", item.id, "Retired objects removed"); err != nil {
				return err
			}
		}
		return nil
	})
}

var rootScratch = regexp.MustCompile(`^\.(snapshot-[A-Za-z0-9_-]{16}(-(journal|wal|shm))?|reparse-[0-9]+)$`)
var cacheScratch = regexp.MustCompile(`^\.(query-[0-9]+\.tmp|download-[0-9]+)$`)

// Called only under the exclusive directory lock. The WAL or pending copy
// can rebuild an interrupted stage. A durable PUT intent lives in segments/
// and must be preserved across a restart until the upload can be retried.
func (s *store) cleanupInterrupted() error {
	job, err := s.replacement()
	if err != nil {
		return err
	}
	for _, root := range []string{s.root, s.path("segments")} {
		changed := false
		dirs, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, d := range dirs {
			if !d.IsDir() {
				if d.Type().IsRegular() && (root == s.root && rootScratch.MatchString(d.Name()) ||
					root != s.root && cacheScratch.MatchString(d.Name())) {
					if err = os.Remove(filepath.Join(root, d.Name())); err != nil {
						return err
					}
					changed = true
				}
				continue
			}
			id := d.Name()
			if root == s.root {
				if !strings.HasPrefix(id, ".stage-") {
					continue
				}
				id = strings.TrimPrefix(id, ".stage-")
				if mirroredSegment.MatchString(id) || rewriteID(id) {
					if err = os.RemoveAll(filepath.Join(root, d.Name())); err != nil {
						return err
					}
					changed = true
				}
				continue
			}
			if !rewriteID(id) || id == job.ID {
				continue
			}
			var exists bool
			if err = s.catalog.QueryRow("SELECT EXISTS(SELECT 1 FROM segments WHERE id=?)", id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				if err = os.RemoveAll(filepath.Join(root, d.Name())); err != nil {
					return err
				}
				changed = true
			}
		}
		if changed {
			if err = syncPath(root); err != nil {
				return err
			}
		}
	}
	return nil
}

// The offline command owns the directory. Unlike the periodic worker it must
// finish the entire queue, even if one merge retires more than a tick's quota.
func (s *store) compactOffline(ctx context.Context) error {
	if err := s.rewriteHidden(ctx, 0); err != nil {
		return err
	}
	for {
		if err := s.uploadPending(ctx, 0); err != nil {
			return err
		}
		changed := false
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			ok, err := s.compact(ctx, 2)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			changed = true
		}
		// Remote rewrites become candidates for larger merges only after
		// their new objects have been uploaded.
		if !changed || s.disk.remote == nil {
			break
		}
	}
	if troubles := s.currentTroubles(); len(troubles) > 0 {
		return fmt.Errorf("%d files could not be processed: %w", len(troubles), troubles[0].err)
	}
	if s.disk.remote != nil {
		if err := s.backupRemote(ctx); err != nil {
			return err
		}
	}
	previous := -1
	for {
		var pending int
		if err := s.catalog.QueryRowContext(ctx, "SELECT count(*) FROM files WHERE retired_at>0").Scan(&pending); err != nil {
			return err
		}
		if pending == 0 {
			break
		}
		if pending == previous {
			return errors.New("cannot remove retired files with incomplete successors")
		}
		previous = pending
		if err := s.collectRetired(ctx); err != nil {
			return err
		}
	}
	if err := s.finishDeletions(); err != nil {
		return err
	}
	if _, err := s.catalog.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	if s.disk.remote != nil {
		if err := s.backupRemote(ctx); err != nil {
			return err
		}
		return s.evictCold(time.Now())
	}
	return nil
}
