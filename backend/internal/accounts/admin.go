package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Limits of the admin forms (ROUTES.md §6).
const (
	MaxInviteLabelRunes int           = 100 // the size of invites.label
	MinInviteLifetime   time.Duration = time.Hour
	MaxInviteLifetime   time.Duration = 30 * 24 * time.Hour
	MaxSiteLimit        uint32        = 1000
	// invitesShown is how many of the newest invites the Accounts page lists.
	invitesShown int32 = 200
)

// Account list filters.
const (
	FilterAll      string = "all"
	FilterWaiting  string = "waiting"
	FilterDisabled string = "disabled"
)

// ErrInviteClosed means the invite was already used or revoked.
var ErrInviteClosed error = errors.New("invite already used or revoked")

// Invite states shown on the Accounts page.
const (
	InviteOpen    string = "open"
	InviteUsed    string = "used"
	InviteRevoked string = "revoked"
	InviteExpired string = "expired"
)

// InviteInfo is one invite on the Accounts page. The token itself is never
// stored, so it can't be shown again.
type InviteInfo struct {
	ID        uint64
	Label     string
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedBy    string
	State     string
}

// AccountSummary is one account on the Accounts page.
type AccountSummary struct {
	ID                  uint64
	Username            string
	IsAdmin             bool
	Disabled            bool
	MaxSites            uint32
	SiteCount           int64
	SiteCreationBlocked bool
	CreatedAt           time.Time
	LastLoginAt         *time.Time
}

// SiteUsage is what an admin may see of another account's site.
// It has only the site's id, name, port, status and usage numbers
// (PLANNING.md §5; a test checks the fields).
type SiteUsage struct {
	ID              uint64
	Name            string
	HostPort        *uint16
	Status          string
	StoppedByAdmin  bool
	RestartCount    uint32
	DataSizeBytes   *uint64
	StartedAt       *time.Time
	CPUPercent      *float64
	CPULimitPercent *float64
	MemBytes        *uint64
	MemLimit        *uint64
	NetRxGbps       *float64
	NetTxGbps       *float64
	MetricsAt       *time.Time
}

// siteUsageOf copies a usage row; both queries return the same columns.
func siteUsageOf(row store.ListSiteUsageForOwnerRow) SiteUsage {
	return SiteUsage{
		ID:              row.ID,
		Name:            row.Name,
		HostPort:        row.HostPort,
		Status:          string(row.Status),
		StoppedByAdmin:  row.StoppedByAdmin,
		RestartCount:    row.RestartCount,
		DataSizeBytes:   row.DataSizeBytes,
		StartedAt:       timePointer(row.StartedAt),
		CPUPercent:      floatPointer(row.CpuPercent),
		CPULimitPercent: floatPointer(row.CpuLimitPercent),
		MemBytes:        row.MemBytes,
		MemLimit:        row.MemLimit,
		NetRxGbps:       floatPointer(row.NetRxGbps),
		NetTxGbps:       floatPointer(row.NetTxGbps),
		MetricsAt:       timePointer(row.MetricsAt),
	}
}

// floatPointer turns a nullable number into a pointer.
func floatPointer(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	var copied float64 = value.Float64
	return &copied
}

