package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

// A mirror holds only the compressed WAL awaiting local publication or
// remote acknowledgement. It is never a second live catalog. An independent
// owner and lock prevent an unrelated project from cleaning these files.
type walMirror struct {
	dir   string
	lock  *os.File
	owner string
}

const (
	mirrorOwner  = ".cairn-wal-owner"
	mirrorActive = ".wal-mirror-enabled"
	mirrorHead   = ".wal-inflight"
	mirrorSuffix = ".wal"
	maxWALBytes  = 64 << 20
)

var mirroredSegment = regexp.MustCompile(`^[0-9]{13}-[0-9a-f]{24}$`)
var mirrorNonce = regexp.MustCompile(`^[a-zA-Z0-9_-]{32}$`)
var unfinishedWAL = regexp.MustCompile(`^\.cairn-write-[0-9]+$`)
var errMirror = errors.New("WAL mirror missing, invalid or owned by a different data directory")

func atomicBytes(file string, data []byte) error {
	dir := filepath.Dir(file)
	tmp, err := os.CreateTemp(dir, ".cairn-write-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), file); err != nil {
		return err
	}
	return syncPath(dir)
}

// A kill before an atomic rename can leave compressed log bodies behind.
// Only clean reserved names after locking and verifying the directory.
func cleanWALTemps(dir string, primary bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	changed := false
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !(unfinishedWAL.MatchString(entry.Name()) || primary && entry.Name() == "wal.tmp") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return syncPath(dir)
	}
	return nil
}

// Resolve the nearest existing parent before creating a new directory.
// A symlink to the primary must not create an accidental "second disk".
func proposedDirectory(path string) (string, error) {
	base := path
	for {
		resolved, err := filepath.EvalSymlinks(base)
		if err == nil {
			rel, err := filepath.Rel(base, path)
			return filepath.Join(resolved, rel), err
		}
		if !os.IsNotExist(err) || base == filepath.Dir(base) {
			return "", err
		}
		base = filepath.Dir(base)
	}
}

func mirrorToken(dir string) (string, error) {
	name := filepath.Join(dir, mirrorOwner)
	info, err := os.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		return "", errMirror
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	if !mirrorNonce.Match(raw) {
		return "", errMirror
	}
	return string(raw), nil
}

// A stable directory handle detects a lost or changed mount even if
// there happens to be a writable path of the same name underneath it.
func (m *walMirror) available() error {
	if m == nil {
		return nil
	}
	lock, err := m.lock.Stat()
	if err != nil {
		return err
	}
	info, err := os.Stat(m.dir)
	if err != nil || !os.SameFile(lock, info) {
		return errMirror
	}
	token, err := mirrorToken(m.dir)
	if err != nil || token != m.owner {
		return errMirror
	}
	return nil
}
func lockMirror(dir string) (*walMirror, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("WAL mirror requires a private directory (0700)")
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock WAL mirror: %w", err)
	}
	return &walMirror{dir: dir, lock: f}, nil
}

