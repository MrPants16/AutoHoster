// Package server is the dashboard's HTTP server: router, middleware and
// handlers. It never talks to Docker; buttons only queue jobs (later steps).
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/ratelimit"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/web"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
	"github.com/mrpants16/autohoster/backend/internal/webhook"
)

// HTTP server limits.
const (
	readHeaderTimeout time.Duration = 5 * time.Second
	readTimeout       time.Duration = 30 * time.Second
	writeTimeout      time.Duration = 60 * time.Second
	idleTimeout       time.Duration = 120 * time.Second
	maxHeaderBytes    int           = 16 << 10
	shutdownTimeout   time.Duration = 10 * time.Second
	// handlerTimeout is the deadline of a request's context.
	handlerTimeout time.Duration = 30 * time.Second
	// defaultBodyLimit applies to every request unless a route raises it
	// (uploads and webhooks have their own limits, ROUTES.md §0).
	defaultBodyLimit int64 = 64 << 10
)

// Rate limit per client IP (IPv6: per /64) for all dashboard requests.
// Login, sign-up and invite checks get their own, stricter limits (Step 5).
var dashboardRateLimit ratelimit.Settings = ratelimit.Settings{
	PerSecond: 10,
	Burst:     60,
	IdleAfter: 10 * time.Minute,
	MaxKeys:   100_000,
}

// Pinger checks the database connection (*sql.DB is one).
type Pinger interface {
	PingContext(ctx context.Context) error
}

