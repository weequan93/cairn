package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The single maintenance writer can have one unpublished replacement. Its
// intent is durable before the first PUT. Old parts stay active and the
// intent is removed in the same transaction that publishes the new files.
type pendingRewrite struct {
	ID     string
	Inputs map[string]string // input path -> checksum of its deletion mask
	Output manifest
}

func rewriteID(id string) bool {
	return strings.HasPrefix(id, "rewrite_") && len(id) == len("rewrite_")+16 && safeIdentifier.MatchString(id)
}

func maskDigest(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	return digest(asText(ordered))
}

func (s *store) stageReplacement(id string, m manifest, files []part) error {
	job := pendingRewrite{ID: id, Output: m, Inputs: map[string]string{}}
	s.mu.RLock()
	for _, p := range files {
		job.Inputs[p.Path] = maskDigest(s.hidden[p.Path])
	}
	s.mu.RUnlock()
	b, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = s.catalog.Exec("INSERT INTO settings(name,value) VALUES('pending_rewrite',?)", string(b))
	return err
}

func (s *store) replacement() (pendingRewrite, error) {
	var job pendingRewrite
	err := s.setting("pending_rewrite", &job)
	if err != nil || job.ID == "" {
		return job, err
	}
	if !rewriteID(job.ID) || len(job.Inputs) == 0 || len(job.Inputs) > 64 ||
		len(job.Output.Files) != 1 || len(job.Output.Keys) != 0 || job.Output.Count != 0 {
		return job, errors.New("invalid replacement intent")
	}
	for _, p := range job.Output.Files {
		if err = validatePart(job.ID, p); err != nil {
			return job, err
		}
		if !strings.HasPrefix(filepath.Base(p.Path), job.ID+"-") {
			return job, errors.New("inconsistent replacement filename")
		}
	}
	var committed bool
	if err = s.catalog.QueryRow("SELECT EXISTS(SELECT 1 FROM segments WHERE id=?)", job.ID).Scan(&committed); err != nil {
		return job, err
	}
	if committed {
		return job, errors.New("inconsistent replacement state")
	}
	return job, nil
}

func (job pendingRewrite) clear(db executor) error {
	res, err := db.Exec("DELETE FROM settings WHERE name='pending_rewrite' AND json_extract(value,'$.ID')=?", job.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("replacement intent has changed")
	}
	return nil
}

// Retention or a new deletion may have been confirmed during an outage.
// In that case the old, still-active files remain authoritative. Remove all
// unpublished objects (including any PUT with a lost response) before retry.
func (s *store) abandonReplacement(ctx context.Context, job pendingRewrite) error {
	for _, p := range job.Output.Files {
		for _, obj := range p.objects() {
			if err := s.disk.remote.remove(ctx, obj.key); err != nil && !objectMissing(err) {
				return err
			}
		}
	}
	if err := os.RemoveAll(s.path("segments", job.ID)); err != nil {
		return err
	}
	return job.clear(s.catalog)
}

// Called by the maintenance writer or an offline command. No writer mutex
// or catalog transaction is held over the network during normal compaction.
func (s *store) finishReplacement(ctx context.Context) error {
	if s.disk.remote == nil {
		return nil
	}
	job, err := s.replacement()
	if err != nil || job.ID == "" {
		return err
	}
	old := make([]part, 0, len(job.Inputs))
	s.mu.RLock()
	for _, f := range s.files {
		if expected, ok := job.Inputs[f.Path]; ok && maskDigest(s.hidden[f.Path]) == expected {
			old = append(old, f)
		}
	}
	s.mu.RUnlock()
	if len(old) != len(job.Inputs) {
		return s.abandonReplacement(ctx, job)
	}
	for _, p := range job.Output.Files {
		if err = s.uploadPart(ctx, p); err != nil {
			s.disk.failures.Add(1)
			s.disk.remoteOK.Store(false)
			// A lost or corrupt private stage can be regenerated from the
			// originals. Network failures retry the same durable object path.
			if ctx.Err() == nil {
				for _, obj := range p.objects() {
					if verifyLocalFile(s.path(obj.rel), obj) != nil {
						return errors.Join(err, s.abandonReplacement(ctx, job))
					}
				}
			}
			return err
		}
	}
	now := time.Now().UnixMilli()
	for i := range job.Output.Files {
		job.Output.Files[i].UploadedAt = now
	}
	if err = s.install(job.ID, job.Output, old, func(tx *sql.Tx) error {
		for path, want := range job.Inputs {
			if maskDigest(s.hidden[path]) != want {
				return errors.New("deletion changed during replacement")
			}
		}
		return job.clear(tx)
	}); err != nil {
		return err
	}
	s.disk.uploaded.Store(now)
	s.disk.remoteOK.Store(true)
	return nil
}
