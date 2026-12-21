package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// AuditPageSize is the number of entries per audit log page.
const AuditPageSize int = 50

// maxAuditPage stops absurd offsets.
const maxAuditPage int = 10_000

// AccountInfo is what the "My account" page shows.
type AccountInfo struct {
	Username            string
	IsAdmin             bool
	MaxSites            uint32
	SiteCreationBlocked bool
	CreatedAt           time.Time
	LastLoginAt         *time.Time
	TOTPEnabled         bool
	TOTPPending         bool
}

// AuditEntry is one line on the audit page.
type AuditEntry struct {
	Username  string
	Action    string
	SiteID    *uint64
	IP        string
	Detail    map[string]string
	CreatedAt time.Time
}

// Account returns the account's details for the "My account" page.
func (s *Service) Account(ctx context.Context, identity Identity) (AccountInfo, error) {
	var user store.GetUserByIDRow
	var err error
	user, err = s.queries.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("load account: %w", err)
	}
	var info AccountInfo = AccountInfo{
		Username:            user.Username,
		IsAdmin:             user.IsAdmin == 1,
		MaxSites:            user.MaxSites,
		SiteCreationBlocked: user.SiteCreationBlocked,
		CreatedAt:           user.CreatedAt,
		TOTPEnabled:         len(user.TotpSecret) > 0,
		TOTPPending:         len(user.PendingTotpSecret) > 0,
	}
	if user.LastLoginAt.Valid {
		var lastLogin time.Time = user.LastLoginAt.Time
		info.LastLoginAt = &lastLogin
	}
	return info, nil
}

// ChangePassword sets a new password after checking the current one, then
// ends every other session of the account.
func (s *Service) ChangePassword(ctx context.Context, identity Identity, current string, newPassword string, newPasswordRepeat string, client Client) error {
	var user store.GetUserByIDRow
	var err error
	user, err = s.queries.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	var match bool = false
	if user.PasswordHash.Valid {
		match, _, err = auth.VerifyPassword(ctx, current, user.PasswordHash.String)
		if err != nil {
			return fmt.Errorf("check password: %w", err)
		}
	}
	if !match {
		return FieldErrors{"currentPassword": "the current password is wrong"}
	}
	var passwordErr error = auth.CheckPassword(newPassword, user.Username)
	if passwordErr != nil {
		return FieldErrors{"newPassword": passwordErr.Error()}
	}
	if newPassword != newPasswordRepeat {
		return FieldErrors{"newPasswordRepeat": "the passwords don't match"}
	}
	var hash string
	hash, err = auth.HashPassword(ctx, newPassword)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = queries.SetPasswordHash(ctx, store.SetPasswordHashParams{PasswordHash: sql.NullString{String: hash, Valid: true}, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("set password: %w", txErr)
		}
		_, txErr = queries.DeleteOtherSessions(ctx, store.DeleteOtherSessionsParams{UserID: user.ID, IDHash: identity.SessionHash})
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionPasswordChange, IP: client.IP})
	})
}

// StartTOTPReset creates a new 2FA secret that replaces the current one once
// a code for it is confirmed. Until then the old secret keeps working.
func (s *Service) StartTOTPReset(ctx context.Context, identity Identity) (Enrollment, error) {
	var sealed []byte
	var err error
	sealed, err = s.newPendingSecret(identity.UserID)
	if err != nil {
		return Enrollment{}, err
	}
	err = s.queries.SetPendingTOTPSecret(ctx, store.SetPendingTOTPSecretParams{PendingTotpSecret: sealed, ID: identity.UserID})
	if err != nil {
		return Enrollment{}, fmt.Errorf("store 2FA secret: %w", err)
	}
	return s.enrollment(identity.UserID, identity.Username, sealed)
}

// PendingEnrollment returns the 2FA setup in progress, to show it again.
func (s *Service) PendingEnrollment(ctx context.Context, identity Identity) (Enrollment, error) {
	var user store.GetUserByIDRow
	var err error
	user, err = s.queries.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return Enrollment{}, fmt.Errorf("load account: %w", err)
	}
	return s.enrollment(user.ID, user.Username, user.PendingTotpSecret)
}

// ConfirmTOTPReset activates the new 2FA secret with its first code and
// ends every other session.
func (s *Service) ConfirmTOTPReset(ctx context.Context, identity Identity, code string, client Client) error {
	var user store.GetUserByIDRow
	var err error
	user, err = s.queries.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	var now time.Time = s.clock()
	var sealed []byte
	var step int64
	sealed, step, err = s.checkPendingCode(user.ID, user.PendingTotpSecret, code, now)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(queries *store.Queries) error {
		var changed int64
		var txErr error
		changed, txErr = queries.ActivateTOTPSecret(ctx, store.ActivateTOTPSecretParams{TotpSecret: sealed, TotpLastStep: step, ID: user.ID})
		if txErr != nil {
			return fmt.Errorf("activate 2FA: %w", txErr)
		}
		if changed != 1 {
			return ErrNoPendingSecret
		}
		_, txErr = queries.DeleteOtherSessions(ctx, store.DeleteOtherSessionsParams{UserID: user.ID, IDHash: identity.SessionHash})
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{UserID: userIDPointer(user.ID), Action: audit.ActionTOTPReset, IP: client.IP})
	})
}

// AuditLog returns one page of audit entries the account may see: its own,
// and for admins also every account-level event. hasMore says whether
// another page follows.
func (s *Service) AuditLog(ctx context.Context, identity Identity, page int, action string) ([]AuditEntry, bool, error) {
	if page < 1 {
		page = 1
	}
	if page > maxAuditPage {
		page = maxAuditPage
	}
	var limit int32 = int32(AuditPageSize + 1)           // #nosec G115 -- small constant
	var offset int32 = int32((page - 1) * AuditPageSize) // #nosec G115 -- page is capped above
	var entries []AuditEntry
	if identity.IsAdmin {
		var rows []store.ListAuditForAdminRow
		var err error
		rows, err = s.queries.ListAuditForAdmin(ctx, store.ListAuditForAdminParams{
			UserID:         &identity.UserID,
			AccountActions: audit.AccountActions,
			ActionFilter:   action,
			Limit:          limit,
			Offset:         offset,
		})
		if err != nil {
			return nil, false, fmt.Errorf("read audit log: %w", err)
		}
		for _, row := range rows {
			entries = append(entries, newAuditEntry(row.Username, row.Action, row.SiteID, row.Ip, row.Detail, row.CreatedAt))
		}
	} else {
		var rows []store.ListAuditForUserRow
		var err error
		rows, err = s.queries.ListAuditForUser(ctx, store.ListAuditForUserParams{
			UserID:       &identity.UserID,
			ActionFilter: action,
			Limit:        limit,
			Offset:       offset,
		})
		if err != nil {
			return nil, false, fmt.Errorf("read audit log: %w", err)
		}
		for _, row := range rows {
			entries = append(entries, newAuditEntry(row.Username, row.Action, row.SiteID, row.Ip, row.Detail, row.CreatedAt))
		}
	}
	var hasMore bool = len(entries) > AuditPageSize
	if hasMore {
		entries = entries[:AuditPageSize]
	}
	return entries, hasMore, nil
}

// newAuditEntry converts a database row.
func newAuditEntry(username sql.NullString, action string, siteID *uint64, ip string, detail json.RawMessage, createdAt time.Time) AuditEntry {
	var entry AuditEntry = AuditEntry{Username: username.String, Action: action, SiteID: siteID, IP: ip, CreatedAt: createdAt}
	if len(detail) > 0 {
		_ = json.Unmarshal(detail, &entry.Detail)
	}
	return entry
}
