package main

import (
	"os"
	"strings"
	"testing"
)

func TestOIDCConfigurationRequiresCompleteSecureValues(t *testing.T) {
	for _, envName := range []string{"CAIRN_OIDC_CLIENT_SECRET", "CAIRN_CONFIG", "CAIRN_PUBLIC_URL"} {
		t.Setenv(envName, "")
	}
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, []byte(`{"oidc":{"issuer":"https://id.example.test","audience":"cairn","client_id":"web","redirect_url":"https://cairn.example.test/api/v1/login/oidc"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAIRN_CONFIG", path)
	if _, err := parseConfig("serve", nil); err == nil || !strings.Contains(err.Error(), "OIDC requires") {
		t.Fatalf("expected OIDC completeness error, got %v", err)
	}
}

func TestOIDCRedirectAddressIsChecked(t *testing.T) {
	path := t.TempDir() + "/config.json"
	t.Setenv("CAIRN_CONFIG", path)
	t.Setenv("CAIRN_PUBLIC_URL", "")
	t.Setenv("CAIRN_OIDC_CLIENT_SECRET", "test")
	for address, ok := range map[string]bool{
		"https://cairn.example.test/api/v1/login/oidc": true, "http://localhost:8080/api/v1/login/oidc": true,
		"http://cairn.example.test/": false, "https://cairn.example.test:port/": false, "://": false, "https://%zz/": false,
	} {
		if err := os.WriteFile(path, []byte(`{"oidc":{"issuer":"https://id.example.test","audience":"cairn","client_id":"web","redirect_url":"`+address+`"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := parseConfig("serve", nil); (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "oidc.redirect_url") {
			t.Error(address, err)
		}
	}
}
