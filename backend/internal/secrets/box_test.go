package secrets

import (
	"bytes"
	"errors"
	"testing"
)

func testKey(fill byte) []byte {
	return bytes.Repeat([]byte{fill}, masterKeyLength)
}

func newTestBox(t *testing.T, fill byte) *Box {
	t.Helper()
	var box *Box
	var err error
	box, err = NewBox(testKey(fill))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestSealOpenRoundTrip(t *testing.T) {
	var box *Box = newTestBox(t, 1)
	var context string = Context("users", "totp_secret", 42)
	for _, plaintext := range [][]byte{[]byte("JBSWY3DPEHPK3PXP"), {}, bytes.Repeat([]byte{0xff}, 4096)} {
		var sealed []byte
		var err error
		sealed, err = box.Seal(plaintext, context)
		if err != nil {
			t.Fatal(err)
		}
		if len(plaintext) > 4 && bytes.Contains(sealed, plaintext) {
			t.Error("sealed value contains the plaintext")
		}
		var opened []byte
		opened, err = box.Open(sealed, context)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if !bytes.Equal(opened, plaintext) {
			t.Errorf("got %q, want %q", opened, plaintext)
		}
	}
}

func TestSealUsesFreshNonces(t *testing.T) {
	var box *Box = newTestBox(t, 1)
	var first []byte
	var second []byte
	var err error
	first, err = box.Seal([]byte("same"), "ctx")
	if err != nil {
		t.Fatal(err)
	}
	second, err = box.Seal([]byte("same"), "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, second) {
		t.Error("sealing the same value twice must give different results")
	}
}

func TestOpenWithWrongKeyFails(t *testing.T) {
	var sealed []byte
	var err error
	sealed, err = newTestBox(t, 1).Seal([]byte("secret"), "ctx")
	if err != nil {
		t.Fatal(err)
	}
	_, err = newTestBox(t, 2).Open(sealed, "ctx")
	if !errors.Is(err, ErrDecrypt) {
		t.Errorf("wrong key: got %v, want ErrDecrypt", err)
	}
}

func TestOpenWithWrongContextFails(t *testing.T) {
	var box *Box = newTestBox(t, 1)
	var sealed []byte
	var err error
	sealed, err = box.Seal([]byte("secret"), Context("users", "totp_secret", 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, context := range []string{
		Context("users", "totp_secret", 2),
		Context("sites", "deploy_key", 1),
		"",
	} {
		_, err = box.Open(sealed, context)
		if !errors.Is(err, ErrDecrypt) {
			t.Errorf("context %q: got %v, want ErrDecrypt", context, err)
		}
	}
}

func TestOpenTamperedDataFails(t *testing.T) {
	var box *Box = newTestBox(t, 1)
	var sealed []byte
	var err error
	sealed, err = box.Seal([]byte("secret value"), "ctx")
	if err != nil {
		t.Fatal(err)
	}
	// Flip every single bit once: version, nonce, ciphertext and tag.
	for index := range sealed {
		for bit := 0; bit < 8; bit++ {
			var changed []byte = bytes.Clone(sealed)
			changed[index] ^= 1 << bit
			_, err = box.Open(changed, "ctx")
			if !errors.Is(err, ErrDecrypt) {
				t.Fatalf("flipping byte %d bit %d was not detected", index, bit)
			}
		}
	}
	// Cut-off and empty values.
	for _, cut := range [][]byte{nil, sealed[:1], sealed[:headerLength], sealed[:len(sealed)-1]} {
		_, err = box.Open(cut, "ctx")
		if !errors.Is(err, ErrDecrypt) {
			t.Errorf("cut-off value (%d bytes) was not detected", len(cut))
		}
	}
}

func TestNewBoxRejectsBadKeys(t *testing.T) {
	for _, key := range [][]byte{nil, make([]byte, 16), make([]byte, 31), make([]byte, 33)} {
		var err error
		_, err = NewBox(key)
		if err == nil {
			t.Errorf("key of %d bytes accepted", len(key))
		}
	}
}

func TestSealRejectsEmptyContextAndHugeValues(t *testing.T) {
	var box *Box = newTestBox(t, 1)
	var err error
	_, err = box.Seal([]byte("x"), "")
	if err == nil {
		t.Error("empty context accepted")
	}
	_, err = box.Seal(make([]byte, maxPlaintextLength+1), "ctx")
	if err == nil {
		t.Error("huge value accepted")
	}
}

func TestErrorDoesNotLeakDetails(t *testing.T) {
	if ErrDecrypt.Error() == "" {
		t.Fatal("empty error text")
	}
	var box *Box = newTestBox(t, 1)
	var err error
	_, err = box.Open([]byte("garbage that is long enough to look real"), "ctx")
	if err != ErrDecrypt { //nolint:errorlint // must be exactly ErrDecrypt, not wrapped with details
		t.Errorf("got %v, want exactly ErrDecrypt", err)
	}
}

func TestDeriveKey(t *testing.T) {
	var master []byte = bytes.Repeat([]byte{7}, 32)
	var first []byte
	var second []byte
	var again []byte
	var err error
	first, err = DeriveKey(master, "purpose one")
	if err != nil {
		t.Fatal(err)
	}
	second, err = DeriveKey(master, "purpose two")
	if err != nil {
		t.Fatal(err)
	}
	again, err = DeriveKey(master, "purpose one")
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 || bytes.Equal(first, second) || !bytes.Equal(first, again) {
		t.Error("keys must be 32 bytes, stable per purpose and different between purposes")
	}
	_, err = DeriveKey(master, "")
	if err == nil {
		t.Error("empty purpose accepted")
	}
	_, err = DeriveKey(master[:16], "purpose one")
	if err == nil {
		t.Error("short master key accepted")
	}
}
