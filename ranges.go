package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Small files are cheaper as one request. Larger files carry a checked map
// of every column chunk and the remaining structural bytes (magic, optional
// Bloom filters, footer). Empty or older layouts fall back to the whole file.
const rangeThreshold = 128 << 10

type columnBlock struct {
	Group        int  `json:",omitempty"`
	GroupTrailer bool `json:",omitempty"`
	Column       string
	Offset, Size int64
	SHA256       string
}

func (p part) validateLayout() error {
	if len(p.Groups) > 0 {
		var n int
		var raw, payload int64
		for i, g := range p.Groups {
			if g.Rows <= 0 || g.End.Before(g.Start) || g.Start.Before(p.Start) || g.End.After(p.End) ||
				i > 0 && g.Start.Before(p.Groups[i-1].End) || g.RawBytes <= 0 || g.PayloadBytes < 0 || len(g.Users) == 0 {
				return errors.New("invalid Parquet group summary")
			}
			n += g.Rows
			raw += g.RawBytes
			payload += g.PayloadBytes
		}
		if len(p.Blocks) == 0 || n != p.Rows || raw != p.RawBytes || payload != p.totalBytes()-p.Bytes {
			return errors.New("inconsistent Parquet group totals")
		}
	}
	if len(p.Blocks) == 0 {
		return nil
	}
	var end int64
	for _, b := range p.Blocks {
		if len(p.Groups) > 0 && (b.Group < 0 || b.Group >= len(p.Groups)) {
			return errors.New("column block outside groups")
		}
		if b.Offset != end || b.Size <= 0 || b.Size > p.Bytes-end || len(b.SHA256) != 64 {
			return errors.New("invalid Parquet block layout")
		}
		if b.Column != "" && !slices.Contains(names, b.Column) && b.Column != "blob_ref" {
			return errors.New("invalid Parquet column")
		}
		end += b.Size
	}
	if end != p.Bytes {
		return errors.New("incomplete Parquet block layout")
	}
	return nil
}

func (s *store) describeLayout(ctx context.Context, path string, p *part) error {
	if p.Bytes < rangeThreshold && len(p.Groups) == 0 {
		return nil
	}
	if err := s.indexBlocks(ctx, path, p); err != nil {
		return err
	}
	return p.validateLayout()
}

