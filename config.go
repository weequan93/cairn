package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type configuration struct {
	Assistant      assistantConfig `json:"assistant"`
	LateMinutes    int             `json:"late_minutes"`
	AuditDays      int             `json:"audit_days"`
	Redact         []string        `json:"redact_patterns"`
	RedactOnIngest bool            `json:"redact_on_ingest"`
	Data           string          `json:"data"`
	WALMirror      string          `json:"wal_mirror"`
	LeaseFile      string          `json:"lease_file"`
	Host           string          `json:"listen"`
	Port           int             `json:"port"`
	Project        string          `json:"project"`
	Environment    string          `json:"environment"`
	PublicURL      string          `json:"public_url"`
	TermsURL       string          `json:"terms_url"`
	PrivacyURL     string          `json:"privacy_url"`
	TermsVersion   string          `json:"terms_version"`
	Contact        string          `json:"support_contact"`
	OIDC           oidcConfig      `json:"oidc"`
	Stripe         stripeConfig    `json:"stripe"`
	Mail           mailConfig      `json:"mail"`
	Cert           string          `json:"tls_cert"`
	Key            string          `json:"tls_key"`
	Insecure       bool            `json:"allow_http"`
	GRPC           int             `json:"grpc_port"`
	SyslogUDP      int             `json:"syslog_udp"`
	SyslogTCP      int             `json:"syslog_tcp"`
	SyslogTLS      int             `json:"syslog_tls"`
	SyslogPeers    []string        `json:"syslog_peers"`
	Proxies        []string        `json:"trusted_proxies"`
	Archive        archiveConfig   `json:"storage"`
	Output         string          `json:"-"`
	Selection      string          `json:"-"`
	Copy           string          `json:"-"`
	ListCopies     bool            `json:"-"`
	Live           bool            `json:"-"`
}

type oidcConfig struct {
	Issuer       string `json:"issuer"`
	Audience     string `json:"audience"`
	ClientID     string `json:"client_id"`
	RedirectURL  string `json:"redirect_url"`
	ClientSecret string `json:"-"`
	// Signup lets accounts join by themselves: "invite" or "open". Empty keeps
	// membership managed by hand.
	Signup string `json:"signup"`
	// Providers are offered as separate sign-in buttons, passed to a Cognito
	// user pool as identity_provider.
	Providers []string `json:"providers"`
	// LogoutURL ends the provider's session too.
	LogoutURL string `json:"logout_url"`
}

func env(name string, defaultValue string) string {
	if value, ok := os.LookupEnv("CAIRN_" + name); ok {
		return value
	}
	return defaultValue
}

func helpRequested(args []string) bool {
	return len(args) == 1 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help")
}

