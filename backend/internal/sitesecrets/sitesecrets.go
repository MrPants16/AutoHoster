// Package sitesecrets handles the secrets of a site (PLANNING.md §9.7):
// environment variables, the SSH deploy key and the webhook secret. They
// are encrypted with the master key and bound to their column and site, so
// a value copied to another row can't be opened.
package sitesecrets

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/mrpants16/autohoster/backend/internal/secrets"
)

// Limits of the environment variables. The sealed JSON has to fit the
// sites.env_vars BLOB (64 KiB).
const (
	MaxEnvVars       int = 100
	MaxEnvValueBytes int = 4096
	maxEnvJSONBytes  int = 60_000
)

// DraftLifetime is how long a deploy key made on the "Host a site" form
// waits for its site.
const DraftLifetime time.Duration = time.Hour

// Errors shown to the site's owner.
var (
	ErrEnvName     error = errors.New("names use A–Z, 0–9 and _, start with a letter or _, and have at most 64 characters")
	ErrEnvReserved error = errors.New("PORT is set by AutoHoster and can't be changed")
	ErrEnvValue    error = errors.New("values have at most 4096 bytes of text")
	ErrEnvTooMany  error = fmt.Errorf("a site can have at most %d variables", MaxEnvVars)
	ErrEnvTooLarge error = errors.New("all variables together are too large")
)

// envNamePattern is the rule for variable names (ROUTES.md §3).
var envNamePattern *regexp.Regexp = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// Env maps variable names to values.
type Env map[string]string

// CheckEnvName checks a variable's name.
func CheckEnvName(name string) error {
	if !envNamePattern.MatchString(name) {
		return ErrEnvName
	}
	if name == "PORT" {
		return ErrEnvReserved
	}
	return nil
}

// Set adds or replaces a variable after checking it.
func (e Env) Set(name string, value string) error {
	var err error = CheckEnvName(name)
	if err != nil {
		return err
	}
	if len(value) > MaxEnvValueBytes || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return ErrEnvValue
	}
	var exists bool
	_, exists = e[name]
	if !exists && len(e) >= MaxEnvVars {
		return ErrEnvTooMany
	}
	e[name] = value
	return nil
}

// Names returns the variables' names, sorted.
func (e Env) Names() []string {
	var names []string = make([]string, 0, len(e))
	for name := range e {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// List returns the variables as NAME=value, sorted, for a container.
func (e Env) List() []string {
	var list []string = make([]string, 0, len(e))
	for _, name := range e.Names() {
		list = append(list, name+"="+e[name])
	}
	return list
}

// SealEnv encrypts a site's variables; none gives nil (NULL).
func SealEnv(box *secrets.Box, siteID uint64, env Env) ([]byte, error) {
	if len(env) == 0 {
		return nil, nil
	}
	var encoded []byte
	var err error
	encoded, err = json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encode variables: %w", err)
	}
	if len(encoded) > maxEnvJSONBytes {
		return nil, ErrEnvTooLarge
	}
	return box.Seal(encoded, secrets.Context("sites", "env_vars", siteID))
}

// OpenEnv decrypts a site's variables; nil (NULL) gives none.
func OpenEnv(box *secrets.Box, siteID uint64, sealed []byte) (Env, error) {
	var env Env = Env{}
	if len(sealed) == 0 {
		return env, nil
	}
	var encoded []byte
	var err error
	encoded, err = box.Open(sealed, secrets.Context("sites", "env_vars", siteID))
	if err != nil {
		return nil, fmt.Errorf("environment variables: %w", err)
	}
	err = json.Unmarshal(encoded, &env)
	if err != nil {
		return nil, errors.New("environment variables: the stored value is damaged")
	}
	return env, nil
}

// EnvFingerprint changes whenever the variables are saved. It is made from
// the encrypted value (which has a random nonce), so it says nothing about
// the variables themselves. "" = none.
func EnvFingerprint(sealed []byte) string {
	if len(sealed) == 0 {
		return ""
	}
	var sum [sha256.Size]byte = sha256.Sum256(sealed)
	return hex.EncodeToString(sum[:8])
}

// DeployKey is an SSH key pair for one repository.
type DeployKey struct {
	Private []byte // OpenSSH private key (PEM)
	Public  string // authorized_keys line
}

// NewDeployKey makes an Ed25519 key pair.
func NewDeployKey() (DeployKey, error) {
	var public ed25519.PublicKey
	var private ed25519.PrivateKey
	var err error
	public, private, err = ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return DeployKey{}, fmt.Errorf("make a deploy key: %w", err)
	}
	var block *pem.Block
	block, err = ssh.MarshalPrivateKey(private, "autohoster")
	if err != nil {
		return DeployKey{}, fmt.Errorf("make a deploy key: %w", err)
	}
	var sshPublic ssh.PublicKey
	sshPublic, err = ssh.NewPublicKey(public)
	if err != nil {
		return DeployKey{}, fmt.Errorf("make a deploy key: %w", err)
	}
	return DeployKey{
		Private: pem.EncodeToMemory(block),
		Public:  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic))) + " autohoster",
	}, nil
}

// SealDeployKey encrypts a site's private key.
func SealDeployKey(box *secrets.Box, siteID uint64, private []byte) ([]byte, error) {
	return box.Seal(private, secrets.Context("sites", "deploy_key", siteID))
}

// OpenDeployKey decrypts a site's private key; nil (NULL) gives nil.
func OpenDeployKey(box *secrets.Box, siteID uint64, sealed []byte) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, nil
	}
	var private []byte
	var err error
	private, err = box.Open(sealed, secrets.Context("sites", "deploy_key", siteID))
	if err != nil {
		return nil, fmt.Errorf("deploy key: %w", err)
	}
	return private, nil
}

// NewDraftID returns a random id for a deploy key draft.
func NewDraftID() string {
	var random [16]byte
	_, _ = rand.Read(random[:]) // never fails (crypto/rand)
	return hex.EncodeToString(random[:])
}

// draftContext binds a draft's key to its id.
func draftContext(draftID string) string {
	return "deploy_key_drafts.private_key:" + draftID
}

// SealDraftKey encrypts the private key of a draft.
func SealDraftKey(box *secrets.Box, draftID string, private []byte) ([]byte, error) {
	return box.Seal(private, draftContext(draftID))
}

// OpenDraftKey decrypts the private key of a draft.
func OpenDraftKey(box *secrets.Box, draftID string, sealed []byte) ([]byte, error) {
	var private []byte
	var err error
	private, err = box.Open(sealed, draftContext(draftID))
	if err != nil {
		return nil, fmt.Errorf("deploy key draft: %w", err)
	}
	return private, nil
}

// NewWebhookSecret returns a random secret (256 bits, hex).
func NewWebhookSecret() string {
	var random [32]byte
	_, _ = rand.Read(random[:]) // never fails (crypto/rand)
	return hex.EncodeToString(random[:])
}

// SealWebhookSecret encrypts a site's webhook secret.
func SealWebhookSecret(box *secrets.Box, siteID uint64, secret string) ([]byte, error) {
	return box.Seal([]byte(secret), secrets.Context("sites", "webhook_secret", siteID))
}

// OpenWebhookSecret decrypts a site's webhook secret.
func OpenWebhookSecret(box *secrets.Box, siteID uint64, sealed []byte) ([]byte, error) {
	var secret []byte
	var err error
	secret, err = box.Open(sealed, secrets.Context("sites", "webhook_secret", siteID))
	if err != nil {
		return nil, fmt.Errorf("webhook secret: %w", err)
	}
	return secret, nil
}
