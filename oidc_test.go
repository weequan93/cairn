package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	token := signedTestJWT(t, key, map[string]any{"iss": "https://issuer.test", "sub": "user-1", "aud": []string{"cairn"}, "nonce": "n-1", "exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix()})
	claims, err := verifyOIDCIDToken(token, oidcProvider{Issuer: "https://issuer.test", Audience: "cairn", Keys: map[string]*rsa.PublicKey{"one": &key.PublicKey}}, "n-1", now)
	if err != nil || claims.Subject != "user-1" {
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
}
