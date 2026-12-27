package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type counters struct {
	groupedRequests                                      atomic.Uint64
	bufferedBytes                                        atomic.Int64
	http429, http503                                     atomic.Uint64
	truncated                                            atomic.Uint64
	accepted, rejected, parsedBad, duplicates            atomic.Uint64
	queries, queryBytes, queryNanos, queryFailures       atomic.Uint64
	flushNanos, flushes, merges, backpressure, throttled atomic.Uint64
	cacheHits, cacheMisses                               atomic.Uint64
	panics                                               atomic.Uint64
}

// Keep HTTP status counts independent of internal queue saturation.
// For example, a storage readiness failure is a 503 but not a lost write.
type observedResponse struct {
	http.ResponseWriter
	stats   *counters
	started bool
}

func (o *observedResponse) Unwrap() http.ResponseWriter { return o.ResponseWriter }
func (o *observedResponse) WriteHeader(code int) {
	if !o.started && code >= 200 {
		o.started = true
		switch code {
		case http.StatusTooManyRequests:
			o.stats.http429.Add(1)
		case http.StatusServiceUnavailable:
			o.stats.http503.Add(1)
		}
	}
	o.ResponseWriter.WriteHeader(code)
}
func (o *observedResponse) Write(data []byte) (int, error) {
	o.started = true
	return o.ResponseWriter.Write(data)
}
func (o *observedResponse) Flush() {
	o.started = true
	_ = http.NewResponseController(o.ResponseWriter).Flush()
}
func (a *application) observeHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := &observedResponse{ResponseWriter: w, stats: &a.stats}
		defer a.recoverHTTP(o, r)
		next.ServeHTTP(o, r)
	})
}

func (s *store) maintenance(ctx context.Context, periodic bool) error {
	if err := s.assertWriterLease(); err != nil {
		return err
	}
	if !s.maintenanceMu.TryLock() {
		return nil
	}
	defer s.maintenanceMu.Unlock()
	s.currentTroubles() // forgets files that are gone
	// Retry a failed finalization even when no more clients are writing.
	if s.writeMu.TryLock() {
		err := func() error {
			defer s.writeMu.Unlock()
			return s.recoverWAL()
		}()
		if err != nil {
			return err
		}
	}
	if periodic {
		if err := s.expire(time.Now()); err != nil {
			return err
		}
		if _, err := s.catalog.ExecContext(ctx, "DELETE FROM key_usage WHERE minute<=?", time.Now().Unix()/60-1440); err != nil {
			return err
		}
		if _, err := s.catalog.ExecContext(ctx, "DELETE FROM traffic WHERE minute<=?", time.Now().Unix()/60-30*1440); err != nil {
			return err
		}
		if _, err := s.catalog.ExecContext(ctx, "DELETE FROM parser_traffic WHERE minute<=?", time.Now().Unix()/60-1440); err != nil {
			return err
		}
		if err := s.pruneRecords(ctx, time.Now()); err != nil {
			return err
		}
	}
	if err := s.rewriteHidden(ctx, 8); err != nil {
		return err
	}
	// Coalesce bursts before their first PUT. Keep the original WALs and
	// objects until the successful switch is reflected in a remote snapshot.
	minimum := 16
	if periodic {
		minimum = 4
	}
	until := time.Now().Add(500 * time.Millisecond)
	for i := 0; i < 4 && time.Now().Before(until) && len(s.queries) == 0 && s.waiting.Load() == 0; i++ {
		merged, err := s.compact(ctx, minimum)
		if err != nil {
			return err
		}
		if !merged {
			break
		}
		s.stats.merges.Add(1)
		minimum = 16
	}
	if s.disk.remote != nil {
		if err := s.uploadPending(ctx, 128); err != nil {
			return err
		}
		var retired bool
		if err := s.catalog.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM files WHERE retired_at>0)").Scan(&retired); err != nil {
			return err
		}
		// Before discarding any object referenced by an older snapshot, persist
		// its successor. Restores can safely finish idempotent remote deletions.
		if retired || time.Since(time.UnixMilli(s.disk.lastBackup.Load())) >= 15*time.Minute {
			if err := s.saveRemoteSnapshot(ctx, true); err != nil {
				if errors.Is(err, errUploadsPending) {
					return nil
				}
				return err
			}
		}
	}
	// What is left after this time follows in the next round.
	removal, cancel := context.WithTimeout(ctx, 45*time.Second)
	err := s.collectRetired(removal)
	cancel()
	if err != nil {
		return err
	}
	if s.disk.remote != nil {
		if err := s.evictCold(time.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) worker(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastPeriodic time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			periodic := time.Since(lastPeriodic) >= time.Minute
			if periodic {
				lastPeriodic = time.Now()
			}
			// Each step limits its own time, so a long one cannot use up the
			// time of those after it.
			err := s.guard("maintenance", func() error { return s.maintenance(ctx, periodic) })
			if ctx.Err() != nil {
				return
			}
			s.finishedRound(err)
			if err != nil {
				slog.Warn("storage maintenance will retry", "error", err)
			}
			// Leave a pause after a long round: others wait for the same lock.
			ticker.Reset(2 * time.Second)
		}
	}
}

// readyFor is how long one look at the disk and the bucket answers /readyz.
// Anyone can call it, and each look writes to the disk and asks the bucket.
const readyFor = 5 * time.Second

type readyCheck struct {
	sync.Mutex
	at  time.Time
	err error
}

