package main

import (
	"database/sql"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaintenanceRequiresExistingStore(t *testing.T) {
	ctx := t.Context()
	for _, name := range []string{"CONFIG", "S3_BUCKET", "S3_ENDPOINT", "S3_TYPE"} {
		t.Setenv("CAIRN_"+name, "")
	}
	root := t.TempDir()
	unused := filepath.Join(root, "missing")
	for _, dir := range []string{root, unused} {
		for _, cmd := range []string{"verify", "compact", "backup"} {
			args := []string{cmd, "-data", dir}
			if cmd == "backup" {
				args = append(args, "-out", filepath.Join(root, "out"))
			}
			if err := runCommand(ctx, args); err == nil || !strings.Contains(err.Error(), "no Cairn catalog") {
				t.Errorf("unexpected result for %v: %v", args, err)
			}
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("initialized an unrelated directory", entries, err)
	}
	path := filepath.Join(root, "catalog.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE other(value TEXT); PRAGMA user_version=5"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runCommand(ctx, []string{"verify", "-data", root}); err == nil || !strings.Contains(err.Error(), "unrecognized") {
		t.Fatal("unrelated SQLite database accepted", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatal("extra files in unrelated database", entries, err)
	}
	real := t.TempDir()
	s := testStore(t, real)
	s.close()
	if err := runCommand(ctx, []string{"verify", "-data", real}); err != nil {
		t.Fatal("verification of an initialized empty project", err)
	}
	if err := existingStore(ctx, real, true); err == nil {
		t.Fatal("maintenance may not attach a local catalog to an unconfigured archive")
	}
	if err := os.Remove(filepath.Join(real, "catalog.sqlite")); err != nil {
		t.Fatal(err)
	}
	if err := existingStore(ctx, real, false); err == nil || !strings.Contains(err.Error(), "catalog missing") {
		t.Fatal("deleted catalog treated as an empty project", err)
	}
}

func TestCLIHelpAndFlagScopes(t *testing.T) {
	t.Setenv("CAIRN_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	for _, args := range [][]string{{"help"}, {"help", "verify"}, {"help", "upload"}, {"--help"}, {"backup", "-h"}} {
		if err := runCommand(t.Context(), args); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%v failed without a valid config: %v", args, err)
		}
	}
	for _, args := range [][]string{{"--version"}, {"-version"}, {"version"}} {
		if err := runCommand(t.Context(), args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"help", "no-such-command"}, {"version", "serve"}, {"help", "restore", "extra"}} {
		if err := runCommand(t.Context(), args); err == nil {
			t.Fatalf("%v: unexpected success", args)
		}
	}
	for _, cmd := range []string{"serve", "backup", "compact", "verify", "rebuild", "restore"} {
		cfg := configuration{}
		f := configFlags(cmd, &cfg)
		f.SetOutput(io.Discard)
		if (f.Lookup("out") != nil) != (cmd == "backup" || cmd == "rebuild") || (f.Lookup("files") != nil) != (cmd == "rebuild") {
			t.Fatal("irrelevant maintenance options for", cmd)
		}
	}
}
