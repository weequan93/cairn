package cairn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientValidation(t *testing.T) {
	for _, endpoint := range []string{"http://example.org", "https://token@example.org", "https://example.org/exfil", "not a URL"} {
		if _, err := New(Config{Token: "token", URL: endpoint, Service: "app"}); err == nil {
			t.Fatal(endpoint)
		}
	}
	c, err := New(Config{Service: "svc", Token: "token", Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Log(Event{Message: strings.Repeat("a", maxEventBytes)}); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if err = c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.Log(Event{}), ErrClosed) {
		t.Fatal("admitted after close")
	}
	var received error
	slog.New(c.Handler(nil, func(e error) { received = e })).With("group", "a").WithGroup("key").Warn("late")
	if !errors.Is(received, ErrClosed) {
		t.Fatal(received)
	}
}

func TestStructuredGroups(t *testing.T) {
	values := map[string]any{}
	setAttr(values, []string{"app"}, slog.Group("db", "error", errors.New("offline")))
	if values["app"].(map[string]any)["db"].(map[string]any)["error"] != "offline" {
		t.Fatal(values)
	}
}

// The queue must survive an outage longer than a restart of the server.
func TestOutage(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	var mu sync.Mutex
	stored := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		mu.Lock()
		for _, line := range lines {
			stored[line] = true
		}
		mu.Unlock()
		fmt.Fprintf(w, `{"accepted":%d}`, len(lines))
	}))
	defer server.Close()
	c, err := New(Config{URL: server.URL, Token: "token", Service: "app", Interval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 450 {
		if err := c.Log(Event{Message: fmt.Sprint(i), Attributes: map[string]any{"ratio": math.NaN(), "call": func() {}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Flush(context.Background()); !errors.Is(err, ErrUnreachable) {
		t.Fatal(err)
	}
	down.Store(false)
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 450 {
		t.Fatal(len(stored))
	}
	down.Store(true)
	if err := c.Log(Event{Message: "last"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(context.Background()); !errors.Is(err, ErrUnreachable) {
		t.Fatal(err)
	}
}
