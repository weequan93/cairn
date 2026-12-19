package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A completely evicted remote object is normal. Every other active object
// needs a local file of the committed size before the service can start.
func (s *store) checkLocalFiles() error {
	for _, p := range s.files {
		if s.disk.remote != nil && p.UploadedAt > 0 {
			continue
		}
		var damaged []object
		var reason error
		for _, obj := range p.objects() {
			info, err := os.Lstat(s.path(obj.rel))
			if err == nil && !info.Mode().IsRegular() {
				return fmt.Errorf("local object is not a file: %s", obj.rel)
			}
			if err == nil && info.Size() != obj.size {
				err = fmt.Errorf("local object length differs from catalog: %s", obj.rel)
			}
			if err == nil && s.disk.remote != nil {
				// Check unpublished objects before accepting reads or uploads.
				err = verifyLocalFile(s.path(obj.rel), obj)
			}
			if err != nil {
				if s.disk.remote == nil || len(obj.hash) != 64 || !mirroredSegment.MatchString(p.segmentID()) {
					return err
				}
				damaged = append(damaged, obj)
				reason = errors.Join(reason, err)
			}
		}
		if len(damaged) != 0 {
			if err := s.rebuildPendingObjects(p, damaged); err != nil {
				return errors.Join(reason, err)
			}
		}
	}
	return nil
}

// Rebuild only missing or damaged objects still awaiting their first
// archive ACK. Never publish another manifest, touch masks or rewrite an
// acknowledged object. Different encoder versions may produce different
// bytes, in which case the original remains untouched and startup fails.
func (s *store) rebuildPendingObjects(p part, damaged []object) error {
	id := p.segmentID()
	raw, err := os.ReadFile(s.path("pending", id+".zst"))
	if err != nil {
		return err
	}
	seg, err := s.decodeWAL(raw, id)
	if err != nil {
		return err
	}
	selected := seg.Events[:0]
	for _, e := range seg.Events {
		if e.Service == p.Service && !e.Timestamp.Before(p.Start) && !e.Timestamp.After(p.End) {
			selected = append(selected, e)
		}
	}
	if len(selected) != p.Rows || len(selected) == 0 || seg.Rewriting {
		return errors.New("pending WAL does not match committed partition")
	}
	seg.Events = selected
	stage := s.path(".stage-" + id)
	defer os.RemoveAll(stage)
	if _, err = s.stage(seg); err != nil {
		return err
	}
	staged := func(obj object) string {
		return filepath.Join(stage, strings.TrimPrefix(obj.rel, "segments/"+id+"/"))
	}
	for _, obj := range damaged {
		if err = verifyLocalFile(staged(obj), obj); err != nil {
			return fmt.Errorf("reconstructed object does not match committed checksum: %w", err)
		}
	}
	for _, obj := range damaged {
		target := s.path(obj.rel)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		if err = os.Rename(staged(obj), target); err != nil {
			return err
		}
		for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
			if err = syncPath(dir); err != nil {
				return err
			}
			if dir == s.path("segments") {
				break
			}
		}
	}
	return nil
}

type verification struct {
	Files   int   `json:"partitions"`
	Rows    int64 `json:"events"`
	Local   int   `json:"local_objects"`
	Remote  int   `json:"remote_objects"`
	Bytes   int64 `json:"bytes"`
	Pending int   `json:"pending_partitions"`
}

func verifyLocalFile(file string, obj object) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyContent(f, obj)
}

// Offline. Verify authoritative copies in place. Bypass every cache on the
// remote path and stream the data, limiting memory independently of dataset size.
func (s *store) verify(ctx context.Context) (verification, error) {
	var report verification
	var status string
	if err := s.catalog.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&status); err != nil {
		return report, err
	}
	if status != "ok" {
		return report, fmt.Errorf("catalog integrity: %s", status)
	}
	var invalid bool
	if err := s.catalog.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return report, err
	}
	if invalid {
		return report, errors.New("catalog has broken foreign keys")
	}
	for _, p := range s.files {
		archived := s.disk.remote != nil && p.UploadedAt > 0
		if s.disk.remote != nil && !archived {
			report.Pending++
		}
		for _, obj := range p.objects() {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			if !archived {
				if err := verifyLocalFile(s.path(obj.rel), obj); err != nil {
					return report, err
				}
				report.Local++
			} else {
				n, err := s.disk.remote.size(ctx, obj.key)
				if err != nil {
					return report, err
				}
				if n != obj.size {
					return report, fmt.Errorf("archive size mismatch: %s", obj.key)
				}
				h := sha256.New()
				if err = readRanges(ctx, s.disk.remote, obj.key, obj.size, h); err != nil {
					return report, err
				}
				if obj.hash != "" && hex.EncodeToString(h.Sum(nil)) != obj.hash {
					return report, fmt.Errorf("archive checksum mismatch: %s", obj.key)
				}
				report.Remote++
			}
			report.Bytes += obj.size
		}
		report.Files++
		report.Rows += int64(p.Rows)
	}
	return report, nil
}
