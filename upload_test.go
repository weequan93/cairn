package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type uploadTransport func(*http.Request) (*http.Response, error)

func (f uploadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func uploadResponse(code int, content, retry string) (*http.Response, error) {
	h := http.Header{}
	if retry != "" {
		h.Set("Retry-After", retry)
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(content))}, nil
}

func fakeUploader(handler uploadTransport) *uploader {
	return &uploader{endpoint: "https://collector.invalid/ingest/ndjson", token: "test", media: "application/x-ndjson",
		importID: "sample", client: &http.Client{Transport: handler}}
}

func TestUploaderAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := time.Now()
		var sent, key string
		calls := 0
		u := fakeUploader(func(r *http.Request) (*http.Response, error) {
			calls++
			data, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("Content-Type") != "application/x-ndjson" {
				t.Fatal("incorrect metadata")
			}
			k := r.Header.Get("Idempotency-Key")
			if calls == 1 {
				sent, key = string(data), k
			}
			if sent != string(data) || k == "" || k != key {
				t.Fatal("retry changed batch identity")
			}
			switch calls {
			case 1:
				return nil, errors.New("connection lost after commit")
			case 2:
				return uploadResponse(429, "", "7")
			case 3:
				return uploadResponse(503, "", time.Now().Add(4*time.Second).UTC().Format(http.TimeFormat))
			case 4:
				return uploadResponse(502, "", "1000000")
			}
			return uploadResponse(200, `{"duplicates":2}`, "")
		})
		if err := u.send(t.Context(), 42, []byte("{}\n{}\n")); err != nil {
			t.Fatal(err)
		}
		if calls != 5 || time.Since(first) != 42*time.Second || u.total.Duplicates != 2 || u.total.Accepted != 0 {
			t.Fatal(calls, time.Since(first), u.total)
		}
	})
}

func TestUploaderFailureHandling(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		calls    int
		delay    time.Duration
		accepted int
	}{
		{"retry", 503, "", 5, 15 * time.Second, 0},
		{"cut JSON", 200, `{"accepted":`, 5, 15 * time.Second, 0},
		{"denied", 403, "", 1, 0, 0},
		{"wrong format", 200, "{}", 1, 0, 0},
		{"incomplete", 200, `{"accepted":1}`, 1, 0, 0},
		{"negative", 200, `{"accepted":2,"duplicates":-1,"rejected":1}`, 1, 0, 0},
		{"partial", 200, `{"accepted":1,"rejected":1,"errors":["invalid row"]}`, 1, 0, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				start := time.Now()
				u := fakeUploader(func(r *http.Request) (*http.Response, error) {
					calls++
					return uploadResponse(tc.status, tc.body, "")
				})
				err := u.send(t.Context(), 9, []byte("{}\n{}\n"))
				if err == nil || calls != tc.calls || time.Since(start) != tc.delay || u.total.Accepted != tc.accepted {
					t.Fatal(err, calls, time.Since(start), u.total)
				}
			})
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u := fakeUploader(func(r *http.Request) (*http.Response, error) { t.Fatal("request after cancellation"); return nil, nil })
	if err := u.send(ctx, 1, []byte("{}\n")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestUploaderSplitsAtRecordBoundaries(t *testing.T) {
	content := "a\nlonger line of text\nthree\nfour\n"
	var accepted strings.Builder
	keys := map[string]bool{}
	u := fakeUploader(func(r *http.Request) (*http.Response, error) {
		k := r.Header.Get("Idempotency-Key")
		if keys[k] {
			t.Fatalf("reused %s", k)
		}
		keys[k] = true
		raw, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if strings.Count(string(raw), "\n") > 1 || string(raw) == "large\n" {
			return uploadResponse(413, "", "")
		}
		accepted.Write(raw)
		return uploadResponse(200, `{"accepted":1}`, "")
	})
	if err := u.send(t.Context(), 1, []byte(content)); err != nil {
		t.Fatal(err)
	}
	if accepted.String() != content || u.total.Accepted != 4 {
		t.Fatal(accepted.String(), u.total)
	}
	if err := u.send(t.Context(), 5, []byte("large\n")); err == nil || !strings.Contains(err.Error(), "record 5") {
		t.Fatal(err)
	}
}
