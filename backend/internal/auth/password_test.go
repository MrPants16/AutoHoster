package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Reference hashes made with the Python argon2-cffi library (an independent
// implementation), salt "autohoster-salt!".
const (
	referenceHashDefault string = "$argon2id$v=19$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0"
	referenceHashSmall   string = "$argon2id$v=19$m=8192,t=1,p=1$YXV0b2hvc3Rlci1zYWx0IQ$RsNDoKnjjsPmTh6O5cVqPuJ3ZOLea8c6xGZv7Ar9xlw"
)

func TestVerifyReferenceHashes(t *testing.T) {
	var ctx context.Context = context.Background()
	var match bool
	var needsRehash bool
	var err error

	match, needsRehash, err = VerifyPassword(ctx, "correct horse battery staple", referenceHashDefault)
	if err != nil || !match || needsRehash {
		t.Errorf("default reference: match=%v rehash=%v err=%v", match, needsRehash, err)
	}
	match, _, err = VerifyPassword(ctx, "correct horse battery stapler", referenceHashDefault)
	if err != nil || match {
		t.Errorf("wrong password matched: %v %v", match, err)
	}

	// Precomposed Ä (U+00C4), as hashed by the reference.
	match, needsRehash, err = VerifyPassword(ctx, "Passwort-\u00c4pfel-2026", referenceHashSmall)
	if err != nil || !match || !needsRehash {
		t.Errorf("small reference: match=%v rehash=%v err=%v (weaker settings must ask for a rehash)", match, needsRehash, err)
	}
	// Decomposed A + combining diaeresis: the same password typed differently.
	match, _, err = VerifyPassword(ctx, "Passwort-A\u0308pfel-2026", referenceHashSmall)
	if err != nil || !match {
		t.Errorf("NFKC normalisation: decomposed form should match: %v %v", match, err)
	}
}

func TestHashAndVerifyRoundTrip(t *testing.T) {
	var ctx context.Context = context.Background()
	var encoded string
	var err error
	encoded, err = HashPassword(ctx, "a long and unusual passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Errorf("unexpected format: %s", encoded)
	}
	var match bool
	var needsRehash bool
	match, needsRehash, err = VerifyPassword(ctx, "a long and unusual passphrase", encoded)
	if err != nil || !match || needsRehash {
		t.Errorf("round trip: match=%v rehash=%v err=%v", match, needsRehash, err)
	}

	var second string
	second, err = HashPassword(ctx, "a long and unusual passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if second == encoded {
		t.Error("two hashes of the same password must differ (random salt)")
	}
}

func TestVerifyRejectsBadHashes(t *testing.T) {
	var ctx context.Context = context.Background()
	var cases []string = []string{
		"",
		"plaintext",
		"$argon2i$v=19$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=16$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$m=99999999,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$m=65536,t=1000,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$m=65536,t=3,p=0$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$t=3,m=65536,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0",
		"$argon2id$v=19$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$c2hvcnQ",
		"$argon2id$v=19$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$not*base64*at*all",
		"$argon2id$v=19$m=65536,t=3,p=4$YXV0b2hvc3Rlci1zYWx0IQ$pw6n37+cUz6o7C/EJTb1sZ8d2fLyqOlp+mFJc1pN6t0$extra",
	}
	for _, encoded := range cases {
		var err error
		_, _, err = VerifyPassword(ctx, "whatever", encoded)
		if !errors.Is(err, ErrInvalidHash) {
			t.Errorf("%q: got %v, want ErrInvalidHash", encoded, err)
		}
	}
}

func TestTamperedHashDoesNotMatch(t *testing.T) {
	var ctx context.Context = context.Background()
	// Change one character of the stored key.
	var tampered string = strings.Replace(referenceHashSmall, "RsNDo", "RsNDp", 1)
	var match bool
	var err error
	match, _, err = VerifyPassword(ctx, "Passwort-\u00c4pfel-2026", tampered)
	if err != nil || match {
		t.Errorf("tampered hash: match=%v err=%v", match, err)
	}
}

func TestHashingRespectsCancellation(t *testing.T) {
	// Fill every slot, then a canceled context must return at once.
	for index := 0; index < maxConcurrentHashes; index++ {
		hashSlots <- struct{}{}
	}
	defer func() {
		for index := 0; index < maxConcurrentHashes; index++ {
			<-hashSlots
		}
	}()
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var err error
	_, err = HashPassword(ctx, "a long and unusual passphrase")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want context.DeadlineExceeded", err)
	}
}

func TestDummyVerifyRuns(t *testing.T) {
	var start time.Time = time.Now()
	DummyVerify(context.Background(), "nobody's password")
	if time.Since(start) < time.Millisecond {
		t.Error("DummyVerify should do a real argon2id computation")
	}
}
