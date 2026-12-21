// Package secrets encrypts values before they are stored in MySQL (2FA
// secrets, deploy keys, webhook secrets, env vars) with AES-256-GCM.
//
// The AES key is derived from the master key (AUTOHOSTER_MASTER_KEY) with
// HKDF, so the master key itself is never used directly and other keys can
// be derived from it for other purposes later.
//
// Every value is sealed with a "context" that says where it is stored, such
// as "users.totp_secret:42". Opening it with another context fails, so an
// attacker who can write to the database can't move an encrypted value from
// one row or column to another.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// Sizes and format of a sealed value: version byte, nonce, ciphertext + tag.
const (
	masterKeyLength int    = 32
	formatVersion1  byte   = 1
	nonceLength     int    = 12
	tagLength       int    = 16
	headerLength    int    = 1 + nonceLength
	keyInfo         string = "autohoster secrets aes-256-gcm v1"
	// maxPlaintextLength keeps values far below GCM's limits and MySQL's column sizes.
	maxPlaintextLength int = 1 << 20
)

// ErrDecrypt is returned for every failure to open a value: wrong key,
// wrong context, changed or cut-off data. It never says which, so it leaks
// nothing to an attacker.
var ErrDecrypt error = errors.New("secrets: value can't be decrypted (wrong key, wrong context or changed data)")

// Box seals and opens values with one master key. It is safe for concurrent use.
type Box struct {
	aead cipher.AEAD
}

// DeriveKey derives a 32-byte key for one purpose (e.g. "autohoster csrf
// v1") from the master key with HKDF-SHA256. Different purposes give
// unrelated keys, so no key is ever used for two jobs.
func DeriveKey(masterKey []byte, purpose string) ([]byte, error) {
	if len(masterKey) != masterKeyLength {
		return nil, fmt.Errorf("secrets: master key must be %d bytes, got %d", masterKeyLength, len(masterKey))
	}
	if purpose == "" {
		return nil, errors.New("secrets: key purpose must not be empty")
	}
	var key []byte
	var err error
	key, err = hkdf.Key(sha256.New, masterKey, nil, purpose, masterKeyLength)
	if err != nil {
		return nil, fmt.Errorf("secrets: derive key: %w", err)
	}
	return key, nil
}

// NewBox derives the AES-256 key from a 32-byte master key.
func NewBox(masterKey []byte) (*Box, error) {
	var key []byte
	var err error
	key, err = DeriveKey(masterKey, keyInfo)
	if err != nil {
		return nil, err
	}
	var block cipher.Block
	block, err = aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	var aead cipher.AEAD
	aead, err = cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plaintext for the given context (e.g. "sites.deploy_key:12").
// Each call uses a new random nonce, so sealing the same value twice gives
// different results.
func (b *Box) Seal(plaintext []byte, context string) ([]byte, error) {
	if context == "" {
		return nil, errors.New("secrets: context must not be empty")
	}
	if len(plaintext) > maxPlaintextLength {
		return nil, fmt.Errorf("secrets: value is larger than %d bytes", maxPlaintextLength)
	}
	var sealed []byte = make([]byte, headerLength, headerLength+len(plaintext)+tagLength)
	sealed[0] = formatVersion1
	var nonce []byte = sealed[1:headerLength]
	var err error
	_, err = rand.Read(nonce)
	if err != nil {
		return nil, fmt.Errorf("secrets: random nonce: %w", err)
	}
	return b.aead.Seal(sealed, nonce, plaintext, additionalData(formatVersion1, context)), nil
}

// Open decrypts a value sealed with the same master key and context.
func (b *Box) Open(sealed []byte, context string) ([]byte, error) {
	if context == "" || len(sealed) < headerLength+tagLength || sealed[0] != formatVersion1 {
		return nil, ErrDecrypt
	}
	var nonce []byte = sealed[1:headerLength]
	var plaintext []byte
	var err error
	plaintext, err = b.aead.Open(nil, nonce, sealed[headerLength:], additionalData(sealed[0], context))
	if err != nil {
		return nil, ErrDecrypt
	}
	return plaintext, nil
}

// additionalData binds the format version and the context to the ciphertext.
func additionalData(version byte, context string) []byte {
	var data []byte = make([]byte, 0, 1+len(context))
	data = append(data, version)
	return append(data, context...)
}

// Context builds the standard context string "table.column:id".
func Context(table string, column string, id uint64) string {
	return fmt.Sprintf("%s.%s:%d", table, column, id)
}
