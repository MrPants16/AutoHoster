package auth

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// rfcSecret is the SHA-1 secret from RFC 6238 Appendix B.
var rfcSecret []byte = []byte("12345678901234567890")

func TestTOTPMatchesRFC6238Vectors(t *testing.T) {
	// RFC 6238 Appendix B (SHA-1); the RFC lists 8 digits, we use the last 6.
	var vectors []struct {
		unix int64
		code string
	} = []struct {
		unix int64
		code string
	}{
		{unix: 59, code: "287082"},
		{unix: 1111111109, code: "081804"},
		{unix: 1111111111, code: "050471"},
		{unix: 1234567890, code: "005924"},
		{unix: 2000000000, code: "279037"},
		{unix: 20000000000, code: "353130"},
	}
	for _, vector := range vectors {
		var step int64 = vector.unix / 30
		var got string = totpCode(rfcSecret, step)
		if got != vector.code {
			t.Errorf("time %d: got %s, want %s", vector.unix, got, vector.code)
		}
		var matchedStep int64
		var ok bool
		matchedStep, ok = VerifyTOTP(rfcSecret, vector.code, time.Unix(vector.unix, 0), 0)
		if !ok || matchedStep != step {
			t.Errorf("time %d: VerifyTOTP = %d, %v", vector.unix, matchedStep, ok)
		}
	}
}

func TestTOTPClockSkew(t *testing.T) {
	var now time.Time = time.Unix(1234567890, 0)
	var step int64 = now.Unix() / 30
	var ok bool
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step-1), now, 0)
	if !ok {
		t.Error("previous code (30 s ago) should be accepted")
	}
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step+1), now, 0)
	if !ok {
		t.Error("next code (30 s ahead) should be accepted")
	}
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step-2), now, 0)
	if ok {
		t.Error("code from 60 s ago must be refused")
	}
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step+2), now, 0)
	if ok {
		t.Error("code from 60 s ahead must be refused")
	}
}

func TestTOTPReplayIsRefused(t *testing.T) {
	var now time.Time = time.Unix(1234567890, 0)
	var code string = totpCode(rfcSecret, now.Unix()/30)
	var step int64
	var ok bool
	step, ok = VerifyTOTP(rfcSecret, code, now, 0)
	if !ok {
		t.Fatal("first use should work")
	}
	_, ok = VerifyTOTP(rfcSecret, code, now.Add(5*time.Second), step)
	if ok {
		t.Error("the same code must not work twice")
	}
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step-1), now, step)
	if ok {
		t.Error("an older code must not work after a newer one was used")
	}
	_, ok = VerifyTOTP(rfcSecret, totpCode(rfcSecret, step+1), now.Add(30*time.Second), step)
	if !ok {
		t.Error("the next code should work")
	}
}

func TestTOTPRejectsBadInput(t *testing.T) {
	var now time.Time = time.Unix(1234567890, 0)
	var valid string = totpCode(rfcSecret, now.Unix()/30)
	var cases []string = []string{"", "12345", "1234567", "abcdef", "12345a", "١٢٣٤٥٦", "+12345", valid + "0"}
	for _, code := range cases {
		var ok bool
		_, ok = VerifyTOTP(rfcSecret, code, now, 0)
		if ok {
			t.Errorf("%q accepted", code)
		}
	}
	var ok bool
	_, ok = VerifyTOTP(rfcSecret, valid[:3]+" "+valid[3:], now, 0)
	if !ok {
		t.Error("a code with a space in the middle should be accepted")
	}
	_, ok = VerifyTOTP(nil, valid, now, 0)
	if ok {
		t.Error("empty secret must never verify")
	}
	_, ok = VerifyTOTP([]byte("another secret 1234"), valid, now, 0)
	if ok {
		t.Error("code for another secret accepted")
	}
}

func TestTOTPSecretAndURI(t *testing.T) {
	var secret []byte
	var err error
	secret, err = NewTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) != totpSecretBytes {
		t.Errorf("secret has %d bytes", len(secret))
	}
	var text string = TOTPSecretText(secret)
	if len(text) != 32 || strings.Contains(text, "=") {
		t.Errorf("base32 secret %q should be 32 characters without padding", text)
	}

	var uri string = TOTPURI(secret, "AutoHoster", "sam")
	var parsed *url.URL
	parsed, err = url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "otpauth" || parsed.Host != "totp" || parsed.Path != "/AutoHoster:sam" {
		t.Errorf("unexpected URI %s", uri)
	}
	var query url.Values = parsed.Query()
	if query.Get("secret") != text || query.Get("issuer") != "AutoHoster" || query.Get("digits") != "6" || query.Get("period") != "30" {
		t.Errorf("unexpected query in %s", uri)
	}
}

func TestGenerateTOTPMatchesVerify(t *testing.T) {
	var now time.Time = time.Unix(1234567890, 0)
	if GenerateTOTP(rfcSecret, now) != "005924" {
		t.Errorf("got %s, want 005924", GenerateTOTP(rfcSecret, now))
	}
	var ok bool
	_, ok = VerifyTOTP(rfcSecret, GenerateTOTP(rfcSecret, now), now, 0)
	if !ok {
		t.Error("generated code does not verify")
	}
}
