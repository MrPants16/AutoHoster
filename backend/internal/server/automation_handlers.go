package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
	"github.com/mrpants16/autohoster/backend/internal/webhook"
)

// Automatic deploys and the secrets of a site (ROADMAP Phase 2): deploy
// keys, webhook secrets and environment variables. Values are encrypted
// before they reach MySQL and are never sent back to the browser; a webhook
// secret is shown once, when it is made.

// errNoBox means the server runs without the master key (tests only).
var errNoBox error = errors.New("no encryption key")

// automationText describes a site's automatic deploys in a few words.
func automationText(enabled bool, pollSeconds *uint32) string {
	if !enabled {
		return "off — use Check for update"
	}
	if pollSeconds == nil {
		return "on · by webhook only"
	}
	return "on · looks for new commits " + components.PollLabel(pollText(pollSeconds))
}

// ── git with deploy keys ───────────────────────────────────────────────────

// siteGit returns the git runner with the site's deploy key, if it has one.
func (s *Server) siteGit(ctx context.Context, site authz.Site) (gitops.Runner, error) {
	if !site.DeployKeyPublic.Valid {
		return s.options.Git, nil
	}
	if s.options.Box == nil {
		return gitops.Runner{}, errNoBox
	}
	var sealed store.GetOwnSiteSecretsRow
	var err error
	sealed, err = s.options.Queries.GetOwnSiteSecrets(ctx, store.GetOwnSiteSecretsParams{ID: site.ID, OwnerID: site.OwnerID})
	if err != nil {
		return gitops.Runner{}, fmt.Errorf("read the deploy key: %w", err)
	}
	var key []byte
	key, err = sitesecrets.OpenDeployKey(s.options.Box, site.ID, sealed.DeployKey)
	if err != nil {
		return gitops.Runner{}, err
	}
	return s.options.Git.WithKey(key), nil
}

// needsKey reports whether a repository is reached over SSH.
func needsKey(repoURL string) bool {
	var kind gitops.RepoKind
	var err error
	kind, err = gitops.ValidateRepoURL(repoURL)
	return err == nil && kind == gitops.KindSSH
}

// draftKey reads the deploy key made on the "Host a site" form.
func (s *Server) draftKey(ctx context.Context, queries *store.Queries, identity accounts.Identity, draftID string) (sitesecrets.DeployKey, error) {
	if s.options.Box == nil {
		return sitesecrets.DeployKey{}, errNoBox
	}
	var draft store.GetDeployKeyDraftRow
	var err error
	draft, err = queries.GetDeployKeyDraft(ctx, store.GetDeployKeyDraftParams{ID: draftID, UserID: identity.UserID, ExpiresAt: s.options.Now().UTC()})
	if errors.Is(err, sql.ErrNoRows) {
		return sitesecrets.DeployKey{}, errDraftKeyGone
	}
	if err != nil {
		return sitesecrets.DeployKey{}, fmt.Errorf("read the deploy key: %w", err)
	}
	var private []byte
	private, err = sitesecrets.OpenDraftKey(s.options.Box, draft.ID, draft.PrivateKey)
	if err != nil {
		return sitesecrets.DeployKey{}, err
	}
	return sitesecrets.DeployKey{Private: private, Public: draft.PublicKey}, nil
}

// formGit returns the git runner for the "Host a site" form, with the key
// made there when the repository is reached over SSH.
func (s *Server) formGit(ctx context.Context, identity accounts.Identity, spec siteSpec) (gitops.Runner, error) {
	if spec.DraftKeyID == "" || !needsKey(spec.RepoURL) {
		return s.options.Git, nil
	}
	var key sitesecrets.DeployKey
	var err error
	key, err = s.draftKey(ctx, s.options.Queries, identity, spec.DraftKeyID)
	if err != nil {
		return gitops.Runner{}, err
	}
	return s.options.Git.WithKey(key.Private), nil
}

// adoptDraftKey gives a new site the deploy key made on its form.
func (s *Server) adoptDraftKey(ctx context.Context, queries *store.Queries, identity accounts.Identity, siteID uint64, spec siteSpec, now time.Time) error {
	if !needsKey(spec.RepoURL) {
		return nil
	}
	var key sitesecrets.DeployKey
	var err error
	key, err = s.draftKey(ctx, queries, identity, spec.DraftKeyID)
	if err != nil {
		return err
	}
	err = s.storeDeployKey(ctx, queries, identity.UserID, siteID, key, now)
	if err != nil {
		return err
	}
	return queries.DeleteDeployKeyDraft(ctx, store.DeleteDeployKeyDraftParams{ID: spec.DraftKeyID, UserID: identity.UserID})
}

