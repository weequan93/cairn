package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"

	"github.com/minio/minio-go/v7"
)

// adoption takes data files that are newer than a restored catalog into it.
// Most hold the same logs as files the catalog knew, merged since then, so
// without them a restore would lose those logs.
type adoption struct {
	db      *sql.DB
	remote  archive
	present map[string]minio.ObjectInfo
	scratch *store // reads files; its own catalog is thrown away
	failed  error  // the bucket could not be read: nothing wrong with the file
}

type adoptedFile struct {
	key     string
	p       part
	keys    []string
	old     bool // known to the restored catalog
	records map[[16]byte]bool
}

// adoptObjects adds the files named by keys. It prints those that it cannot
// use, and returns how many files and rows were added and how many printed.
func adoptObjects(ctx context.Context, db *sql.DB, dir string, b archive, present map[string]minio.ObjectInfo, keys []string, out io.Writer) (files, rows, left int, err error) {
	if len(keys) == 0 {
		return 0, 0, 0, nil
	}
	temporary, err := os.MkdirTemp(dir, ".adopt-")
	if err != nil {
		return 0, 0, 0, err
	}
	defer os.RemoveAll(temporary)
	scratch, err := openStore(temporary)
	if err != nil {
		return 0, 0, 0, err
	}
	defer scratch.close()
	a := &adoption{db: db, remote: b, present: present, scratch: scratch}

	known, err := a.knownFiles(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	// A merge stays within one service and hour, which is one folder. Folders
	// are taken oldest first, so that the newest log IDs are remembered.
	folders := map[string][]string{}
	for _, key := range keys {
		folders[path.Dir(key)] = append(folders[path.Dir(key)], key)
	}
	newest := map[string]int64{}
	for folder, names := range folders {
		for _, key := range names {
			newest[folder] = max(newest[folder], present[key].LastModified.UnixMilli())
		}
	}
	order := make([]string, 0, len(folders))
	for folder := range folders {
		order = append(order, folder)
	}
	slices.SortFunc(order, func(x, y string) int {
		return cmp.Or(cmp.Compare(newest[x], newest[y]), cmp.Compare(x, y))
	})
	for i, folder := range order {
		if i > 0 && i%100 == 0 {
			fmt.Fprintf(os.Stderr, "Read the newer files of %d of %d service hours.\n", i, len(order))
		}
		n, added, refused, err := a.folder(ctx, folders[folder], known[folder])
		if err != nil {
			return files, rows, left, err
		}
		files, rows, left = files+n, rows+added, left+len(refused)
		for _, key := range refused {
			if _, err := fmt.Fprintln(out, key); err != nil {
				return files, rows, left, err
			}
		}
	}
	return files, rows, left, nil
}

// knownFiles are the files the restored catalog lists, by folder.
func (a *adoption) knownFiles(ctx context.Context) (map[string][]part, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT metadata FROM files WHERE retired_at=0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[string][]part{}
	for rows.Next() {
		var raw string
		var p part
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		folder := path.Dir(p.parquet().key)
		known[folder] = append(known[folder], p)
	}
	return known, rows.Err()
}

func (a *adoption) fetch(ctx context.Context, key, rel string) error {
	item, ok := a.present[key]
	if !ok {
		return errors.New("a part of this file is missing")
	}
	err := download(ctx, a.remote, key, a.scratch.path(rel), item.Size)
	if err != nil && !objectMissing(err) {
		a.failed = err
	}
	return err
}

// folder adds the newer files of one service hour.
func (a *adoption) folder(ctx context.Context, keys []string, known []part) (files, rows int, refused []string, err error) {
	var all []*adoptedFile
	defer func() {
		for _, f := range all {
			os.RemoveAll(a.scratch.path("segments", f.p.segmentID()))
		}
	}()
	// Reading back takes the whole file, so files are only compared where
	// several could hold the same logs.
	compare := len(keys)+len(known) > 1
	slices.Sort(keys)
	for _, key := range keys {
		f := &adoptedFile{key: key}
		all = append(all, f)
		if err := a.inspect(ctx, f, compare); err != nil {
			if err := cmp.Or(ctx.Err(), a.failed); err != nil {
				return 0, 0, nil, fmt.Errorf("%s: %w", key, err)
			}
			fmt.Fprintf(os.Stderr, "Left out %s: %v\n", key, err)
			refused = append(refused, key)
			f.p.Rows = 0
		}
	}
	for _, p := range known {
		f := &adoptedFile{key: p.parquet().key, p: p, old: true}
		all = append(all, f)
		for _, obj := range p.objects() {
			if err := a.fetch(ctx, obj.key, obj.rel); err != nil {
				return 0, 0, nil, fmt.Errorf("%s: %w", obj.key, err)
			}
		}
		if err := a.read(ctx, f); err != nil {
			return 0, 0, nil, fmt.Errorf("%s: %w", f.key, err)
		}
	}
	var replaced []*adoptedFile
	for _, f := range all {
		if f.p.Rows > 0 && slices.ContainsFunc(all, func(by *adoptedFile) bool { return f.heldBy(by, replaced) }) {
			replaced = append(replaced, f)
		}
	}
	err = inTx(a.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(recentSchema); err != nil { // the copy may be older
			return err
		}
		for _, f := range all {
			gone := slices.Contains(replaced, f)
			switch {
			case f.old && gone:
				if err := forgetFile(tx, f.p.Path); err != nil {
					return err
				}
			case !f.old && !gone && f.p.Rows > 0:
				if _, err := tx.Exec("INSERT OR IGNORE INTO segments(id,tenant_id,received_at) VALUES(?,?,?)", f.p.segmentID(), tenantOrDefault(f.p.Tenant), f.p.ReceivedAt); err != nil {
					return err
				}
				if err := insertParts(tx, f.p.segmentID(), manifest{ReceivedAt: f.p.ReceivedAt, Tenant: f.p.Tenant, Files: []part{f.p}, Keys: f.keys}); err != nil {
					return err
				}
				files++
				rows += f.p.Rows
			}
		}
		return nil
	})
	return files, rows, refused, err
}

