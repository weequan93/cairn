package main

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	cairn "github.com/weequan93/cairn/sdk/go"
)

func main() {
	c, err := cairn.NewFromEnv("sdk-go")
	if err != nil {
		panic(err)
	}
	if err = c.Log(cairn.Event{Message: "go direct", TraceID: "sdk-check", Attributes: map[string]any{"test": true}}); err != nil {
		panic(err)
	}
	logger := slog.New(c.Handler(slog.LevelDebug, func(err error) { panic(err) }))
	logger.With("trace_id", "sdk-check").Warn("go slog", slog.Bool("test", true), slog.Group("details", "duration", 3*time.Second))
	if len(os.Args) >= 3 && os.Args[1] == "--test-incidents" {
		emit := func(name, trace, summary string, failure error) {
			logger.Error(summary, "trace_id", trace, "err", failure)
			if err := json.NewEncoder(os.Stdout).Encode(map[string]string{
				"name": name, "trace_id": trace, "message": failure.Error(),
			}); err != nil {
				panic(err)
			}
		}
		_, failure := base64.StdEncoding.DecodeString("aGVs!G8=")
		if failure == nil {
			panic("invalid attachment was accepted")
		}
		emit("slog", os.Args[2], "attachment rejected", failure)
		if len(os.Args) == 4 {
			// Validate both the file and the declared digest before rejecting an import.
			_, header := gzip.NewReader(strings.NewReader("no gzip header for this attachment"))
			_, digest := hex.DecodeString("f2d3a")
			if header == nil || digest == nil {
				panic("invalid attachment or digest was accepted")
			}
			emit("slog-joined", os.Args[3], "cannot import attachment", errors.Join(header, digest))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err = c.Close(ctx); err != nil {
		panic(err)
	}
}
