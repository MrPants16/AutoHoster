package server

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// accountNotices are the success messages of the account page, chosen with
// ?done=… after a redirect.
var accountNotices map[string]string = map[string]string{
	"password": "Your password was changed. All other sessions were logged out.",
	"2fa":      "Two-factor authentication now uses the new device. All other sessions were logged out.",
	"session":  "The session was logged out.",
	"sessions": "All other sessions were logged out.",
}

// totpResetEnroll is the 2FA setup page for a new device.
var totpResetEnroll enrollPage = enrollPage{
	heading:   "Set up 2FA on a new device",
	intro:     "Your current authenticator keeps working until you enter the first code from the new one.",
	action:    "/account/2fa/confirm",
	cancelURL: "/account",
}

// identityOf returns the logged-in account. Only call it behind requireUser.
func identityOf(r *http.Request) accounts.Identity {
	var identity accounts.Identity
	identity, _ = IdentityFrom(r.Context())
	return identity
}

// handleAccount shows the "My account" page (GET /account).
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, accountNotices[r.URL.Query().Get("done")], nil)
}

// renderAccount shows the account page.
func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, notice string, passwordErrors map[string]string) {
	var identity accounts.Identity = identityOf(r)
	var info accounts.AccountInfo
	var err error
	info, err = s.accounts.Account(r.Context(), identity)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var sessions []accounts.SessionInfo
	sessions, err = s.accounts.ListSessions(r.Context(), identity)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var view components.AccountView = components.AccountView{
		Username:            info.Username,
		Role:                "User",
		MaxSites:            info.MaxSites,
		SiteCreationBlocked: info.SiteCreationBlocked,
		CreatedAt:           info.CreatedAt,
		LastLoginAt:         info.LastLoginAt,
		PasswordErrors:      passwordErrors,
		Notice:              notice,
	}
	if info.IsAdmin {
		view.Role = "Admin"
	}
	for _, session := range sessions {
		view.Sessions = append(view.Sessions, components.SessionRow{
			PublicID:   session.PublicID,
			IP:         session.IP,
			UserAgent:  session.UserAgent,
			CreatedAt:  session.CreatedAt,
			LastSeenAt: session.LastSeenAt,
			Current:    session.Current,
		})
	}
	s.render(w, r, status, components.Account(s.page(r, "My account"), view))
}

// handleChangePassword changes the password (POST /account/password).
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.limits.reauthPerUser, userKey(identity)) {
		return
	}
	var err error = s.accounts.ChangePassword(r.Context(), identity, r.PostFormValue("currentPassword"), r.PostFormValue("newPassword"), r.PostFormValue("newPasswordRepeat"), clientOf(r))
	if err != nil {
		var problems map[string]string
		var ok bool
		problems, ok = fieldErrors(err)
		if !ok {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		s.renderAccount(w, r, http.StatusUnprocessableEntity, "", problems)
		return
	}
	redirect(w, r, "/account?done=password")
}

// handleStartTOTPReset starts setting up 2FA on a new device
// (POST /account/2fa/reset, needs re-authentication).
func (s *Server) handleStartTOTPReset(w http.ResponseWriter, r *http.Request) {
	var enrollment accounts.Enrollment
	var err error
	enrollment, err = s.accounts.StartTOTPReset(r.Context(), identityOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.renderEnroll(w, r, http.StatusOK, totpResetEnroll, enrollment, "")
}

// handleConfirmTOTPReset activates the new 2FA device with its first code
// (POST /account/2fa/confirm).
func (s *Server) handleConfirmTOTPReset(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.limits.codePerIP, ipKey(r)) {
		return
	}
	var err error = s.accounts.ConfirmTOTPReset(r.Context(), identity, r.PostFormValue("code"), clientOf(r))
	switch {
	case err == nil:
		redirect(w, r, "/account?done=2fa")
	case errors.Is(err, accounts.ErrNoPendingSecret):
		redirect(w, r, "/account")
	case errors.Is(err, accounts.ErrInvalidCode):
		var enrollment accounts.Enrollment
		var loadErr error
		enrollment, loadErr = s.accounts.PendingEnrollment(r.Context(), identity)
		if errors.Is(loadErr, accounts.ErrNoPendingSecret) {
			redirect(w, r, "/account")
			return
		}
		if loadErr != nil {
			s.renderError(w, r, http.StatusInternalServerError, loadErr)
			return
		}
		s.renderEnroll(w, r, http.StatusUnprocessableEntity, totpResetEnroll, enrollment, userMessage(err))
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// handleRevokeSession logs out one other session
// (POST /account/sessions/{publicID}/revoke).
func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	var err error = s.accounts.RevokeSession(r.Context(), identityOf(r), chi.URLParam(r, "publicID"), clientOf(r))
	if errors.Is(err, accounts.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	redirect(w, r, "/account?done=session")
}

// handleRevokeOtherSessions logs out every other session
// (POST /account/sessions/revoke-all).
func (s *Server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	var err error
	_, err = s.accounts.RevokeOtherSessions(r.Context(), identityOf(r), clientOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	redirect(w, r, "/account?done=sessions")
}

// handleAudit shows the audit log (GET /audit?page=…&action=…): the
// account's own entries, and for admins every account-level event too.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	var page int
	var err error
	page, err = strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	var action string = r.URL.Query().Get("action")
	if !slices.Contains(audit.AllActions, action) {
		action = ""
	}
	var entries []accounts.AuditEntry
	var hasMore bool
	entries, hasMore, err = s.accounts.AuditLog(r.Context(), identity, page, action)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var view components.AuditView = components.AuditView{
		Page:     page,
		HasMore:  hasMore,
		Action:   action,
		Actions:  audit.AllActions,
		ShowUser: identity.IsAdmin,
	}
	for _, entry := range entries {
		view.Rows = append(view.Rows, components.AuditRow{
			CreatedAt: entry.CreatedAt,
			Username:  entry.Username,
			Action:    entry.Action,
			IP:        entry.IP,
			Detail:    formatDetail(entry),
		})
	}
	s.render(w, r, http.StatusOK, components.Audit(s.page(r, "Audit log"), view))
}

// formatDetail shows an audit entry's details as "key=value, …", sorted.
func formatDetail(entry accounts.AuditEntry) string {
	var parts []string = []string{}
	if entry.SiteID != nil {
		parts = append(parts, "site="+strconv.FormatUint(*entry.SiteID, 10))
	}
	var keys []string = make([]string, 0, len(entry.Detail))
	for key := range entry.Detail {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts = append(parts, key+"="+entry.Detail[key])
	}
	return strings.Join(parts, ", ")
}
