package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// mysqlErrDuplicateEntry is MySQL's "Duplicate entry" error.
const mysqlErrDuplicateEntry uint16 = 1062

// errUsernameTaken is shown next to the username field.
var errUsernameTaken error = errors.New("this username is taken")

// Invite is what the sign-up page shows about its invite.
type Invite struct {
	ID        uint64
	Label     string
	ExpiresAt time.Time
}

// CreateInvite makes a new invite link token. createdBy is the admin, or nil
// for the command line. Only the token's hash is stored.
func (s *Service) CreateInvite(ctx context.Context, label string, lifetime time.Duration, createdBy *uint64, client Client) (string, time.Time, error) {
	var token string
	var hash []byte
	var err error
	token, hash, err = auth.NewToken()
	if err != nil {
		return "", time.Time{}, err
	}
	var now time.Time = s.clock()
	var expiresAt time.Time = now.Add(lifetime)
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error
		_, txErr = queries.CreateInvite(ctx, store.CreateInviteParams{
			TokenHash: hash,
			Label:     sql.NullString{String: label, Valid: label != ""},
			CreatedBy: createdBy,
			CreatedAt: now,
			ExpiresAt: expiresAt,
		})
		if txErr != nil {
			return fmt.Errorf("store invite: %w", txErr)
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: createdBy,
			Action: audit.ActionInviteCreate,
			IP:     client.IP,
			Detail: map[string]string{"label": label, "expires": expiresAt.Format(time.RFC3339)},
		})
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// CheckInvite returns an invite that can still be used. Unknown, used,
// revoked and expired invites all give ErrInvalidInvite.
func (s *Service) CheckInvite(ctx context.Context, token string) (Invite, error) {
	var hash []byte
	var err error
	hash, err = auth.HashToken(token)
	if err != nil {
		return Invite{}, ErrInvalidInvite
	}
	var row store.Invite
	row, err = s.queries.GetInviteByTokenHash(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrInvalidInvite
	}
	if err != nil {
		return Invite{}, fmt.Errorf("load invite: %w", err)
	}
	if row.UsedAt.Valid || row.RevokedAt.Valid || !s.clock().Before(row.ExpiresAt) {
		return Invite{}, ErrInvalidInvite
	}
	return Invite{ID: row.ID, Label: row.Label.String, ExpiresAt: row.ExpiresAt}, nil
}

// CheckUsername returns nil if the name follows the rules and is free, or
// the message to show.
func (s *Service) CheckUsername(ctx context.Context, username string) error {
	var err error = auth.CheckUsername(username)
	if err != nil {
		return err
	}
	var taken int64
	taken, err = s.queries.UsernameExists(ctx, username)
	if err != nil {
		return fmt.Errorf("check username: %w", err)
	}
	if taken == 1 {
		return errUsernameTaken
	}
	return nil
}

// Register starts a sign-up with an invite: it checks the form, creates the
// account in "setup" state (site limit 0) with a new 2FA secret waiting for
// confirmation, and returns the token of the half-finished sign-up. The
// invite is used up only when 2FA is confirmed.
func (s *Service) Register(ctx context.Context, inviteToken string, username string, password string, passwordRepeat string) (string, error) {
	var invite Invite
	var err error
	invite, err = s.CheckInvite(ctx, inviteToken)
	if err != nil {
		return "", err
	}
	var problems FieldErrors = FieldErrors{}
	var usernameErr error = s.CheckUsername(ctx, username)
	if usernameErr != nil {
		if !isUserMessage(usernameErr) {
			return "", usernameErr
		}
		problems["username"] = usernameErr.Error()
	}
	var passwordErr error = auth.CheckPassword(password, strings.ToLower(username))
	if passwordErr != nil {
		problems["password"] = passwordErr.Error()
	} else if password != passwordRepeat {
		problems["passwordRepeat"] = "the passwords don't match"
	}
	if len(problems) > 0 {
		return "", problems
	}

	var hash string
	hash, err = auth.HashPassword(ctx, password)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	var now time.Time = s.clock()
	var flowToken string
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var userID int64
		var txErr error
		userID, txErr = queries.CreateUser(ctx, store.CreateUserParams{
			Username:     username,
			Status:       store.UsersStatusSetup,
			PasswordHash: sql.NullString{String: hash, Valid: true},
			InviteID:     &invite.ID,
			CreatedAt:    now,
		})
		if txErr != nil {
			var mysqlErr *mysql.MySQLError
			if errors.As(txErr, &mysqlErr) && mysqlErr.Number == mysqlErrDuplicateEntry {
				return FieldErrors{"username": errUsernameTaken.Error()}
			}
			return fmt.Errorf("create account: %w", txErr)
		}
		var id uint64 = uint64(userID) // #nosec G115 -- AUTO_INCREMENT ids are positive
		var sealed []byte
		sealed, txErr = s.newPendingSecret(id)
		if txErr != nil {
			return txErr
		}
		txErr = queries.SetPendingTOTPSecret(ctx, store.SetPendingTOTPSecretParams{PendingTotpSecret: sealed, ID: id})
		if txErr != nil {
			return fmt.Errorf("store 2FA secret: %w", txErr)
		}
		flowToken, txErr = createFlow(ctx, queries, store.AuthFlowsKindRegister, id, &invite.ID, now, registerFlowLifetime)
		return txErr
	})
	if err != nil {
		return "", err
	}
	return flowToken, nil
}

