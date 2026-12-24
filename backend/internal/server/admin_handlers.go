package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// defaultInviteDays is the preset of the "valid for" field.
const defaultInviteDays int = 7

// accountFilters are the account list's filter choices.
var accountFilters []components.Filter = []components.Filter{
	{Value: accounts.FilterAll, Label: "All"},
	{Value: accounts.FilterWaiting, Label: "Limit 0 — waiting"},
	{Value: accounts.FilterDisabled, Label: "Disabled"},
}

// accountsNotices are the success messages of the Accounts page (?done=…).
var accountsNotices map[string]string = map[string]string{
	"revoked": "The invite link was revoked.",
}

// profileNotices are the success messages of a profile (?done=…).
var profileNotices map[string]string = map[string]string{
	"limit":     "The site limit was saved.",
	"blocked":   "Creating new sites is now blocked for this account. Its existing sites are not affected.",
	"unblocked": "This account may create new sites again (up to its limit).",
	"disabled":  "The account was disabled and logged out everywhere. Its sites keep running.",
	"enabled":   "The account can log in again.",
}

// requireAdmin lets only admins through. Everyone else gets the same 404 as
// for a page that doesn't exist. The admin flag is read from the database
// with the session on every request (loadIdentity).
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var identity accounts.Identity
		var ok bool
		identity, ok = IdentityFrom(r.Context())
		if !ok || !identity.IsAdmin {
			s.renderError(w, r, http.StatusNotFound, nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// profilePathOf is the profile page of the account in the URL.
func profilePathOf(r *http.Request) string {
	return "/admin/accounts/" + chi.URLParam(r, "userID")
}

// handleAdminAccounts shows invites and accounts (GET /admin/accounts).
func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	var view components.AdminAccountsView = components.AdminAccountsView{
		Filter:          r.URL.Query().Get("filter"),
		InviteValidDays: strconv.Itoa(defaultInviteDays),
		Notice:          accountsNotices[r.URL.Query().Get("done")],
	}
	s.renderAdminAccounts(w, r, http.StatusOK, view)
}

// renderAdminAccounts fills in the lists and shows the Accounts page.
func (s *Server) renderAdminAccounts(w http.ResponseWriter, r *http.Request, status int, view components.AdminAccountsView) {
	if view.Filter != accounts.FilterWaiting && view.Filter != accounts.FilterDisabled {
		view.Filter = accounts.FilterAll
	}
	view.Filters = accountFilters
	view.MaxValidDays = int(accounts.MaxInviteLifetime / (24 * time.Hour))
	view.MaxLabelRunes = accounts.MaxInviteLabelRunes
	var invites []accounts.InviteInfo
	var err error
	invites, err = s.accounts.ListInvites(r.Context())
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	for _, invite := range invites {
		view.Invites = append(view.Invites, components.InviteRow{
			ID:        invite.ID,
			Label:     invite.Label,
			CreatedBy: invite.CreatedBy,
			CreatedAt: invite.CreatedAt,
			ExpiresAt: invite.ExpiresAt,
			UsedBy:    invite.UsedBy,
			State:     invite.State,
		})
	}
	var list []accounts.AccountSummary
	list, err = s.accounts.ListAccounts(r.Context(), view.Filter)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	for _, account := range list {
		view.Accounts = append(view.Accounts, accountRow(account))
	}
	s.render(w, r, status, components.AdminAccounts(s.page(r, "Accounts"), view))
}

// accountRow converts an account for the templates.
func accountRow(account accounts.AccountSummary) components.AccountRow {
	return components.AccountRow{
		ID:          account.ID,
		Username:    account.Username,
		IsAdmin:     account.IsAdmin,
		Disabled:    account.Disabled,
		Blocked:     account.SiteCreationBlocked,
		MaxSites:    account.MaxSites,
		SiteCount:   account.SiteCount,
		CreatedAt:   account.CreatedAt,
		LastLoginAt: account.LastLoginAt,
	}
}

// handleCreateInvite makes an invite link and shows it once
// (POST /admin/invites, needs re-authentication).
func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	var view components.AdminAccountsView = components.AdminAccountsView{
		InviteLabel:     r.PostFormValue("label"),
		InviteValidDays: strings.TrimSpace(r.PostFormValue("validDays")),
		InviteErrors:    map[string]string{},
	}
	var label string
	var err error
	label, err = accounts.ValidateInviteLabel(view.InviteLabel)
	if err != nil {
		view.InviteErrors["label"] = err.Error()
	}
	var maxDays int = int(accounts.MaxInviteLifetime / (24 * time.Hour))
	var days int
	days, err = strconv.Atoi(view.InviteValidDays)
	if err != nil || days < 1 || days > maxDays {
		view.InviteErrors["validDays"] = fmt.Sprintf("valid for must be a whole number of days from 1 to %d", maxDays)
	}
	if len(view.InviteErrors) > 0 {
		s.renderAdminAccounts(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	var identity accounts.Identity = identityOf(r)
	var token string
	var expiresAt time.Time
	token, expiresAt, err = s.accounts.CreateInvite(r.Context(), label, time.Duration(days)*24*time.Hour, &identity.UserID, clientOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.renderAdminAccounts(w, r, http.StatusOK, components.AdminAccountsView{
		NewInvite:       &components.NewLink{URL: s.options.BaseURL + "/register?invite=" + token, ExpiresAt: expiresAt},
		InviteValidDays: strconv.Itoa(defaultInviteDays),
	})
}

// handleRevokeInvite stops an unused invite link
// (POST /admin/invites/{inviteID}/revoke).
func (s *Server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	var inviteID uint64
	var err error
	inviteID, err = authz.ParseID(chi.URLParam(r, "inviteID"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	err = s.accounts.RevokeInvite(r.Context(), identityOf(r), inviteID, clientOf(r))
	switch {
	case err == nil:
		redirect(w, r, "/admin/accounts?done=revoked")
	case errors.Is(err, accounts.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, nil)
	case errors.Is(err, accounts.ErrInviteClosed):
		s.renderAdminAccounts(w, r, http.StatusConflict, components.AdminAccountsView{
			Notice:          "This invite link was already used or revoked.",
			NoticeIsProblem: true,
			InviteValidDays: strconv.Itoa(defaultInviteDays),
		})
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// profileUserID reads {userID}; on a malformed id it answers 404.
func (s *Server) profileUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	var userID uint64
	var err error
	userID, err = authz.ParseID(chi.URLParam(r, "userID"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, nil)
		return 0, false
	}
	return userID, true
}

// handleAdminProfile shows a user profile (GET /admin/accounts/{userID}).
func (s *Server) handleAdminProfile(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	s.renderAdminProfile(w, r, http.StatusOK, userID, components.AdminProfileView{Notice: profileNotices[r.URL.Query().Get("done")]})
}

// renderAdminProfile loads the account and shows its profile; view carries
// the parts that depend on the request (notice, errors, a new reset link).
func (s *Server) renderAdminProfile(w http.ResponseWriter, r *http.Request, status int, userID uint64, view components.AdminProfileView) {
	var profile accounts.AccountProfile
	var err error
	profile, err = s.accounts.Profile(r.Context(), userID)
	if errors.Is(err, accounts.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Account = accountRow(profile.AccountSummary)
	view.TOTPEnabled = profile.TOTPEnabled
	view.ResetPending = profile.ResetPending
	view.MaxSiteLimit = accounts.MaxSiteLimit
	if view.LimitValue == "" {
		view.LimitValue = strconv.FormatUint(uint64(profile.MaxSites), 10)
	}
	var now time.Time = time.Now()
	for _, site := range profile.Sites {
		view.Sites = append(view.Sites, siteUsageRow(site, now))
	}
	s.render(w, r, status, components.AdminProfile(s.page(r, profile.Username), view))
}

// siteUsageRow formats one site's usage.
func siteUsageRow(site accounts.SiteUsage, now time.Time) components.SiteUsageRow {
	var row components.SiteUsageRow = components.SiteUsageRow{
		Name:           site.Name,
		Port:           "—",
		Status:         site.Status,
		StoppedByAdmin: site.StoppedByAdmin,
		DataSize:       "—",
		Uptime:         "—",
		Restarts:       site.RestartCount,
	}
	if site.HostPort != nil {
		row.Port = strconv.FormatUint(uint64(*site.HostPort), 10)
	}
	if site.DataSizeBytes != nil {
		row.DataSize = formatBytes(*site.DataSizeBytes)
	}
	if site.StartedAt != nil && site.Status == "up" {
		row.Uptime = formatUptime(now.Sub(*site.StartedAt))
	}
	return row
}

// formatBytes shows a size in binary units ("40 MiB", "1.2 GiB").
func formatBytes(size uint64) string {
	var units []string = []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	var value float64 = float64(size)
	var unit int = 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return strconv.FormatUint(size, 10) + " B"
	}
	if value < 10 {
		return strconv.FormatFloat(value, 'f', 1, 64) + " " + units[unit]
	}
	return strconv.FormatFloat(value, 'f', 0, 64) + " " + units[unit]
}

// formatUptime shows a duration as "4 d 2 h" or "3 h 12 min".
func formatUptime(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	var days int64 = int64(duration / (24 * time.Hour))
	var hours int64 = int64(duration%(24*time.Hour)) / int64(time.Hour)
	var minutes int64 = int64(duration%time.Hour) / int64(time.Minute)
	if days > 0 {
		return fmt.Sprintf("%d d %d h", days, hours)
	}
	return fmt.Sprintf("%d h %d min", hours, minutes)
}

// adminActionResult answers an account action: 303 back to the profile
// with a notice, 404 for missing or admin accounts.
func (s *Server) adminActionResult(w http.ResponseWriter, r *http.Request, userID uint64, err error, done string) {
	switch {
	case err == nil:
		redirect(w, r, "/admin/accounts/"+strconv.FormatUint(userID, 10)+"?done="+done)
	case errors.Is(err, accounts.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, nil)
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// handleSetSiteLimit sets the account's site limit
// (POST /admin/accounts/{userID}/limit, needs re-authentication).
func (s *Server) handleSetSiteLimit(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	var value string = r.PostFormValue("maxSites")
	var err error = s.accounts.SetSiteLimit(r.Context(), identityOf(r), userID, value, clientOf(r))
	var problems map[string]string
	problems, ok = fieldErrors(err)
	if ok {
		s.renderAdminProfile(w, r, http.StatusUnprocessableEntity, userID, components.AdminProfileView{LimitValue: value, LimitErrors: problems})
		return
	}
	s.adminActionResult(w, r, userID, err, "limit")
}

// handleSetBlocked turns "Block new sites" on or off
// (POST /admin/accounts/{userID}/block).
func (s *Server) handleSetBlocked(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	var blocked bool
	switch r.PostFormValue("blocked") {
	case "true":
		blocked = true
	case "false":
		blocked = false
	default:
		s.renderError(w, r, http.StatusBadRequest, nil)
		return
	}
	var err error = s.accounts.SetSiteCreationBlocked(r.Context(), identityOf(r), userID, blocked, clientOf(r))
	var done string = "unblocked"
	if blocked {
		done = "blocked"
	}
	s.adminActionResult(w, r, userID, err, done)
}

// confirmed checks the "I understand" box of a destructive action; without
// it the profile is shown again with a message.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, userID uint64) bool {
	if r.PostFormValue("confirm") == "yes" {
		return true
	}
	s.renderAdminProfile(w, r, http.StatusUnprocessableEntity, userID, components.AdminProfileView{ConfirmError: "tick the box to confirm"})
	return false
}

// handleAdminReset clears the account's password and 2FA and shows a reset
// link once (POST /admin/accounts/{userID}/reset, needs re-authentication).
func (s *Server) handleAdminReset(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok || !s.confirmed(w, r, userID) {
		return
	}
	var token string
	var expiresAt time.Time
	var err error
	token, expiresAt, err = s.accounts.AdminResetLink(r.Context(), identityOf(r), userID, clientOf(r))
	if err != nil {
		s.adminActionResult(w, r, userID, err, "")
		return
	}
	s.renderAdminProfile(w, r, http.StatusOK, userID, components.AdminProfileView{
		ResetLink: &components.NewLink{URL: s.options.BaseURL + "/reset?token=" + token, ExpiresAt: expiresAt},
		Notice:    "The password and 2FA were cleared and the account was logged out everywhere.",
	})
}

// handleDisableAccount disables the account
// (POST /admin/accounts/{userID}/disable, needs re-authentication).
func (s *Server) handleDisableAccount(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok || !s.confirmed(w, r, userID) {
		return
	}
	s.adminActionResult(w, r, userID, s.accounts.DisableAccount(r.Context(), identityOf(r), userID, clientOf(r)), "disabled")
}

// handleEnableAccount enables a disabled account
// (POST /admin/accounts/{userID}/enable).
func (s *Server) handleEnableAccount(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	s.adminActionResult(w, r, userID, s.accounts.EnableAccount(r.Context(), identityOf(r), userID, clientOf(r)), "enabled")
}
