// Package auth holds the login building blocks: password hashing and rules,
// random tokens for sessions, invites and reset links, and TOTP 2FA codes.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// PasswordParams are the argon2id settings.
type PasswordParams struct {
	MemoryKiB  uint32
	Iterations uint32
	Threads    uint8
	SaltLength uint32
	KeyLength  uint32
}

// DefaultPasswordParams are the settings for new hashes: 64 MiB memory, 3 iterations, 4 threads, 16-byte salt.
var DefaultPasswordParams PasswordParams = PasswordParams{
	MemoryKiB:  64 * 1024,
	Iterations: 3,
	Threads:    4,
	SaltLength: 16,
	KeyLength:  32,
}

// Limits for hashes read back from the database, so a changed hash can't
// make verification use huge amounts of memory or time.
const (
	maxMemoryKiB   uint32 = 1024 * 1024
	maxIterations  uint32 = 16
	maxSaltLength  int    = 64
	minSaltLength  int    = 8
	maxKeyLength   int    = 64
	minKeyLength   int    = 16
	argon2Version  int    = argon2.Version
	hashPartsCount int    = 6
)

// maxConcurrentHashes limits how many argon2id hashes run at the same time.
// Each one uses MemoryKiB of memory, so this caps the memory a burst of
// logins can use (4 × 64 MiB).
const maxConcurrentHashes int = 4

// hashSlots is the semaphore for maxConcurrentHashes.
var hashSlots chan struct{} = make(chan struct{}, maxConcurrentHashes)

// ErrInvalidHash means a stored hash can't be parsed or has unsafe settings.
var ErrInvalidHash error = errors.New("auth: invalid password hash")

// HashPassword hashes a password with argon2id and returns it in the
// standard PHC format: $argon2id$v=19$m=65536,t=3,p=4$<salt>$<hash>.
// The password is NFKC-normalised first (NIST SP 800-63B), so the same
// password typed on different keyboards gives the same hash.
func HashPassword(ctx context.Context, password string) (string, error) {
	return hashPasswordWith(ctx, password, DefaultPasswordParams)
}

func hashPasswordWith(ctx context.Context, password string, params PasswordParams) (string, error) {
	var salt []byte = make([]byte, params.SaltLength)
	var err error
	_, err = rand.Read(salt)
	if err != nil {
		return "", fmt.Errorf("auth: random salt: %w", err)
	}
	var key []byte
	key, err = deriveKey(ctx, password, salt, params, params.KeyLength)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version, params.MemoryKiB, params.Iterations, params.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks a password against a stored hash in constant time.
// needsRehash is true when the hash uses other settings than
// DefaultPasswordParams; the caller should then store a new hash after a
// successful login.
func VerifyPassword(ctx context.Context, password string, encoded string) (match bool, needsRehash bool, err error) {
	var params PasswordParams
	var salt []byte
	var want []byte
	params, salt, want, err = parseHash(encoded)
	if err != nil {
		return false, false, err
	}
	var keyLength uint32 = uint32(len(want)) // #nosec G115 -- parseHash limits the length to maxKeyLength
	var got []byte
	got, err = deriveKey(ctx, password, salt, params, keyLength)
	if err != nil {
		return false, false, err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}
	return true, params != DefaultPasswordParams, nil
}

// dummyHash is used by DummyVerify; created once on first use.
var (
	dummyHashOnce sync.Once
	dummyHash     string
)

// DummyVerify spends the same time as VerifyPassword without a real
// account. Call it when a username doesn't exist, so response times don't
// reveal which usernames exist.
func DummyVerify(ctx context.Context, password string) {
	dummyHashOnce.Do(func() {
		dummyHash, _ = HashPassword(context.Background(), "autohoster-dummy-password")
	})
	_, _, _ = VerifyPassword(ctx, password, dummyHash)
}

// deriveKey runs argon2id while holding one of the hashSlots.
func deriveKey(ctx context.Context, password string, salt []byte, params PasswordParams, keyLength uint32) ([]byte, error) {
	select {
	case hashSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-hashSlots }()
	var normalized []byte = norm.NFKC.Bytes([]byte(password))
	return argon2.IDKey(normalized, salt, params.Iterations, params.MemoryKiB, params.Threads, keyLength), nil
}

// parseHash reads a PHC argon2id string and checks its settings are safe.
func parseHash(encoded string) (PasswordParams, []byte, []byte, error) {
	var parts []string = strings.Split(encoded, "$")
	if len(parts) != hashPartsCount || parts[0] != "" || parts[1] != "argon2id" {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}
	if parts[2] != "v="+strconv.Itoa(argon2Version) {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}

	var params PasswordParams
	var memory uint64
	var iterations uint64
	var threads uint64
	var err error
	memory, iterations, threads, err = parseHashSettings(parts[3])
	if err != nil {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}
	if memory < 8*threads || memory > uint64(maxMemoryKiB) || iterations < 1 || iterations > uint64(maxIterations) || threads < 1 || threads > 255 {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}
	params.MemoryKiB = uint32(memory)      // #nosec G115 -- checked against maxMemoryKiB above
	params.Iterations = uint32(iterations) // #nosec G115 -- checked against maxIterations above
	params.Threads = uint8(threads)        // #nosec G115 -- checked ≤ 255 above

	var salt []byte
	var key []byte
	salt, err = base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLength || len(salt) > maxSaltLength {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}
	key, err = base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(key) < minKeyLength || len(key) > maxKeyLength {
		return PasswordParams{}, nil, nil, ErrInvalidHash
	}
	params.SaltLength = uint32(len(salt)) // #nosec G115 -- at most maxSaltLength
	params.KeyLength = uint32(len(key))   // #nosec G115 -- at most maxKeyLength
	return params, salt, key, nil
}

// parseHashSettings reads "m=65536,t=3,p=4" (exactly in this order).
func parseHashSettings(text string) (uint64, uint64, uint64, error) {
	var fields []string = strings.Split(text, ",")
	if len(fields) != 3 {
		return 0, 0, 0, ErrInvalidHash
	}
	var values [3]uint64
	var names [3]string = [3]string{"m=", "t=", "p="}
	for index, field := range fields {
		var digits string
		var found bool
		digits, found = strings.CutPrefix(field, names[index])
		if !found {
			return 0, 0, 0, ErrInvalidHash
		}
		var value uint64
		var err error
		value, err = strconv.ParseUint(digits, 10, 32)
		if err != nil {
			return 0, 0, 0, ErrInvalidHash
		}
		values[index] = value
	}
	return values[0], values[1], values[2], nil
}
