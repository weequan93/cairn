package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A partition owns one stream of independent Zstd frames. Each frame is a
// complete NDJSON line. Decompressing the entire stream also works with
// standard tools. Offsets and checksums are in the corresponding Parquet row.
const packSuffix = ".ndjson.zst"
const maxPackedBytes = 512 << 20

type payloadRecord struct {
	ID         string          `json:"log_id"`
	Message    string          `json:"message"`
	Attributes json.RawMessage `json:"attributes"`
}

type payloadWriter struct {
	file *os.File
	out  *bufio.Writer
	hash hash.Hash
	name string
	pos  int64
}

func (w *payloadWriter) append(s *store, p *part, e event) (string, error) {
	seg := p.segmentID()
	if w.file == nil {
		w.name = digest(p.Path) + packSuffix
		f, err := os.OpenFile(s.path(".stage-"+seg, w.name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		w.file = f
		w.hash = sha256.New()
		w.out = bufio.NewWriterSize(io.MultiWriter(f, w.hash), 64<<10)
	}
	attrs := json.RawMessage(e.Attributes)
	if len(attrs) == 0 {
		attrs = json.RawMessage("{}")
	}
	line, err := json.Marshal(payloadRecord{e.ID, e.Message, attrs})
	if err != nil {
		return "", err
	}
	frame := s.encoder.EncodeAll(append(line, '\n'), nil)
	ref := fmt.Sprintf("%s/%s#%d:%d:%x", seg, w.name, w.pos, len(frame), sha256.Sum256(frame))
	n, err := w.out.Write(frame)
	w.pos += int64(n)
	return ref, err
}

func (w *payloadWriter) finish(p *part) error {
	if w.file == nil {
		return nil
	}
	if err := errors.Join(w.out.Flush(), w.file.Sync(), w.file.Close()); err != nil {
		return err
	}
	p.Blobs = []sidecar{{Name: w.name, SHA256: hex.EncodeToString(w.hash.Sum(nil)), Bytes: w.pos}}
	return nil
}

type payloadFrame struct {
	path, hash  string
	start, size int64
}

var errPayloadRef = errors.New("invalid payload reference")

func parseFrame(ref string) (payloadFrame, error) {
	path, suffix, ok := strings.Cut(ref, "#")
	if !ok || !filepath.IsLocal(path) || filepath.Clean(path) != path || !strings.HasSuffix(path, packSuffix) {
		return payloadFrame{}, errPayloadRef
	}
	fields := strings.SplitN(suffix, ":", 3)
	if len(fields) != 3 || len(fields[2]) != 64 {
		return payloadFrame{}, errPayloadRef
	}
	start, e1 := strconv.ParseInt(fields[0], 10, 64)
	size, e2 := strconv.ParseInt(fields[1], 10, 64)
	_, e3 := hex.DecodeString(fields[2])
	if e1 != nil || e2 != nil || e3 != nil || start < 0 || start > maxPackedBytes || size <= 0 || size > 2*maxBatch || start+size > maxPackedBytes {
		return payloadFrame{}, errPayloadRef
	}
	return payloadFrame{path, fields[2], start, size}, nil
}

func (f payloadFrame) valid(buf []byte) bool {
	sum := sha256.Sum256(buf)
	return int64(len(buf)) == f.size && hex.EncodeToString(sum[:]) == f.hash
}

// A point lookup in a cold pack fetches only the desired frame. Full scans
// call prefetchPacks once so that each qualifying pack uses the disk LRU.
func (s *store) readFrame(ctx context.Context, obj object, uploaded bool, f payloadFrame) ([]byte, error) {
	if f.start+f.size > obj.size {
		return nil, errPayloadRef
	}
	file := s.path(obj.rel)
	if s.disk.remote != nil && uploaded {
		if _, err := os.Stat(file); os.IsNotExist(err) {
			var buf bytes.Buffer
			buf.Grow(int(f.size))
			s.disk.misses.Add(1)
			if err = readRangesAt(ctx, s.disk.remote, obj.key, f.start, f.size, &buf); err != nil {
				return nil, err
			}
			if !f.valid(buf.Bytes()) {
				return nil, errors.New("archived frame checksum mismatch")
			}
			s.disk.downloaded.Add(uint64(f.size))
			return buf.Bytes(), nil
		}
	}
	data := make([]byte, f.size)
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := s.ensureRange(ctx, obj, true, 0, true); err != nil {
				return nil, err
			}
		}
		in, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		_, readErr := in.ReadAt(data, f.start)
		if err = errors.Join(readErr, in.Close()); err == nil && f.valid(data) {
			if s.disk.remote != nil {
				s.disk.cacheMu.Lock()
				s.disk.touched[obj.rel] = time.Now()
				s.disk.cacheMu.Unlock()
				s.disk.hits.Add(1)
			}
			return data, nil
		}
		if s.disk.remote == nil || !uploaded {
			break
		}
	}
	return nil, errors.New("payload frame is incomplete or corrupt")
}

// A nil selection requests whole-partition reads for maintenance. During
// a filtered search a single selected frame can still use a point Range GET.
func (s *store) prefetchPacks(ctx context.Context, files []part, selection map[string]int) error {
	if s.disk.remote == nil {
		return nil
	}
	for _, p := range files {
		if len(p.Blobs) != 1 || !strings.HasSuffix(p.Blobs[0].Name, packSuffix) {
			continue
		}
		if selection != nil && (len(p.selected) > 0 || selection[p.segmentID()+"/"+p.Blobs[0].Name] < 2) {
			continue
		}
		if err := s.ensureObject(ctx, p.blob(p.Blobs[0]), p.UploadedAt != 0); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) packedBody(ctx context.Context, files []part, ref, id string) (map[string]string, error) {
	frame, err := parseFrame(ref)
	if err != nil {
		return nil, err
	}
	seg, name, ok := strings.Cut(frame.path, "/")
	if !ok {
		return nil, errPayloadRef
	}
	for _, p := range files {
		if len(p.Blobs) != 1 || p.Blobs[0].Name != name || p.segmentID() != seg {
			continue
		}
		raw, err := s.readFrame(ctx, p.blob(p.Blobs[0]), p.UploadedAt != 0, frame)
		if err != nil {
			return nil, err
		}
		body, err := s.decoder.DecodeAll(raw, nil)
		if err != nil {
			return nil, err
		}
		var value payloadRecord
		if err = json.Unmarshal(body, &value); err != nil {
			return nil, err
		}
		if value.ID != id || len(value.Attributes) == 0 || value.Attributes[0] != '{' {
			return nil, errPayloadRef
		}
		return map[string]string{"message": value.Message, "attributes": string(value.Attributes)}, nil
	}
	return nil, errPayloadRef
}