// storeDeployKey encrypts a key pair for a site and saves it.
func (s *Server) storeDeployKey(ctx context.Context, queries *store.Queries, ownerID uint64, siteID uint64, key sitesecrets.DeployKey, now time.Time) error {
	var sealed []byte
	var err error
	sealed, err = sitesecrets.SealDeployKey(s.options.Box, siteID, key.Private)
	if err != nil {
		return err
	}
	var rows int64
	rows, err = queries.SetOwnSiteDeployKey(ctx, store.SetOwnSiteDeployKeyParams{
		DeployKey: sealed, DeployKeyPublic: nullString(key.Public), Now: now, ID: siteID, OwnerID: &ownerID,
	})
	if err != nil {
		return fmt.Errorf("save the deploy key: %w", err)
	}
	if rows == 0 {
		return authz.ErrNotFound
	}
	return nil
}

// handleDraftDeployKey makes a key pair for a private repository before the
// site exists (POST /sites/new/deploy-key). Only the public half is shown.
func (s *Server) handleDraftDeployKey(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
		return
	}
	if s.options.Queries == nil || s.options.Box == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, nil)
		return
	}
	var key sitesecrets.DeployKey
	var err error
	key, err = sitesecrets.NewDeployKey()
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var draftID string = sitesecrets.NewDraftID()
	var sealed []byte
	sealed, err = sitesecrets.SealDraftKey(s.options.Box, draftID, key.Private)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var now time.Time = s.options.Now().UTC()
	_, err = s.options.Queries.DeleteExpiredDeployKeyDrafts(r.Context(), now)
	if err == nil {
		err = s.options.Queries.CreateDeployKeyDraft(r.Context(), store.CreateDeployKeyDraftParams{
			ID: draftID, UserID: identity.UserID, PrivateKey: sealed, PublicKey: key.Public,
			CreatedAt: now, ExpiresAt: now.Add(sitesecrets.DraftLifetime),
		})
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.DraftDeployKey(draftID, key.Public))
}

// ── automatic deploys page ─────────────────────────────────────────────────

// webhookURL is the address a git host sends a site's pushes to.
func (s *Server) webhookURL(siteID uint64) string {
	if s.options.Webhooks.BaseURL != "" {
		return s.options.Webhooks.BaseURL + webhook.SitePath(siteID)
	}
	var port string
	_, port, _ = net.SplitHostPort(s.options.Webhooks.ListenAddr)
	return "http://<this server>:" + port + webhook.SitePath(siteID)
}

// renderAutomation shows a site's "Automatic deploys" page. view carries
// what the request just did (a new secret, a notice).
func (s *Server) renderAutomation(w http.ResponseWriter, r *http.Request, site authz.Site, view components.AutomationView) {
	var now time.Time = s.options.Now()
	view.SiteID = site.ID
	view.Name = site.Name
	view.HasRepo = site.RepoUrl.Valid
	view.Enabled = site.AutoDeploy
	view.Summary = automationText(site.AutoDeploy, site.PollIntervalSec)
	view.Polls = site.AutoDeploy && site.PollIntervalSec != nil
	view.Stopped = site.Status == store.SitesStatusStopped
	view.LastPoll = "not yet"
	if site.PolledAt.Valid {
		view.LastPoll = components.RelativeTime(site.PolledAt.Time, now)
	}
	view.PollError = site.PollError.String
	view.WebhooksOn = s.options.Webhooks.ListenAddr != ""
	view.BaseURLSet = s.options.Webhooks.BaseURL != ""
	view.HasWebhook = site.HasWebhook
	view.LastDelivery = "none yet"
	if site.WebhookAt.Valid {
		view.LastDelivery = components.RelativeTime(site.WebhookAt.Time, now)
	}
	if view.WebhooksOn {
		view.WebhookURL = s.webhookURL(site.ID)
	}
	view.PublicKey = site.DeployKeyPublic.String
	view.UsesSSH = needsKey(site.RepoUrl.String)
	s.render(w, r, http.StatusOK, components.Automation(s.page(r, "Automatic deploys of "+site.Name), view))
}