func parseConfig(command string, args []string) (configuration, error) {
	cfg := configuration{LateMinutes: 60, AuditDays: 365, Host: "127.0.0.1", Port: 4318, Data: "data", Project: "Cairn", Environment: "local", Archive: archiveConfig{Prefix: "cairn/", HotMinutes: 15, CacheMB: 256}}
	// Keep help usable even if the configured instance cannot start.
	if helpRequested(args) {
		flags := configFlags(command, &cfg)
		flags.Usage()
		return cfg, flag.ErrHelp
	}
	file := env("CONFIG", "")
	for i, arg := range args {
		if arg == "-config" || arg == "--config" {
			if i+1 < len(args) {
				file = args[i+1]
			}
		} else if v, ok := strings.CutPrefix(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "config="); ok {
			file = v
		}
	}
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return cfg, err
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err = d.Decode(&cfg); err != nil {
			return cfg, err
		}
		if d.Decode(new(any)) != io.EOF {
			return cfg, errors.New("expected one JSON configuration object")
		}
	}
	for name, to := range map[string]*string{
		"WAL_MIRROR":  &cfg.WALMirror,
		"LEASE_FILE":  &cfg.LeaseFile,
		"LOCAL_MODEL": &cfg.Assistant.Model, "LOCAL_ENDPOINT": &cfg.Assistant.Endpoint,
		"DATA": &cfg.Data, "LISTEN": &cfg.Host, "PROJECT": &cfg.Project, "ENV": &cfg.Environment,
		"TLS_CERT": &cfg.Cert, "TLS_KEY": &cfg.Key, "PUBLIC_URL": &cfg.PublicURL, "TERMS_URL": &cfg.TermsURL, "PRIVACY_URL": &cfg.PrivacyURL, "TERMS_VERSION": &cfg.TermsVersion, "SUPPORT_CONTACT": &cfg.Contact,
		"S3_TYPE": &cfg.Archive.Type, "S3_BUCKET": &cfg.Archive.Bucket, "S3_ENDPOINT": &cfg.Archive.Endpoint,
		"S3_REGION": &cfg.Archive.Region, "S3_PREFIX": &cfg.Archive.Prefix, "S3_CREDENTIALS": &cfg.Archive.Credentials,
	} {
		*to = env(name, *to)
	}
	cfg.OIDC.ClientSecret = env("OIDC_CLIENT_SECRET", "")
	for name, to := range map[string]*int{
		"PORT": &cfg.Port, "GRPC_PORT": &cfg.GRPC, "SYSLOG_UDP": &cfg.SyslogUDP, "SYSLOG_TCP": &cfg.SyslogTCP, "SYSLOG_TLS": &cfg.SyslogTLS,
		"LATE_MINUTES": &cfg.LateMinutes, "AUDIT_DAYS": &cfg.AuditDays, "HOT_MINUTES": &cfg.Archive.HotMinutes, "CACHE_MB": &cfg.Archive.CacheMB,
	} {
		v, err := strconv.Atoi(env(name, strconv.Itoa(*to)))
		if err != nil {
			return cfg, fmt.Errorf("CAIRN_%s must be an integer", name)
		}
		*to = v
	}
	for name, to := range map[string]*bool{"ALLOW_HTTP": &cfg.Insecure, "S3_ALLOW_HTTP": &cfg.Archive.AllowHTTP, "REDACT_ON_INGEST": &cfg.RedactOnIngest} {
		v, err := strconv.ParseBool(env(name, strconv.FormatBool(*to)))
		if err != nil {
			return cfg, fmt.Errorf("CAIRN_%s must be a boolean", name)
		}
		*to = v
	}
	if peers := env("SYSLOG_PEERS", ""); peers != "" {
		cfg.SyslogPeers = strings.Split(peers, ",")
	}
	if proxies := env("TRUSTED_PROXIES", ""); proxies != "" {
		cfg.Proxies = strings.Split(proxies, ",")
	}
	if command == "health" {
		cfg.Insecure = true // it only asks a server that already runs
	}
	flags := configFlags(command, &cfg)
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	if flags.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if err := cfg.Assistant.validate(); err != nil {
		return cfg, err
	}
	if _, err := parseProxies(cfg.Proxies); err != nil {
		return cfg, err
	}
	if cfg.AuditDays != 0 && (cfg.AuditDays < 30 || cfg.AuditDays > 36500) {
		return cfg, errors.New("audit_days must be 0 (keep all) or 30 to 36500")
	}
	if cfg.LateMinutes < 1 || cfg.LateMinutes > 525600 {
		return cfg, errors.New("late_minutes must be between 1 and 525600")
	}
	ip := net.ParseIP(cfg.Host)
	if ip == nil || cfg.Data == "" {
		return cfg, errors.New("specify a listen IP and data directory")
	}
	for _, n := range []int{cfg.Port, cfg.GRPC, cfg.SyslogUDP, cfg.SyslogTCP, cfg.SyslogTLS} {
		if n < 0 || n > 65535 {
			return cfg, errors.New("invalid listener port")
		}
	}
	if (cfg.Cert == "") != (cfg.Key == "") || cfg.SyslogTLS > 0 && cfg.Cert == "" {
		return cfg, errors.New("configure both a TLS certificate and key")
	}
	if !ip.IsLoopback() && !cfg.Insecure && (cfg.Cert == "" || cfg.SyslogUDP != 0 || cfg.SyslogTCP != 0) {
		return cfg, errors.New("non-loopback listeners require TLS or explicit -allow-http")
	}
	if !ip.IsLoopback() && (cfg.SyslogUDP+cfg.SyslogTCP+cfg.SyslogTLS > 0) && len(cfg.SyslogPeers) == 0 {
		return cfg, errors.New("set syslog_peers CIDRs for non-loopback Syslog")
	}
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" || strings.ContainsAny(u.Host, "'\"$\x60 ") {
			return cfg, errors.New("public_url must be an HTTP(S) origin")
		}
		cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")
	}
	for name, value := range map[string]string{"terms_url": cfg.TermsURL, "privacy_url": cfg.PrivacyURL} {
		if u, err := url.Parse(value); value != "" && (err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil) {
			return cfg, fmt.Errorf("%s must be an HTTP(S) address", name)
		}
	}
	contact, err := contactLink(cfg.Contact)
	if err != nil {
		return cfg, err
	}
	cfg.Contact = contact
	if (cfg.TermsURL == "") != (cfg.PrivacyURL == "") {
		return cfg, errors.New("set both terms_url and privacy_url")
	}
	// What a person agreed to can only be shown later if it has a version.
	if (cfg.TermsURL == "") != (cfg.TermsVersion == "") || cfg.TermsVersion != "" && !validName(cfg.TermsVersion, 64) {
		return cfg, errors.New("terms_url needs terms_version, for example the date of the terms, up to 64 bytes")
	}
	if cfg.OIDC.Issuer != "" || cfg.OIDC.Audience != "" || cfg.OIDC.ClientID != "" || cfg.OIDC.RedirectURL != "" || cfg.OIDC.ClientSecret != "" {
		if cfg.OIDC.Issuer == "" || cfg.OIDC.Audience == "" || cfg.OIDC.ClientID == "" || cfg.OIDC.RedirectURL == "" || cfg.OIDC.ClientSecret == "" {
			return cfg, errors.New("OIDC requires issuer, audience, client_id, redirect_url and CAIRN_OIDC_CLIENT_SECRET")
		}
		issuer, err := url.Parse(cfg.OIDC.Issuer)
		if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
			return cfg, errors.New("oidc.issuer must be an HTTPS origin")
		}
		redirect, err := url.Parse(cfg.OIDC.RedirectURL)
		loopback := err == nil && redirect.Scheme == "http" && (redirect.Hostname() == "127.0.0.1" || redirect.Hostname() == "localhost")
		if err != nil || redirect.Host == "" || redirect.Scheme != "https" && !loopback || redirect.User != nil || redirect.RawQuery != "" || redirect.Fragment != "" {
			return cfg, errors.New("oidc.redirect_url must be an HTTPS callback or loopback HTTP callback")
		}
		if s := cfg.OIDC.Signup; s != "" && s != "off" && s != "invite" && s != "open" {
			return cfg, errors.New("oidc.signup must be off, invite or open")
		}
		if len(cfg.OIDC.Providers) > 8 || slices.ContainsFunc(cfg.OIDC.Providers, func(name string) bool { return !validName(name, 64) }) {
			return cfg, errors.New("oidc.providers holds at most 8 provider names")
		}
		if cfg.OIDC.LogoutURL != "" {
			logout, err := url.Parse(cfg.OIDC.LogoutURL)
			if err != nil || logout.Scheme != "https" || logout.Host == "" || logout.User != nil {
				return cfg, errors.New("oidc.logout_url must be an HTTPS address")
			}
		}
	}
	return cfg, nil
}

