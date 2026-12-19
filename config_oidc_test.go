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
