package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Identity is the logged-in account behind a request.
type Identity struct {
	UserID   uint64
	Username string
	// IsAdmin is read from the admins table on every request.
	IsAdmin             bool
	MaxSites            uint32
	SiteCreationBlocked bool
	// SessionHash is the SHA-256 of the session token; the CSRF token is
	// bound to it.
	SessionHash []byte
	PublicID    string
	ReauthAt    *time.Time
}

// SessionInfo is one session in the "My account" list.
type SessionInfo struct {
	PublicID   string
	IP         string
	UserAgent  string
	CreatedAt  time.Time
	LastSeenAt time.Time
	Current    bool
}

// Client describes where a request came from.
type Client struct {
	IP        string
	UserAgent string
}

// createSession stores a new session and returns its token (for the cookie).
func createSession(ctx context.Context, queries *store.Queries, userID uint64, client Client, now time.Time) (string, error) {
	var token string
	var hash []byte
	var err error
	token, hash, err = auth.NewToken()
	if err != nil {
		return "", err
	}
	var publicID []byte
	publicID, err = auth.NewRandomBytes(publicIDBytes)
	if err != nil {
		return "", err
	}
	err = queries.CreateSession(ctx, store.CreateSessionParams{
		IDHash:     hash,
		PublicID:   base64.RawURLEncoding.EncodeToString(publicID),
		UserID:     userID,
		Ip:         client.IP,
		UserAgent:  cleanUserAgent(client.UserAgent),
		CreatedAt:  now,
		LastSeenAt: now,
	})
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return token, nil
}

// Authenticate returns the account of a session token. Expired sessions
// (idle for 30 minutes, or older than 12 hours) and sessions of accounts
// that are no longer active are deleted and give ErrNoSession.
func (s *Service) Authenticate(ctx context.Context, token string) (Identity, error) {
	var hash []byte
	var err error
	hash, err = auth.HashToken(token)
	if err != nil {
		return Identity{}, ErrNoSession
	}
	var row store.GetSessionUserRow
	row, err = s.queries.GetSessionUser(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, ErrNoSession
	}
	if err != nil {
		return Identity{}, fmt.Errorf("load session: %w", err)
	}
	var now time.Time = s.clock()
	if row.Status != store.UsersStatusActive ||
		now.Sub(row.LastSeenAt) > SessionIdleTimeout ||
		now.Sub(row.CreatedAt) > SessionMaxAge {
		err = s.queries.DeleteSession(ctx, hash)
		if err != nil {
			return Identity{}, fmt.Errorf("delete expired session: %w", err)
		}
		return Identity{}, ErrNoSession
	}
	if now.Sub(row.LastSeenAt) >= sessionTouchInterval {
		err = s.queries.TouchSession(ctx, store.TouchSessionParams{LastSeenAt: now, IDHash: hash})
		if err != nil {
			return Identity{}, fmt.Errorf("touch session: %w", err)
		}
	}
	var identity Identity = Identity{
		UserID:              row.UserID,
		Username:            row.Username,
		IsAdmin:             row.IsAdmin == 1,
		MaxSites:            row.MaxSites,
		SiteCreationBlocked: row.SiteCreationBlocked,
		SessionHash:         hash,
		PublicID:            row.PublicID,
	}
	if row.ReauthAt.Valid {
		var reauthAt time.Time = row.ReauthAt.Time
		identity.ReauthAt = &reauthAt
	}
	return identity, nil
}

// Logout ends the current session.
func (s *Service) Logout(ctx context.Context, identity Identity, client Client) error {
	var err error = s.queries.DeleteSession(ctx, identity.SessionHash)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(identity.UserID), Action: audit.ActionLogout, IP: client.IP})
	return nil
}

// ReauthValid reports whether the session re-authenticated in the last
// five minutes.
func (s *Service) ReauthValid(identity Identity) bool {
	return identity.ReauthAt != nil && s.clock().Sub(*identity.ReauthAt) <= ReauthWindow
}

// Reauth confirms the person at the keyboard with their password or a 2FA
// code, for sensitive actions.
func (s *Service) Reauth(ctx context.Context, identity Identity, password string, code string, client Client) error {
	var user store.GetUserByIDRow
	var err error
	user, err = s.queries.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	var now time.Time = s.clock()
	var confirmed bool = false
	if code != "" {
		confirmed, err = s.useLoginCode(ctx, s.queries, user.ID, user.TotpSecret, user.TotpLastStep, code, now)
		if err != nil {
			return err
		}
	} else if password != "" && user.PasswordHash.Valid {
		confirmed, _, err = auth.VerifyPassword(ctx, password, user.PasswordHash.String)
		if err != nil {
			return fmt.Errorf("check password: %w", err)
		}
	}
	if !confirmed {
		s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionReauthFail, IP: client.IP})
		return ErrInvalidCredentials
	}
	err = s.queries.SetSessionReauth(ctx, store.SetSessionReauthParams{ReauthAt: sql.NullTime{Time: now, Valid: true}, IDHash: identity.SessionHash})
	if err != nil {
		return fmt.Errorf("store re-authentication: %w", err)
	}
	s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionReauthOK, IP: client.IP})
	return nil
}

