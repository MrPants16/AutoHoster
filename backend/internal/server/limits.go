package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/ratelimit"
)

// authLimits are the stricter rate limits of the login, sign-up and reset
// forms (PLANNING.md §9.2), on top of the general per-IP limit.
type authLimits struct {
	loginPerIP      *ratelimit.Limiter
	loginPerAccount *ratelimit.Limiter
	codePerIP       *ratelimit.Limiter
	registerPerIP   *ratelimit.Limiter
	usernamePerIP   *ratelimit.Limiter
	resetPerIP      *ratelimit.Limiter
	reauthPerUser   *ratelimit.Limiter
}

// perMinute builds limiter settings for count requests a minute with the
// given burst.
func perMinute(count float64, burst int) ratelimit.Settings {
	return ratelimit.Settings{PerSecond: count / 60, Burst: burst, IdleAfter: 30 * time.Minute, MaxKeys: 100_000}
}

func newAuthLimits() authLimits {
	return authLimits{
		loginPerIP:      ratelimit.New(perMinute(10, 10)),
		loginPerAccount: ratelimit.New(perMinute(5, 5)),
		codePerIP:       ratelimit.New(perMinute(10, 10)),
		registerPerIP:   ratelimit.New(perMinute(10, 10)),
		usernamePerIP:   ratelimit.New(perMinute(60, 20)),
		resetPerIP:      ratelimit.New(perMinute(10, 10)),
		reauthPerUser:   ratelimit.New(perMinute(5, 5)),
	}
}

// allow takes a token from limiter for key; if none is left it answers 429
// with Retry-After and returns false.
func (s *Server) allow(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter, key string) bool {
	var ok bool
	var wait time.Duration
	ok, wait = limiter.Allow(key, time.Now())
	if ok {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
	s.renderError(w, r, http.StatusTooManyRequests, nil)
	return false
}

// ipKey is the rate-limit key of the request's client.
func ipKey(r *http.Request) string {
	return ratelimit.IPKey(ClientIP(r.Context()))
}

// accountKey is the rate-limit key of a username typed into the login form.
func accountKey(username string) string {
	return "user:" + strings.ToLower(username)
}
