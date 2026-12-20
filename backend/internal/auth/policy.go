package auth

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed" // for the common password list
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Password length limits (NIST SP 800-63B: at least 8, we use 12; long
// passphrases allowed; no forced character classes).
const (
	MinPasswordLength int = 12
	MaxPasswordLength int = 128
	// maxPasswordBytes stops very long multi-byte input before hashing.
	maxPasswordBytes int = 4 * MaxPasswordLength
	// minDistinctRunes refuses passwords like "aaaaaaaaaaaa" or "121212121212".
	minDistinctRunes int = 5
)

// commonPasswordsGzip is Django's list of 20,000 common passwords
// (django/contrib/auth/common-passwords.txt.gz, BSD-3-Clause, see
// common-passwords.LICENSE). It is checked offline; nothing is sent anywhere.
//
//go:embed common-passwords.txt.gz
var commonPasswordsGzip []byte

var (
	commonPasswordsOnce sync.Once
	commonPasswords     map[string]struct{}
	commonPasswordsErr  error
)

// Errors returned by CheckPassword. The messages are shown to the user.
var (
	ErrPasswordTooShort     error = fmt.Errorf("the password must be at least %d characters", MinPasswordLength)
	ErrPasswordTooLong      error = fmt.Errorf("the password may be at most %d characters", MaxPasswordLength)
	ErrPasswordInvalid      error = errors.New("the password contains characters that aren't allowed")
	ErrPasswordCommon       error = errors.New("this password is too common; choose another one")
	ErrPasswordRepetitive   error = errors.New("this password repeats too few different characters")
	ErrPasswordHasUsername  error = errors.New("the password must not contain your username")
	ErrUsernameInvalid      error = errors.New("usernames are 3–32 characters: a–z, 0–9, _ and -, starting with a letter or digit")
	ErrUsernameReserved     error = errors.New("this username is reserved")
	errCommonPasswordsBroke error = errors.New("auth: common password list can't be read")
)

// usernamePattern is the sign-up rule for usernames.
var usernamePattern *regexp.Regexp = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{2,31}$`)

// reservedUsernames can't be registered, so nobody can pose as the system.
var reservedUsernames map[string]struct{} = map[string]struct{}{
	"admin": {}, "administrator": {}, "root": {}, "autohoster": {}, "system": {},
	"support": {}, "security": {}, "help": {}, "info": {}, "mail": {}, "postmaster": {},
	"webmaster": {}, "hostmaster": {}, "abuse": {}, "noreply": {}, "no-reply": {},
	"null": {}, "nobody": {}, "operator": {}, "owner": {}, "staff": {}, "moderator": {},
	"api": {}, "www": {}, "test": {}, "guest": {}, "anonymous": {}, "unknown": {},
	"mysql": {}, "docker": {}, "daemon": {}, "sudo": {}, "user": {}, "users": {},
}

// CheckUsername applies the sign-up rule and the reserved list.
func CheckUsername(username string) error {
	if !usernamePattern.MatchString(username) {
		return ErrUsernameInvalid
	}
	var reserved bool
	_, reserved = reservedUsernames[username]
	if reserved {
		return ErrUsernameReserved
	}
	return nil
}

// CheckPassword applies the password rules: 12–128 characters, not in the
// common password list, enough different characters, and not containing
// the username. Length counts characters after NFKC normalisation, the same
// form that is hashed.
func CheckPassword(password string, username string) error {
	if len(password) > maxPasswordBytes {
		return ErrPasswordTooLong
	}
	if !utf8.ValidString(password) {
		return ErrPasswordInvalid
	}
	var normalized string = norm.NFKC.String(password)
	for _, char := range normalized {
		if unicode.IsControl(char) {
			return ErrPasswordInvalid
		}
	}
	var length int = utf8.RuneCountInString(normalized)
	if length < MinPasswordLength {
		return ErrPasswordTooShort
	}
	if length > MaxPasswordLength {
		return ErrPasswordTooLong
	}

	var lower string = strings.ToLower(normalized)
	var common bool
	var err error
	common, err = isCommonPassword(lower)
	if err != nil {
		return err
	}
	if common {
		return ErrPasswordCommon
	}
	if countDistinctRunes(lower) < minDistinctRunes {
		return ErrPasswordRepetitive
	}
	if username != "" && strings.Contains(lower, strings.ToLower(username)) {
		return ErrPasswordHasUsername
	}
	return nil
}

// isCommonPassword looks up a lower-case password in the embedded list.
func isCommonPassword(lower string) (bool, error) {
	commonPasswordsOnce.Do(loadCommonPasswords)
	if commonPasswordsErr != nil {
		return false, commonPasswordsErr
	}
	var found bool
	_, found = commonPasswords[lower]
	return found, nil
}

// loadCommonPasswords decompresses the embedded list once.
func loadCommonPasswords() {
	var reader *gzip.Reader
	var err error
	reader, err = gzip.NewReader(bytes.NewReader(commonPasswordsGzip))
	if err != nil {
		commonPasswordsErr = errCommonPasswordsBroke
		return
	}
	defer func() { _ = reader.Close() }()
	var passwords map[string]struct{} = make(map[string]struct{}, 20000)
	var scanner *bufio.Scanner = bufio.NewScanner(reader)
	for scanner.Scan() {
		var line string = strings.TrimSpace(scanner.Text())
		if line != "" {
			passwords[strings.ToLower(line)] = struct{}{}
		}
	}
	if scanner.Err() != nil || len(passwords) == 0 {
		commonPasswordsErr = errCommonPasswordsBroke
		return
	}
	commonPasswords = passwords
}

// countDistinctRunes counts the different characters in a string.
func countDistinctRunes(text string) int {
	var seen map[rune]struct{} = make(map[rune]struct{})
	for _, char := range text {
		seen[char] = struct{}{}
	}
	return len(seen)
}
