package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Texts of the sign-up and reset pages.
const (
	inviteInvalidText string = "This invite link is not valid: it may have expired or been used already. Ask an admin for a new one."
	inviteMissingText string = "AutoHoster is invite-only. Ask an admin for an invite link."
	resetInvalidText  string = "This reset link is not valid: it may have expired or been used already. Ask an admin for a new one."
	loggedInText      string = "You are logged in. Log out first to use this link."
)

var (
	registerEnroll enrollPage = enrollPage{
		heading: "Set up two-factor authentication",
		intro:   "Every login needs a code from an authenticator app. Your account is created once you enter the first code.",
		action:  "/register/2fa",
	}
	resetEnroll enrollPage = enrollPage{
		heading: "Set up two-factor authentication again",
		intro:   "Your old authenticator stops working. The reset is finished once you enter the first code.",
		action:  "/reset/2fa",
	}
)

// fieldErrors returns the per-field messages of err, if it is a
// accounts.FieldErrors.
func fieldErrors(err error) (map[string]string, bool) {
	var problems accounts.FieldErrors
	if errors.As(err, &problems) {
		return problems, true
	}
	var portProblems ports.FieldErrors
	if errors.As(err, &portProblems) {
		return portProblems, true
	}
	return nil, false
}

// handleRegisterPage shows the sign-up form of an invite link
// (GET /register?invite=…).
func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		s.renderMessage(w, r, http.StatusConflict, "Already logged in", loggedInText)
		return
	}
	var token string = r.URL.Query().Get("invite")
	if token == "" {
		s.renderMessage(w, r, http.StatusNotFound, "Invite needed", inviteMissingText)
		return
	}
	s.renderRegister(w, r, http.StatusOK, token, "", nil)
}

// renderRegister shows the sign-up form, or the "invalid invite" page.
func (s *Server) renderRegister(w http.ResponseWriter, r *http.Request, status int, token string, username string, problems map[string]string) {
	var invite accounts.Invite
	var err error
	invite, err = s.accounts.CheckInvite(r.Context(), token)
	if errors.Is(err, accounts.ErrInvalidInvite) {
		s.renderMessage(w, r, http.StatusNotFound, "Invite not valid", inviteInvalidText)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, status, components.Register(s.page(r, "Create account"), components.RegisterForm{
		Invite:    token,
		Label:     invite.Label,
		ExpiresAt: invite.ExpiresAt,
		Username:  username,
		Errors:    problems,
	}))
}

// handleUsernameCheck is the live username check of the sign-up form
// (POST /register/check/username). It works only with a valid invite, so it
// can't be used to list accounts.
func (s *Server) handleUsernameCheck(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, r, s.limits.usernamePerIP, ipKey(r)) {
		return
	}
	var err error
	_, err = s.accounts.CheckInvite(r.Context(), r.PostFormValue("invite"))
	if errors.Is(err, accounts.ErrInvalidInvite) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var problem string = ""
	err = s.accounts.CheckUsername(r.Context(), strings.TrimSpace(r.PostFormValue("username")))
	if err != nil {
		if !accounts.IsUsernameProblem(err) {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		problem = err.Error()
	}
	s.render(w, r, http.StatusOK, components.UsernameStatus(problem))
}

// handleRegister checks the sign-up form (POST /register) and moves on to
// the 2FA setup.
func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		s.renderMessage(w, r, http.StatusConflict, "Already logged in", loggedInText)
		return
	}
	if !s.allow(w, r, s.limits.registerPerIP, ipKey(r)) {
		return
	}
	var token string = r.PostFormValue("invite")
	var username string = strings.TrimSpace(r.PostFormValue("username"))
	var flowToken string
	var err error
	flowToken, err = s.accounts.Register(r.Context(), token, username, r.PostFormValue("password"), r.PostFormValue("passwordRepeat"))
	if err != nil {
		var problems map[string]string
		var ok bool
		problems, ok = fieldErrors(err)
		switch {
		case ok:
			s.renderRegister(w, r, http.StatusUnprocessableEntity, token, username, problems)
		case errors.Is(err, accounts.ErrInvalidInvite):
			s.renderMessage(w, r, http.StatusNotFound, "Invite not valid", inviteInvalidText)
		default:
			s.renderError(w, r, http.StatusInternalServerError, err)
		}
		return
	}
	setCookie(w, flowCookieName, flowToken)
	redirect(w, r, "/register/2fa")
}

// handleRegisterEnrollPage shows the 2FA setup of a sign-up
// (GET /register/2fa).
func (s *Server) handleRegisterEnrollPage(w http.ResponseWriter, r *http.Request) {
	s.showFlowEnrollment(w, r, http.StatusOK, store.AuthFlowsKindRegister, registerEnroll, "")
}

// handleRegisterEnroll checks the first 2FA code (POST /register/2fa): the
// account becomes active and is logged in.
func (s *Server) handleRegisterEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, r, s.limits.codePerIP, ipKey(r)) {
		return
	}
	var sessionToken string
	var err error
	sessionToken, err = s.accounts.ConfirmRegistration(r.Context(), cookieValue(r, flowCookieName), r.PostFormValue("code"), clientOf(r))
	s.finishFlow(w, r, err, sessionToken, store.AuthFlowsKindRegister, registerEnroll)
}