// inspect describes a file from its content, as a rebuild does.
func (a *adoption) inspect(ctx context.Context, f *adoptedFile, compare bool) error {
	rel, err := recoveryPath(f.key, true)
	if err != nil {
		return err
	}
	f.p.Path = rel
	tenant, _, err := splitTenant(f.key)
	if err != nil {
		return err
	}
	var exists bool
	if err := a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tenants WHERE id=? AND status<>'closed')", tenantOrDefault(tenant)).Scan(&exists); err != nil {
		a.failed = err
		return err
	}
	if !exists {
		return errors.New("its organisation is not in this catalog")
	}
	if err := a.fetch(ctx, f.key, rel); err != nil {
		return err
	}
	// One file can hold an ID twice when a client used it again.
	p, keys, err := a.scratch.inspectPartWithIDs(ctx, rel, func(key, rel string) error { return a.fetch(ctx, key, rel) }, func(string) error { return nil })
	if err != nil {
		return err
	}
	stored := a.present[f.key].LastModified.UnixMilli()
	p.ReceivedAt, p.UploadedAt = stored, stored
	f.p, f.keys = p, keys
	if compare {
		return a.read(ctx, f)
	}
	return nil
}

// read remembers which logs a file holds, without those already deleted.
func (a *adoption) read(ctx context.Context, f *adoptedFile) error {
	hidden := map[string]bool{}
	if f.old {
		rows, err := a.db.QueryContext(ctx, "SELECT j.value FROM deletion_files d, json_each(d.hidden_ids) j WHERE d.path=?", f.p.Path)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			hidden[id] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	local := f.p
	local.UploadedAt = 0 // it is here
	f.records = make(map[[16]byte]bool, f.p.Rows)
	return a.scratch.eachEvent(ctx, local, true, func(e event) error {
		if !hidden[e.ID] {
			sum := sha256.Sum256(fmt.Appendf(nil, "%q%d%q%q%q%q", e.ID, e.Timestamp.UnixMicro(), e.Level, e.Trace, e.Message, e.Attributes))
			f.records[[16]byte(sum[:])] = true
		}
		return nil
	})
}

// heldBy reports whether every log of f is also in another file that stays, so
// that f was merged into it. Files that only overlap both stay: showing a log
// twice is better than losing one.
func (f *adoptedFile) heldBy(by *adoptedFile, replaced []*adoptedFile) bool {
	if by == f || by.old || by.p.Rows == 0 || len(by.records) < len(f.records) || slices.Contains(replaced, by) {
		return false
	}
	for record := range f.records {
		if !by.records[record] {
			return false
		}
	}
	return true
}

func forgetFile(tx *sql.Tx, path string) error {
	for _, statement := range []string{"DELETE FROM deletion_files WHERE path=?", "DELETE FROM files WHERE path=?"} {
		if _, err := tx.Exec(statement, path); err != nil {
			return err
		}
	}
	return nil
}
