package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Login checks a username and password (step 1 of 2). On success it returns
// the token of a half-finished login that needs a 2FA code next.
//
// Every failure gives the same ErrInvalidCredentials and takes about the
// same time: unknown accounts still compute a password hash (DummyVerify),
// locked accounts still check the password. Nobody can tell which accounts
// exist or are locked.
func (s *Service) Login(ctx context.Context, username string, password string, client Client) (string, error) {
	var user store.GetUserByUsernameRow
	var err error
	user, err = s.queries.GetUserByUsername(ctx, username)
	if errors.Is(err, sql.ErrNoRows) {
		auth.DummyVerify(ctx, password)
		s.writeAudit(ctx, audit.Entry{Action: audit.ActionLoginFail, IP: client.IP})
		return "", ErrInvalidCredentials
	}
	if err != nil {
		return "", fmt.Errorf("load account: %w", err)
	}
	if !user.PasswordHash.Valid {
		// Reset in progress: no password to check.
		auth.DummyVerify(ctx, password)
		s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionLoginFail, IP: client.IP})
		return "", ErrInvalidCredentials
	}

	var match bool
	var needsRehash bool
	match, needsRehash, err = auth.VerifyPassword(ctx, password, user.PasswordHash.String)
	if err != nil {
		return "", fmt.Errorf("check password: %w", err)
	}
	var now time.Time = s.clock()
	var locked bool = user.LockedUntil.Valid && now.Before(user.LockedUntil.Time)
	var usable bool = user.Status == store.UsersStatusActive && len(user.TotpSecret) > 0 && len(user.ResetTokenHash) == 0

	if !match {
		if !locked {
			s.recordFailure(ctx, user.ID, user.FailedLogins, now)
		}
		s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionLoginFail, IP: client.IP})
		return "", ErrInvalidCredentials
	}
	if locked || !usable {
		var reason string = "locked"
		if !usable {
			reason = "account not usable"
		}
		s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionLoginFail, IP: client.IP, Detail: map[string]string{"reason": reason}})
		return "", ErrInvalidCredentials
	}

	if needsRehash {
		var newHash string
		newHash, err = auth.HashPassword(ctx, password)
		if err == nil {
			err = s.queries.SetPasswordHash(ctx, store.SetPasswordHashParams{PasswordHash: sql.NullString{String: newHash, Valid: true}, ID: user.ID})
		}
		if err != nil {
			s.logger.Warn("rehash password", slog.Any("error", err))
		}
	}
	return createFlow(ctx, s.queries, store.AuthFlowsKindLogin, user.ID, nil, now, loginFlowLifetime)
}

// recordFailure counts a failed login and locks the account with back-off.
func (s *Service) recordFailure(ctx context.Context, userID uint64, failedBefore uint32, now time.Time) {
	var err error = s.queries.RecordLoginFailure(ctx, store.RecordLoginFailureParams{
		LockedUntil: nullTime(lockoutUntil(failedBefore+1, now)),
		ID:          userID,
	})
	if err != nil {
		s.logger.Error("record failed login", slog.Any("error", err))
	}
}

// LoginFlowValid reports whether a half-finished login can still take a code.
func (s *Service) LoginFlowValid(ctx context.Context, flowToken string) bool {
	var err error
	_, err = s.loadFlow(ctx, flowToken, store.AuthFlowsKindLogin)
	return err == nil
}

// ConfirmLogin checks the 2FA code of a half-finished login (step 2 of 2)
// and returns a new session token. After maxFailedCodes wrong codes the
// login is dropped (ErrTooManyCodes); wrong codes also count towards the
// account lockout.
func (s *Service) ConfirmLogin(ctx context.Context, flowToken string, code string, client Client) (string, error) {
	var flow store.AuthFlow
	var err error
	flow, err = s.loadFlow(ctx, flowToken, store.AuthFlowsKindLogin)
	if err != nil {
		return "", err
	}
	var user store.GetUserByIDRow
	user, err = s.queries.GetUserByID(ctx, flow.UserID)
	if err != nil {
		return "", fmt.Errorf("load account: %w", err)
	}
	var now time.Time = s.clock()
	if user.Status != store.UsersStatusActive || (user.LockedUntil.Valid && now.Before(user.LockedUntil.Time)) {
		_ = s.queries.DeleteAuthFlow(ctx, flow.IDHash)
		return "", ErrFlowExpired
	}

	var sessionToken string
	var ok bool
	err = s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error
		ok, txErr = s.useLoginCode(ctx, queries, user.ID, user.TotpSecret, user.TotpLastStep, code, now)
		if txErr != nil || !ok {
			return txErr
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
		return audit.Write(ctx, queries, now, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionLoginOK, IP: client.IP})
	})
	if err != nil {
		return "", err
	}
	if ok {
		return sessionToken, nil
	}

	s.recordFailure(ctx, user.ID, user.FailedLogins, now)
	s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionTOTPFail, IP: client.IP})
	if flow.FailedCodes+1 >= maxFailedCodes {
		err = s.queries.DeleteAuthFlow(ctx, flow.IDHash)
		if err != nil {
			return "", fmt.Errorf("drop login: %w", err)
		}
		return "", ErrTooManyCodes
	}
	err = s.queries.AddAuthFlowFailure(ctx, flow.IDHash)
	if err != nil {
		return "", fmt.Errorf("count wrong code: %w", err)
	}
	return "", ErrInvalidCode
}
