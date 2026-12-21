package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"hash"
	"net/http"
	"strings"
)

// CSRF protection (PLANNING.md §9.3), three layers:
//
//  1. SameSite=Strict cookies: browsers don't send them with requests that
//     another site starts.
//  2. Every request that may change something (anything but GET, HEAD,
//     OPTIONS) must carry an Origin header equal to the dashboard's own
//     origin (AUTOHOSTER_BASE_URL). If the browser sends Sec-Fetch-Site, it
//     must say same-origin.
//  3. It must also carry the CSRF token, in the X-CSRF-Token header (htmx
//     sends it through hx-headers on <body>) or in a csrfToken form field.
//
// The token is HMAC-SHA256(csrfKey, random secret in the __Host-csrf
// cookie). Another site can neither read the cookie nor compute the token.
// Step 5 adds the session to the HMAC input, so tokens change on login.

const (
	csrfCookieName  string = "__Host-csrf"
	csrfHeaderName  string = "X-CSRF-Token"
	csrfFormField   string = "csrfToken"
	csrfSecretBytes int    = 32
	csrfTokenLabel  string = "autohoster csrf token v1|" // #nosec G101 -- HMAC domain label, not a credential
)

// errCSRF is the reason logged for a refused request; the client only sees 403.
var errCSRF error = errors.New("csrf check failed")

// csrfTokenKey is the context key for the page's CSRF token.
type csrfTokenKey struct{}

// CSRFToken returns the token for the current request, for templates.
func CSRFToken(ctx context.Context) string {
	var token string
	token, _ = ctx.Value(csrfTokenKey{}).(string)
	return token
}

// csrfProtector checks requests and hands out tokens.
type csrfProtector struct {
	key    []byte
	origin string // e.g. "https://autohoster.lan"
}

// tokenFor computes the token that belongs to a cookie secret.
func (p *csrfProtector) tokenFor(secret []byte) string {
	var mac hash.Hash = hmac.New(sha256.New, p.key)
	_, _ = mac.Write([]byte(csrfTokenLabel))
	_, _ = mac.Write(secret)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validToken compares a supplied token with the expected one in constant time.
func (p *csrfProtector) validToken(secret []byte, supplied string) bool {
	if supplied == "" {
		return false
	}
	return hmac.Equal([]byte(p.tokenFor(secret)), []byte(supplied))
}

// originAllowed checks the Origin and Sec-Fetch-Site headers.
func (p *csrfProtector) originAllowed(r *http.Request) bool {
	var site string = r.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" {
		return false
	}
	var origins []string = r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	return strings.EqualFold(origins[0], p.origin)
}

// readSecret returns the secret from the CSRF cookie, if it is well formed.
func readSecret(r *http.Request) ([]byte, bool) {
	var cookie *http.Cookie
	var err error
	cookie, err = r.Cookie(csrfCookieName)
	if err != nil {
		return nil, false
	}
	var secret []byte
	secret, err = base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(secret) != csrfSecretBytes {
		return nil, false
	}
	return secret, true
}

// isSafeMethod reports whether a method must never change anything.
func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// middleware makes sure every browser has a CSRF cookie, puts the token
// into the context and refuses unsafe requests that fail a check.
func (p *csrfProtector) middleware(failed func(http.ResponseWriter, *http.Request, int, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var secret []byte
			var hadCookie bool
			secret, hadCookie = readSecret(r)
			if !hadCookie {
				secret = make([]byte, csrfSecretBytes)
				_, _ = rand.Read(secret) // crypto/rand.Read never fails (Go 1.24+)
				http.SetCookie(w, &http.Cookie{
					Name:     csrfCookieName,
					Value:    base64.RawURLEncoding.EncodeToString(secret),
					Path:     "/",
					Secure:   true,
					HttpOnly: true,
					SameSite: http.SameSiteStrictMode,
				})
			}
			var ctx context.Context = context.WithValue(r.Context(), csrfTokenKey{}, p.tokenFor(secret))
			r = r.WithContext(ctx)

			if !isSafeMethod(r.Method) {
				if !hadCookie || !p.originAllowed(r) {
					failed(w, r, http.StatusForbidden, errCSRF)
					return
				}
				var supplied string = r.Header.Get(csrfHeaderName)
				if supplied == "" {
					// Only url-encoded forms are parsed here; uploads
					// (multipart) must use the header.
					var err error = r.ParseForm()
					if err != nil {
						var tooLarge *http.MaxBytesError
						if errors.As(err, &tooLarge) {
							failed(w, r, http.StatusRequestEntityTooLarge, err)
							return
						}
						failed(w, r, http.StatusBadRequest, err)
						return
					}
					supplied = r.PostForm.Get(csrfFormField)
				}
				if !p.validToken(secret, supplied) {
					failed(w, r, http.StatusForbidden, errCSRF)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
