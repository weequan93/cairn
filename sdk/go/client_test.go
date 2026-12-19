package cairn

import (
	"context"
	"errors"
	"log/slog"
	"strings"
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
