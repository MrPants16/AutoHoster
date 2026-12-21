package accounts

import (
	"errors"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
)

// Columns that hold encrypted 2FA secrets; each value is bound to its
// column and row (secrets.Context).
const (
	columnTOTPSecret        string = "totp_secret"
	columnPendingTOTPSecret string = "pending_totp_secret" // #nosec G101 -- a column name, not a credential
)

// Enrollment is what a 2FA setup page shows.
type Enrollment struct {
	Username string
	// SecretText is the secret in base32, for typing it into an app.
	SecretText string
	// URI is the otpauth:// link inside the QR code.
	URI string
}

// errNoBox means the service was created without the encryption box.
var errNoBox error = errors.New("accounts: 2FA needs the master key")

// sealSecret encrypts a 2FA secret for one column of one user.
func (s *Service) sealSecret(userID uint64, column string, secret []byte) ([]byte, error) {
	if s.box == nil {
		return nil, errNoBox
	}
	return s.box.Seal(secret, secrets.Context("users", column, userID))
}

// openSecret decrypts a 2FA secret.
func (s *Service) openSecret(userID uint64, column string, sealed []byte) ([]byte, error) {
	if s.box == nil {
		return nil, errNoBox
	}
	return s.box.Open(sealed, secrets.Context("users", column, userID))
}

// newPendingSecret creates a new secret and seals it for pending_totp_secret.
func (s *Service) newPendingSecret(userID uint64) ([]byte, error) {
	var secret []byte
	var err error
	secret, err = auth.NewTOTPSecret()
	if err != nil {
		return nil, err
	}
	return s.sealSecret(userID, columnPendingTOTPSecret, secret)
}

// enrollment builds the setup page data from a sealed pending secret.
func (s *Service) enrollment(userID uint64, username string, sealedPending []byte) (Enrollment, error) {
	if len(sealedPending) == 0 {
		return Enrollment{}, ErrNoPendingSecret
	}
	var secret []byte
	var err error
	secret, err = s.openSecret(userID, columnPendingTOTPSecret, sealedPending)
	if err != nil {
		return Enrollment{}, err
	}
	return Enrollment{
		Username:   username,
		SecretText: auth.TOTPSecretText(secret),
		URI:        auth.TOTPURI(secret, totpIssuer, username),
	}, nil
}

// checkPendingCode verifies a code against the pending secret and returns
// the new secret sealed for totp_secret, plus the code's time step.
func (s *Service) checkPendingCode(userID uint64, sealedPending []byte, code string, now time.Time) ([]byte, int64, error) {
	if len(sealedPending) == 0 {
		return nil, 0, ErrNoPendingSecret
	}
	var secret []byte
	var err error
	secret, err = s.openSecret(userID, columnPendingTOTPSecret, sealedPending)
	if err != nil {
		return nil, 0, err
	}
	var step int64
	var ok bool
	step, ok = auth.VerifyTOTP(secret, code, now, 0)
	if !ok {
		return nil, 0, ErrInvalidCode
	}
	var sealed []byte
	sealed, err = s.sealSecret(userID, columnTOTPSecret, secret)
	if err != nil {
		return nil, 0, err
	}
	return sealed, step, nil
}
