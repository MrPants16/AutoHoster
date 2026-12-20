package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

// tokenBytes is the size of every random token: 256 bits.
const tokenBytes int = 32

// TokenHashLength is the size of a token's SHA-256 hash, as stored in MySQL.
const TokenHashLength int = sha256.Size

// ErrInvalidToken means a token from a cookie or link is malformed.
var ErrInvalidToken error = errors.New("auth: invalid token")

// NewToken returns a random 256-bit token for a session cookie, invite link or
// reset link, and the SHA-256 hash to store in the database. Only the hash is
// stored, so a database leak doesn't reveal usable tokens. The token is
// base64url without padding (43 characters, safe in URLs and cookies).
func NewToken() (token string, hash []byte, err error) {
	var raw []byte = make([]byte, tokenBytes)
	_, err = rand.Read(raw)
	if err != nil {
		return "", nil, fmt.Errorf("auth: random token: %w", err)
	}
	var sum [sha256.Size]byte = sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(raw), sum[:], nil
}

// HashToken checks a token received from a browser and returns the hash to
// look up in the database. Malformed tokens are refused before any lookup.
func HashToken(token string) ([]byte, error) {
	if len(token) != base64.RawURLEncoding.EncodedLen(tokenBytes) {
		return nil, ErrInvalidToken
	}
	var raw []byte
	var err error
	raw, err = base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != tokenBytes {
		return nil, ErrInvalidToken
	}
	var sum [sha256.Size]byte = sha256.Sum256(raw)
	return sum[:], nil
}

// NewRandomBytes returns n random bytes, e.g. for a session's CSRF token.
func NewRandomBytes(n int) ([]byte, error) {
	var buffer []byte = make([]byte, n)
	var err error
	_, err = rand.Read(buffer)
	if err != nil {
		return nil, fmt.Errorf("auth: random bytes: %w", err)
	}
	return buffer, nil
}
