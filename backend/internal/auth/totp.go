package auth

import (
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- TOTP (RFC 6238) uses HMAC-SHA1, which every authenticator app expects; HMAC-SHA1 is not broken
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"net/url"
	"strings"
	"time"
)

// TOTP settings: the defaults every authenticator app understands.
const (
	totpSecretBytes int           = 20 // 160 bits, as RFC 4226 recommends
	totpDigits      int           = 6
	totpPeriod      time.Duration = 30 * time.Second
	// totpSkewSteps accepts the code before and after the current one, for
	// clocks that are a little off (±30 s).
	totpSkewSteps int64  = 1
	totpModulo    uint32 = 1_000_000 // 10^totpDigits
)

// totpEncoding is base32 without padding, as authenticator apps expect.
var totpEncoding *base32.Encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret returns a new random 160-bit TOTP secret. Store it encrypted
// (secrets.Box) and never show it again after 2FA setup.
func NewTOTPSecret() ([]byte, error) {
	return NewRandomBytes(totpSecretBytes)
}

// TOTPSecretText is the secret as base32, for typing it into an app by hand.
func TOTPSecretText(secret []byte) string {
	return totpEncoding.EncodeToString(secret)
}

// TOTPURI returns the otpauth:// link that the setup QR code contains.
func TOTPURI(secret []byte, issuer string, account string) string {
	var label string = url.PathEscape(issuer + ":" + account)
	var query url.Values = url.Values{}
	query.Set("secret", TOTPSecretText(secret))
	query.Set("issuer", issuer)
	query.Set("algorithm", "SHA1")
	query.Set("digits", fmt.Sprint(totpDigits))
	query.Set("period", fmt.Sprint(int(totpPeriod/time.Second)))
	return "otpauth://totp/" + label + "?" + query.Encode()
}

// VerifyTOTP checks a 6-digit code (spaces are ignored) at time now. It
// accepts the current time step and one step before and after.
//
// lastUsedStep is the step of the last code this account used (0 if none).
// A code from that step or an earlier one is refused, so a code that was
// seen once (e.g. over someone's shoulder) can't be used again. On success
// the caller stores the returned step as the new lastUsedStep.
func VerifyTOTP(secret []byte, code string, now time.Time, lastUsedStep int64) (step int64, ok bool) {
	var cleaned string = strings.ReplaceAll(code, " ", "")
	if len(cleaned) != totpDigits || len(secret) == 0 {
		return 0, false
	}
	for _, char := range cleaned {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	var current int64 = now.Unix() / int64(totpPeriod/time.Second)
	var matchedStep int64 = 0
	var matched int = 0
	// Check every candidate step without stopping early, so timing doesn't
	// show which step matched.
	for candidate := current - totpSkewSteps; candidate <= current+totpSkewSteps; candidate++ {
		if candidate <= 0 {
			continue
		}
		var expected string = totpCode(secret, candidate)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(cleaned)) == 1 && candidate > lastUsedStep {
			matchedStep = candidate
			matched = 1
		}
	}
	return matchedStep, matched == 1
}

// totpCode computes the code for one time step (RFC 4226 HOTP with the step
// as the counter).
func totpCode(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step)) // #nosec G115 -- steps are positive (checked by the caller)
	var mac hash.Hash = hmac.New(sha1.New, secret)
	_, _ = mac.Write(counter[:])
	var sum []byte = mac.Sum(nil)
	var offset byte = sum[len(sum)-1] & 0x0f
	var value uint32 = binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, value%totpModulo)
}

// GenerateTOTP returns the current code for a secret, as an authenticator
// app shows it. AutoHoster itself only verifies codes; this is for tests and
// tools.
func GenerateTOTP(secret []byte, now time.Time) string {
	return totpCode(secret, now.Unix()/int64(totpPeriod/time.Second))
}