// Options configures the server.
type Options struct {
	// BaseURL is the dashboard's address (AUTOHOSTER_BASE_URL), e.g.
	// "https://autohoster.lan". Unsafe requests must come from this origin.
	BaseURL string
	// TrustedProxies may set X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// TLSCertFile and TLSKeyFile make Run serve HTTPS (both or neither).
	TLSCertFile string
	TLSKeyFile  string
	// CSRFKey is the 32-byte key for CSRF tokens (derived from the master key).
	CSRFKey []byte
	// DB is checked by /healthz.
	DB Pinger
	// SitesRoot is checked by /healthz (the mount marker file must exist).
	SitesRoot string
	// Accounts is the account logic (login, sessions, sign-up, …).
	Accounts *accounts.Service
	// Queries reads sites for loadOwnSite. Nil only in tests without a database.
	Queries *store.Queries
	// Ports is the port range and port assignment. Nil only in tests without
	// a database.
	Ports *ports.Service
	// SQL runs the transactions of the site forms (create, edit, delete).
	// Nil only in tests without a database.
	SQL *sql.DB
	// Git checks repository URLs on the "Host a site" form (git ls-remote).
	Git gitops.Runner
	// Box encrypts the sites' deploy keys, webhook secrets and variables.
	// Nil only in tests without a database.
	Box *secrets.Box
	// Webhooks is where git hosts reach the webhook listener.
	Webhooks WebhookOptions
	// Uploads are the Files panel's limits; zero values use the defaults.
	Uploads UploadLimits
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// WebhookOptions say where git hosts reach the webhook listener, to show
// the address on a site's "Automatic deploys" page.
type WebhookOptions struct {
	ListenAddr string // "" = webhooks are off on this server
	BaseURL    string // AUTOHOSTER_WEBHOOK_BASE_URL; "" = not set
}

// Server holds the dashboard and webhook handlers.
type Server struct {
	options    Options
	logger     *slog.Logger
	assets     *web.Assets
	accounts   *accounts.Service
	limits     authLimits
	siteLimits siteLimits
	sites      *sitefs.Root
	confirmKey []byte
	// uploadLimits are Options.Uploads with defaults filled in.
	uploadLimits UploadLimits
	dashboard    http.Handler
	webhook      http.Handler
}

// errorRenderer answers a request with a generic error page. cause is
// logged (at debug level for client errors), never shown.
type errorRenderer func(w http.ResponseWriter, r *http.Request, status int, cause error)

// New builds the server.
func New(options Options) (*Server, error) {
	if options.Logger == nil {
		return nil, errors.New("server: logger is required")
	}
	if len(options.CSRFKey) != 32 {
		return nil, errors.New("server: CSRF key must be 32 bytes")
	}
	if options.BaseURL == "" {
		return nil, errors.New("server: base URL is required")
	}
	if options.Accounts == nil {
		return nil, errors.New("server: accounts service is required")
	}
	var assets *web.Assets
	var err error
	assets, err = web.LoadAssets()
	if err != nil {
		return nil, err
	}
	// The sites folder is needed by the site routes, which all need the
	// database too; tests without a database may leave it out.
	var sites *sitefs.Root
	if options.Queries != nil || options.SitesRoot != "" {
		sites, err = sitefs.New(options.SitesRoot)
		if err != nil {
			return nil, fmt.Errorf("server: %w", err)
		}
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Git.Timeout == 0 {
		options.Git.Timeout = repoCheckTimeout
	}
	var server *Server = &Server{
		options:      options,
		logger:       options.Logger,
		assets:       assets,
		accounts:     options.Accounts,
		limits:       newAuthLimits(),
		siteLimits:   newSiteLimits(),
		sites:        sites,
		confirmKey:   deriveConfirmKey(options.CSRFKey),
		uploadLimits: options.Uploads.withDefaults(),
	}
	server.dashboard = server.dashboardRoutes()
	server.webhook, err = server.webhookRoutes()
	if err != nil {
		return nil, err
	}
	return server, nil
}

// Dashboard returns the dashboard handler.
func (s *Server) Dashboard() http.Handler {
	return s.dashboard
}

// Webhook returns the webhook listener's handler.
func (s *Server) Webhook() http.Handler {
	return s.webhook
}

// dashboardRoutes builds the dashboard router with its middleware.
func (s *Server) dashboardRoutes() http.Handler {
	var csrf *csrfProtector = &csrfProtector{key: s.options.CSRFKey, origin: s.options.BaseURL}
	var router *chi.Mux = chi.NewRouter()

	// Outermost first. Client IP before logging (logged) and rate limiting
	// (keyed by it); panic recovery inside logging, so a panic is logged as
	// a 500; headers before any handler writes.
	router.Use(
		withClientIP(s.options.TrustedProxies),
		logRequests(s.logger),
		recoverPanic(s.logger, s.renderError),
		securityHeaders(strings.HasPrefix(s.options.BaseURL, "https://")),
		rateLimit(ratelimit.New(dashboardRateLimit), s.renderError),
		requestTimeout(handlerTimeout),
		limitBody(defaultBodyLimit, s.renderError),
	)
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusNotFound, nil)
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusMethodNotAllowed, nil)
	})

	// No CSRF cookie needed for these.
	router.Method(http.MethodGet, web.StaticPrefix+"*", s.assets)
	router.Method(http.MethodHead, web.StaticPrefix+"*", s.assets)
	router.Get("/healthz", s.handleHealthz)

	// Pages: every request below has its session looked up, gets the CSRF
	// cookie and token, and every unsafe request is checked.
	router.Group(func(pages chi.Router) {
		pages.Use(s.loadIdentity, csrf.middleware(s.renderError))

		// Public and half-finished (pending) steps.
		pages.Get("/login", s.handleLoginPage)
		pages.Post("/login", s.handleLogin)
		pages.Get("/login/2fa", s.handleLoginCodePage)
		pages.Post("/login/2fa", s.handleLoginCode)
		pages.Get("/register", s.handleRegisterPage)
		pages.Post("/register/check/username", s.handleUsernameCheck)
		pages.Post("/register", s.handleRegister)
		pages.Get("/register/2fa", s.handleRegisterEnrollPage)
		pages.Post("/register/2fa", s.handleRegisterEnroll)
		pages.Get("/reset", s.handleResetPage)
		pages.Post("/reset", s.handleReset)
		pages.Get("/reset/2fa", s.handleResetEnrollPage)
		pages.Post("/reset/2fa", s.handleResetEnroll)

		// Logged in.
		pages.Group(func(user chi.Router) {
			user.Use(s.requireUser)
			user.Get("/", s.handleHome)
			user.Post("/logout", s.handleLogout)
			user.Post("/reauth", s.handleReauth)
			user.Get("/account", s.handleAccount)
			user.Post("/account/password", s.handleChangePassword)
			user.With(s.requireReauth("/account")).Post("/account/2fa/reset", s.handleStartTOTPReset)
			user.Post("/account/2fa/confirm", s.handleConfirmTOTPReset)
			user.Post("/account/sessions/revoke-all", s.handleRevokeOtherSessions)
			user.Post("/account/sessions/{publicID}/revoke", s.handleRevokeSession)
			user.Get("/audit", s.handleAudit)

			// Sites (ROUTES.md §2–§3). Every route with a {siteID} loads the
			// site through loadOwnSite: another account's site is a 404.
			user.Get("/sites/rows", s.handleSiteRows)
			user.Get("/sites/new", s.handleNewSite)
			user.Get("/sites/new/type-fields", s.handleTypeFields)
			user.Post("/sites/new/check", s.handleFullCheck)
			user.Post("/sites/new/check/{field}", s.handleFieldCheck)
			user.Post("/sites/new/deploy-key", s.handleDraftDeployKey)
			user.Post("/sites/new/suggest-type", s.handleSuggestType)
			user.Post("/sites", s.handleCreateSite)
			user.Route("/sites/{siteID}", func(site chi.Router) {
				site.Get("/", s.handleSitePage)
				site.Post("/", s.handleUpdateSite)
				site.Get("/status", s.handleSiteStatus)
				site.Get("/edit", s.handleEditSite)
				site.Get("/delete", s.handleDeletePage)
				site.With(s.requireReauthFor(siteSubPath("delete"))).Post("/delete", s.handleDeleteSite)
				site.Post("/check", s.handleSiteAction(store.JobsActionCheck))
				site.Post("/rebuild", s.handleSiteAction(store.JobsActionRebuild))
				site.Post("/start", s.handleSiteAction(store.JobsActionStart))
				site.Post("/stop", s.handleSiteAction(store.JobsActionStop))
				site.Post("/restart", s.handleSiteAction(store.JobsActionRestart))
				site.With(s.requireReauthFor(siteSubPath("env"))).Get("/env", s.handleEnvPage)
				site.With(s.requireReauthFor(siteSubPath("env"))).Post("/env", s.handleSetEnv)
				site.With(s.requireReauthFor(siteSubPath("env"))).Post("/env/delete", s.handleDeleteEnv)
				site.Get("/automation", s.handleAutomation)
				site.With(s.requireReauthFor(siteSubPath("automation"))).Post("/webhook/rotate", s.handleRotateWebhook)
				site.With(s.requireReauthFor(siteSubPath("automation"))).Post("/deploy-key/rotate", s.handleRotateDeployKey)
				site.Get("/activity", s.handleSiteActivity)
				site.Get("/dockerfile", s.handleDockerfile)
				site.Get("/files", s.handleFiles)
				site.Post("/files", s.handleUpload)
				site.Post("/files/delete", s.handleFileDelete)
				site.Get("/deployments", s.handleDeployments)
				site.Get("/deployments/{deploymentID}/logs", s.handleDeployLog)
				site.Get("/deployments/{deploymentID}/logs/stream", s.handleDeployLogStream)
				site.Post("/deployments/{deploymentID}/rollback", s.handleRollback)
				site.Get("/metrics", s.handleSiteMetrics)
				site.Get("/logs/stream", s.handleContainerLogStream)
			})
		})

		// Admins only. Everyone else, logged in or not, gets 404, so these
		// routes look like they don't exist.
		pages.Route("/admin", func(admin chi.Router) {
			admin.Use(s.requireAdmin)
			admin.Get("/accounts", s.handleAdminAccounts)
			admin.With(s.requireReauth("/admin/accounts")).Post("/invites", s.handleCreateInvite)
			admin.Post("/invites/{inviteID}/revoke", s.handleRevokeInvite)
			admin.Get("/settings", s.handleSettings)
			admin.With(s.requireReauth("/admin/settings")).Post("/settings/port-range", s.handleSetPortRange)
			admin.With(s.requireReauth("/admin/settings")).Post("/settings/limits", s.handleSetLimits)
			admin.With(s.requireReauth("/admin/settings")).Post("/settings/port-range/reassign", s.handleReassignPorts)
			admin.Get("/archived", s.handleArchivedSites)
			admin.With(s.requireReauthFor(archivedPathOf)).Post("/archived/{siteID}/transfer", s.handleTransferSite)
			admin.Route("/accounts/{userID}", func(profile chi.Router) {
				var reauth func(http.Handler) http.Handler = s.requireReauthFor(profilePathOf)
				profile.Get("/", s.handleAdminProfile)
				profile.With(reauth).Post("/limit", s.handleSetSiteLimit)
				profile.Post("/block", s.handleSetBlocked)
				profile.With(reauth).Post("/reset", s.handleAdminReset)
				profile.With(reauth).Post("/disable", s.handleDisableAccount)
				profile.Post("/enable", s.handleEnableAccount)
				profile.With(reauth).Post("/delete", s.handleDeleteAccount)
				profile.Get("/sites/rows", s.handleAdminUsageRows)
				profile.Post("/sites/{siteID}/start", s.handleAdminSiteAction(store.JobsActionStart))
				profile.Post("/sites/{siteID}/stop", s.handleAdminSiteAction(store.JobsActionStop))
				profile.Post("/sites/{siteID}/restart", s.handleAdminSiteAction(store.JobsActionRestart))
			})
		})
	})
	return router
}

