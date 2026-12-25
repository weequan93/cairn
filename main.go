package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "0.2.3"

func main() {
	// Native libraries also create SQLite journals, Parquet and spill files.
	// Keep their permissions private even under a permissive shell umask.
	syscall.Umask(syscall.Umask(0077) | 0077)
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(320 << 20)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runCommand(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("cairn stopped", "error", err)
		os.Exit(1)
	}
}

func runCommand(ctx context.Context, args []string) error {
	command := "serve"
	if len(args) != 0 && args[0] == "help" {
		switch len(args) {
		case 1:
			args = []string{"-help"}
		case 2:
			if strings.HasPrefix(args[1], "-") || args[1] == "" {
				return errors.New("usage: cairn help [command]")
			}
			args = []string{args[1], "-help"}
		default:
			return errors.New("usage: cairn help [command]")
		}
	}
	if len(args) != 0 && (args[0] == "--version" || args[0] == "-version") {
		command, args = "version", args[1:]
	} else if len(args) != 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	switch command {
	case "upload":
		return uploadCommand(ctx, args)
	case "version":
		if len(args) > 0 && !helpRequested(args) {
			return errors.New("usage: cairn version")
		}
		fmt.Println(version)
		return nil
	case "serve", "backup", "restore", "compact", "rebuild", "verify", "recover-wal", "health":
	default:
		return fmt.Errorf("unknown command %q, see cairn -help", command)
	}
	c, err := parseConfig(command, args)
	if err != nil {
		return err
	}
	if command == "health" {
		return checkHealth(ctx, c)
	}
	if command == "recover-wal" {
		return recoverMirror(ctx, c, os.Stdout)
	}
	if command == "backup" || command == "verify" || command == "compact" {
		if err := existingStore(ctx, c.Data, c.Archive.Bucket != "" && command != "backup"); err != nil {
			return fmt.Errorf("%s: %w", command, err)
		}
	}
	if command == "backup" {
		if c.Archive.Bucket != "" && c.Output != "" {
			return errors.New("object archives back up to the configured bucket, omit -out")
		}
		if c.Archive.Bucket == "" && c.Output == "" {
			return errors.New("specify -out DIR for the local backup")
		}
	}
	cfg, remote, err := c.bucket()
	if err != nil {
		return err
	}
	if command == "rebuild" {
		bucket, _ := remote.(*s3Bucket)
		return rebuild(ctx, c, bucket, os.Stdout)
	}
	if command == "restore" {
		if c.ListCopies {
			return listCopies(ctx, remote, os.Stdout)
		}
		return restoreCopy(ctx, c.Data, remote, c.Copy, os.Stdout)
	}
	s, err := openWithLease(c.Data, cfg, remote, c.WALMirror, c.LeaseFile)
	if err != nil {
		return err
	}
	defer s.close()
	switch command {
	case "verify":
		report, err := s.verify(ctx)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	case "backup":
		if remote == nil {
			return s.backupLocal(ctx, c.Output)
		}
		if err = s.uploadPending(ctx, 0); err != nil {
			return err
		}
		return s.backupRemote(ctx)
	case "compact":
		return s.compactOffline(ctx)
	}
	return s.serve(ctx, c)
}

func (s *store) serve(parent context.Context, c configuration) error {
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return err
	}
	options, adminFile, err := c.accounts()
	if err != nil {
		return err
	}
	s.redact, err = newRedactor(c.Redact)
	s.redactOnIngest = c.RedactOnIngest
	if err != nil {
		return err
	}
	if options.OIDC.Signup == "open" && options.Contact == "" {
		slog.Warn("sign-up is open but support_contact is not set: customers cannot reach you")
	}
	if options.OIDC.Signup == "open" && options.TermsURL == "" {
		slog.Warn("sign-up is open but terms_url and privacy_url are not set")
	}
	if options.OIDC.Signup == "open" && tlsConfig == nil && len(options.Proxies) == 0 {
		slog.Warn("sign-up is open without TLS and trusted_proxies is not set: behind a proxy all customers would share one address and its limits")
	}
	s.auditDays = c.AuditDays
	s.lateWindow = time.Duration(c.LateMinutes) * time.Minute
	app := newApplication(s, options)
	listener, err := net.Listen("tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stopListeners, err := app.listeners(ctx, c, tlsConfig)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler: app.routes(), TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	protocol := "http"
	if tlsConfig != nil {
		protocol = "https"
	}
	info := []any{"version", version, "address", listener.Addr().String(), "console", protocol + "://" + listener.Addr().String() + "/console/", "data", s.root}
	if adminFile != "" {
		info = append(info, "admin_password_file", adminFile)
	}
	if options.AdminTOTPFile != "" {
		info = append(info, "admin_totp_file", options.AdminTOTPFile)
	}
	slog.Info("cairn listening", info...)
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); s.worker(ctx) }()
	alertDone := make(chan struct{})
	go func() { defer close(alertDone); app.alertWorker(ctx) }()
	closureDone := make(chan struct{})
	go func() { defer close(closureDone); app.closureWorker(ctx) }()
	done := make(chan error, 1)
	go func() {
		if tlsConfig != nil {
			done <- srv.ServeTLS(listener, "", "")
		} else {
			done <- srv.Serve(listener)
		}
	}()
	select {
	case err = <-done:
		cancel()
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 25*time.Second)
		err = srv.Shutdown(shutdown)
		stop()
		if err != nil {
			srv.Close()
		}
	}
	stopListeners()
	<-workerDone
	<-alertDone
	<-closureDone
	if err == nil && s.disk.remote != nil {
		finish, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := s.uploadPending(finish, 0); e != nil {
			slog.Warn("local data pending upload", "error", e)
		} else if e = s.backupRemote(finish); e != nil {
			slog.Warn("metadata backup pending", "error", e)
		}
	}
	return err
}
