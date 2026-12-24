package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Cookies. All are __Host- cookies: Secure, Path=/, no Domain, so no other
// host can set or read them. None has an expiry: they end with the browser
// session, and the server enforces its own timeouts.
const (
	sessionCookieName string = "__Host-session"
	flowCookieName    string = "__Host-flow"
)

// identityKey is the context key for the logged-in account.
type identityKey struct{}

// IdentityFrom returns the logged-in account of a request, if any.
func IdentityFrom(ctx context.Context) (accounts.Identity, bool) {
	var identity accounts.Identity
	var ok bool
	identity, ok = ctx.Value(identityKey{}).(accounts.Identity)
	return identity, ok
}

// setCookie sets one of AutoHoster's cookies.
func setCookie(w http.ResponseWriter, name string, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// clearCookie removes one of AutoHoster's cookies.
func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// cookieValue returns a cookie's value, or "".
func cookieValue(r *http.Request, name string) string {
	var cookie *http.Cookie
	var err error
	cookie, err = r.Cookie(name)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// clientOf describes where a request came from, for sessions and the audit log.
func clientOf(r *http.Request) accounts.Client {
	return accounts.Client{IP: ClientIP(r.Context()).String(), UserAgent: r.UserAgent()}
}

// loadIdentity looks up the session cookie and puts the account into the
// request context. Invalid or expired sessions lose their cookie.
func (s *Server) loadIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var token string = cookieValue(r, sessionCookieName)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		var identity accounts.Identity
		var err error
		identity, err = s.accounts.Authenticate(r.Context(), token)
		if errors.Is(err, accounts.ErrNoSession) {
			clearCookie(w, sessionCookieName)
			next.ServeHTTP(w, r)
			return
		}
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, identity)))
	})
}

// requireUser sends people who aren't logged in to the login page.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		_, ok = IdentityFrom(r.Context())
		if !ok {
			redirect(w, r, "/login")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireReauth lets a sensitive action through only if the session
// re-authenticated in the last five minutes. Otherwise it shows the
// confirmation form (401); after confirming, the person is sent to returnTo
// and repeats the action.
func (s *Server) requireReauth(returnTo string) func(http.Handler) http.Handler {
	return s.requireReauthFor(func(*http.Request) string { return returnTo })
}

// requireReauthFor is requireReauth for pages whose address depends on the
// request (a profile, a site).
func (s *Server) requireReauthFor(returnTo func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var identity accounts.Identity
			identity, _ = IdentityFrom(r.Context())
			if s.accounts.ReauthValid(identity) {
				next.ServeHTTP(w, r)
				return
			}
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Trigger", "reauthRequired")
			}
			s.render(w, r, http.StatusUnauthorized, components.Reauth(s.page(r, "Confirm it's you"), components.ReauthForm{Next: returnTo(r)}))
		})
	}
}

// redirect sends the browser elsewhere after a form: 303 See Other, or for
// htmx requests 200 with HX-Redirect (htmx doesn't follow 303 for the page).
func redirect(w http.ResponseWriter, r *http.Request, location string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", location)
		w.WriteHeader(http.StatusOK)
		return
	}
	// #nosec G710 -- every location is a fixed path or passed through safeNext
	http.Redirect(w, r, location, http.StatusSeeOther)
}

// safeNext accepts only paths on this dashboard as a redirect target, so a
// form can't send people to another site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	return next
}

// startSession sets the session cookie after a login, sign-up or reset and
// drops the half-finished flow.
func (s *Server) startSession(w http.ResponseWriter, sessionToken string) {
	clearCookie(w, flowCookieName)
	setCookie(w, sessionCookieName, sessionToken)
}

// userMessage turns an accounts error into the text people see, or "" if
// it isn't one meant for them (then it's a server error).
func userMessage(err error) string {
	switch {
	case errors.Is(err, accounts.ErrInvalidCredentials):
		return "Invalid username or password."
	case errors.Is(err, accounts.ErrInvalidCode):
		return "Invalid code."
	case errors.Is(err, accounts.ErrTooManyCodes):
		return "Too many wrong codes. Log in again."
	case errors.Is(err, accounts.ErrFlowExpired):
		return "This step has expired. Start again."
	case errors.Is(err, accounts.ErrInvalidInvite):
		return "This invite link is not valid."
	case errors.Is(err, accounts.ErrInvalidResetLink):
		return "This reset link is not valid."
	}
	return ""
}
