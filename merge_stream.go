package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The archive object target is independent of the memory budget for a
// single DuckDB write. Small, low-volume hours never need this second pass.
const (
	targetArchiveBytes = 128 << 20
	maxArchiveBytes    = 256 << 20
	maxArchiveRaw      = 512 << 20
	maxArchiveRows     = 2_000_000
	archiveGroupBytes  = 8 << 20
)

var errLargeArchive = errors.New("combined archive exceeds bounds")

// Streaming in event time order is sufficient for adjacent segments.
// Overlapping windows (e.g. repeated backfills) use a private disk sort.
// The sort contains only already-durable records and is never recovered.
func (s *store) orderedEvents(ctx context.Context, files []part, stage string, visit func(event) error) error {
	ordered := slices.Clone(files)
	slices.SortFunc(ordered, func(a, b part) int { return a.Start.Compare(b.Start) })
	var overlap bool
	var count int
	for i, p := range ordered {
		count += p.Rows
		if i > 0 && !ordered[i-1].End.Before(p.Start) {
			overlap = true
		}
	}
	if count > maxArchiveRows {
		return errLargeArchive
	}
	read := func(emit func(event) error) error {
		// A hash collision aborts the merge. It never drops a row.
		var seen map[[16]byte]struct{}
		if len(ordered) > 1 {
			seen = make(map[[16]byte]struct{}, count)
		}
		for _, p := range ordered {
			if err := s.eachEvent(ctx, p, true, func(e event) error {
				if seen != nil {
					sum := sha256.Sum256([]byte(e.ID))
					key := [16]byte(sum[:16])
					if _, exists := seen[key]; exists {
						return errRepeatedID
					}
					seen[key] = struct{}{}
				}
				return emit(e)
			}); err != nil {
				return &fileError{p, err}
			}
		}
		return nil
	}
	if !overlap {
		return read(visit)
	}
	file := filepath.Join(stage, "order.sqlite")
	u := url.URL{Scheme: "file", Path: file, RawQuery: "_journal_mode=OFF&_synchronous=OFF&_cache_size=-8192"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return err
	}
	defer os.Remove(file)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `CREATE TABLE ordered (
	  ts INTEGER NOT NULL, id TEXT NOT NULL, service TEXT, level TEXT, trace TEXT, message TEXT, attrs TEXT, record_ref TEXT,
	  PRIMARY KEY(ts,id)
	) WITHOUT ROWID`)
	if err != nil {
		return err
	}
	err = inTx(db, func(tx *sql.Tx) error {
		q, err := tx.PrepareContext(ctx, "INSERT INTO ordered VALUES(?,?,?,?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer q.Close()
		return read(func(e event) error {
			_, err := q.Exec(e.Timestamp.UnixMicro(), e.ID, e.Service, e.Level, e.Trace, e.Message, e.Attributes, e.recordRef)
			return err
		})
	})
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT ts,id,service,level,trace,message,attrs,record_ref FROM ordered ORDER BY ts,id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e event
		var ts int64
		if err = rows.Scan(&ts, &e.ID, &e.Service, &e.Level, &e.Trace, &e.Message, &e.Attributes, &e.recordRef); err != nil {
			return err
		}
		e.Timestamp = time.UnixMicro(ts).UTC()
		if err = visit(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (p *part) addGroup(g part, payload int64) error {
	if p.Rows == 0 {
		p.Start = g.Start
		p.IDTimePruning = true
		p.Summary = fileSummary{Levels: map[string]int{}, Keys: map[string]int{}, Bindings: newBloom(128)}
	} else if g.Start.Before(p.End) {
		return errors.New("out-of-order Parquet group")
	}
	p.Groups = append(p.Groups, groupSummary{
		Summary: g.Summary,
		Start:   g.Start, End: g.End, Rows: g.Rows, RawBytes: g.RawBytes, PayloadBytes: payload,
		Logs: g.Logs, Users: g.Users, Trigrams: g.Trigrams, Traces: g.Traces,
	})
	p.End = g.End
	p.Rows += g.Rows
	p.RawBytes += g.RawBytes
	p.IDTimePruning = p.IDTimePruning && g.IDTimePruning
	for i, b := range g.Summary.Bindings {
		p.Summary.Bindings[i] |= b
	}
	for k, v := range g.Summary.Levels {
		p.Summary.Levels[k] += v
	}
	for k, v := range g.Summary.Keys {
		if len(p.Summary.Keys) < 256 || p.Summary.Keys[k] > 0 {
			p.Summary.Keys[k] += v
		}
	}
	return nil
}

// Write at most one bounded slice at a time. The same stream of independent
// payload frames is shared by all groups and still supports point range reads.
func (s *store) writeGroups(ctx context.Context, files []part, dir, path string, p *part, groupLimit int64) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w := groupWriter{out: f}
	var blobs payloadWriter
	defer func() {
		err = errors.Join(err, blobs.finish(p), f.Sync(), f.Close())
	}()
	var rows []event
	var size int64
	fragment := filepath.Join(dir, "group.parquet")
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		start := blobs.pos
		g := part{Start: rows[0].Timestamp, End: rows[0].Timestamp, ReceivedAt: p.ReceivedAt, ReceivedTo: p.ReceivedTo}
		g.summarize(rows)
		if err := s.copyRows(ctx, fragment, rows, p, &blobs); err != nil {
			return err
		}
		if err := w.add(fragment, len(rows)); err != nil {
			return err
		}
		if err := p.addGroup(g, blobs.pos-start); err != nil {
			return err
		}
		clear(rows)
		rows = rows[:0]
		size = 0
		return os.Remove(fragment)
	}
	err = s.orderedEvents(ctx, files, dir, func(e event) error {
		if len(rows) > 0 && (size+e.rawSize() > groupLimit || len(rows) >= maxRewriteRows) {
			if err := flush(); err != nil {
				return err
			}
		}
		rows = append(rows, e)
		size += e.rawSize()
		if size+p.RawBytes > maxArchiveRaw {
			return errLargeArchive
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = flush(); err != nil {
		return err
	}
	if w.metadata == nil {
		return nil
	}
	return writeFooter(ctx, f, w.metadata)
}

func (s *store) rewriteLarge(ctx context.Context, files []part, groupLimit int64) error {
	id := newID("rewrite")
	stage := s.path(".stage-" + id)
	p := part{Service: files[0].Service, Tenant: files[0].Tenant, ReceivedAt: files[0].ReceivedAt}
	for _, input := range files {
		if tenantOrDefault(input.Tenant) != tenantOrDefault(p.Tenant) || input.Service != p.Service || !input.Start.Truncate(time.Hour).Equal(files[0].Start.Truncate(time.Hour)) {
			return errors.New("mixed partition in archive merge")
		}
		p.ReceivedAt = min(p.ReceivedAt, input.ReceivedAt)
		p.ReceivedTo = max(p.ReceivedTo, input.ReceivedAt, input.ReceivedTo)
	}
	rel := filepath.Join(tenantPartition(p.Tenant, event{Service: p.Service, Timestamp: files[0].Start}), id+"-"+digest(p.Service)[:16]+".parquet")
	p.Path = filepath.Join("segments", id, rel)
	path := filepath.Join(stage, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := s.writeGroups(ctx, files, stage, path, &p, groupLimit); err != nil {
		return err
	}
	if p.Rows == 0 {
		return s.install("", manifest{}, files)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	p.Bytes = info.Size()
	if p.Bytes > maxArchiveBytes || p.totalBytes()-p.Bytes > maxPackedBytes {
		return errLargeArchive
	}
	if p.SHA256, err = checksum(path); err != nil {
		return err
	}
	if err = s.describeLayout(ctx, path, &p); err != nil {
		return err
	}
	if err = validatePart(id, p); err != nil {
		return err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if err = syncPath(dir); err != nil {
			return err
		}
		if dir == stage {
			break
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	m := manifest{ReceivedAt: p.ReceivedAt, Tenant: tenantFromParts(files), Raw: p.RawBytes, Compressed: p.totalBytes(), Files: []part{p}}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err = os.Rename(stage, s.path("segments", id)); err != nil {
		return err
	}
	if err = syncPath(s.path("segments")); err != nil {
		return err
	}
	if s.disk.remote != nil {
		return s.stageReplacement(id, m, files)
	}
	return s.install(id, m, files)
}

// A client can reuse an ID outside the deduplication window. On this
// uncommon path read just the IDs to select a non-overlapping subset.
// Never keep a partial input file or drop an event. The ordinary merge
// still checks the entire selected stream before publication.
func (s *store) compatibleParts(ctx context.Context, files []part) ([]part, error) {
	owners := make(map[[16]byte]int)
	skipped := make([]bool, len(files))
	var selected []part
	for i, file := range files {
		sc := scan{files: []part{file}, paths: []string{s.path(file.Path)}}
		sc.project(map[string]bool{"log_id": true}, false)
		err := func() error {
			c, done, issue := s.beginRead(ctx, sc)
			if issue != nil {
				return queryError(issue)
			}
			defer done()
			src, args := sc.source()
			rows, err := c.QueryContext(ctx, src+"SELECT log_id FROM logs", args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				h := sha256.Sum256([]byte(id))
				key := [16]byte(h[:16])
				if prev, ok := owners[key]; ok && !skipped[prev] {
					skipped[i] = true
					return nil
				}
				owners[key] = i
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
		if !skipped[i] {
			selected = append(selected, file)
		}
	}
	return selected, nil
}

func (s *store) mergeLarge(ctx context.Context, files []part) error {
	ctx, cancel := context.WithTimeout(ctx, workTime(files...))
	defer cancel()
	err := s.rewriteLarge(ctx, files, archiveGroupBytes)
	if errors.Is(err, errRepeatedID) && len(files) > 2 {
		subset, readErr := s.compatibleParts(ctx, files)
		if readErr != nil {
			return readErr
		}
		if len(subset) >= 2 && len(subset) < len(files) {
			err = s.rewriteLarge(ctx, subset, archiveGroupBytes)
		}
	}
	return err
}

// Consolidate closed hours on the slower maintenance pass. The burst
// pass remains cheap and never starts a disk sort. Respect both the
// compressed target and upper bounds on rows and decoded data.
func (s *store) compactLarge(ctx context.Context, minimum int) (bool, error) {
	type candidate struct {
		files       []part
		raw, stored int64
		rows        int
		large       bool
	}
	current := map[string]*candidate{}
	var batches []*candidate
	now := time.Now().UTC().Truncate(time.Hour)
	s.mu.RLock()
	for _, p := range s.files {
		if p.RawBytes <= 0 || p.RawBytes >= maxArchiveRaw || p.totalBytes() >= targetArchiveBytes ||
			p.Rows >= maxArchiveRows || s.paused(p.Path) || len(s.hidden[p.Path]) != 0 || (minimum > 2 && !p.Start.Before(now)) {
			continue
		}
		key := tenantOrDefault(p.Tenant) + "\x00" + p.Service + "\x00" + p.Start.UTC().Format("2006010215")
		group := current[key]
		if group == nil || len(group.files) >= 64 || p.Rows+group.rows > maxArchiveRows ||
			group.raw+p.RawBytes > maxArchiveRaw || group.stored >= targetArchiveBytes ||
			group.stored+p.totalBytes() > maxArchiveBytes {
			group = &candidate{}
			batches = append(batches, group)
			current[key] = group
		}
		group.files = append(group.files, p)
		group.raw += p.RawBytes
		group.stored += p.totalBytes()
		group.rows += p.Rows
		group.large = group.large || len(p.Groups) > 0 || p.RawBytes > maxRewriteBytes/2 || group.raw > maxRewriteBytes || group.rows > maxRewriteRows
	}
	s.mu.RUnlock()
	failed := 0
	for _, group := range batches {
		if failed >= troubleLimit || s.waiting.Load() > 0 {
			break
		}
		if !group.large || len(group.files) < 2 || (len(group.files) < minimum && group.stored < targetArchiveBytes) {
			continue
		}
		err := s.guard("merge", func() error { return s.mergeLarge(ctx, group.files) })
		if errors.Is(err, errRepeatedID) || errors.Is(err, errLargeArchive) {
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