// SiteUsage returns one site's usage row for an admin: a site of the
// account, not archived. ErrNotFound otherwise.
func (s *Service) SiteUsage(ctx context.Context, ownerID uint64, siteID uint64) (SiteUsage, error) {
	var row store.GetSiteUsageForOwnerRow
	var err error
	row, err = s.queries.GetSiteUsageForOwner(ctx, store.GetSiteUsageForOwnerParams{ID: siteID, OwnerID: &ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return SiteUsage{}, ErrNotFound
	}
	if err != nil {
		return SiteUsage{}, fmt.Errorf("read site usage: %w", err)
	}
	return siteUsageOf(store.ListSiteUsageForOwnerRow(row)), nil
}

// AccountProfile is a user profile for admins.
type AccountProfile struct {
	AccountSummary
	TOTPEnabled  bool
	ResetPending bool
	Sites        []SiteUsage
}

// ValidateInviteLabel checks an invite's label (optional; required is the
// caller's choice) and returns it trimmed.
func ValidateInviteLabel(label string) (string, error) {
	var trimmed string = strings.TrimSpace(label)
	if len([]rune(trimmed)) > MaxInviteLabelRunes {
		return "", fmt.Errorf("the label may be at most %d characters", MaxInviteLabelRunes)
	}
	for _, char := range trimmed {
		if unicode.IsControl(char) {
			return "", errors.New("the label must not contain control characters")
		}
	}
	return trimmed, nil
}

// ListInvites returns the newest invites.
func (s *Service) ListInvites(ctx context.Context) ([]InviteInfo, error) {
	var rows []store.ListInvitesRow
	var err error
	rows, err = s.queries.ListInvites(ctx, invitesShown)
	if err != nil {
		return nil, fmt.Errorf("list invites: %w", err)
	}
	var now time.Time = s.clock()
	var invites []InviteInfo = make([]InviteInfo, 0, len(rows))
	for _, row := range rows {
		var info InviteInfo = InviteInfo{
			ID:        row.ID,
			Label:     row.Label.String,
			CreatedBy: row.CreatedByName.String,
			CreatedAt: row.CreatedAt,
			ExpiresAt: row.ExpiresAt,
			UsedBy:    row.UsedByName.String,
			State:     InviteOpen,
		}
		switch {
		case row.UsedAt.Valid:
			info.State = InviteUsed
		case row.RevokedAt.Valid:
			info.State = InviteRevoked
		case !now.Before(row.ExpiresAt):
			info.State = InviteExpired
		}
		invites = append(invites, info)
	}
	return invites, nil
}

// RevokeInvite stops an unused invite from working.
func (s *Service) RevokeInvite(ctx context.Context, admin Identity, inviteID uint64, client Client) error {
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var changed int64
		var err error
		changed, err = queries.RevokeInvite(ctx, store.RevokeInviteParams{RevokedAt: sql.NullTime{Time: now, Valid: true}, ID: inviteID})
		if err != nil {
			return fmt.Errorf("revoke invite: %w", err)
		}
		if changed != 1 {
			_, err = queries.GetInviteByID(ctx, inviteID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("load invite: %w", err)
			}
			return ErrInviteClosed
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: userIDPointer(admin.UserID),
			Action: audit.ActionInviteRevoke,
			IP:     client.IP,
			Detail: map[string]string{"invite": strconv.FormatUint(inviteID, 10)},
		})
	})
}

// ListAccounts returns the accounts for one of the filters.
func (s *Service) ListAccounts(ctx context.Context, filter string) ([]AccountSummary, error) {
	if filter != FilterWaiting && filter != FilterDisabled {
		filter = FilterAll
	}
	var rows []store.ListAccountsRow
	var err error
	rows, err = s.queries.ListAccounts(ctx, store.ListAccountsParams{Filter: filter})
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	var accounts []AccountSummary = make([]AccountSummary, 0, len(rows))
	for _, row := range rows {
		accounts = append(accounts, AccountSummary{
			ID:                  row.ID,
			Username:            row.Username,
			IsAdmin:             row.IsAdmin,
			Disabled:            row.Status == store.UsersStatusDisabled,
			MaxSites:            row.MaxSites,
			SiteCount:           row.SiteCount,
			SiteCreationBlocked: row.SiteCreationBlocked,
			CreatedAt:           row.CreatedAt,
			LastLoginAt:         timePointer(row.LastLoginAt),
		})
	}
	return accounts, nil
}

// Profile returns a user profile with the usage of the account's sites.
// Unfinished sign-ups and unknown ids are ErrNotFound.
func (s *Service) Profile(ctx context.Context, userID uint64) (AccountProfile, error) {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.queries.GetAccountProfile(ctx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountProfile{}, ErrNotFound
	}
	if err != nil {
		return AccountProfile{}, fmt.Errorf("load account: %w", err)
	}
	var profile AccountProfile = AccountProfile{
		AccountSummary: AccountSummary{
			ID:                  row.ID,
			Username:            row.Username,
			IsAdmin:             row.IsAdmin,
			Disabled:            row.Status == store.UsersStatusDisabled,
			MaxSites:            row.MaxSites,
			SiteCount:           row.SiteCount,
			SiteCreationBlocked: row.SiteCreationBlocked,
			CreatedAt:           row.CreatedAt,
			LastLoginAt:         timePointer(row.LastLoginAt),
		},
		TOTPEnabled:  row.TotpEnabled,
		ResetPending: row.ResetPending,
	}
	var sites []store.ListSiteUsageForOwnerRow
	sites, err = s.queries.ListSiteUsageForOwner(ctx, &row.ID)
	if err != nil {
		return AccountProfile{}, fmt.Errorf("list site usage: %w", err)
	}
	for _, site := range sites {
		profile.Sites = append(profile.Sites, siteUsageOf(site))
	}
	return profile, nil
}

// manageableAccount loads an account an admin may act on: it exists, has
// finished sign-up and isn't an admin. Everything else is ErrNotFound (the
// routes answer 404, as for a missing account).
func (s *Service) manageableAccount(ctx context.Context, userID uint64) (store.GetAccountProfileRow, error) {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.queries.GetAccountProfile(ctx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return store.GetAccountProfileRow{}, ErrNotFound
	}
	if err != nil {
		return store.GetAccountProfileRow{}, fmt.Errorf("load account: %w", err)
	}
	if row.IsAdmin {
		return store.GetAccountProfileRow{}, ErrNotFound
	}
	return row, nil
}

