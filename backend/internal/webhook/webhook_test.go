package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestValidSignature(t *testing.T) {
	// The example of GitHub's documentation.
	var documented string = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	var key []byte = []byte("It's a Secret to Everybody")
	var body []byte = []byte("Hello, World!")
	if !ValidSignature(key, body, documented) {
		t.Error("GitHub's own example is refused")
	}
	var mac = hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	var digest string = hex.EncodeToString(mac.Sum(nil))
	for _, bad := range []string{"", digest, "sha1=" + digest, "sha256=", "sha256=zz", documented + "00", "sha256=" + digest[:62]} {
		if ValidSignature(key, body, bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if ValidSignature([]byte("other"), body, documented) || ValidSignature(key, []byte("Hello, World"), documented) {
		t.Error("another key or body accepted")
	}
}
