// Package webhook receives push events from git hosts (ROUTES.md §8):
// POST /hooks/{siteId}, signed with the site's own secret the way GitHub,
// Gitea and Forgejo do it (X-Hub-Signature-256). It is the only part of
// AutoHoster meant to be reachable from the internet, so it answers as
// little as possible: a wrong signature and a site that doesn't exist get
// the same answer.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/autodeploy"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/ratelimit"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
)

// MaxBodyBytes is the largest payload read.
const MaxBodyBytes int64 = 1 << 20

// pathPrefix starts every webhook address.
const pathPrefix string = "/hooks/"

const signaturePrefix string = "sha256="

// commitPattern is a full commit id; a deleted branch sends only zeros.
var commitPattern *regexp.Regexp = regexp.MustCompile(`^[0-9a-f]{40}$`)

var deletedCommit string = strings.Repeat("0", 40)

// Options configure the handler.
type Options struct {
	DB     *sql.DB
	Box    *secrets.Box
	Logger *slog.Logger
	Now    func() time.Time
}

// Handler answers the webhook listener. Rate limits per IP, logging and
// headers are the server's middleware.
type Handler struct {
	options  Options
	queries  *store.Queries
	perSite  *ratelimit.Limiter
	dummyKey []byte
}

// New returns the handler.
func New(options Options) (*Handler, error) {
	if options.DB == nil || options.Box == nil || options.Logger == nil {
		return nil, errors.New("webhook: DB, Box and Logger are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	var dummy []byte = make([]byte, 32)
	_, _ = rand.Read(dummy) // never fails (crypto/rand)
	return &Handler{
		options: options, queries: store.New(options.DB), dummyKey: dummy,
		perSite: ratelimit.New(ratelimit.Settings{PerSecond: 0.5, Burst: 20, IdleAfter: 30 * time.Minute, MaxKeys: 10_000}),
	}, nil
}

// SitePath is a site's webhook path.
func SitePath(siteID uint64) string {
	return pathPrefix + strconv.FormatUint(siteID, 10)
}

// ServeHTTP handles POST /hooks/{siteId}; everything else is a 404.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var idText string
	var found bool
	idText, found = strings.CutPrefix(r.URL.Path, pathPrefix)
	if !found || r.Method != http.MethodPost {
		answer(w, http.StatusNotFound, "not found")
		return
	}
	var siteID uint64
	var err error
	siteID, err = authz.ParseID(idText)
	if err != nil && strings.Contains(idText, "/") {
		answer(w, http.StatusNotFound, "not found")
		return
	}
	var body []byte
	body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			answer(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		answer(w, http.StatusBadRequest, "bad request")
		return
	}
	var key []byte
	var known bool
	key, known, err = h.secretOf(r.Context(), siteID)
	if err != nil {
		h.options.Logger.Error("webhook", slog.Uint64("site", siteID), slog.Any("error", err))
		answer(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	// The signature is always worked out, so an unknown site takes as long
	// as a wrong signature.
	if !ValidSignature(key, body, r.Header.Get("X-Hub-Signature-256")) || !known {
		answer(w, http.StatusUnauthorized, "signature not valid")
		return
	}
	var allowed bool
	var wait time.Duration
	allowed, wait = h.perSite.Allow(idText, time.Now())
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
		answer(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	err = h.queries.SetSiteWebhookAt(r.Context(), store.SetSiteWebhookAtParams{
		Now: sql.NullTime{Time: h.options.Now().UTC(), Valid: true}, ID: siteID,
	})
	if err != nil {
		h.options.Logger.Warn("webhook: can't save the delivery time", slog.Uint64("site", siteID), slog.Any("error", err))
	}
	h.handleEvent(w, r, siteID, body)
}

// handleEvent acts on a correctly signed delivery.
func (h *Handler) handleEvent(w http.ResponseWriter, r *http.Request, siteID uint64, body []byte) {
	switch r.Header.Get("X-GitHub-Event") {
	case "ping":
		answerJSON(w, http.StatusOK, `{"pong": true}`)
		return
	case "push":
	default:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var mediaType string
	mediaType, _, _ = mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		answer(w, http.StatusUnsupportedMediaType, "set the webhook's content type to application/json")
		return
	}
	var payload struct {
		Ref   string `json:"ref"`
		After string `json:"after"`
	}
	var err error = json.Unmarshal(body, &payload)
	if err != nil {
		answer(w, http.StatusBadRequest, "not a push payload")
		return
	}
	var branch string
	var isBranch bool
	branch, isBranch = strings.CutPrefix(payload.Ref, "refs/heads/")
	if !isBranch || payload.After == deletedCommit || !commitPattern.MatchString(payload.After) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var result autodeploy.Result
	result, err = autodeploy.Queue(r.Context(), h.options.DB, h.options.Now(), autodeploy.Push{
		SiteID: siteID, Trigger: store.DeploymentsTriggerTypeWebhook, Branch: branch, Commit: payload.After,
	})
	if err != nil {
		h.options.Logger.Error("webhook: queue a deploy", slog.Uint64("site", siteID), slog.Any("error", err))
		answer(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	if result == autodeploy.Ignored {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.options.Logger.Info("webhook: push received", slog.Uint64("site", siteID), slog.String("commit", payload.After[:12]),
		slog.Bool("alreadyWaiting", result == autodeploy.Waiting))
	answerJSON(w, http.StatusAccepted, `{"queued": true}`)
}

// secretOf returns the key to check a delivery with. For a site that
// doesn't exist or has no webhook it is a random one that nothing matches.
func (h *Handler) secretOf(ctx context.Context, siteID uint64) ([]byte, bool, error) {
	var site store.GetSiteForWebhookRow
	var err error
	site, err = h.queries.GetSiteForWebhook(ctx, siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return h.dummyKey, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !site.RepoUrl.Valid || len(site.WebhookSecret) == 0 {
		return h.dummyKey, false, nil
	}
	var secret []byte
	secret, err = sitesecrets.OpenWebhookSecret(h.options.Box, siteID, site.WebhookSecret)
	if err != nil {
		return nil, false, err
	}
	return secret, true, nil
}

// ValidSignature checks an X-Hub-Signature-256 header ("sha256=<hex>") in
// constant time.
func ValidSignature(key []byte, body []byte, header string) bool {
	var mac = hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	var given []byte
	var err error
	given, err = hex.DecodeString(strings.TrimPrefix(header, signaturePrefix))
	if err != nil || !strings.HasPrefix(header, signaturePrefix) {
		given = nil
	}
	return hmac.Equal(given, mac.Sum(nil))
}

// answer writes a short plain-text answer.
func answer(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text+"\n")
}

func answerJSON(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text+"\n")
}