// handleAutomation shows how a site gets new commits
// (GET /sites/{siteID}/automation).
func (s *Server) handleAutomation(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	s.renderAutomation(w, r, site, components.AutomationView{})
}

// loadRepoSite is loadOwnSite for actions that need a repository; it also
// takes a token of the action rate limit.
func (s *Server) loadRepoSite(w http.ResponseWriter, r *http.Request) (authz.Site, bool) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok || !s.allow(w, r, s.siteLimits.actions, userKey(identityOf(r))) {
		return authz.Site{}, false
	}
	if !site.RepoUrl.Valid {
		s.renderError(w, r, http.StatusBadRequest, nil)
		return authz.Site{}, false
	}
	if s.options.Box == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, errNoBox)
		return authz.Site{}, false
	}
	return site, true
}

// handleRotateWebhook makes a new webhook secret and shows it once
// (POST /sites/{siteID}/webhook/rotate, after re-authentication).
func (s *Server) handleRotateWebhook(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadRepoSite(w, r)
	if !ok {
		return
	}
	var identity accounts.Identity = identityOf(r)
	var secret string = sitesecrets.NewWebhookSecret()
	var sealed []byte
	var err error
	sealed, err = sitesecrets.SealWebhookSecret(s.options.Box, site.ID, secret)
	if err == nil {
		err = s.changeSecret(r.Context(), identity, site, audit.ActionSiteWebhookRotate, nil, func(queries *store.Queries, now time.Time) error {
			var rows int64
			var txErr error
			rows, txErr = queries.SetOwnSiteWebhookSecret(r.Context(), store.SetOwnSiteWebhookSecretParams{
				WebhookSecret: sealed, Now: now, ID: site.ID, OwnerID: &identity.UserID,
			})
			if txErr == nil && rows == 0 {
				return authz.ErrNotFound
			}
			return txErr
		})
	}
	if err != nil {
		s.renderSecretError(w, r, err)
		return
	}
	site.HasWebhook = true
	site.WebhookAt = sql.NullTime{}
	s.renderAutomation(w, r, site, components.AutomationView{NewSecret: secret})
}

// handleRotateDeployKey makes a new deploy key for a site and shows its
// public half (POST /sites/{siteID}/deploy-key/rotate, after
// re-authentication). The old key stops being used at once.
func (s *Server) handleRotateDeployKey(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadRepoSite(w, r)
	if !ok {
		return
	}
	var identity accounts.Identity = identityOf(r)
	var key sitesecrets.DeployKey
	var err error
	key, err = sitesecrets.NewDeployKey()
	if err == nil {
		err = s.changeSecret(r.Context(), identity, site, audit.ActionSiteDeployKeyRotate, nil, func(queries *store.Queries, now time.Time) error {
			return s.storeDeployKey(r.Context(), queries, identity.UserID, site.ID, key, now)
		})
	}
	if err != nil {
		s.renderSecretError(w, r, err)
		return
	}
	site.DeployKeyPublic = nullString(key.Public)
	s.renderAutomation(w, r, site, components.AutomationView{NewKey: true})
}

// changeSecret runs a change to one of a site's secrets with its audit
// entry, in one transaction.
func (s *Server) changeSecret(ctx context.Context, identity accounts.Identity, site authz.Site, action string, detail map[string]string, change func(queries *store.Queries, now time.Time) error) error {
	var now time.Time = s.options.Now().UTC()
	if detail == nil {
		detail = map[string]string{}
	}
	detail["name"] = site.Name
	return s.inTx(ctx, func(queries *store.Queries) error {
		var err error = change(queries, now)
		if err != nil {
			return err
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: action, SiteID: &site.ID, IP: ClientIP(ctx).String(), Detail: detail,
		})
	})
}

// renderSecretError answers a failed change: 404 when the site is gone.
func (s *Server) renderSecretError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, authz.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	s.renderError(w, r, http.StatusInternalServerError, err)
}

// ── environment variables ──────────────────────────────────────────────────

// envNotices are the page's messages (?done=…).
var envNotices map[string]string = map[string]string{
	"set":    "Saved. The site uses it after its next restart or deploy.",
	"delete": "Deleted. The site stops using it after its next restart or deploy.",
}

