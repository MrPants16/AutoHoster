package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckPassword(t *testing.T) {
	var cases []struct {
		password string
		username string
		want     error
	} = []struct {
		password string
		username string
		want     error
	}{
		{password: "correct horse battery staple", username: "sam", want: nil},
		{password: "Grüne Äpfel im Herbst", username: "sam", want: nil},
		{password: "short", username: "sam", want: ErrPasswordTooShort},
		{password: "elevenchars", username: "sam", want: ErrPasswordTooShort},
		{password: strings.Repeat("abcdefgh", 16) + "x", username: "sam", want: ErrPasswordTooLong},
		{password: strings.Repeat("ab", 600), username: "sam", want: ErrPasswordTooLong},
		{password: "aaaaaaaaaaaaaaaa", username: "sam", want: ErrPasswordRepetitive},
		{password: "121212121212", username: "sam", want: ErrPasswordRepetitive},
		{password: "my name is sam-123 ok", username: "sam-123", want: ErrPasswordHasUsername},
		{password: "My Name Is SAMANTHA!", username: "samantha", want: ErrPasswordHasUsername},
		{password: "line\nbreak in the middle", username: "sam", want: ErrPasswordInvalid},
		{password: "bad utf8 \xff\xfe here!!", username: "sam", want: ErrPasswordInvalid},
	}
	for _, testCase := range cases {
		var err error = CheckPassword(testCase.password, testCase.username)
		if !errors.Is(err, testCase.want) {
			t.Errorf("CheckPassword(%q, %q) = %v, want %v", testCase.password, testCase.username, err, testCase.want)
		}
	}
}

func TestCommonPasswordsAreRefused(t *testing.T) {
	var common bool
	var err error
	common, err = isCommonPassword("password")
	if err != nil || !common {
		t.Fatalf("the list should contain \"password\": %v %v", common, err)
	}
	if len(commonPasswords) < 19000 {
		t.Errorf("list has only %d entries", len(commonPasswords))
	}
	// Long entries from the list, checked case-insensitively.
	var refused int = 0
	for password := range commonPasswords {
		if len([]rune(password)) < MinPasswordLength || countDistinctRunes(password) < minDistinctRunes {
			continue
		}
		err = CheckPassword(strings.ToUpper(password), "")
		if !errors.Is(err, ErrPasswordCommon) {
			t.Errorf("%q (upper case) not refused: %v", password, err)
		}
		refused++
	}
	if refused == 0 {
		t.Error("no list entry is long enough to test")
	}
}

func TestCheckUsername(t *testing.T) {
	var valid []string = []string{"sam", "sam_1", "family-photos", "a1b", strings.Repeat("a", 32)}
	for _, username := range valid {
		var err error = CheckUsername(username)
		if err != nil {
			t.Errorf("%q should be valid: %v", username, err)
		}
	}
	var invalid []string = []string{"", "ab", "Sam", "-sam", "_sam", "sam!", "sam smith", "säm", strings.Repeat("a", 33), "../x"}
	for _, username := range invalid {
		var err error = CheckUsername(username)
		if !errors.Is(err, ErrUsernameInvalid) {
			t.Errorf("%q: got %v, want ErrUsernameInvalid", username, err)
		}
	}
	for _, username := range []string{"admin", "root", "autohoster", "system"} {
		var err error = CheckUsername(username)
		if !errors.Is(err, ErrUsernameReserved) {
			t.Errorf("%q: got %v, want ErrUsernameReserved", username, err)
		}
	}
}