// isUserMessage reports whether an error from CheckUsername is a rule
// violation to show, rather than a database failure.
func isUserMessage(err error) bool {
	return errors.Is(err, errUsernameTaken) || errors.Is(err, auth.ErrUsernameInvalid) || errors.Is(err, auth.ErrUsernameReserved)
}

// IsUsernameProblem reports whether an error from CheckUsername is a rule
// violation to show next to the field (rather than a database failure).
func IsUsernameProblem(err error) bool {
	return isUserMessage(err)
}

// FlowEnrollment returns the 2FA setup data of a half-finished sign-up or
// reset.
func (s *Service) FlowEnrollment(ctx context.Context, flowToken string, kind store.AuthFlowsKind) (Enrollment, error) {
	var flow store.AuthFlow
	var err error
	flow, err = s.loadFlow(ctx, flowToken, kind)
	if err != nil {
		return Enrollment{}, err
	}
	var user store.GetUserByIDRow
	user, err = s.queries.GetUserByID(ctx, flow.UserID)
	if err != nil {
		return Enrollment{}, fmt.Errorf("load account: %w", err)
	}
	return s.enrollment(user.ID, user.Username, user.PendingTotpSecret)
}

// ConfirmRegistration checks the first 2FA code of a new account. On
// success the account becomes active, the invite is used up and a session
// is created. If someone else used the invite in the meantime, the new
// account is deleted and ErrInvalidInvite returned.
func (s *Service) ConfirmRegistration(ctx context.Context, flowToken string, code string, client Client) (string, error) {
	var flow store.AuthFlow
	var err error
	flow, err = s.loadFlow(ctx, flowToken, store.AuthFlowsKindRegister)
	if err != nil {
		return "", err
	}
	var user store.GetUserByIDRow
	user, err = s.queries.GetUserByID(ctx, flow.UserID)
	if err != nil {
		return "", fmt.Errorf("load account: %w", err)
	}
	var now time.Time = s.clock()
	var sealed []byte
	var step int64
	sealed, step, err = s.checkPendingCode(user.ID, user.PendingTotpSecret, code, now)
	if err != nil {
		return "", err
	}

	var sessionToken string
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var changed int64
		var txErr error
		changed, txErr = queries.UseInvite(ctx, store.UseInviteParams{
			UsedBy:       &user.ID,
			UsedAt:       sql.NullTime{Time: now, Valid: true},
			ID:           *flow.InviteID,
			NotExpiredAt: now,
		})
		if txErr != nil {
			return fmt.Errorf("use invite: %w", txErr)
		}
		if changed != 1 {
			return ErrInvalidInvite
		}
		_, txErr = queries.ActivateTOTPSecret(ctx, store.ActivateTOTPSecretParams{TotpSecret: sealed, TotpLastStep: step, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("activate 2FA: %w", txErr)
		}
		changed, txErr = queries.ActivateUser(ctx, user.ID)
		if txErr != nil {
			return fmt.Errorf("activate account: %w", txErr)
		}
		if changed != 1 {
			return ErrFlowExpired
		}
		txErr = queries.RecordLoginSuccess(ctx, store.RecordLoginSuccessParams{LastLoginAt: sql.NullTime{Time: now, Valid: true}, ID: user.ID})
		if txErr != nil {
			return txErr
		}
		txErr = queries.DeleteAuthFlow(ctx, flow.IDHash)
		if txErr != nil {
			return txErr
		}
		sessionToken, txErr = createSession(ctx, queries, user.ID, client, now)
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionRegister, IP: client.IP})
	})
	if errors.Is(err, ErrInvalidInvite) {
		// Lost the race for the invite: remove the half-made account.
		var deleteErr error = s.queries.DeleteUnfinishedSignup(ctx, user.ID)
		if deleteErr != nil {
			return "", fmt.Errorf("remove unfinished sign-up: %w", deleteErr)
		}
	}
	if err != nil {
		return "", err
	}
	return sessionToken, nil
}
