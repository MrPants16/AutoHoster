package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// CreateResetLink clears an account's password and 2FA, ends all its
// sessions and returns a one-time reset link token. createdBy is the admin,
// or nil for the command line. Only the token's hash is stored.
func (s *Service) CreateResetLink(ctx context.Context, username string, lifetime time.Duration, createdBy *uint64, client Client) (string, time.Time, error) {
	var user store.GetUserByUsernameRow
	var err error
	user, err = s.queries.GetUserByUsername(ctx, username)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("load account: %w", err)
	}
	var token string
	var hash []byte
	token, hash, err = auth.NewToken()
	if err != nil {
		return "", time.Time{}, err
	}
	var now time.Time = s.clock()
	var expiresAt time.Time = now.Add(lifetime)
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var changed int64
		var txErr error
		changed, txErr = queries.StartReset(ctx, store.StartResetParams{
			ResetTokenHash:    hash,
			ResetTokenExpires: sql.NullTime{Time: expiresAt, Valid: true},
			ID:                user.ID,
		})
		if txErr != nil {
			return fmt.Errorf("start reset: %w", txErr)
		}
		if changed != 1 {
			// Sign-ups that never finished 2FA can't be reset.
			return ErrNotFound
		}
		_, txErr = queries.DeleteUserSessions(ctx, user.ID)
		if txErr != nil {
			return txErr
		}
		txErr = queries.DeleteUserAuthFlows(ctx, user.ID)
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, resetLinkEntry(user.ID, user.Username, expiresAt, createdBy, client))
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// CheckResetLink returns the username of a reset link that can still be
// used. Unknown and expired links both give ErrInvalidResetLink.
func (s *Service) CheckResetLink(ctx context.Context, token string) (string, error) {
	var user store.GetUserByResetTokenHashRow
	var err error
	user, err = s.resetUser(ctx, token)
	if err != nil {
		return "", err
	}
	return user.Username, nil
}

// resetUser loads the account of a valid reset link.
func (s *Service) resetUser(ctx context.Context, token string) (store.GetUserByResetTokenHashRow, error) {
	var hash []byte
	var err error
	hash, err = auth.HashToken(token)
	if err != nil {
		return store.GetUserByResetTokenHashRow{}, ErrInvalidResetLink
	}
	var user store.GetUserByResetTokenHashRow
	user, err = s.queries.GetUserByResetTokenHash(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return store.GetUserByResetTokenHashRow{}, ErrInvalidResetLink
	}
	if err != nil {
		return store.GetUserByResetTokenHashRow{}, fmt.Errorf("load reset link: %w", err)
	}
	if !user.ResetTokenExpires.Valid || !s.clock().Before(user.ResetTokenExpires.Time) {
		return store.GetUserByResetTokenHashRow{}, ErrInvalidResetLink
	}
	return user, nil
}

// SubmitReset sets the new password from a reset link and prepares a new
// 2FA secret. It returns the token of the half-finished reset; the link
// stays valid until 2FA is confirmed.
func (s *Service) SubmitReset(ctx context.Context, token string, password string, passwordRepeat string) (string, error) {
	var user store.GetUserByResetTokenHashRow
	var err error
	user, err = s.resetUser(ctx, token)
	if err != nil {
		return "", err
	}
	var passwordErr error = auth.CheckPassword(password, user.Username)
	if passwordErr != nil {
		return "", FieldErrors{"password": passwordErr.Error()}
	}
	if password != passwordRepeat {
		return "", FieldErrors{"passwordRepeat": "the passwords don't match"}
	}
	var hash string
	hash, err = auth.HashPassword(ctx, password)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	var sealed []byte
	sealed, err = s.newPendingSecret(user.ID)
	if err != nil {
		return "", err
	}
	var now time.Time = s.clock()
	var flowToken string
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = queries.SetPasswordHash(ctx, store.SetPasswordHashParams{PasswordHash: sql.NullString{String: hash, Valid: true}, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("set password: %w", txErr)
		}
		txErr = queries.SetPendingTOTPSecret(ctx, store.SetPendingTOTPSecretParams{PendingTotpSecret: sealed, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("store 2FA secret: %w", txErr)
		}
		flowToken, txErr = createFlow(ctx, queries, store.AuthFlowsKindReset, user.ID, nil, now, resetFlowLifetime)
		return txErr
	})
	if err != nil {
		return "", err
	}
	return flowToken, nil
}

// ConfirmReset checks the first code of the new 2FA secret. On success the
// reset link is used up, every old session ends and a new session is
// created.
func (s *Service) ConfirmReset(ctx context.Context, flowToken string, code string, client Client) (string, error) {
	var flow store.AuthFlow
	var err error
	flow, err = s.loadFlow(ctx, flowToken, store.AuthFlowsKindReset)
	if err != nil {
		return "", err
	}
	var user store.GetUserByIDRow
	user, err = s.queries.GetUserByID(ctx, flow.UserID)
	if err != nil {
		return "", fmt.Errorf("load account: %w", err)
	}
	var now time.Time = s.clock()
	if len(user.ResetTokenHash) == 0 || !user.ResetTokenExpires.Valid || !now.Before(user.ResetTokenExpires.Time) {
		return "", ErrInvalidResetLink
	}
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
		changed, txErr = queries.FinishReset(ctx, user.ID)
		if txErr != nil {
			return fmt.Errorf("finish reset: %w", txErr)
		}
		if changed != 1 {
			return ErrInvalidResetLink
		}
		_, txErr = queries.ActivateTOTPSecret(ctx, store.ActivateTOTPSecretParams{TotpSecret: sealed, TotpLastStep: step, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("activate 2FA: %w", txErr)
		}
		_, txErr = queries.DeleteUserSessions(ctx, user.ID)
		if txErr != nil {
			return txErr
		}
		txErr = queries.DeleteUserAuthFlows(ctx, user.ID)
		if txErr != nil {
			return txErr
		}
		txErr = queries.RecordLoginSuccess(ctx, store.RecordLoginSuccessParams{LastLoginAt: sql.NullTime{Time: now, Valid: true}, ID: user.ID})
		if txErr != nil {
			return txErr
		}
		sessionToken, txErr = createSession(ctx, queries, user.ID, client, now)
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionResetComplete, IP: client.IP})
	})
	if err != nil {
		return "", err
	}
	return sessionToken, nil
}

// resetLinkEntry is the audit entry of a new reset link. An admin's link is
// logged as the admin's action (their IP, the account in the details), so
// the account doesn't see the admin's IP; a link from the command line is
// logged on the account itself.
func resetLinkEntry(userID uint64, username string, expiresAt time.Time, createdBy *uint64, client Client) audit.Entry {
	var detail map[string]string = map[string]string{"expires": expiresAt.Format(time.RFC3339), "createdBy": createdByText(createdBy)}
	if createdBy == nil {
		return audit.Entry{UserID: userIDPointer(userID), Action: audit.ActionResetLinkCreate, IP: client.IP, Detail: detail}
	}
	detail["account"] = username
	return audit.Entry{UserID: createdBy, Action: audit.ActionResetLinkCreate, IP: client.IP, Detail: detail}
}

// createdByText names who made a reset link in the audit log: an admin's
// user ID, or "cli".
func createdByText(createdBy *uint64) string {
	if createdBy == nil {
		return audit.SourceCLI
	}
	return strconv.FormatUint(*createdBy, 10)
}
