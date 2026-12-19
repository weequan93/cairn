package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/bits"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/cespare/xxhash/v2"
)

// One Bloom summary per row group. Every byte trigram in the original
// message (including text kept in a sidecar) is indexed before truncation.
// An empty index is an older file and must never be pruned.
type bloom []byte

func (b bloom) locations(v string) (uint64, uint64) {
	h := xxhash.Sum64String(v)
	return h, (h >> 32) | 1
}

func (b bloom) add(v string) {
	h, d := b.locations(v)
	for range 4 {
		bit := h % (uint64(len(b)) * 8)
		b[bit/8] |= 1 << (bit % 8)
		h += d
	}
}

func (b bloom) mayHave(v string) bool {
	if len(b) == 0 {
		return true
	}
	h, d := b.locations(v)
	for range 4 {
		bit := h % (uint64(len(b)) * 8)
		if b[bit/8]&(1<<(bit%8)) == 0 {
			return false
		}
		h += d
	}
	return true
}

func (b bloom) mayContain(q string) bool {
	if len(b) == 0 {
		return true
	}
	q = strings.ToLower(q)
	for i := 0; i+3 <= len(q); i++ {
		if !b.mayHave(q[i : i+3]) {
			return false
		}
	}
	return true
}

// Folding a power-of-two bitmap preserves hash positions modulo the smaller
// length. Size by the number of set bits, so repeated templates and empty
// trace/user fields do not fill the catalog with zeros.
func (b bloom) fold() bloom {
	ones := 0
	for _, v := range b {
		ones += bits.OnesCount8(v)
	}
	size := len(b)
	for size > 64 && ones <= size {
		size /= 2
		for i := 0; i < size; i++ {
			b[i] |= b[i+size]
		}
	}
	if size != len(b) {
		return slices.Clone(b[:size])
	}
	return b
}

func newBloom(capacity int) bloom {
	size := 64
	for size < capacity && size < 65536 {
		size *= 2
	}
	return make(bloom, size)
}

// Generated IDs are <13 digit receipt ms>-<24 hex nonce>-<4 digit ordinal>.
// Supplied IDs can look identical. Verify the invariant for the entire part
// before using it for pruning, including after a rewrite or catalog rebuild.
func idMillis(id string) int64 {
	if len(id) != 43 || id[13] != '-' || id[38] != '-' {
		return 0
	}
	for i, c := range []byte(id) {
		if i == 13 || i == 38 {
			continue
		}
		if c >= '0' && c <= '9' || (i > 13 && i < 38 && c >= 'a' && c <= 'f') {
			continue
		}
		return 0
	}
	n, _ := strconv.ParseInt(id[:13], 10, 64)
	return n
}
func (p *part) received(ms int64) bool { return ms >= p.ReceivedAt && ms <= p.ReceivedTo }

func (e event) rawSize() int64 {
	return int64(len(e.Message) + len(e.Attributes) + len(e.ID) + len(e.Trace) + len(e.Service) + len(e.Level) + 8)
}

func (p *part) summarize(events []event) {
	p.Rows = len(events)
	p.IDTimePruning = p.ReceivedAt > 0 && p.ReceivedTo >= p.ReceivedAt
	for _, e := range events {
		if ms := idMillis(e.ID); ms != 0 && !p.received(ms) {
			p.IDTimePruning = false
		}
		p.RawBytes += e.rawSize()
		if e.Timestamp.Before(p.Start) {
			p.Start = e.Timestamp
		}
		if e.Timestamp.After(p.End) {
			p.End = e.Timestamp
		}
	}
	p.Trigrams = newBloom(int(p.RawBytes) * 2)
	p.Traces = newBloom(len(events) * 2)
	p.Logs = newBloom(len(events) * 2)
	p.Users = newBloom(len(events) * 2)
	for i, e := range events {
		p.Logs.add(e.ID)
		p.Summary.observe(e, i < 128)
		if strings.Contains(e.Attributes, "user_id") {
			if user, present := attribute(e.Attributes, "user_id"); present {
				events[i].userID = &user
				p.Users.add(user)
			}
		}
		m := strings.ToLower(e.Message)
		for i := 0; i+3 <= len(m); i++ {
			p.Trigrams.add(m[i : i+3])
		}
		if e.Trace != "" {
			p.Traces.add(e.Trace)
		}
	}
	p.Trigrams = p.Trigrams.fold()
	p.Traces = p.Traces.fold()
	p.Logs = p.Logs.fold()
	p.Users = p.Users.fold()
}

func checksum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (p part) segmentID() string {
	id, _, _ := strings.Cut(strings.TrimPrefix(p.Path, "segments/"), "/")
	return id
}
func (p part) totalBytes() int64 {
	size := p.Bytes
	for _, blob := range p.Blobs {
		size += blob.Bytes
	}
	return size
}
