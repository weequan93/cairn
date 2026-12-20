package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

func signedTestJWT(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "one"})
	payload, _ := json.Marshal(claims)
	enc := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	input := enc(header) + "." + enc(payload)
	h := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + enc(sig)
}

func TestOIDCIDTokenVerification(t *testing.T) {
	key, err := generateOIDCTestKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := signedTestJWT(t, key, map[string]any{"iss": "https://issuer.test", "sub": "user-1", "tenant_id": "tenant_custom", "aud": []string{"cairn"}, "nonce": "n-1", "exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix()})
	claims, err := verifyOIDCIDToken(token, oidcProvider{Issuer: "https://issuer.test", Audience: "cairn", Keys: map[string]*rsa.PublicKey{"one": &key.PublicKey}}, "n-1", now)
	if err != nil || claims.Subject != "user-1" || claims.Tenant != "tenant_custom" {
		t.Fatalf("valid token rejected: %#v %v", claims, err)
	}
	for _, badNonce := range []string{"wrong", ""} {
		if _, err := verifyOIDCIDToken(token, oidcProvider{Issuer: "https://issuer.test", Audience: "cairn", Keys: map[string]*rsa.PublicKey{"one": &key.PublicKey}}, badNonce, now); err == nil {
			t.Fatal("bad nonce accepted")
		}
	}
	if verifyOIDCState([]byte("secret"), signOIDCState([]byte("secret"), "value", now), "other", now) {
		t.Fatal("wrong state value accepted")
	}
	if !strings.Contains(signOIDCState([]byte("secret"), "value", now), "") {
		t.Fatal("state not encoded")
	}
	state := signOIDCState([]byte("secret"), "value", now.Add(-11*time.Minute))
	if verifyOIDCState([]byte("secret"), state, "value", now) {
		t.Fatal("expired OIDC state accepted")
	}
	future := signOIDCState([]byte("secret"), "value", now.Add(11*time.Minute))
	if verifyOIDCState([]byte("secret"), future, "value", now) {
		t.Fatal("future OIDC state accepted")
	}
}

func TestOIDCDiscoveryAndJWKSParsing(t *testing.T) {
	key, err := generateOIDCTestKey()
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{"kid": "one", "kty": "RSA", "n": enc(key.N.Bytes()), "e": enc([]byte{1, 0, 1})}}})
	keys, err := parseOIDCJWKS(raw)
	if err != nil || keys["one"] == nil {
		t.Fatalf("JWKS parse failed: %v", err)
	}
	doc := []byte(`{"issuer":"https://issuer.test","authorization_endpoint":"https://issuer.test/auth","token_endpoint":"https://issuer.test/token","jwks_uri":"https://issuer.test/keys"}`)
	if _, err := parseOIDCDiscovery(doc, "https://issuer.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := parseOIDCDiscovery(doc, "https://other.test"); err == nil {
		t.Fatal("issuer mismatch accepted")
	}
}

func TestOIDCAuthorizeURLContainsBoundParameters(t *testing.T) {
	u, err := buildOIDCAuthorizeURL("https://issuer.test/auth", "client", "https://cairn.test/callback", "state-1", "nonce-1")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	for key, want := range map[string]string{"response_type": "code", "client_id": "client", "redirect_uri": "https://cairn.test/callback", "scope": "openid profile email", "state": "state-1", "nonce": "nonce-1"} {
		if q.Get(key) != want {
			t.Fatalf("%s=%q", key, q.Get(key))
		}
	}
}
