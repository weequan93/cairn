package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// Maintenance serves every organisation, so a file it cannot process is set
// aside and tried again later. The others go on without it.
type fileTrouble struct {
	file        part
	since, next time.Time
	tries       int
	lost        bool // never uploaded, and no longer readable here
	err         error
}

const (
	firstPause = time.Minute
	longPause  = 30 * time.Minute
	// After this many failures the cause is probably not in the files.
	troubleLimit = 4
)

// fileError names the input that a rewrite could not read.
type fileError struct {
	file part
	err  error
}

func (e *fileError) Error() string { return e.file.Path + ": " + e.err.Error() }
func (e *fileError) Unwrap() error { return e.err }

// setAside records a failure of these files, or of the one err names.
func (s *store) setAside(files []part, err error, lost bool) {
	var one *fileError
	if errors.As(err, &one) {
		files = []part{one.file}
	}
	now := time.Now()
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	if s.troubles == nil {
		s.troubles = map[string]*fileTrouble{}
	}
	for _, p := range files {
		t := s.troubles[p.Path]
		if t == nil {
			t = &fileTrouble{file: p, since: now}
			s.troubles[p.Path] = t
		}
		t.next = now.Add(min(longPause, firstPause<<min(t.tries, 10)))
		t.tries++
		t.err, t.lost = err, t.lost || lost
	}
	slog.Error("storage maintenance set files aside", "first", files[0].Path, "tenant", tenantOrDefault(files[0].Tenant), "count", len(files), "error", err)
}

func (s *store) resolved(path string) {
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	delete(s.troubles, path)
}

// paused tells whether a file is waiting for its next attempt.
func (s *store) paused(path string) bool {
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	t := s.troubles[path]
	return t != nil && time.Now().Before(t.next)
}

// lostFiles lists files whose only copy is gone. A catalog snapshot leaves them
// out, since nobody could restore them and all others must stay protected.
func (s *store) lostFiles() map[string]bool {
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	out := map[string]bool{}
	for path, t := range s.troubles {
		if t.lost {
			out[path] = true
		}
	}
	return out
}

// currentTroubles returns the files still in use that are set aside, oldest first.
func (s *store) currentTroubles() []fileTrouble {
	s.mu.RLock()
	active := make(map[string]bool, len(s.files))
	for _, p := range s.files {
		active[p.Path] = true
	}
	s.mu.RUnlock()
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	var out []fileTrouble
	for path, t := range s.troubles {
		if active[path] {
			out = append(out, *t)
		} else {
			delete(s.troubles, path)
		}
	}
	slices.SortFunc(out, func(a, b fileTrouble) int { return a.since.Compare(b.since) })
	return out
}

// workTime is how long processing files may take. A fixed limit would start
// large files over for ever; this one only stops work that is stuck.
func workTime(files ...part) time.Duration {
	limit := 45 * time.Second
	for _, p := range files {
		limit += transferTime(p.RawBytes) + time.Duration(p.Rows)*(100*time.Microsecond)
	}
	return limit
}

// transferTime allows for 1 MiB a second.
func transferTime(size int64) time.Duration {
	return time.Duration(size) * time.Second / (1 << 20)
}

// rewriteTimed gives one rewrite its own time, whatever came before it.
func (s *store) rewriteTimed(ctx context.Context, files []part) error {
	ctx, cancel := context.WithTimeout(ctx, workTime(files...))
	defer cancel()
	// Failing alone, these files are set aside and do not hold up the others.
	return s.guard("rewrite", func() error { return s.rewrite(ctx, files) })
}

// yield tells maintenance to finish the round: it has worked for a while, or
// somebody is waiting to confirm a deletion or a retention change.
func (s *store) yield(started time.Time) bool {
	return time.Since(started) > roundTime || s.waiting.Load() > 0
}

// How long a round goes on starting work of one kind.
const roundTime = 20 * time.Second

// roundState remembers whether maintenance as a whole gets through.
type roundState struct {
	since time.Time // of the first failure in a row
	err   error
}

func (s *store) finishedRound(err error) {
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	if err == nil {
		s.rounds = roundState{}
		return
	}
	if s.rounds.err == nil {
		s.rounds.since = time.Now()
	}
	s.rounds.err = err
}

func (s *store) failingSince() (time.Time, error) {
	s.troubleMu.Lock()
	defer s.troubleMu.Unlock()
	return s.rounds.since, s.rounds.err
}