func configFlags(command string, cfg *configuration) *flag.FlagSet {
	flags := flag.NewFlagSet("cairn "+command, flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `Cairn · 寻迹

Usage: cairn [command] [options]
  serve      Run the server and console (default)
  upload     Import a file, standard input or an S3 prefix
  backup     Save a local copy with -out DIR or snapshot the configured archive
  restore    Restore the archive catalog into an empty -data DIR
  verify     Check an existing catalog and its data files
  compact    Rewrite small files and complete pending cleanup
  rebuild    List recovery candidates, or rebuild with -files LIST -out DIR
  recover-wal  List mirrored batches, or recover a reviewed list to an empty local directory
  health     Ask the running server whether it works, for container health checks
  version    Print the installed version

Stop the writer before offline maintenance. Use 'cairn help COMMAND' for options.`)
		fmt.Fprintf(flags.Output(), "\nOptions for %s:\n", command)
		flags.PrintDefaults()
	}
	flags.String("config", "", "JSON configuration file")
	flags.StringVar(&cfg.Data, "data", cfg.Data, "private data directory")
	if command != "restore" && command != "rebuild" {
		flags.StringVar(&cfg.WALMirror, "wal-mirror", cfg.WALMirror, "optional private WAL directory on a separate disk")
		flags.StringVar(&cfg.LeaseFile, "lease-file", cfg.LeaseFile, "optional shared writer lease file")
	}
	flags.BoolVar(&cfg.Insecure, "allow-http", cfg.Insecure, "explicitly permit plaintext on a non-loopback address")
	if command == "restore" {
		flags.BoolVar(&cfg.ListCopies, "list", false, "list the earlier catalog copies instead of restoring")
		flags.StringVar(&cfg.Copy, "copy", "", "restore this earlier copy instead of the newest snapshot")
	}
	if command == "health" {
		flags.BoolVar(&cfg.Live, "live", false, "only check that the server answers, not its storage")
	}
	if command == "serve" || command == "health" {
		flags.StringVar(&cfg.Host, "listen", cfg.Host, "listen IP address")
		flags.IntVar(&cfg.Port, "port", cfg.Port, "console, OTLP/HTTP and MCP port")
		flags.StringVar(&cfg.Cert, "tls-cert", cfg.Cert, "server certificate chain")
		flags.StringVar(&cfg.Key, "tls-key", cfg.Key, "server private key")
		flags.IntVar(&cfg.GRPC, "grpc-port", cfg.GRPC, "OTLP/gRPC port (0 disables)")
		flags.IntVar(&cfg.SyslogUDP, "syslog-udp", cfg.SyslogUDP, "Syslog UDP port (0 disables)")
		flags.IntVar(&cfg.SyslogTCP, "syslog-tcp", cfg.SyslogTCP, "Syslog TCP port (0 disables)")
		flags.IntVar(&cfg.SyslogTLS, "syslog-tls", cfg.SyslogTLS, "Syslog TLS port (0 disables)")
	}
	if command == "backup" || command == "rebuild" || command == "recover-wal" {
		flags.StringVar(&cfg.Output, "out", "", "new directory for local backup or recovery")
	}
	if command == "rebuild" || command == "recover-wal" {
		flags.StringVar(&cfg.Selection, "files", "", "reviewed file list for recovery")
	}
	return flags
}