// webhookRoutes builds the webhook listener's handler (ROUTES.md §8):
// POST /hooks/{siteId}, and 404 for everything else.
func (s *Server) webhookRoutes() (http.Handler, error) {
	// Tests without a database get a listener that knows no site.
	var handler http.Handler = http.NotFoundHandler()
	if s.options.SQL != nil && s.options.Box != nil {
		var err error
		handler, err = webhook.New(webhook.Options{DB: s.options.SQL, Box: s.options.Box, Logger: s.logger, Now: s.options.Now})
		if err != nil {
			return nil, err
		}
	}
	handler = limitBody(webhook.MaxBodyBytes, s.renderPlainError)(handler)
	handler = rateLimit(ratelimit.New(dashboardRateLimit), s.renderPlainError)(handler)
	handler = securityHeaders(false)(handler)
	handler = recoverPanic(s.logger, s.renderPlainError)(handler)
	handler = logRequests(s.logger.With(slog.String("listener", "webhook")))(handler)
	handler = withClientIP(s.options.TrustedProxies)(handler)
	return handler, nil
}

// page builds the data every full page needs.
func (s *Server) page(r *http.Request, title string) components.Page {
	var page components.Page = components.Page{Title: title, CSRFToken: CSRFToken(r.Context())}
	var identity accounts.Identity
	var ok bool
	identity, ok = IdentityFrom(r.Context())
	if ok {
		page.User = &components.User{Username: identity.Username, IsAdmin: identity.IsAdmin}
	}
	return page
}

