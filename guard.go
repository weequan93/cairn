package main

import (
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
)

// A mistake in the code that handles one request or one organisation must not
// end the process, which serves all of them. net/http recovers only what runs
// on the goroutine of a request, so everything else passes through guard.

var errPanicked = errors.New("unexpected failure, see the service log")

// guard turns a panic of work into an error. Locks that work takes have to be
// released with defer.
func (s *store) guard(where string, work func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = s.panicked(where, cause)
		}
	}()
	return work()
}

// panicked records a recovered panic. Call it from the deferred function.
func (s *store) panicked(where string, cause any) error {
	s.stats.panics.Add(1)
	slog.Error("unexpected failure", "in", where, "cause", cause, "stack", string(debug.Stack()))
	return errPanicked
}

// recoverHTTP answers a request whose handler panicked. What has been sent in
// part is cut off instead, so that nobody takes it for complete.
func (s *store) recoverHTTP(w *observedResponse, r *http.Request) {
	cause := recover()
	if cause == nil {
		return
	}
	if cause == http.ErrAbortHandler {
		panic(cause)
	}
	s.panicked(r.Method+" "+r.URL.Path, cause)
	if w.started {
		panic(http.ErrAbortHandler)
	}
	for _, name := range []string{"Content-Length", "Content-Encoding", "Content-Disposition"} {
		w.Header().Del(name)
	}
	send(w, 500, internalError)
}