// adminEntry is the audit entry of an admin's action on another account. It
// is logged on the admin (their IP stays out of the account's own log).
func adminEntry(admin Identity, action string, username string, client Client, detail map[string]string) audit.Entry {
	if detail == nil {
		detail = map[string]string{}
	}
	detail["account"] = username
	return audit.Entry{UserID: userIDPointer(admin.UserID), Action: action, IP: client.IP, Detail: detail}
}

// requireChanged turns "no row changed" into ErrNotFound: the account
// became an admin or vanished between loading and changing it.
func requireChanged(changed int64, err error) error {
	if err != nil {
		return fmt.Errorf("update account: %w", err)
	}
	if changed != 1 {
		return ErrNotFound
	}
	return nil
}

// SetSiteLimit sets how many sites the account may have. Lowering it below
// the current count removes no sites.
func (s *Service) SetSiteLimit(ctx context.Context, admin Identity, userID uint64, maxSitesText string, client Client) error {
	var parsed uint64
	var err error
	parsed, err = strconv.ParseUint(strings.TrimSpace(maxSitesText), 10, 32)
	if err != nil || parsed > uint64(MaxSiteLimit) {
		return FieldErrors{"maxSites": fmt.Sprintf("enter a whole number from 0 to %d", MaxSiteLimit)}
	}
	var maxSites uint32 = uint32(parsed) // #nosec G115 -- checked against MaxSiteLimit above
	var row store.GetAccountProfileRow
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return err
	}
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = requireChanged(queries.SetSiteLimit(ctx, store.SetSiteLimitParams{MaxSites: maxSites, ID: userID}))
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, adminEntry(admin, audit.ActionAccountLimit, row.Username, client, map[string]string{
			"from": strconv.FormatUint(uint64(row.MaxSites), 10),
			"to":   strconv.FormatUint(uint64(maxSites), 10),
		}))
	})
}

// SetSiteCreationBlocked turns "Block new sites" on or off. A blocked
// account keeps full control of its existing sites.
func (s *Service) SetSiteCreationBlocked(ctx context.Context, admin Identity, userID uint64, blocked bool, client Client) error {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return err
	}
	var action string = audit.ActionAccountUnblock
	if blocked {
		action = audit.ActionAccountBlock
	}
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = requireChanged(queries.SetSiteCreationBlocked(ctx, store.SetSiteCreationBlockedParams{Blocked: blocked, ID: userID}))
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, adminEntry(admin, action, row.Username, client, nil))
	})
}

// DisableAccount stops the account from logging in and ends all its
// sessions and half-finished logins at once. Its sites keep running.
func (s *Service) DisableAccount(ctx context.Context, admin Identity, userID uint64, client Client) error {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return err
	}
	if row.Status == store.UsersStatusDisabled {
		return nil
	}
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = requireChanged(queries.DisableUser(ctx, userID))
		if txErr != nil {
			return txErr
		}
		_, txErr = queries.DeleteUserSessions(ctx, userID)
		if txErr != nil {
			return fmt.Errorf("end sessions: %w", txErr)
		}
		txErr = queries.DeleteUserAuthFlows(ctx, userID)
		if txErr != nil {
			return fmt.Errorf("end logins: %w", txErr)
		}
		return audit.Write(ctx, queries, now, adminEntry(admin, audit.ActionAccountDisable, row.Username, client, nil))
	})
}

// EnableAccount lets a disabled account log in again (and clears its
// lockout).
func (s *Service) EnableAccount(ctx context.Context, admin Identity, userID uint64, client Client) error {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return err
	}
	if row.Status != store.UsersStatusDisabled {
		return nil
	}
	var now time.Time = s.clock()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = requireChanged(queries.EnableUser(ctx, userID))
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, adminEntry(admin, audit.ActionAccountEnable, row.Username, client, nil))
	})
}

// AdminResetLink clears another account's password and 2FA, logs it out
// everywhere and returns a one-time reset link token. Admin accounts can
// only be reset on the command line (`autohoster reset create`).
func (s *Service) AdminResetLink(ctx context.Context, admin Identity, userID uint64, client Client) (string, time.Time, error) {
	var row store.GetAccountProfileRow
	var err error
	row, err = s.manageableAccount(ctx, userID)
	if err != nil {
		return "", time.Time{}, err
	}
	return s.CreateResetLink(ctx, row.Username, DefaultResetLifetime, userIDPointer(admin.UserID), client)
}

// timePointer converts a nullable time.
func timePointer(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	var copied time.Time = value.Time
	return &copied
}
