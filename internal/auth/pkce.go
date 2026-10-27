// Package auth signs in with ChatGPT and keeps the resulting tokens fresh.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// newVerifier returns a fresh PKCE code verifier (RFC 7636 §4.1):
// 32 random bytes as unpadded base64url, which is 43 characters.
func newVerifier() string {
	b := make([]byte, 32)
	rand.Read(b) // never returns an error since Go 1.24; it crashes instead
	return base64.RawURLEncoding.EncodeToString(b)
}

// challengeFor returns the S256 code challenge for a verifier (RFC 7636 §4.2).
func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
