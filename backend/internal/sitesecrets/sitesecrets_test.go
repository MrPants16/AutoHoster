package sitesecrets

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/mrpants16/autohoster/backend/internal/secrets"
)

func testBox(t *testing.T) *secrets.Box {
	t.Helper()
	var box *secrets.Box
	var err error
	box, err = secrets.NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestEnvRules(t *testing.T) {
	type envCase struct {
		name  string
		value string
		want  error
	}
	var cases []envCase = []envCase{
		{"DATABASE_URL", "mysql://x?a=b\nsecond line", nil},
		{"_X1", "", nil},
		{"lower", "x", ErrEnvName},
		{"1X", "x", ErrEnvName},
		{"A=B", "x", ErrEnvName},
		{"", "x", ErrEnvName},
		{strings.Repeat("A", 65), "x", ErrEnvName},
		{"PORT", "80", ErrEnvReserved},
		{"BIG", strings.Repeat("x", MaxEnvValueBytes+1), ErrEnvValue},
		{"NUL", "a\x00b", ErrEnvValue},
		{"BAD", "\xff", ErrEnvValue},
	}
	for _, testCase := range cases {
		var env Env = Env{}
		var err error = env.Set(testCase.name, testCase.value)
		if !errors.Is(err, testCase.want) {
			t.Errorf("%q: got %v, want %v", testCase.name, err, testCase.want)
		}
	}
	var env Env = Env{}
	for index := range MaxEnvVars {
		if err := env.Set("V"+strconv.Itoa(index), "x"); err != nil {
			t.Fatal(err)
		}
	}
	if !errors.Is(env.Set("ONE_MORE", "x"), ErrEnvTooMany) || env.Set("V1", "y") != nil {
		t.Error("the limit must refuse a new variable, not a changed one")
	}
}

func TestEnvSealing(t *testing.T) {
	var box *secrets.Box = testBox(t)
	var env Env = Env{"B": "2", "A": "one=1"}
	var sealed []byte
	var err error
	sealed, err = SealEnv(box, 5, env)
	if err != nil || bytes.Contains(sealed, []byte("one=1")) {
		t.Fatalf("seal: %v", err)
	}
	var opened Env
	opened, err = OpenEnv(box, 5, sealed)
	if err != nil || !slices.Equal(opened.List(), []string{"A=one=1", "B=2"}) {
		t.Errorf("open: %v %v", opened, err)
	}
	_, err = OpenEnv(box, 6, sealed)
	if !errors.Is(err, secrets.ErrDecrypt) {
		t.Errorf("another site opened it: %v", err)
	}
	var again []byte
	again, _ = SealEnv(box, 5, env)
	if EnvFingerprint(sealed) == EnvFingerprint(again) || EnvFingerprint(nil) != "" {
		t.Error("the fingerprint must change with every save")
	}
	sealed, err = SealEnv(box, 5, Env{})
	if err != nil || sealed != nil {
		t.Errorf("no variables: %v %v", sealed, err)
	}
	var large Env = Env{}
	for index := range 20 {
		large["V"+strconv.Itoa(index)] = strings.Repeat("x", MaxEnvValueBytes)
	}
	_, err = SealEnv(box, 5, large)
	if !errors.Is(err, ErrEnvTooLarge) {
		t.Errorf("too large: %v", err)
	}
}

func TestKeysAndWebhookSecret(t *testing.T) {
	var box *secrets.Box = testBox(t)
	var key DeployKey
	var err error
	key, err = NewDeployKey()
	if err != nil {
		t.Fatal(err)
	}
	var signer ssh.Signer
	signer, err = ssh.ParsePrivateKey(key.Private)
	if err != nil {
		t.Fatal(err)
	}
	var public ssh.PublicKey
	public, _, _, _, err = ssh.ParseAuthorizedKey([]byte(key.Public))
	if err != nil || !bytes.Equal(public.Marshal(), signer.PublicKey().Marshal()) {
		t.Errorf("the halves don't match: %v", err)
	}
	var sealed []byte
	sealed, err = SealDeployKey(box, 3, key.Private)
	if err != nil {
		t.Fatal(err)
	}
	var opened []byte
	opened, err = OpenDeployKey(box, 3, sealed)
	if err != nil || !bytes.Equal(opened, key.Private) {
		t.Errorf("deploy key: %v", err)
	}
	_, err = OpenDeployKey(box, 4, sealed)
	if err == nil {
		t.Error("another site opened the deploy key")
	}
	var draftID string = NewDraftID()
	sealed, _ = SealDraftKey(box, draftID, key.Private)
	opened, err = OpenDraftKey(box, draftID, sealed)
	if err != nil || !bytes.Equal(opened, key.Private) {
		t.Errorf("draft: %v", err)
	}
	_, err = OpenDraftKey(box, NewDraftID(), sealed)
	if err == nil {
		t.Error("another draft id opened the key")
	}
	var secret string = NewWebhookSecret()
	sealed, _ = SealWebhookSecret(box, 3, secret)
	opened, err = OpenWebhookSecret(box, 3, sealed)
	if err != nil || string(opened) != secret || len(secret) != 64 || len(sealed) > 255 {
		t.Errorf("webhook secret: %v (%d bytes sealed)", err, len(sealed))
	}
}
