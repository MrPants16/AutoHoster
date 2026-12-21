// Package accounts holds the account logic: invites, sign-up with 2FA,
// login, sessions, re-authentication, reset links, password and 2FA
// changes, and the audit log view. HTTP handling lives in internal/server.
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
)

// Timings (PLANNING.md §4.5, §9.2).
const (
	// SessionIdleTimeout ends a session nobody used for this long.
	SessionIdleTimeout time.Duration = 30 * time.Minute
	// SessionMaxAge ends every session this long after login.
	SessionMaxAge time.Duration = 12 * time.Hour
	// ReauthWindow is how long a re-authentication counts.
	ReauthWindow time.Duration = 5 * time.Minute
	// sessionTouchInterval limits last_seen_at writes to one a minute.
	sessionTouchInterval time.Duration = time.Minute

	loginFlowLifetime    time.Duration = 5 * time.Minute
	registerFlowLifetime time.Duration = time.Hour // also how long an unfinished sign-up is kept
	resetFlowLifetime    time.Duration = 30 * time.Minute

	// maxFailedCodes ends a half-finished login after this many wrong codes.
	maxFailedCodes uint32 = 5

	// Lockout: from lockoutThreshold failed logins on, the account is locked
	// for 1, 2, 4, 8 … minutes, at most lockoutMax. It is never locked for
	// good, so nobody can lock someone else out permanently.
	lockoutThreshold uint32        = 5
	lockoutBase      time.Duration = time.Minute
	lockoutMax       time.Duration = 15 * time.Minute

	// DefaultInviteLifetime and DefaultResetLifetime are the link lifetimes.
	DefaultInviteLifetime time.Duration = 7 * 24 * time.Hour
	DefaultResetLifetime  time.Duration = 24 * time.Hour

	// totpIssuer is the name authenticator apps show.
	totpIssuer string = "AutoHoster"

	maxUserAgentBytes int = 255
	publicIDBytes     int = 16
)

// Errors. The server turns them into the messages people see; those are
// deliberately vague where details would help an attacker (which part of a
// login was wrong, why an invite is invalid).
var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrInvalidCode        = errors.New("invalid code")
	ErrTooManyCodes       = errors.New("too many wrong codes")
	ErrInvalidInvite      = errors.New("invite not valid")
	ErrInvalidResetLink   = errors.New("reset link not valid")
	ErrFlowExpired        = errors.New("step expired or unknown")
	ErrNoSession          = errors.New("not logged in")
	ErrNotFound           = errors.New("not found")
	ErrNoPendingSecret    = errors.New("no 2FA setup in progress")
)

// FieldErrors maps form field names to messages, for forms shown again
// with an error next to each bad field (HTTP 422).
type FieldErrors map[string]string

// Error lists the fields, for logs.
func (f FieldErrors) Error() string {
	var names []string
	for name := range f {
		names = append(names, name)
	}
	sort.Strings(names)
	return "invalid fields: " + strings.Join(names, ", ")
}

// Options configures the service.
type Options struct {
	DB *sql.DB
	// Box encrypts 2FA secrets. Commands that never touch 2FA (invite and
	// reset links) may leave it nil.
	Box    *secrets.Box
	Logger *slog.Logger
	// Now is the clock; nil means time.Now. Tests set it to move time.
	Now func() time.Time
}

// Service is the account logic. It is safe for concurrent use.
type Service struct {
	db      *sql.DB
	queries *store.Queries
	box     *secrets.Box
	logger  *slog.Logger
	now     func() time.Time
}

// New creates the service.
func New(options Options) *Service {
	var now func() time.Time = options.Now
	if now == nil {
		now = time.Now
	}
	var logger *slog.Logger = options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var queries *store.Queries
	if options.DB != nil {
		queries = store.New(options.DB)
	}
	return &Service{db: options.DB, queries: queries, box: options.Box, logger: logger, now: now}
}

// clock returns the current time in UTC, cut to microseconds like MySQL's
// DATETIME(6), so values read back compare equal.
func (s *Service) clock() time.Time {
	return s.now().UTC().Truncate(time.Microsecond)
}

// inTx runs fn in a transaction, committing if it returns nil.
func (s *Service) inTx(ctx context.Context, fn func(queries *store.Queries) error) error {
	var tx *sql.Tx
	var err error
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	err = fn(s.queries.WithTx(tx))
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// writeAudit stores an audit entry outside a transaction. A failure is
// logged but doesn't undo what already happened.
func (s *Service) writeAudit(ctx context.Context, entry audit.Entry) {
	var err error = audit.Write(ctx, s.queries, s.clock(), entry)
	if err != nil {
		s.logger.Error("write audit log", slog.String("action", entry.Action), slog.Any("error", err))
	}
}

// Cleanup deletes expired sessions and flows and sign-ups whose 2FA setup
// was never finished.
func (s *Service) Cleanup(ctx context.Context) error {
	var now time.Time = s.clock()
	var err error
	_, err = s.queries.DeleteExpiredSessions(ctx, store.DeleteExpiredSessionsParams{
		IdleBefore:    now.Add(-SessionIdleTimeout),
		CreatedBefore: now.Add(-SessionMaxAge),
	})
	if err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	_, err = s.queries.DeleteExpiredAuthFlows(ctx, now)
	if err != nil {
		return fmt.Errorf("delete expired flows: %w", err)
	}
	_, err = s.queries.DeleteUnfinishedSignups(ctx, now.Add(-registerFlowLifetime))
	if err != nil {
		return fmt.Errorf("delete unfinished sign-ups: %w", err)
	}
	return nil
}

// RunCleanup calls Cleanup every interval until ctx ends.
func (s *Service) RunCleanup(ctx context.Context, interval time.Duration) {
	var ticker *time.Ticker = time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var err error = s.Cleanup(ctx)
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("account cleanup", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// lockoutUntil returns when an account with this many failed logins is
// unlocked again, or nil if it isn't locked.
func lockoutUntil(failedLogins uint32, now time.Time) *time.Time {
	if failedLogins < lockoutThreshold {
		return nil
	}
	var duration time.Duration = lockoutMax
	var doublings uint32 = failedLogins - lockoutThreshold
	if doublings < 5 {
		duration = min(lockoutBase<<doublings, lockoutMax)
	}
	var until time.Time = now.Add(duration)
	return &until
}

// cleanUserAgent keeps a browser's User-Agent short and printable.
func cleanUserAgent(userAgent string) string {
	var builder strings.Builder
	for _, char := range userAgent {
		if char == utf8.RuneError || unicode.IsControl(char) {
			continue
		}
		if builder.Len()+utf8.RuneLen(char) > maxUserAgentBytes {
			break
		}
		builder.WriteRune(char)
	}
	return builder.String()
}

// nullTime converts a *time.Time for sqlc.
func nullTime(value *time.Time) sql.NullTime {
	if value == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *value, Valid: true}
}

// userIDPointer returns a pointer for audit entries.
func userIDPointer(id uint64) *uint64 {
	return &id
}
