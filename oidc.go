package main

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type oidcProvider struct {
	Issuer                string
	Audience              string
	Keys                  map[string]*rsa.PublicKey
	AuthorizationEndpoint string
	TokenEndpoint         string
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

func buildOIDCAuthorizeURL(endpoint, clientID, redirectURL, state, nonce string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || clientID == "" || redirectURL == "" || state == "" || nonce == "" {
		return "", errors.New("invalid OIDC authorization request")
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURL)
	q.Set("scope", "openid profile email")
	q.Set("state", state)
	q.Set("nonce", nonce)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func parseOIDCDiscovery(raw []byte, expectedIssuer string) (oidcDiscovery, error) {
	var d oidcDiscovery
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, errors.New("invalid OIDC discovery document")
	}
	issuer, err := url.Parse(d.Issuer)
	if err != nil || d.Issuer != expectedIssuer || issuer.Scheme != "https" || issuer.Host == "" || d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return d, errors.New("OIDC discovery issuer or endpoints are invalid")
	}
	for _, endpoint := range []string{d.AuthorizationEndpoint, d.TokenEndpoint, d.JWKSURI} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return d, errors.New("OIDC discovery endpoint must be HTTPS")
		}
	}
	return d, nil
}

func parseOIDCJWKS(raw []byte) (map[string]*rsa.PublicKey, error) {
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Keys) == 0 {
		return nil, errors.New("invalid OIDC JWKS")
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	// Providers also list keys for other algorithms and purposes.
	for _, item := range doc.Keys {
		kid, _ := item["kid"].(string)
		if key, err := rsaPublicKeyFromJWK(item); err == nil && kid != "" && item["use"] != "enc" {
			keys[kid] = key
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("OIDC JWKS has no RSA signing key")
	}
	return keys, nil
}

type oidcClaims struct {
	Issuer   string `json:"iss"`
	Subject  string `json:"sub"`
	Audience any    `json:"aud"`
	Nonce    string `json:"nonce"`
	Expires  int64  `json:"exp"`
	Issued   int64  `json:"iat"`
	Tenant   string `json:"tenant_id"`
	Email    string `json:"email"`
	// Some providers send "true" as a string.
	EmailVerified any `json:"email_verified"`
}

// verifiedEmail is the address the provider vouches for, or "".
func (c oidcClaims) verifiedEmail() string {
	email, ok := normalEmail(c.Email)
	if !ok || c.EmailVerified != true && c.EmailVerified != "true" {
		return ""
	}
	return email
}

func decodeBase64URL(value string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(value) }

func verifyOIDCIDToken(token string, provider oidcProvider, nonce string, now time.Time) (oidcClaims, error) {
	var claims oidcClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, errors.New("invalid OIDC token format")
	}
	headerRaw, err := decodeBase64URL(parts[0])
	if err != nil {
		return claims, errors.New("invalid OIDC header")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(headerRaw, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return claims, errors.New("OIDC token must use RS256 with kid")
	}
	key := provider.Keys[header.Kid]
	if key == nil {
		return claims, errors.New("unknown OIDC signing key")
	}
	signature, err := decodeBase64URL(parts[2])
	if err != nil {
		return claims, errors.New("invalid OIDC signature")
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, hash[:], signature); err != nil {
		return claims, errors.New("invalid OIDC signature")
	}
	payload, err := decodeBase64URL(parts[1])
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return claims, errors.New("invalid OIDC claims")
	}
	if claims.Issuer != provider.Issuer || claims.Subject == "" || claims.Expires <= now.Unix() || claims.Issued > now.Add(5*time.Minute).Unix() {
		return claims, errors.New("invalid OIDC issuer or time claims")
	}
	if !audienceMatches(claims.Audience, provider.Audience) || claims.Nonce != nonce {
		return claims, errors.New("invalid OIDC audience or nonce")
	}
	return claims, nil
}

func audienceMatches(value any, expected string) bool {
	switch v := value.(type) {
	case string:
		return v == expected
	case []any:
		for _, item := range v {
			if item == expected {
				return true
			}
		}
	}
	return false
}

func rsaPublicKeyFromJWK(k map[string]any) (*rsa.PublicKey, error) {
	if k["kty"] != "RSA" {
		return nil, errors.New("OIDC JWK is not RSA")
	}
	nRaw, nOK := k["n"].(string)
	eRaw, eOK := k["e"].(string)
	if !nOK || !eOK {
		return nil, errors.New("OIDC JWK missing modulus or exponent")
	}
	nBytes, err := decodeBase64URL(nRaw)
	if err != nil {
		return nil, err
	}
	eBytes, err := decodeBase64URL(eRaw)
	if err != nil || len(eBytes) == 0 {
		return nil, errors.New("invalid OIDC exponent")
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	if e < 2 {
		return nil, errors.New("invalid OIDC exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}

func signOIDCState(secret []byte, value string, now time.Time) string {
	body := fmt.Sprintf("%d:%s", now.Unix(), value)
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString([]byte(body + ":" + base64.RawURLEncoding.EncodeToString(h.Sum(nil))))
}

func verifyOIDCState(secret []byte, state, value string, now time.Time) bool {
	raw, err := base64.RawURLEncoding.DecodeString(state)
	if err != nil {
		return false
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 3 || parts[1] != value {
		return false
	}
	unix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	issued := time.Unix(unix, 0)
	if now.Sub(issued) > 10*time.Minute || issued.Sub(now) > 10*time.Minute {
		return false
	}
	body := parts[0] + ":" + parts[1]
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(body))
	expected, err := base64.RawURLEncoding.DecodeString(parts[2])
	return err == nil && hmac.Equal(expected, h.Sum(nil))
}

func generateOIDCTestKey() (*rsa.PrivateKey, error)          { return rsa.GenerateKey(rand.Reader, 2048) }
func marshalRSAPublicKey(key *rsa.PublicKey) ([]byte, error) { return x509.MarshalPKIXPublicKey(key) }
