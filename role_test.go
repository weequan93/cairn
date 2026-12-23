package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRoleCredentialsComeFromInstanceMetadata(t *testing.T) {
	// The first answer is already close to expiry, so it has to be renewed.
	issued := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/latest/api/token":
			fmt.Fprint(w, "imds-token")
		case r.Header.Get("X-aws-ec2-metadata-token") != "imds-token":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			fmt.Fprint(w, "cairn-archive")
		case strings.HasSuffix(r.URL.Path, "/cairn-archive"):
			issued++
			life := time.Hour
			if issued == 1 {
				life = time.Millisecond
			}
			fmt.Fprintf(w, `{"Code":"Success","AccessKeyId":"key-%d","SecretAccessKey":"secret","Token":"session-%d","Expiration":%q}`, issued, issued, time.Now().Add(life).UTC().Format(time.RFC3339Nano))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	for _, name := range []string{"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(name, "")
	}
	creds := roleCredentials(srv.URL)
	for i, want := range []string{"session-1", "session-2", "session-2"} {
		v, err := creds.GetWithContext(nil)
		if err != nil || v.SessionToken != want {
			t.Fatalf("request %d used %q: %v", i, v.SessionToken, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRoleCredentialsConfiguration(t *testing.T) {
	role := archiveConfig{Bucket: "logs", Region: "ap-southeast-1", Credentials: "role"}
	if _, err := newBucket(role, "", "", ""); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*archiveConfig){
		"other store":   func(c *archiveConfig) { c.Type, c.Endpoint = "r2", "https://account.r2.cloudflarestorage.com" },
		"other host":    func(c *archiveConfig) { c.Endpoint = "https://s3.amazonaws.com.example.test" },
		"unknown value": func(c *archiveConfig) { c.Credentials = "auto" },
	} {
		cfg := role
		change(&cfg)
		if _, err := newBucket(cfg, "", "", ""); err == nil {
			t.Fatal("accepted " + name)
		}
	}
	if _, err := newBucket(role, "access", "secret", ""); err == nil {
		t.Fatal("accepted a role together with access keys")
	}
	if _, err := newBucket(archiveConfig{Bucket: "logs"}, "", "", ""); err == nil {
		t.Fatal("used a role without being asked to")
	}
	t.Setenv("CAIRN_S3_BUCKET", "logs")
	t.Setenv("CAIRN_S3_CREDENTIALS", "role")
	for _, name := range []string{"CAIRN_S3_ACCESS_KEY", "CAIRN_S3_SECRET_KEY", "CAIRN_S3_SESSION_TOKEN"} {
		t.Setenv(name, "")
		t.Setenv(name+"_FILE", "")
	}
	cfg, err := parseConfig("serve", nil)
	if err == nil {
		_, _, err = cfg.bucket()
	}
	if err != nil {
		t.Fatal(err)
	}
}