func (a *application) readiness(w http.ResponseWriter, r *http.Request) {
	if err := a.assertWriterLease(); err != nil {
		send(w, 503, problem{"WRITER_LEASE_LOST", "Writer lease is no longer valid", "Stop this writer and allow the current epoch holder to serve traffic."})
		return
	}
	if err := a.checkReady(r.Context()); err != nil {
		var known *apiError
		if !errors.As(err, &known) {
			known = &apiError{503, *internalError}
		}
		send(w, 503, known.body)
		return
	}
	send(w, 200, map[string]bool{"ok": true})
}

// checkReady runs one check at a time; those who waited get its result.
func (a *application) checkReady(ctx context.Context) error {
	a.ready.Lock()
	defer a.ready.Unlock()
	if time.Since(a.ready.at) < readyFor {
		return a.ready.err
	}
	// A caller who hangs up must not make the instance look broken to others.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	a.ready.err = nil
	if err := a.writable(ctx); err != nil {
		a.ready.err = failure(503, "NOT_READY", "Local storage is unavailable", "Check the data directory and available disk space.")
	} else if a.disk.remote != nil {
		err := a.disk.remote.check(ctx)
		a.disk.remoteOK.Store(err == nil)
		if err != nil {
			a.ready.err = &apiError{503, *archiveProblem(err)}
		}
	}
	a.ready.at = time.Now()
	return a.ready.err
}

func (a *application) metrics(w http.ResponseWriter, r *http.Request) {
	if a.options.MetricsHash != "" && digest(r.Header.Get("Authorization")) != a.options.MetricsHash {
		send(w, 401, problem{"UNAUTHORIZED", "Metrics token required", "Provide the configured metrics token."})
		return
	}
	size, count, err := a.backlog()
	if err != nil {
		writeFailure(w, err)
		return
	}
	a.mu.RLock()
	active := len(a.files)
	var pending int
	groups := map[string]int{}
	for _, p := range a.files {
		if a.disk.remote != nil && p.UploadedAt == 0 {
			pending++
		}
		groups[tenantOrDefault(p.Tenant)+"\x00"+p.Service+"\x00"+p.Start.Format("2006010215")]++
	}
	a.mu.RUnlock()
	var candidates int
	for _, n := range groups {
		if n >= 4 {
			candidates++
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	metric := func(name, kind string, value any) {
		fmt.Fprintf(w, "# TYPE cairn_%s %s\ncairn_%s %v\n", name, kind, name, value)
	}
	m := &a.stats
	metric("ingested_total", "counter", m.accepted.Load())
	metric("rejected_total", "counter", m.rejected.Load())
	metric("duplicates_total", "counter", m.duplicates.Load())
	metric("parse_errors_total", "counter", m.parsedBad.Load())
	metric("wal_bytes", "gauge", size)
	metric("truncated_total", "counter", m.truncated.Load())
	metric("wal_segments", "gauge", count)
	leaseHealthy := 0
	if a.assertWriterLease() == nil {
		leaseHealthy = 1
	}
	metric("writer_lease_healthy", "gauge", leaseHealthy)
	metric("writer_epoch", "gauge", a.writerLease.Epoch)
	mirrored, healthy := 0, 0
	if a.mirror != nil {
		mirrored = 1
		if a.mirror.available() == nil {
			healthy = 1
		}
	}
	metric("wal_mirror_enabled", "gauge", mirrored)
	metric("wal_mirror_ready", "gauge", healthy)
	metric("writes_in_flight", "gauge", len(a.writing)+len(a.smallWrites))
	metric("grouped_requests_total", "counter", m.groupedRequests.Load())
	metric("buffer_bytes", "gauge", m.bufferedBytes.Load())
	metric("http_429_total", "counter", m.http429.Load())
	metric("http_503_total", "counter", m.http503.Load())
	if volume := diskSpace(a.root); volume != nil {
		metric("disk_total_bytes", "gauge", volume.Total)
		metric("disk_available_bytes", "gauge", volume.Free)
		metric("disk_used_bytes", "gauge", volume.Used)
	}
	metric("flushes_total", "counter", m.flushes.Load())
	metric("flush_seconds_total", "counter", float64(m.flushNanos.Load())/1e9)
	metric("parquet_files", "gauge", active)
	metric("pending_uploads", "gauge", pending)
	metric("upload_failures_total", "counter", a.disk.failures.Load())
	metric("files_set_aside", "gauge", len(a.currentTroubles()))
	failing := 0
	if _, err := a.failingSince(); err != nil {
		failing = 1
	}
	metric("maintenance_failing", "gauge", failing)
	metric("compaction_candidates", "gauge", candidates)
	metric("compactions_total", "counter", m.merges.Load())
	metric("queries_total", "counter", m.queries.Load())
	metric("queries_in_flight", "gauge", len(a.queries))
	metric("query_errors_total", "counter", m.queryFailures.Load())
	metric("unexpected_failures_total", "counter", m.panics.Load())
	metric("query_seconds_total", "counter", float64(m.queryNanos.Load())/1e9)
	metric("query_scan_bytes_total", "counter", m.queryBytes.Load())
	metric("query_cache_hits_total", "counter", m.cacheHits.Load())
	metric("query_cache_misses_total", "counter", m.cacheMisses.Load())
	metric("object_cache_hits_total", "counter", a.disk.hits.Load())
	metric("download_bytes_total", "counter", a.disk.downloaded.Load())
	metric("object_cache_misses_total", "counter", a.disk.misses.Load())
	metric("throttled_total", "counter", m.throttled.Load())
	metric("backpressure_total", "counter", m.backpressure.Load())
}
