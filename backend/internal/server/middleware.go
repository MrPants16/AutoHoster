package server

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/ratelimit"
)

// contentSecurityPolicy allows only the dashboard's own scripts, styles and
// connections: no inline code, no other sites, no framing (PLANNING.md §9.3).
const contentSecurityPolicy string = "default-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// permissionsPolicy turns off browser features the dashboard never uses.
const permissionsPolicy string = "accelerometer=(), autoplay=(), browsing-topics=(), camera=(), " +
	"display-capture=(), encrypted-media=(), fullscreen=(), geolocation=(), gyroscope=(), " +
	"hid=(), magnetometer=(), microphone=(), midi=(), payment=(), picture-in-picture=(), " +
	"publickey-credentials-get=(), screen-wake-lock=(), serial=(), usb=(), xr-spatial-tracking=()"

// hstsValue tells browsers to use only HTTPS for a year. It is sent only when
// AUTOHOSTER_BASE_URL is https://. No includeSubDomains: other hosts under
// the same domain are not ours to decide for.
const hstsValue string = "max-age=31536000"

// securityHeaders sets the headers every response gets. Handlers may
// override Cache-Control (static files do).
func securityHeaders(sendHSTS bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var header http.Header = w.Header()
			header.Set("Content-Security-Policy", contentSecurityPolicy)
			header.Set("X-Content-Type-Options", "nosniff")
			header.Set("X-Frame-Options", "DENY")
			// same-origin, not no-referrer: with no-referrer browsers send
			// "Origin: null" on form POSTs, and the CSRF check needs the
			// real origin. Other sites still get no referrer at all.
			header.Set("Referrer-Policy", "same-origin")
			header.Set("Permissions-Policy", permissionsPolicy)
			header.Set("Cross-Origin-Opener-Policy", "same-origin")
			header.Set("Cross-Origin-Resource-Policy", "same-origin")
			header.Set("Cache-Control", "no-store")
			if sendHSTS {
				header.Set("Strict-Transport-Security", hstsValue)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// statusRecorder remembers the status code and size of a response.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
}

// WriteHeader records the status.
func (s *statusRecorder) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
	s.ResponseWriter.WriteHeader(status)
}

// Write records the size (and an implicit 200).
func (s *statusRecorder) Write(data []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	var count int
	var err error
	count, err = s.ResponseWriter.Write(data)
	s.written += int64(count)
	return count, err
}

// Unwrap lets http.ResponseController reach the real writer (Flush,
// deadlines for SSE and uploads later).
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// logRequests writes one log line per request. The query string is left
// out on purpose: it can hold invite and reset tokens.
func logRequests(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var start time.Time = time.Now()
			var recorder *statusRecorder = &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(recorder, r)
			var status int = recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			logger.LogAttrs(r.Context(), slog.LevelInfo, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", status),
				slog.Int64("bytes", recorder.written),
				slog.Duration("duration", time.Since(start)),
				slog.String("client", ClientIP(r.Context()).String()),
			)
		})
	}
}

// recoverPanic turns a panic into a generic 500 page. The stack trace goes
// to the log only, never to the client.
func recoverPanic(logger *slog.Logger, failed errorRenderer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				var recovered any = recover()
				if recovered == nil {
					return
				}
				if recovered == http.ErrAbortHandler { //nolint:errorlint // re-panic exactly this sentinel, as net/http expects
					panic(recovered)
				}
				logger.Error("panic while handling a request",
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Any("panic", recovered),
					slog.String("stack", string(debug.Stack())),
				)
				failed(w, r, http.StatusInternalServerError, nil)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// rateLimit refuses clients that send too many requests with 429 and a
// Retry-After header.
func rateLimit(limiter *ratelimit.Limiter, failed errorRenderer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ok bool
			var wait time.Duration
			ok, wait = limiter.Allow(ratelimit.IPKey(ClientIP(r.Context())), time.Now())
			if !ok {
				w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
				failed(w, r, http.StatusTooManyRequests, nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requestTimeout gives every request a deadline. Database queries and other
// work that use the request context stop when it passes.
func requestTimeout(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Live logs (…/stream) and uploads set their own, longer limit.
			if (strings.HasSuffix(r.URL.Path, "/stream") && r.Method == http.MethodGet) || isUpload(r) {
				next.ServeHTTP(w, r)
				return
			}
			var ctx context.Context
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// uploadPath is the Files panel's upload route (POST /sites/{id}/files),
// which has its own body limit and deadline (handleUpload).
var uploadPath *regexp.Regexp = regexp.MustCompile(`^/sites/[0-9]{1,20}/files$`)

// isUpload is a request to the upload route.
func isUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && uploadPath.MatchString(r.URL.Path)
}

// limitBody caps request bodies. Reading past the limit fails with
// *http.MaxBytesError, which handlers answer with 413. Routes with bigger
// bodies (uploads) are left out here and set their own limit.
func limitBody(maxBytes int64, failed errorRenderer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isUpload(r) {
				next.ServeHTTP(w, r)
				return
			}
			if r.ContentLength > maxBytes {
				w.Header().Set("Connection", "close")
				failed(w, r, http.StatusRequestEntityTooLarge, nil)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}