// renderEnv shows the names of a site's variables and the form.
func (s *Server) renderEnv(w http.ResponseWriter, r *http.Request, site authz.Site, status int, view components.EnvView) {
	if s.options.Box == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, errNoBox)
		return
	}
	var sealed store.GetOwnSiteSecretsRow
	var err error
	sealed, err = s.options.Queries.GetOwnSiteSecrets(r.Context(), store.GetOwnSiteSecretsParams{ID: site.ID, OwnerID: site.OwnerID})
	if err != nil {
		s.renderSecretError(w, r, err)
		return
	}
	var env sitesecrets.Env
	env, err = sitesecrets.OpenEnv(s.options.Box, site.ID, sealed.EnvVars)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Status, err = s.siteStatusView(r.Context(), site)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.SiteID = site.ID
	view.Name = site.Name
	view.Names = env.Names()
	s.render(w, r, status, components.EnvPage(s.page(r, "Variables of "+site.Name), view))
}

// handleEnvPage shows a site's variables, names only
// (GET /sites/{siteID}/env, after re-authentication).
func (s *Server) handleEnvPage(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	s.renderEnv(w, r, site, http.StatusOK, components.EnvView{Notice: envNotices[r.URL.Query().Get("done")]})
}

// errEnvMissing means a variable to delete isn't there (any more).
var errEnvMissing error = errors.New("the site has no variable with this name")

// changeEnv applies a change to a site's variables. The site row is locked
// meanwhile, so two changes at once can't lose one.
func (s *Server) changeEnv(w http.ResponseWriter, r *http.Request, action string, done string, change func(env sitesecrets.Env, name string) error) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
		return
	}
	if s.options.Box == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, errNoBox)
		return
	}
	var name string = strings.TrimSpace(r.PostFormValue("name"))
	var problem error
	var err error = s.changeSecret(r.Context(), identity, site, action, map[string]string{"variable": name}, func(queries *store.Queries, now time.Time) error {
		var sealed []byte
		var txErr error
		sealed, txErr = queries.LockOwnSiteEnv(r.Context(), store.LockOwnSiteEnvParams{ID: site.ID, OwnerID: &identity.UserID})
		if txErr != nil {
			return txErr
		}
		var env sitesecrets.Env
		env, txErr = sitesecrets.OpenEnv(s.options.Box, site.ID, sealed)
		if txErr != nil {
			return txErr
		}
		problem = change(env, name)
		if problem != nil {
			return problem
		}
		sealed, txErr = sitesecrets.SealEnv(s.options.Box, site.ID, env)
		if errors.Is(txErr, sitesecrets.ErrEnvTooLarge) {
			problem = txErr
		}
		if txErr != nil {
			return txErr
		}
		_, txErr = queries.SetOwnSiteEnv(r.Context(), store.SetOwnSiteEnvParams{EnvVars: sealed, Now: now, ID: site.ID, OwnerID: &identity.UserID})
		return txErr
	})
	if problem != nil {
		s.renderEnv(w, r, site, http.StatusUnprocessableEntity, components.EnvView{Error: problem.Error(), NewName: name})
		return
	}
	if err != nil {
		s.renderSecretError(w, r, err)
		return
	}
	redirect(w, r, sitePathOf(site.ID)+"/env?done="+done)
}

// handleSetEnv adds or replaces a variable (POST /sites/{siteID}/env, after
// re-authentication). Line breaks arrive as CRLF from a form and are stored
// as LF.
func (s *Server) handleSetEnv(w http.ResponseWriter, r *http.Request) {
	var value string = strings.ReplaceAll(r.PostFormValue("value"), "\r\n", "\n")
	s.changeEnv(w, r, audit.ActionSiteEnvSet, "set", func(env sitesecrets.Env, name string) error {
		return env.Set(name, value)
	})
}

// handleDeleteEnv deletes a variable (POST /sites/{siteID}/env/delete,
// after re-authentication).
func (s *Server) handleDeleteEnv(w http.ResponseWriter, r *http.Request) {
	s.changeEnv(w, r, audit.ActionSiteEnvDelete, "delete", func(env sitesecrets.Env, name string) error {
		var ok bool
		_, ok = env[name]
		if !ok {
			return errEnvMissing
		}
		delete(env, name)
		return nil
	})
}
