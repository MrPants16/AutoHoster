package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/web"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// loggedIn reports whether the request belongs to a logged-in account.
func loggedIn(r *http.Request) bool {
	var ok bool
	_, ok = IdentityFrom(r.Context())
	return ok
}

// renderLogin shows the login page with an optional message.
func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, form components.LoginForm) {
	s.render(w, r, status, components.Login(s.page(r, "Log in"), form))
}

// handleLoginPage shows the login form (GET /login).
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		redirect(w, r, "/")
		return
	}
	s.renderLogin(w, r, http.StatusOK, components.LoginForm{})
}

// handleLogin checks username and password (POST /login) and moves on to
// the 2FA step. Every failure gets the same message.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		redirect(w, r, "/")
		return
	}
	if !s.allow(w, r, s.limits.loginPerIP, ipKey(r)) {
		return
	}
	var username string = strings.TrimSpace(r.PostFormValue("username"))
	var password string = r.PostFormValue("password")
	if !s.allow(w, r, s.limits.loginPerAccount, accountKey(username)) {
		return
	}
	var flowToken string
	var err error
	flowToken, err = s.accounts.Login(r.Context(), username, password, clientOf(r))
	if err != nil {
		var message string = userMessage(err)
		if message == "" {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		s.renderLogin(w, r, http.StatusUnprocessableEntity, components.LoginForm{Username: username, Error: message})
		return
	}
	setCookie(w, flowCookieName, flowToken)
	redirect(w, r, "/login/2fa")
}

// handleLoginCodePage shows the 2FA step (GET /login/2fa).
func (s *Server) handleLoginCodePage(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		redirect(w, r, "/")
		return
	}
	if !s.accounts.LoginFlowValid(r.Context(), cookieValue(r, flowCookieName)) {
		clearCookie(w, flowCookieName)
		redirect(w, r, "/login")
		return
	}
	s.render(w, r, http.StatusOK, components.LoginCode(s.page(r, "Two-factor code"), components.CodeForm{}))
}

// handleLoginCode checks the 2FA code (POST /login/2fa) and starts the
// session.
func (s *Server) handleLoginCode(w http.ResponseWriter, r *http.Request) {
	if loggedIn(r) {
		redirect(w, r, "/")
		return
	}
	if !s.allow(w, r, s.limits.codePerIP, ipKey(r)) {
		return
	}
	var sessionToken string
	var err error
	sessionToken, err = s.accounts.ConfirmLogin(r.Context(), cookieValue(r, flowCookieName), r.PostFormValue("code"), clientOf(r))
	switch {
	case err == nil:
		s.startSession(w, sessionToken)
		redirect(w, r, "/")
	case errors.Is(err, accounts.ErrInvalidCode):
		s.render(w, r, http.StatusUnprocessableEntity, components.LoginCode(s.page(r, "Two-factor code"), components.CodeForm{Error: userMessage(err)}))
	case errors.Is(err, accounts.ErrTooManyCodes), errors.Is(err, accounts.ErrFlowExpired):
		clearCookie(w, flowCookieName)
		s.renderLogin(w, r, http.StatusUnprocessableEntity, components.LoginForm{Error: userMessage(err)})
	default:
		s.renderError(w, r, http.StatusInternalServerError, err)
	}
}

// handleLogout ends the session (POST /logout).
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity
	identity, _ = IdentityFrom(r.Context())
	var err error = s.accounts.Logout(r.Context(), identity, clientOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	clearCookie(w, sessionCookieName)
	redirect(w, r, "/login")
}

// handleReauth confirms the person with their password or a 2FA code
// (POST /reauth) and sends them back to where they came from.
func (s *Server) handleReauth(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity
	identity, _ = IdentityFrom(r.Context())
	if !s.allow(w, r, s.limits.reauthPerUser, userKey(identity)) {
		return
	}
	var next string = safeNext(r.PostFormValue("next"))
	var err error = s.accounts.Reauth(r.Context(), identity, r.PostFormValue("password"), strings.TrimSpace(r.PostFormValue("code")), clientOf(r))
	if err != nil {
		var message string = userMessage(err)
		if message == "" {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		if errors.Is(err, accounts.ErrInvalidCredentials) {
			message = "Wrong password or code."
		}
		s.render(w, r, http.StatusUnprocessableEntity, components.Reauth(s.page(r, "Confirm it's you"), components.ReauthForm{Next: next, Error: message}))
		return
	}
	redirect(w, r, next)
}

// enrollPage describes one of the 2FA setup pages.
type enrollPage struct {
	heading   string
	intro     string
	action    string
	cancelURL string
}

// renderEnroll shows a 2FA setup page with its QR code.
func (s *Server) renderEnroll(w http.ResponseWriter, r *http.Request, status int, setup enrollPage, enrollment accounts.Enrollment, message string) {
	var qrCode templ.Component
	var err error
	qrCode, err = web.QRCodeSVG(enrollment.URI, "QR code for your authenticator app")
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, status, components.Enroll(s.page(r, setup.heading), components.Enrollment{
		Heading:    setup.heading,
		Intro:      setup.intro,
		Action:     setup.action,
		QRCode:     qrCode,
		SecretText: enrollment.SecretText,
		Username:   enrollment.Username,
		Error:      message,
		CancelURL:  setup.cancelURL,
	}))
}

// renderMessage shows a page with a heading and one paragraph.
func (s *Server) renderMessage(w http.ResponseWriter, r *http.Request, status int, heading string, text string) {
	s.render(w, r, status, components.Message(s.page(r, heading), heading, text))
}

// userKey is the rate-limit key of a logged-in account.
func userKey(identity accounts.Identity) string {
	return "id:" + strconv.FormatUint(identity.UserID, 10)
}
