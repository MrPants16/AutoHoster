package auth

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestNewTokenAndHash(t *testing.T) {
	var token string
	var hash []byte
	var err error
	token, hash, err = NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 43 || strings.ContainsAny(token, "+/=") {
		t.Errorf("token %q should be 43 URL-safe characters", token)
	}
	if len(hash) != TokenHashLength {
		t.Errorf("hash has %d bytes", len(hash))
	}
	var again []byte
	again, err = HashToken(token)
	if err != nil || !bytes.Equal(again, hash) {
		t.Errorf("HashToken must give the stored hash: %v", err)
	}
}

func TestTokensAreUnique(t *testing.T) {
	var seen map[string]bool = make(map[string]bool)
	for index := 0; index < 1000; index++ {
		var token string
		var err error
		token, _, err = NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if seen[token] {
			t.Fatal("duplicate token")
		}
		seen[token] = true
	}
}

func TestHashTokenRejectsMalformed(t *testing.T) {
	var token string
	var err error
	token, _, err = NewToken()
	if err != nil {
		t.Fatal(err)
	}
	var cases []string = []string{
		"",
		token[:42],
		token + "A",
		strings.Repeat("!", 43),
		strings.Replace(token, token[:1], "+", 1),
		token[:42] + "=",
	}
	for _, bad := range cases {
		_, err = HashToken(bad)
		if !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%q: got %v, want ErrInvalidToken", bad, err)
		}
	}
}