// render writes a templ component as HTML.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, component templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	var err error = component.Render(r.Context(), w)
	if err != nil {
		s.logger.Error("render page", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
}

// errorMessages are the only texts error pages show.
var errorMessages map[int]string = map[int]string{
	http.StatusBadRequest:            "Bad request.",
	http.StatusUnauthorized:          "Please log in.",
	http.StatusForbidden:             "This request was refused. Reload the page and try again.",
	http.StatusNotFound:              "Page not found.",
	http.StatusMethodNotAllowed:      "This action isn't allowed here.",
	http.StatusRequestEntityTooLarge: "The request is too large.",
	http.StatusTooManyRequests:       "Too many requests. Wait a moment and try again.",
	http.StatusInternalServerError:   "Something went wrong. The details are in the server log.",
	http.StatusServiceUnavailable:    "The dashboard is not ready. Try again shortly.",
}

// errorMessage returns the generic text for a status code.
func errorMessage(status int) string {
	var message string
	var ok bool
	message, ok = errorMessages[status]
	if !ok {
		return http.StatusText(status)
	}
	return message
}

// renderError writes a generic error page (a fragment for htmx requests).
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, cause error) {
	s.logCause(r, status, cause)
	var message string = errorMessage(status)
	if r.Header.Get("HX-Request") == "true" {
		s.render(w, r, status, components.ErrorFragment(message))
		return
	}
	s.render(w, r, status, components.ErrorPage(s.page(r, http.StatusText(status)), status, message))
}