func (s *store) attachMirror(dir string) error {
	if err := cleanWALTemps(s.root, true); err != nil {
		return err
	}
	if s.disk.remote != nil {
		if err := cleanWALTemps(s.path("pending"), false); err != nil {
			return err
		}
	}
	_, activeErr := os.Lstat(s.path(mirrorActive))
	if activeErr != nil && !os.IsNotExist(activeErr) {
		return activeErr
	}
	enabled := activeErr == nil
	owner, err := mirrorToken(s.root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if dir == "" {
		if _, err := os.Lstat(s.path(mirrorHead)); !os.IsNotExist(err) {
			return errMirror
		}
		if enabled {
			_, pending, err := s.backlog()
			if err != nil {
				return err
			}
			if pending > 0 {
				return errors.New("outstanding WAL requires the configured -wal-mirror directory")
			}
			if err = os.Remove(s.path(mirrorActive)); err != nil {
				return err
			}
			return syncPath(s.root)
		}
		return nil
	}
	primary, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir, err = proposedDirectory(dir)
	if err != nil {
		return err
	}
	if strings.HasPrefix(dir+"/", primary+"/") || strings.HasPrefix(primary+"/", dir+"/") {
		return errors.New("use a separate WAL mirror outside the data directory")
	}
	if !enabled {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	m, err := lockMirror(dir)
	if err != nil {
		return err
	}
	s.mirror = m
	existing, err := mirrorToken(dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if existing == "" {
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(files) > 0 || enabled {
			return errMirror
		}
		if owner == "" {
			owner = randomText(24)
			if err = atomicBytes(s.path(mirrorOwner), []byte(owner)); err != nil {
				return err
			}
		}
		if err = atomicBytes(filepath.Join(dir, mirrorOwner), []byte(owner)); err != nil {
			return err
		}
	} else if owner == "" || existing != owner {
		return errMirror
	}
	m.owner = owner
	if err = m.available(); err != nil {
		return err
	}
	if err = cleanWALTemps(dir, false); err != nil {
		return err
	}
	if err = s.syncPendingMirror(); err != nil {
		return err
	}
	if !enabled {
		return atomicBytes(s.path(mirrorActive), []byte("1\n"))
	}
	return nil
}

func (m *walMirror) store(id string, compressed []byte) error {
	if m == nil {
		return nil
	}
	if !mirroredSegment.MatchString(id) || len(compressed) == 0 || len(compressed) > maxWALBytes {
		return errMirror
	}
	if err := m.available(); err != nil {
		return err
	}
	sum := sha256.Sum256(compressed)
	data := make([]byte, 0, sha256.Size+len(compressed))
	data = append(data, sum[:]...)
	return atomicBytes(filepath.Join(m.dir, id+mirrorSuffix), append(data, compressed...))
}
func (m *walMirror) read(id string) ([]byte, error) {
	if !mirroredSegment.MatchString(id) {
		return nil, errMirror
	}
	path := filepath.Join(m.dir, id+mirrorSuffix)
	stat, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() <= sha256.Size || stat.Size() > maxWALBytes+sha256.Size {
		return nil, errMirror
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) <= sha256.Size {
		return nil, errMirror
	}
	sum := sha256.Sum256(raw[sha256.Size:])
	if !bytes.Equal(raw[:sha256.Size], sum[:]) {
		return nil, errors.New("WAL mirror checksum mismatch")
	}
	return raw[sha256.Size:], nil
}
func (m *walMirror) remove(id string) error {
	if m == nil {
		return nil
	}
	if !mirroredSegment.MatchString(id) {
		// Legacy and rewrite files have no mirrored WAL.
		return nil
	}
	if err := m.available(); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(m.dir, id+mirrorSuffix)); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return syncPath(m.dir)
}

func (s *store) retirePending(id string) error {
	if err := s.mirror.remove(id); err != nil {
		return err
	}
	if err := os.Remove(s.path("pending", id+".zst")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *store) duplicateWAL(id string, compressed []byte) error {
	if s.mirror == nil {
		return nil
	}
	// A primary intent authenticates the one segment eligible for repair.
	// An older mirror file alone can never publish previously retired rows.
	if err := atomicBytes(s.path(mirrorHead), []byte(id+"\n"+digest(string(compressed)))); err != nil {
		return err
	}
	return s.mirror.store(id, compressed)
}

func (s *store) walBytes() ([]byte, error) {
	local := s.path("wal.zst")
	raw, primaryErr := os.ReadFile(local)
	if s.mirror == nil {
		return raw, primaryErr
	}
	head, err := os.ReadFile(s.path(mirrorHead))
	if os.IsNotExist(err) {
		return raw, primaryErr
	}
	if err != nil {
		return nil, err
	}
	id, hash, ok := strings.Cut(string(head), "\n")
	if !ok || !mirroredSegment.MatchString(id) || len(hash) != 64 {
		return nil, errMirror
	}
	if primaryErr == nil && digest(string(raw)) == hash {
		return raw, nil
	}
	compressed, err := s.mirror.read(id)
	if err != nil || digest(string(compressed)) != hash {
		return nil, errMirror
	}
	return compressed, atomicBytes(local, compressed)
}

func (s *store) clearHead(id string) error {
	if s.mirror == nil {
		return nil
	}
	if s.disk.remote == nil {
		if err := s.mirror.remove(id); err != nil {
			return err
		}
	}
	if err := os.Remove(s.path(mirrorHead)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncPath(s.root)
}

// Mirror writes in progress during initial attachment. A damaged local
// pending WAL can be restored from the verified copy, never by re-ingesting.
func (s *store) syncPendingMirror() error {
	if s.disk.remote == nil {
		return nil
	}
	entries, err := os.ReadDir(s.path("pending"))
	if err != nil {
		return err
	}
	active := make(map[string]bool)
	for _, p := range s.files {
		if p.UploadedAt == 0 {
			active[p.segmentID()] = true
		}
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".zst")
		if !ok || !mirroredSegment.MatchString(id) {
			continue
		}
		path := s.path("pending", entry.Name())
		delete(active, id)
		if !entry.Type().IsRegular() {
			return errMirror
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		old, readErr := s.mirror.read(id)
		if readErr == nil && bytes.Equal(old, raw) {
			continue
		}
		if _, err = s.decodeWAL(raw, id); err != nil {
			if readErr != nil {
				return errors.Join(err, readErr)
			}
			if _, err = s.decodeWAL(old, id); err != nil {
				return err
			}
			if err = atomicBytes(path, old); err != nil {
				return err
			}
			continue
		}
		if readErr == nil {
			return errors.New("WAL mirror does not match pending batch")
		}
		if err = s.mirror.store(id, raw); err != nil {
			return err
		}
	}
	// An active unacknowledged file plus the exact segment ID recorded
	// in SQLite is required to recreate a missing pending copy. No new
	// catalog rows are installed on this path.
	for id := range active {
		if !mirroredSegment.MatchString(id) {
			continue
		}
		data, err := s.mirror.read(id)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err = s.decodeWAL(data, id); err != nil {
			return err
		}
		if err = atomicBytes(s.path("pending", id+".zst"), data); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) decodeWAL(raw []byte, expected string) (segment, error) {
	var seg segment
	data, err := s.decoder.DecodeAll(raw, nil)
	if err != nil {
		return seg, err
	}
	if err = json.Unmarshal(data, &seg); err != nil {
		return seg, err
	}
	if !filepath.IsLocal(seg.ID) || filepath.Base(seg.ID) != seg.ID || seg.ID == "." || len(seg.Events) == 0 || expected != "" && expected != seg.ID {
		return seg, errors.New("invalid WAL segment")
	}
	return seg, nil
}

// Recover only an explicit selection, in a separate empty local directory.
// Nothing here authorizes replay into an existing log set or access to a
// remote bucket. Control-plane state and deletion predicates require a backup.
func recoverMirror(ctx context.Context, c configuration, out io.Writer) error {
	if c.WALMirror == "" {
		return errors.New("specify the private -wal-mirror directory")
	}
	dir, err := filepath.Abs(c.WALMirror)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	m, err := lockMirror(dir)
	if err != nil {
		return err
	}
	defer m.lock.Close()
	if m.owner, err = mirrorToken(dir); err != nil {
		return err
	}
	if c.Selection == "" {
		if c.Output != "" {
			return errors.New("first list WAL files, then supply -files LIST -out EMPTY_DIR")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Recovery candidates only. Review pending batches for deletions, retention, unacknowledged requests and overlap before recovery.")
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), mirrorSuffix)
			if !ok || !e.Type().IsRegular() || !mirroredSegment.MatchString(id) {
				continue
			}
			if _, err = fmt.Fprintln(out, e.Name()); err != nil {
				return err
			}
		}
		return nil
	}
	f, err := os.Open(c.Selection)
	if err != nil {
		return err
	}
	defer f.Close()
	dest, err := filepath.Abs(c.Output)
	if err != nil {
		return err
	}
	dest, err = proposedDirectory(dest)
	if err != nil || strings.HasPrefix(dest+"/", dir+"/") {
		return errors.New("choose a recovery directory outside the WAL mirror")
	}
	if err = freshDirectory(c.Output); err != nil {
		return err
	}
	s, err := openStore(c.Output)
	if err != nil {
		return err
	}
	defer s.close()
	marker := s.path(".incomplete-rebuild")
	if err = persist(marker, []byte("WAL recovery unfinished\n")); err != nil {
		return err
	}
	if err = syncPath(s.root); err != nil {
		return err
	}
	scanner := bufio.NewScanner(f)
	files, rows := 0, 0
	for scanner.Scan() {
		if err = ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if line == "" {
			continue
		}
		id, ok := strings.CutSuffix(line, mirrorSuffix)
		if !ok || !mirroredSegment.MatchString(id) {
			return errors.New("invalid WAL file selection")
		}
		var exists bool
		if err = s.catalog.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM segments WHERE id=?)", id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errors.New("duplicate WAL selection")
		}
		raw, err := m.read(id)
		if err != nil {
			return err
		}
		seg, err := s.decodeWAL(raw, id)
		if err != nil {
			return err
		}
		if seg.Rewriting || len(seg.Events) > maxRecords {
			return errMirror
		}
		for _, e := range seg.Events {
			if !validLogID(e.ID) || !validName(e.Service, 128) || len(e.Message) > maxField || len(e.Attributes) > maxField || decodeObject(e.Attributes) == nil {
				return errMirror
			}
		}
		if err = s.saveWAL(seg); err != nil {
			return err
		}
		if err = s.publish(seg); err != nil {
			return err
		}
		files++
		rows += len(seg.Events)
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if rows == 0 {
		return errors.New("empty WAL recovery selection")
	}
	if err = logAction(s.catalog, principal{}, "mirror_recovery", "wal", fmt.Sprintf("%d batches, %d rows", files, rows)); err != nil {
		return err
	}
	if _, err = s.verify(ctx); err != nil {
		return err
	}
	if err = os.Remove(marker); err != nil {
		return err
	}
	if err = syncPath(s.root); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Recovered %d records from %d WAL files into an isolated local store. Reapply retention, deletions and access controls before use.\n", rows, files)
	return err
}