// useLoginCode checks a code against the account's active 2FA secret and
// marks its time step as used, atomically, so it works only once.
func (s *Service) useLoginCode(ctx context.Context, queries *store.Queries, userID uint64, sealed []byte, lastStep int64, code string, now time.Time) (bool, error) {
	if len(sealed) == 0 {
		return false, nil
	}
	var secret []byte
	var err error
	secret, err = s.openSecret(userID, columnTOTPSecret, sealed)
	if err != nil {
		return false, err
	}
	var step int64
	var ok bool
	step, ok = auth.VerifyTOTP(secret, code, now, lastStep)
	if !ok {
		return false, nil
	}
	var changed int64
	changed, err = queries.UseTOTPStep(ctx, store.UseTOTPStepParams{Step: step, ID: userID})
	if err != nil {
		return false, fmt.Errorf("mark code as used: %w", err)
	}
	return changed == 1, nil
}

// ListSessions returns the account's sessions, newest activity first.
func (s *Service) ListSessions(ctx context.Context, identity Identity) ([]SessionInfo, error) {
	var rows []store.ListUserSessionsRow
	var err error
	rows, err = s.queries.ListUserSessions(ctx, identity.UserID)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	var sessions []SessionInfo = make([]SessionInfo, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, SessionInfo{
			PublicID:   row.PublicID,
			IP:         row.Ip,
			UserAgent:  row.UserAgent,
			CreatedAt:  row.CreatedAt,
			LastSeenAt: row.LastSeenAt,
			Current:    bytes.Equal(row.IDHash, identity.SessionHash),
		})
	}
	return sessions, nil
}

// RevokeSession ends one of the account's other sessions.
func (s *Service) RevokeSession(ctx context.Context, identity Identity, publicID string, client Client) error {
	var changed int64
	var err error
	changed, err = s.queries.DeleteSessionByPublicID(ctx, store.DeleteSessionByPublicIDParams{
		PublicID: publicID,
		UserID:   identity.UserID,
		IDHash:   identity.SessionHash,
	})
	if err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	if changed == 0 {
		return ErrNotFound
	}
	s.writeAudit(ctx, audit.Entry{UserID: userIDPointer(identity.UserID), Action: audit.ActionSessionRevoke, IP: client.IP})
	return nil
}

// RevokeOtherSessions ends every session of the account except this one.
func (s *Service) RevokeOtherSessions(ctx context.Context, identity Identity, client Client) (int64, error) {
	var changed int64
	var err error
	changed, err = s.queries.DeleteOtherSessions(ctx, store.DeleteOtherSessionsParams{UserID: identity.UserID, IDHash: identity.SessionHash})
	if err != nil {
		return 0, fmt.Errorf("revoke sessions: %w", err)
	}
	s.writeAudit(ctx, audit.Entry{
		UserID: userIDPointer(identity.UserID),
		Action: audit.ActionSessionsRevokeAll,
		IP:     client.IP,
		Detail: map[string]string{"count": fmt.Sprint(changed)},
	})
	return changed, nil
}

// createFlow stores a half-finished login, sign-up or reset and returns its
// token (for the __Host-flow cookie).
func createFlow(ctx context.Context, queries *store.Queries, kind store.AuthFlowsKind, userID uint64, inviteID *uint64, now time.Time, lifetime time.Duration) (string, error) {
	var token string
	var hash []byte
	var err error
	token, hash, err = auth.NewToken()
	if err != nil {
		return "", err
	}
	err = queries.CreateAuthFlow(ctx, store.CreateAuthFlowParams{
		IDHash:    hash,
		Kind:      kind,
		UserID:    userID,
		InviteID:  inviteID,
		CreatedAt: now,
		ExpiresAt: now.Add(lifetime),
	})
	if err != nil {
		return "", fmt.Errorf("create flow: %w", err)
	}
	return token, nil
}

// loadFlow returns a flow of the given kind that hasn't expired.
func (s *Service) loadFlow(ctx context.Context, token string, kind store.AuthFlowsKind) (store.AuthFlow, error) {
	var hash []byte
	var err error
	hash, err = auth.HashToken(token)
	if err != nil {
		return store.AuthFlow{}, ErrFlowExpired
	}
	var flow store.AuthFlow
	flow, err = s.queries.GetAuthFlow(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AuthFlow{}, ErrFlowExpired
	}
	if err != nil {
		return store.AuthFlow{}, fmt.Errorf("load flow: %w", err)
	}
	if flow.Kind != kind || !s.clock().Before(flow.ExpiresAt) {
		return store.AuthFlow{}, ErrFlowExpired
	}
	return flow, nil
}