// handleResetPage shows the new-password form of a reset link
// (GET /reset?token=…).
func (s *Server) handleResetPage(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		s.renderMessage(w, r, http.StatusConflict, "Already logged in", loggedInText)
		return
	}
	s.renderReset(w, r, http.StatusOK, r.URL.Query().Get("token"), nil)
}

// renderReset shows the new-password form, or the "invalid link" page.
func (s *Server) renderReset(w http.ResponseWriter, r *http.Request, status int, token string, problems map[string]string) {
	var username string
	var err error
	username, err = s.accounts.CheckResetLink(r.Context(), token)
	if errors.Is(err, accounts.ErrInvalidResetLink) {
		s.renderMessage(w, r, http.StatusNotFound, "Reset link not valid", resetInvalidText)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, status, components.ResetPassword(s.page(r, "Reset account"), components.ResetForm{Token: token, Username: username, Errors: problems}))
}

// handleReset sets the new password (POST /reset) and moves on to the new
// 2FA setup.
func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		s.renderMessage(w, r, http.StatusConflict, "Already logged in", loggedInText)
		return
	}
	if !s.allow(w, r, s.limits.resetPerIP, ipKey(r)) {
		return
	}
	var token string = r.PostFormValue("token")
	var flowToken string
	var err error
	flowToken, err = s.accounts.SubmitReset(r.Context(), token, r.PostFormValue("password"), r.PostFormValue("passwordRepeat"))
	if err != nil {
		var problems map[string]string
		var ok bool
		problems, ok = fieldErrors(err)
		switch {
		case ok:
			s.renderReset(w, r, http.StatusUnprocessableEntity, token, problems)
		case errors.Is(err, accounts.ErrInvalidResetLink):
			s.renderMessage(w, r, http.StatusNotFound, "Reset link not valid", resetInvalidText)
		default:
			s.renderError(w, r, http.StatusInternalServerError, err)
		}
		return
	}
	setCookie(w, flowCookieName, flowToken)
	redirect(w, r, "/reset/2fa")
}

// handleResetEnrollPage shows the new 2FA setup of a reset (GET /reset/2fa).
func (s *Server) handleResetEnrollPage(w http.ResponseWriter, r *http.Request) {
	s.showFlowEnrollment(w, r, http.StatusOK, store.AuthFlowsKindReset, resetEnroll, "")
}

// handleResetEnroll checks the first code of the new 2FA secret
// (POST /reset/2fa), finishes the reset and logs the account in.
func (s *Server) handleResetEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, r, s.limits.codePerIP, ipKey(r)) {
		return
	}
	var sessionToken string
	var err error
	sessionToken, err = s.accounts.ConfirmReset(r.Context(), cookieValue(r, flowCookieName), r.PostFormValue("code"), clientOf(r))
	s.finishFlow(w, r, err, sessionToken, store.AuthFlowsKindReset, resetEnroll)
}

// showFlowEnrollment shows the 2FA setup of a half-finished sign-up or reset.
func (s *Server) showFlowEnrollment(w http.ResponseWriter, r *http.Request, status int, kind store.AuthFlowsKind, setup enrollPage, message string) {
	if loggedIn(r) {
		redirect(w, r, "/")
		return
	}
	var enrollment accounts.Enrollment
	var err error
	enrollment, err = s.accounts.FlowEnrollment(r.Context(), cookieValue(r, flowCookieName), kind)
	if errors.Is(err, accounts.ErrFlowExpired) {
		clearCookie(w, flowCookieName)
		s.renderMessage(w, r, http.StatusNotFound, "Step expired", flowExpiredText(kind))
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.renderEnroll(w, r, status, setup, enrollment, message)
}

// finishFlow handles the result of the last step of a sign-up or reset.
func (s *Server) finishFlow(w http.ResponseWriter, r *http.Request, err error, sessionToken string, kind store.AuthFlowsKind, setup enrollPage) {
	switch {
	case err == nil:
		s.startSession(w, sessionToken)
		redirect(w, r, "/")
	case errors.Is(err, accounts.ErrInvalidCode):
		s.showFlowEnrollment(w, r, http.StatusUnprocessableEntity, kind, setup, userMessage(err))
	case errors.Is(err, accounts.ErrFlowExpired), errors.Is(err, accounts.ErrNoPendingSecret):
		clearCookie(w, flowCookieName)
		s.renderMessage(w, r, http.StatusNotFound, "Step expired", flowExpiredText(kind))
	case errors.Is(err, accounts.ErrInvalidInvite):
		clearCookie(w, flowCookieName)
		s.renderMessage(w, r, http.StatusNotFound, "Invite not valid", inviteInvalidText)
	case errors.Is(err, accounts.ErrInvalidResetLink):
		clearCookie(w, flowCookieName)
		s.renderMessage(w, r, http.StatusNotFound, "Reset link not valid", resetInvalidText)
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// flowExpiredText tells people how to start a sign-up or reset again.
func flowExpiredText(kind store.AuthFlowsKind) string {
	if kind == store.AuthFlowsKindReset {
		return "This step has expired. Open your reset link again."
	}
	return "This step has expired. Open your invite link again."
}