// renderPlainError writes a plain-text error, for the webhook listener.
func (s *Server) renderPlainError(w http.ResponseWriter, r *http.Request, status int, cause error) {
	s.logCause(r, status, cause)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintln(w, strings.ToLower(http.StatusText(status)))
}

// logCause logs why a request failed, if there is a reason worth keeping.
func (s *Server) logCause(r *http.Request, status int, cause error) {
	if cause == nil {
		return
	}
	var level slog.Level = slog.LevelDebug
	if status >= http.StatusInternalServerError {
		level = slog.LevelError
	} else if errors.Is(cause, errCSRF) {
		level = slog.LevelWarn
	}
	s.logger.Log(r.Context(), level, "request refused",
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("client", ClientIP(r.Context()).String()),
		slog.Any("reason", cause),
	)
}

// Run serves the dashboard on listenAddr and, if webhookAddr isn't empty,
// the webhook listener, until ctx is canceled. Then it lets running
// requests finish (up to 10 s) and returns.
func (s *Server) Run(ctx context.Context, listenAddr string, webhookAddr string) error {
	var servers []*http.Server
	var listeners []net.Listener
	var addresses []string = []string{listenAddr}
	var handlers []http.Handler = []http.Handler{s.dashboard}
	var names []string = []string{"dashboard"}
	if webhookAddr != "" {
		addresses = append(addresses, webhookAddr)
		handlers = append(handlers, s.webhook)
		names = append(names, "webhook")
	}

	var reloader *certReloader
	if s.options.TLSCertFile != "" {
		var err error
		reloader, err = newCertReloader(s.options.TLSCertFile, s.options.TLSKeyFile, s.logger)
		if err != nil {
			return err
		}
	}

	var listenConfig net.ListenConfig
	for index, address := range addresses {
		var listener net.Listener
		var err error
		listener, err = listenConfig.Listen(ctx, "tcp", address)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("listen on %s (%s): %w", address, names[index], err)
		}
		listeners = append(listeners, listener)
		var httpServer *http.Server = s.newHTTPServer(ctx, handlers[index])
		if reloader != nil {
			httpServer.TLSConfig = reloader.tlsConfig()
		}
		servers = append(servers, httpServer)
	}

	var errs chan error = make(chan error, len(servers))
	for index, httpServer := range servers {
		s.logger.Info("listening", slog.String("listener", names[index]), slog.String("address", listeners[index].Addr().String()),
			slog.Bool("tls", reloader != nil))
		go func(httpServer *http.Server, listener net.Listener) {
			if httpServer.TLSConfig != nil {
				// The certificate comes from TLSConfig.GetCertificate.
				errs <- httpServer.ServeTLS(listener, "", "")
				return
			}
			errs <- httpServer.Serve(listener)
		}(httpServer, listeners[index])
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}

	var shutdownCtx context.Context
	var cancel context.CancelFunc
	shutdownCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	for _, httpServer := range servers {
		var err error = httpServer.Shutdown(shutdownCtx)
		if err != nil {
			s.logger.Warn("shutdown", slog.Any("error", err))
		}
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		return runErr
	}
	return nil
}

// newHTTPServer creates an http.Server with the timeouts and limits.
func (s *Server) newHTTPServer(ctx context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
		BaseContext: func(net.Listener) context.Context {
			return context.WithoutCancel(ctx)
		},
	}
}

// Route is one route of the dashboard, for tests that check every route
// (admin routes 404 for non-admins, site routes 404 for other accounts).
type Route struct {
	Method  string
	Pattern string
}

// Routes lists the dashboard's routes.
func (s *Server) Routes() ([]Route, error) {
	var routes []Route
	var walk chi.WalkFunc = func(method string, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, Route{Method: method, Pattern: pattern})
		return nil
	}
	var router chi.Routes
	var ok bool
	router, ok = s.dashboard.(chi.Routes)
	if !ok {
		return nil, errors.New("server: dashboard is not a chi router")
	}
	var err error = chi.Walk(router, walk)
	return routes, err
}
