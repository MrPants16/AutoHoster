package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// confirmLifetime is how long a "Host a site" check stays valid (ROUTES.md
// §2: confirmToken, 10 minutes).
const confirmLifetime time.Duration = 10 * time.Minute

// confirmKeyPurpose separates the confirm token key from the CSRF key it is
// derived from.
const confirmKeyPurpose string = "autohoster site confirm token v1"

// errConfirmMismatch means the token is missing, expired, or the form
// changed since the check.
var errConfirmMismatch error = errors.New("the form changed since the check, or the check is older than 10 minutes; check again")

// deriveConfirmKey derives the confirm token key from the CSRF key.
func deriveConfirmKey(csrfKey []byte) []byte {
	var mac = hmac.New(sha256.New, csrfKey)
	_, _ = mac.Write([]byte(confirmKeyPurpose))
	return mac.Sum(nil)
}

// confirmedSite is what a confirm token vouches for: the checked form,
// plus the port and branch the check settled on.
type confirmedSite struct {
	UserID     uint64           `json:"u"`
	RepoURL    string           `json:"r"`
	Branch     string           `json:"b"`
	Name       string           `json:"n"`
	FolderName string           `json:"f"`
	Port       uint16           `json:"p"`
	Type       sitetypes.Type   `json:"t"`
	Config     sitetypes.Config `json:"c"`
	HealthPath string           `json:"h"`
	MountPath  string           `json:"m"`
	AutoDeploy bool             `json:"a"`
	Poll       string           `json:"i"`
	DraftKeyID string           `json:"k"`
	// AskedPort and AskedBranch are the form's own fields (0 / "" = automatic),
	// so changing them after the check is noticed too.
	AskedPort   uint16 `json:"ap"`
	AskedBranch string `json:"ab"`
}

// confirmation builds what a token covers from a checked form and the
// values the check settled on.
func confirmation(userID uint64, spec siteSpec, port uint16, branch string) confirmedSite {
	return confirmedSite{
		UserID: userID, RepoURL: spec.RepoURL, Branch: branch, Name: spec.Name, FolderName: spec.FolderName,
		Port: port, Type: spec.Type, Config: spec.Config, HealthPath: spec.HealthPath, MountPath: spec.MountPath,
		AutoDeploy: spec.AutoDeploy, Poll: pollText(spec.PollSeconds), DraftKeyID: spec.DraftKeyID, AskedPort: spec.Port, AskedBranch: spec.Branch,
	}
}

// confirmMAC signs the values and the expiry time.
func (s *Server) confirmMAC(site confirmedSite, expires int64) []byte {
	var encoded []byte
	var err error
	encoded, err = json.Marshal(site)
	if err != nil {
		return nil
	}
	var mac = hmac.New(sha256.New, s.confirmKey)
	var expiry [8]byte
	binary.BigEndian.PutUint64(expiry[:], uint64(expires)) // #nosec G115 -- a Unix time after 1970
	_, _ = mac.Write(expiry[:])
	_, _ = mac.Write(encoded)
	return mac.Sum(nil)
}

// newConfirmToken signs the checked values for confirmLifetime.
func (s *Server) newConfirmToken(site confirmedSite) string {
	var expires int64 = s.options.Now().Add(confirmLifetime).Unix()
	return strconv.FormatInt(expires, 10) + "." + base64.RawURLEncoding.EncodeToString(s.confirmMAC(site, expires))
}

// checkConfirmToken accepts the token only if it is unexpired and was made
// for exactly these values.
func (s *Server) checkConfirmToken(token string, site confirmedSite) error {
	var expiresText string
	var macText string
	var found bool
	expiresText, macText, found = strings.Cut(token, ".")
	if !found {
		return errConfirmMismatch
	}
	var expires int64
	var err error
	expires, err = strconv.ParseInt(expiresText, 10, 64)
	if err != nil || s.options.Now().Unix() > expires {
		return errConfirmMismatch
	}
	var given []byte
	given, err = base64.RawURLEncoding.DecodeString(macText)
	if err != nil || !hmac.Equal(given, s.confirmMAC(site, expires)) {
		return errConfirmMismatch
	}
	return nil
}
