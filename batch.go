package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

const (
	maxSmallWriters = 16
	gatherDelay     = 4 * time.Millisecond
)

type writeRequest struct {
	batch batch
	key   string
}
type batchGroup struct {
	requests   []*writeRequest
	rows, size int
	full       chan struct{}
	done       chan struct{}
	err        error
}
type batchBuffer struct {
	mu   sync.Mutex
	open map[string]*batchGroup
}

// Only coalesce requests with identical tenant, source and service/hour routing.
// Each caller waits for its own receipt and the same durable WAL commit.
// There is no background queue to lose on graceful shutdown or cancellation.
func (s *store) bufferedIngest(b batch, key string) (receipt, error) {
	if b.history || b.late || len(b.events) == 0 || len(b.events) > 512 || b.size > 256<<10 {
		return s.ingest(b, key)
	}
	base := b.events[0]
	hour := base.Timestamp.Truncate(time.Hour)
	for _, e := range b.events[1:] {
		if e.Service != base.Service || !e.Timestamp.Truncate(time.Hour).Equal(hour) {
			return s.ingest(b, key)
		}
	}
	name := tenantOrDefault(b.tenantID) + "\x00" + b.sourceID + "\x00" + partition(base)
	request := &writeRequest{b, key}
	q := &s.batches
	q.mu.Lock()
	group := q.open[name]
	if group != nil && (group.rows+len(b.events) > maxRecords || group.size+b.size > maxBatch) {
		delete(q.open, name)
		close(group.full)
		group = nil
	}
	leader := group == nil
	if leader {
		group = &batchGroup{full: make(chan struct{}), done: make(chan struct{})}
		if q.open == nil {
			q.open = map[string]*batchGroup{}
		}
		q.open[name] = group
	}
	group.requests = append(group.requests, request)
	group.rows += len(b.events)
	group.size += b.size
	if len(group.requests) == maxSmallWriters || group.rows == maxRecords || group.size >= maxBatch {
		delete(q.open, name)
		close(group.full)
	}
	q.mu.Unlock()
	if leader {
		timer := time.NewTimer(gatherDelay)
		select {
		case <-timer.C:
		case <-group.full:
			timer.Stop()
		}
		q.mu.Lock()
		if q.open[name] == group {
			delete(q.open, name)
		}
		q.mu.Unlock()
		group.err = s.commitRequests(group.requests)
		close(group.done)
	} else {
		<-group.done
	}
	if group.err != nil {
		return receipt{}, group.err
	}
	return request.batch.receipt, nil
}

func (s *store) ingest(b batch, key string) (receipt, error) {
	request := &writeRequest{b, key}
	if err := s.commitRequests([]*writeRequest{request}); err != nil {
		return receipt{}, err
	}
	return request.batch.receipt, nil
}

func (s *store) commitRequests(requests []*writeRequest) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.assertWriterLease(); err != nil {
		return err
	}
	if err := s.recoverWAL(); err != nil {
		return err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	received := time.Now().UnixMilli()
	seg := segment{ID: fmt.Sprintf("%013d-%s", received, hex.EncodeToString(nonce[:])), Source: requests[0].batch.sourceID, Tenant: requests[0].batch.tenantID, ReceivedAt: received}
	seen := map[string]bool{}
	keys := map[string]bool{}
	parts := map[string]bool{}
	ordinal, truncated := 0, 0
	// Every request of a group belongs to the same organisation.
	window, err := s.recentFor(seg.Tenant)
	if err != nil {
		return err
	}
	for _, request := range requests {
		b := &request.batch
		key := request.key
		if key != "" {
			key = "key:" + digest(dedupeScope(b.tenantID)+key)
			known, err := s.arrived(window, key)
			if err != nil {
				return err
			}
			if keys[key] || known {
				b.Duplicates = len(b.events)
				continue
			}
		}
		if b.history && key != "" {
			// An import that skipped expired logs may be sent again once they
			// are kept longer. The batch is not finished then, so its logs are
			// recognised one by one instead of by the key of the whole.
			partial := "key:" + digest(key+"\x00partial")
			known, err := s.arrived(window, partial)
			if err != nil {
				return err
			}
			if b.Expired > 0 || known {
				for i := range b.events {
					if e := &b.events[i]; e.ID == "" {
						e.ID = fmt.Sprintf("import-%s-%d", digest(key)[:32], e.line)
					}
				}
				key = partial
			}
		}
		initial := len(seg.Events)
		for _, e := range b.events {
			inputBytes := len(e.Message) + len(e.Attributes) + len(e.Service) + len(e.Trace) + len(e.ID)
			known := false
			if e.ID == "" {
				e.ID = fmt.Sprintf("%s-%04d", seg.ID, ordinal)
			} else if known, err = s.arrived(window, idFingerprint(b.tenantID, e.ID)); err != nil {
				return err
			}
			ordinal++
			if seen[e.ID] || known {
				b.Duplicates++
				continue
			}
			seen[e.ID] = true
			if e.truncated {
				b.Truncated++
				truncated++
			}
			parts[partition(e)] = true
			seg.Events = append(seg.Events, e)
			b.acceptedBytes += inputBytes
		}
		b.Accepted = len(seg.Events) - initial
		if key != "" && b.Accepted != 0 {
			keys[key] = true
			if seg.Key == "" {
				seg.Key = key
			} else {
				seg.Keys = append(seg.Keys, key)
			}
		}
	}
	if len(parts) > maxPartitions {
		return errPartitions
	}
	if len(seg.Events) == 0 {
		return nil
	}
	started := time.Now()
	if err := s.saveWAL(seg); err != nil {
		return err
	}
	// A lease may be replaced while compression and fsync are in progress.
	// Refuse publication under a stale epoch so recovery can decide what to do.
	if err := s.assertWriterLease(); err != nil {
		return err
	}
	if err := s.publish(seg); err != nil {
		return err
	}
	s.stats.accepted.Add(uint64(len(seg.Events)))
	s.stats.truncated.Add(uint64(truncated))
	for _, e := range seg.Events {
		if e.ParseError {
			s.stats.parsedBad.Add(1)
		}
	}
	if len(requests) > 1 {
		s.stats.groupedRequests.Add(uint64(len(requests)))
	}
	s.stats.flushes.Add(1)
	s.stats.flushNanos.Add(uint64(time.Since(started)))
	return nil
}