func (c configuration) tlsConfig() (*tls.Config, error) {
	if c.Cert == "" {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(c.Cert, c.Key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

func secret(name string) (string, error) {
	value := env(name, "")
	if file := env(name+"_FILE", ""); file != "" {
		if value != "" {
			return "", fmt.Errorf("provide only one of CAIRN_%s and its _FILE form", name)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		value = strings.TrimRight(string(data), "\r\n")
	}
	return value, nil
}

func (c configuration) bucket() (archiveConfig, archive, error) {
	if c.Archive.Bucket == "" {
		if c.Archive.Type != "" && c.Archive.Type != "local" || c.Archive.Endpoint != "" {
			return c.Archive, nil, errors.New("missing S3 bucket")
		}
		return c.Archive, nil, nil
	}
	keys := make([]string, 3)
	for i, name := range []string{"S3_ACCESS_KEY", "S3_SECRET_KEY", "S3_SESSION_TOKEN"} {
		v, err := secret(name)
		if err != nil {
			return c.Archive, nil, err
		}
		keys[i] = v
	}
	b, err := newBucket(c.Archive, keys[0], keys[1], keys[2])
	if err != nil {
		return c.Archive, nil, err
	}
	return b.config, b, nil
}

// On a local first run create a random administrator password without
// printing it, placing it in shell history, or baking it into a web asset.
func localPassword(dir string) (string, string, error) {
	file := filepath.Join(dir, "admin.password")
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		data = []byte(randomText(24) + "\n")
		if err := writeSecret(file, data); err != nil {
			return "", "", err
		}
	} else if err != nil {
		return "", "", err
	}
	pass := strings.TrimSpace(string(data))
	if pass == "" {
		return "", "", errors.New("empty local admin.password")
	}
	return pass, file, nil
}
func (c configuration) accounts() (appOptions, string, error) {
	opts := appOptions{Assistant: c.Assistant, Project: c.Project, Environment: c.Environment, PublicURL: c.PublicURL, TermsURL: c.TermsURL, PrivacyURL: c.PrivacyURL, TermsVersion: c.TermsVersion, Contact: c.Contact, SecureCookies: c.Cert != "" || strings.HasPrefix(c.PublicURL, "https://"), OIDC: c.OIDC}
	for name, to := range map[string]*string{"ADMIN_PASSWORD": &opts.AdminPassword, "VIEWER_PASSWORD": &opts.ViewerPassword, "WRITE_TOKEN": &opts.WriteToken, "READ_TOKEN": &opts.ReadToken} {
		v, err := secret(name)
		if err != nil {
			return opts, "", err
		}
		*to = v
	}
	proxies, err := parseProxies(c.Proxies)
	if err != nil {
		return opts, "", err
	}
	opts.Proxies = proxies
	opts.Stripe = c.Stripe
	for name, to := range map[string]*string{"STRIPE_SECRET_KEY": &opts.Stripe.SecretKey, "STRIPE_WEBHOOK_SECRET": &opts.Stripe.WebhookSecret} {
		v, err := secret(name)
		if err != nil {
			return opts, "", err
		}
		*to = v
	}
	if err := checkStripe(opts.Stripe, c.PublicURL); err != nil {
		return opts, "", err
	}
	opts.Mail = c.Mail
	mailPassword, err := secret("MAIL_PASSWORD")
	if err != nil {
		return opts, "", err
	}
	opts.Mail.Password = mailPassword
	if err := checkMail(opts.Mail, c.PublicURL); err != nil {
		return opts, "", err
	}
	var path string
	if opts.AdminPassword == "" {
		if !net.ParseIP(c.Host).IsLoopback() {
			return opts, "", errors.New("set CAIRN_ADMIN_PASSWORD or CAIRN_ADMIN_PASSWORD_FILE before listening externally")
		}
		opts.AdminPassword, path, err = localPassword(c.Data)
		if err != nil {
			return opts, "", err
		}
	}
	code, err := secret("ADMIN_TOTP_SECRET")
	if err != nil {
		return opts, "", err
	}
	// Customers reach the sign-in page, so the operator needs a second factor.
	if code == "" && (c.OIDC.Signup == "invite" || c.OIDC.Signup == "open") {
		if code, opts.AdminTOTPFile, err = localTOTP(c.Data); err != nil {
			return opts, "", err
		}
	}
	if code != "" {
		if opts.AdminTOTP, err = decodeTOTP(code); err != nil {
			return opts, "", err
		}
	}
	metrics, err := secret("METRICS_TOKEN")
	if err != nil {
		return opts, "", err
	}
	if metrics != "" {
		opts.MetricsHash = digest("Bearer " + metrics)
	} else if !net.ParseIP(c.Host).IsLoopback() {
		opts.MetricsHash = "closed" // matches no request
	}
	seen := map[string]bool{}
	for _, value := range []string{opts.AdminPassword, opts.ViewerPassword, opts.WriteToken, opts.ReadToken, metrics} {
		if value == "" {
			continue
		}
		if seen[value] {
			return opts, "", errors.New("use distinct account passwords and tokens")
		}
		seen[value] = true
	}
	return opts, path, nil
}

// contactLink turns the operator's email or web address into a link target.
func contactLink(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if address, ok := normalEmail(strings.TrimPrefix(value, "mailto:")); ok && !strings.ContainsAny(address, "?&%\"<>") {
		return "mailto:" + address, nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil {
		return "", errors.New("support_contact must be an email address or an HTTP(S) address")
	}
	return value, nil
}
