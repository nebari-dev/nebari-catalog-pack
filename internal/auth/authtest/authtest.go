// Package authtest provides a throwaway RS256 signing key, a JWKS endpoint and
// a token minter for tests of code that verifies Keycloak-style access tokens.
package authtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// KeyID is the kid stamped on tokens and published in the JWKS.
const KeyID = "test-key"

// Issuer signs tokens and serves the matching JWKS.
type Issuer struct {
	Key     *rsa.PrivateKey
	JWKSURL string
	server  *httptest.Server
}

// NewIssuer generates a key and starts a JWKS server that is closed when the
// test ends.
func NewIssuer(t testing.TB) *Issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	iss := &Issuer{Key: key}
	jwks := map[string]any{"keys": []map[string]string{JWK(&key.PublicKey, KeyID)}}
	iss.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(iss.server.Close)
	iss.JWKSURL = iss.server.URL
	return iss
}

// JWK renders an RSA public key as a JSON Web Key.
func JWK(pub *rsa.PublicKey, kid string) map[string]string {
	return map[string]string{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": kid,
		"n":   b64(pub.N.Bytes()),
		"e":   b64(big.NewInt(int64(pub.E)).Bytes()),
	}
}

// Sign returns a compact RS256 JWT carrying claims, signed with the issuer key.
func (i *Issuer) Sign(t testing.TB, claims map[string]any) string {
	t.Helper()
	return SignWith(t, i.Key, claims)
}

// SignWith signs claims with an arbitrary key (for wrong-key tests).
func SignWith(t testing.TB, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": KeyID})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signingInput := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + b64(sig)
}

// Claims returns a valid claim set for issuer/clientID that expires an hour
// after now and carries groups.
func Claims(issuer, clientID string, now time.Time, groups ...string) map[string]any {
	return map[string]any{
		"iss":                issuer,
		"sub":                "user-1",
		"aud":                "account",
		"azp":                clientID,
		"iat":                now.Unix(),
		"exp":                now.Add(time.Hour).Unix(),
		"preferred_username": "alice",
		"groups":             groups,
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