func (s *store) indexBlocks(ctx context.Context, path string, p *part) error {
	rows, err := s.writer.QueryContext(ctx, `SELECT row_group_id, path_in_schema, coalesce(dictionary_page_offset, data_page_offset) AS start_at,
        total_compressed_size FROM parquet_metadata(?) ORDER BY start_at`, path)
	if err != nil {
		return err
	}
	defer rows.Close()
	var end int64
	for rows.Next() {
		var b columnBlock
		if err = rows.Scan(&b.Group, &b.Column, &b.Offset, &b.Size); err != nil {
			return err
		}
		if b.Offset < end || b.Size <= 0 || b.Size > p.Bytes-b.Offset {
			return errors.New("inconsistent column offsets")
		}
		if b.Offset > end {
			gap := columnBlock{Offset: end, Size: b.Offset - end}
			// Each stitched fragment ends with optional per-column Bloom
			// data. The initial magic and the final footer are always needed.
			if len(p.Blocks) > 0 && b.Group > 0 && p.Blocks[len(p.Blocks)-1].Group == b.Group-1 {
				gap.GroupTrailer = true
				gap.Group = b.Group - 1
			}
			p.Blocks = append(p.Blocks, gap)
		}
		p.Blocks = append(p.Blocks, b)
		end = b.Offset + b.Size
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if end < p.Bytes {
		p.Blocks = append(p.Blocks, columnBlock{Offset: end, Size: p.Bytes - end})
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	for i, b := range p.Blocks {
		hash.Reset()
		if _, err = io.CopyN(hash, f, b.Size); err != nil {
			return err
		}
		p.Blocks[i].SHA256 = hex.EncodeToString(hash.Sum(nil))
	}
	return nil
}

func (p part) block(i int) object {
	o := p.parquet()
	b := p.Blocks[i]
	o.rel += fmt.Sprintf(".blk-%d", i)
	o.hash, o.size = b.SHA256, b.Size
	return o
}

func (p part) localObjects() []object {
	list := p.objects()
	for i := range p.Blocks {
		list = append(list, p.block(i))
	}
	return list
}

// 'columns' comes strictly from the parsed SELECT or from the console's
// server-side projection. Timestamp bounds and deletion masks always apply.
func (sc *scan) project(columns map[string]bool, matchBodies bool) {
	if columns == nil {
		return
	}
	sc.columns = map[string]bool{"timestamp": true}
	for col, needed := range columns {
		if needed {
			sc.columns[col] = true
		}
	}
	if sc.columns["msg_preview"] {
		sc.columns["message"] = true
	}
	if matchBodies {
		sc.columns["has_payload"] = true
		sc.columns["log_id"] = true
		sc.columns["blob_ref"] = true
	}
	if len(sc.masks) > 0 {
		sc.columns["log_id"] = true
	}
	for _, p := range sc.files {
		if !p.promoted() {
			sc.columns = nil
			return
		}
	}
	sc.bytes = 0
	for _, p := range sc.files {
		sc.bytes += p.projectionBytes(sc.columns)
	}
}

func (p part) projectionBytes(columns map[string]bool) int64 {
	if len(columns) == 0 && len(p.selected) == 0 || len(p.Blocks) == 0 {
		return p.Bytes
	}
	var n int64
	for _, b := range p.Blocks {
		if p.includesBlock(b, columns) {
			n += b.Size
		}
	}
	return n
}

// Coalesce contiguous, missing blocks into one bounded request. Verify the
// individual digests before publishing any bytes. Keep separate cache entries
// so a later column projection needs neither a refetch nor a complete file.
func (s *store) readBlockRun(ctx context.Context, p part, columns map[string]bool, first int, out *os.File) (int, error) {
	if first+1 >= len(p.Blocks) || !p.includesBlock(p.Blocks[first+1], columns) {
		return first, nil
	}
	stripe := &s.disk.downloads[sha256.Sum256([]byte(p.Path))[0]%16]
	stripe.Lock()
	defer stripe.Unlock()
	end := first
	var size int64
	for end < len(p.Blocks) {
		b := p.Blocks[end]
		if !p.includesBlock(b, columns) || size+b.Size > rangeSize {
			break
		}
		if _, err := os.Stat(s.path(p.block(end).rel)); !os.IsNotExist(err) {
			break
		}
		size += b.Size
		end++
	}
	if end-first < 2 {
		return first, nil
	}
	var buf bytes.Buffer
	buf.Grow(int(size))
	offset := p.Blocks[first].Offset
	if err := readRangesAt(ctx, s.disk.remote, p.parquet().key, offset, size, &buf); err != nil {
		return first, err
	}
	body := buf.Bytes()
	for _, block := range p.Blocks[first:end] {
		start := block.Offset - offset
		sum := sha256.Sum256(body[start : start+block.Size])
		if hex.EncodeToString(sum[:]) != block.SHA256 {
			return first, errors.New("archive checksum mismatch")
		}
	}
	dir := filepath.Dir(s.path(p.Path))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return first, err
	}
	for i := first; i < end; i++ {
		b := p.Blocks[i]
		obj := p.block(i)
		start := b.Offset - offset
		tmp, err := os.CreateTemp(s.path("segments"), ".download-*")
		if err != nil {
			return first, err
		}
		_, err = tmp.Write(body[start : start+b.Size])
		if err = errors.Join(err, tmp.Close()); err == nil {
			err = os.Rename(tmp.Name(), s.path(obj.rel))
		}
		if err != nil {
			os.Remove(tmp.Name())
			return first, err
		}
		s.disk.cacheMu.Lock()
		s.disk.touched[obj.rel] = time.Now()
		s.disk.cacheMu.Unlock()
	}
	s.disk.misses.Add(uint64(end - first))
	s.disk.downloaded.Add(uint64(size))
	_, err := out.WriteAt(body, offset)
	return end - 1, err
}

func (s *store) assemble(ctx context.Context, p part, columns map[string]bool) (string, error) {
	// A separate ephemeral sparse file per reader prevents cross-query
	// interference. Cached blocks can be shared. No incomplete cache entry
	// is ever visible as a complete Parquet object.
	f, err := os.CreateTemp(s.path("segments"), ".query-*.tmp")
	if err != nil {
		return "", err
	}
	done := false
	defer func() {
		if !done {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	local, err := os.Open(s.path(p.Path))
	if err == nil {
		defer local.Close()
	} else if !os.IsNotExist(err) || p.UploadedAt == 0 || s.disk.remote == nil {
		return "", err
	}
	for i := 0; i < len(p.Blocks); i++ {
		b := p.Blocks[i]
		if !p.includesBlock(b, columns) {
			continue
		}
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if local != nil {
			if _, err = f.Seek(b.Offset, io.SeekStart); err != nil {
				return "", err
			}
			h := sha256.New()
			if _, err = io.CopyN(io.MultiWriter(f, h), io.NewSectionReader(local, b.Offset, b.Size), b.Size); err != nil {
				return "", err
			}
			if hex.EncodeToString(h.Sum(nil)) == b.SHA256 {
				continue
			}
			if p.UploadedAt == 0 || s.disk.remote == nil {
				return "", errors.New("local column checksum mismatch")
			}
		} else {
			last, err := s.readBlockRun(ctx, p, columns, i, f)
			if err != nil {
				return "", err
			}
			if last > i {
				i = last
				continue
			}
		}
		obj := p.block(i)
		// A same-length bit flip on disk must not poison the entry until
		// eviction. A forced download atomically replaces the damaged block.
		for attempt := range 2 {
			if err = s.ensureRange(ctx, obj, true, b.Offset, attempt == 1); err != nil {
				return "", err
			}
			if _, err = f.Seek(b.Offset, io.SeekStart); err != nil {
				return "", err
			}
			in, err := os.Open(s.path(obj.rel))
			if err != nil {
				return "", err
			}
			hash := sha256.New()
			_, err = io.CopyN(io.MultiWriter(f, hash), in, b.Size)
			in.Close()
			if err != nil {
				return "", err
			}
			if hex.EncodeToString(hash.Sum(nil)) == b.SHA256 {
				break
			}
			if attempt == 1 {
				return "", errors.New("cached block checksum mismatch")
			}
		}
	}
	if len(p.selected) > 0 {
		if err = selectFooter(ctx, f, p); err != nil {
			return "", err
		}
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	done = true
	return f.Name(), nil
}

func (s *store) prepareRead(ctx context.Context, sc scan) (func(), error) {
	var scratch []string
	release := func() {
		for _, path := range scratch {
			os.Remove(path)
		}
	}
	for i, p := range sc.files {
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		if len(p.selected) > 0 || s.disk.remote != nil && p.UploadedAt != 0 && p.projectionBytes(sc.columns) < p.Bytes {
			original := sc.paths[i]
			if _, err := os.Stat(original); len(p.selected) > 0 || os.IsNotExist(err) {
				tmp, err := s.assemble(ctx, p, sc.columns)
				if err != nil {
					release()
					return nil, err
				}
				scratch = append(scratch, tmp)
				sc.paths[i] = tmp
				for j, m := range sc.masks {
					if m.file == original {
						sc.masks[j].file = tmp
					}
				}
				continue
			}
		}
		if err := s.ensureObject(ctx, p.parquet(), p.UploadedAt != 0); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}
