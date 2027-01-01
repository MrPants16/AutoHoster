package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// siteFormOf fills the edit form from a stored site.
func siteFormOf(site authz.Site) components.SiteFormValues {
	var config sitetypes.Config
	config, _ = sitetypes.Parse(sitetypes.Type(site.SiteType), site.TypeConfig)
	return components.SiteFormValues{
		RepoURL: site.RepoUrl.String, Branch: site.Branch.String, Name: site.Name, FolderName: site.FolderName,
		Port: portText(site.HostPort), SiteType: string(site.SiteType), HealthPath: site.HealthCheckPath,
		MountPath: site.DataMountPath, AutoDeploy: site.AutoDeploy, PollInterval: pollText(site.PollIntervalSec),
		Type: valuesOfConfig(config),
	}
}

// editView builds the edit page.
func editView(site authz.Site, values components.SiteFormValues, errs map[string]string) components.SiteEditView {
	var folder string = site.FolderName
	return components.SiteEditView{
		ID: site.ID, Name: site.Name, Folder: folder, HasRepo: site.RepoUrl.Valid, Values: values,
		Types: typeOptions(), Fields: typeFieldsView(values.SiteType, values.Type, errs), Errors: errs,
	}
}

// handleEditSite shows the edit form (GET /sites/{siteID}/edit).
func (s *Server) handleEditSite(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.SiteEditView = editView(site, siteFormOf(site), nil)
	view.Folder = s.folderPath(site.FolderName)
	s.render(w, r, http.StatusOK, components.SiteEdit(s.page(r, "Edit "+site.Name), view))
}

// folderPath shows a site folder's full path.
func (s *Server) folderPath(folder string) string {
	var full string
	var err error
	full, err = s.sites.SitePath(folder)
	if err != nil {
		return folder
	}
	return full
}

// siteChange says what saving the edit form changes.
type siteChange struct {
	fields  []string // names of the changed settings, for the audit log
	source  bool     // repository or branch: deploy from the repository
	build   bool     // type or settings: rebuild
	port    bool     // port: restart on the new port
	oldPort uint16
}

// compareSite lists what differs between the stored site and the form.
func compareSite(site authz.Site, spec siteSpec, config sitetypes.Config) siteChange {
	var change siteChange = siteChange{oldPort: portOf(site.HostPort)}
	var mark = func(changed bool, field string) bool {
		if changed {
			change.fields = append(change.fields, field)
		}
		return changed
	}
	mark(site.Name != spec.Name, "name")
	change.source = mark(site.RepoUrl.String != spec.RepoURL, "repoUrl")
	change.source = mark(site.Branch.String != spec.Branch, "branch") || change.source
	change.build = mark(string(site.SiteType) != string(spec.Type), "siteType")
	var stored sitetypes.Config
	stored, _ = sitetypes.Parse(sitetypes.Type(site.SiteType), site.TypeConfig)
	change.build = mark(stored != config && string(site.SiteType) == string(spec.Type), "typeSettings") || change.build
	change.port = mark(portOf(site.HostPort) != spec.Port, "port")
	// The data path and health check apply when the container is made again.
	change.build = mark(site.DataMountPath != spec.MountPath, "dataMountPath") || change.build
	change.build = mark(site.HealthCheckPath != spec.HealthPath, "healthCheckPath") || change.build
	mark(site.AutoDeploy != spec.AutoDeploy, "autoDeploy")
	mark(pollText(site.PollIntervalSec) != pollText(spec.PollSeconds), "pollInterval")
	return change
}

// handleUpdateSite saves the edit form (POST /sites/{siteID}). A new port
// queues a restart, new settings a rebuild, a new repository or branch a
// deploy. Changing the repository asks for the password again.
func (s *Server) handleUpdateSite(w http.ResponseWriter, r *http.Request) {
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
	var values components.SiteFormValues = readSiteForm(r)
	values.FolderName = site.FolderName
	var renderErrors = func(status int, errs map[string]string, problem string) {
		var view components.SiteEditView = editView(site, values, errs)
		view.Folder = s.folderPath(site.FolderName)
		view.Problem = problem
		s.render(w, r, status, components.SiteEdit(s.page(r, "Edit "+site.Name), view))
	}
	if site.RepoUrl.Valid != (values.RepoURL != "") {
		renderErrors(http.StatusUnprocessableEntity, map[string]string{"repoUrl": "a repository can't be added to or taken away from an existing site yet"}, "")
		return
	}
	if values.Port == "" {
		renderErrors(http.StatusUnprocessableEntity, map[string]string{"port": "enter the site's port"}, "")
		return
	}
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(r.Context(), values, true)
	if site.RepoUrl.Valid && spec.Branch == "" && errs["branch"] == "" {
		errs["branch"] = "enter the branch to deploy"
	}
	if len(errs) > 0 {
		renderErrors(http.StatusUnprocessableEntity, errs, "")
		return
	}
	var change siteChange = compareSite(site, spec, spec.Config)
	if len(change.fields) == 0 {
		redirect(w, r, sitePathOf(site.ID))
		return
	}
	if change.source && !s.accounts.ReauthValid(identity) {
		s.render(w, r, http.StatusUnauthorized, components.Reauth(s.page(r, "Confirm it's you"), components.ReauthForm{Next: sitePathOf(site.ID) + "/edit"}))
		return
	}
	if change.source {
		if !s.allow(w, r, s.siteLimits.repo, userKey(identity)) {
			return
		}
		var runner gitops.Runner
		var err error
		runner, err = s.siteGit(r.Context(), site)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		_, err = runner.RemoteHead(r.Context(), spec.RepoURL, spec.Branch)
		if errors.Is(err, gitops.ErrNeedsKey) {
			renderErrors(http.StatusUnprocessableEntity, map[string]string{"repoUrl": "an SSH repository needs a deploy key: create one under Automatic deploys on the site's page first"}, "")
			return
		}
		if err != nil {
			renderErrors(http.StatusUnprocessableEntity, map[string]string{"repoUrl": repoProblem(err)}, "")
			return
		}
	}
	var err error = s.updateSite(r.Context(), identity, ClientIP(r.Context()).String(), site, spec, change)
	switch {
	case errors.Is(err, errNameTaken):
		renderErrors(http.StatusConflict, map[string]string{"name": err.Error()}, "")
		return
	case errors.Is(err, errJobOpen):
		renderErrors(http.StatusConflict, errs, "A job of this site is still running. Save again when it has finished.")
		return
	case errors.Is(err, authz.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	case err != nil:
		var text string = portProblem(err)
		if text == "" {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		renderErrors(http.StatusConflict, map[string]string{"port": text}, "")
		return
	}
	redirect(w, r, sitePathOf(site.ID)+"?notice=saved")
}

// updateSite saves the changes and queues what they need, in one
// transaction.
func (s *Server) updateSite(ctx context.Context, identity accounts.Identity, clientIP string, site authz.Site, spec siteSpec, change siteChange) error {
	var now time.Time = s.options.Now().UTC()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = lockForJob(ctx, queries, site.ID, identity.UserID)
		if txErr != nil {
			return txErr
		}
		var taken bool
		taken, txErr = queries.SiteNameTaken(ctx, store.SiteNameTakenParams{OwnerID: &identity.UserID, Name: spec.Name, ExceptID: site.ID})
		if txErr != nil {
			return txErr
		}
		if taken {
			return errNameTaken
		}
		var port uint16 = change.oldPort
		if change.port {
			port, txErr = s.options.Ports.Assign(ctx, queries, spec.Port)
			if txErr != nil {
				return txErr
			}
		}
		var run sitetypes.RunSpec
		run, txErr = sitetypes.Run(spec.Type, spec.Config)
		if txErr != nil {
			return txErr
		}
		var containerPort uint16 = run.ContainerPort
		var rows int64
		rows, txErr = queries.UpdateOwnSite(ctx, store.UpdateOwnSiteParams{
			Name: spec.Name, RepoUrl: nullString(spec.RepoURL), Branch: nullString(spec.Branch),
			SiteType: store.SitesSiteType(spec.Type), TypeConfig: sitetypes.Encode(spec.Config),
			HostPort: &port, ContainerPort: &containerPort, HealthCheckPath: spec.HealthPath,
			DataMountPath: spec.MountPath, AutoDeploy: spec.AutoDeploy, PollIntervalSec: spec.PollSeconds, UpdatedAt: now,
			ID: site.ID, OwnerID: &identity.UserID,
		})
		if txErr != nil {
			return fmt.Errorf("update site: %w", txErr)
		}
		if rows == 0 {
			return authz.ErrNotFound
		}
		txErr = s.queueAfterEdit(ctx, queries, identity, site, change, now)
		if txErr != nil {
			return txErr
		}
		var detail map[string]string = map[string]string{"name": spec.Name, "changed": strings.Join(change.fields, ",")}
		if change.port {
			detail["port"] = strconv.FormatUint(uint64(change.oldPort), 10) + "→" + strconv.FormatUint(uint64(port), 10)
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: audit.ActionSiteEdit, SiteID: &site.ID, IP: clientIP, Detail: detail,
		})
	})
}

// queueAfterEdit queues the job a change needs: a deploy for a new source,
// a rebuild for new settings, a restart for a new port (only for a site
// that was deployed and isn't stopped; a stopped site gets the port at its
// next start).
func (s *Server) queueAfterEdit(ctx context.Context, queries *store.Queries, identity accounts.Identity, site authz.Site, change siteChange, now time.Time) error {
	var deployed bool = site.LastDeployedAt.Valid
	switch {
	case change.source:
		return queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionDeploy, store.DeploymentsTriggerTypeManual, now)
	case change.build && (deployed || site.RepoUrl.Valid):
		return queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionRebuild, store.DeploymentsTriggerTypeRebuild, now)
	case change.port && deployed && site.Status != store.SitesStatusStopped:
		var _, err = queries.QueueJob(ctx, store.QueueJobParams{SiteID: site.ID, Action: store.JobsActionRestart, CreatedAt: now})
		return err
	}
	return nil
}

// handleDeletePage asks to confirm deleting a site (GET /sites/{siteID}/delete).
func (s *Server) handleDeletePage(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, components.SiteDelete(s.page(r, "Delete "+site.Name), components.SiteDeleteView{
		ID: site.ID, Name: site.Name, Folder: s.folderPath(site.FolderName),
	}))
}

// handleDeleteSite deletes a site (POST /sites/{siteID}/delete, after
// re-authentication): it is archived like the sites of a deleted account
// (PLANNING.md §11). Its port is freed, the executor removes its container,
// network and images; its files and data folder stay.
func (s *Server) handleDeleteSite(w http.ResponseWriter, r *http.Request) {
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
	if strings.TrimSpace(r.PostFormValue("confirmName")) != site.Name {
		s.render(w, r, http.StatusUnprocessableEntity, components.SiteDelete(s.page(r, "Delete "+site.Name), components.SiteDeleteView{
			ID: site.ID, Name: site.Name, Folder: s.folderPath(site.FolderName), Error: "the name doesn't match",
		}))
		return
	}
	var now time.Time = s.options.Now().UTC()
	var err error = s.inTx(r.Context(), func(queries *store.Queries) error {
		var rows int64
		var txErr error
		rows, txErr = queries.ArchiveOwnSite(r.Context(), store.ArchiveOwnSiteParams{
			Now: sql.NullTime{Time: now, Valid: true}, OwnerName: nullString(identity.Username), ID: site.ID, OwnerID: &identity.UserID,
		})
		if txErr != nil {
			return fmt.Errorf("archive site: %w", txErr)
		}
		if rows == 0 {
			return authz.ErrNotFound
		}
		_, txErr = queries.QueueJob(r.Context(), store.QueueJobParams{SiteID: site.ID, Action: store.JobsActionRemove, CreatedAt: now})
		if txErr != nil {
			return txErr
		}
		return audit.Write(r.Context(), queries, now, audit.Entry{
			UserID: &identity.UserID, Action: audit.ActionSiteDelete, SiteID: &site.ID, IP: ClientIP(r.Context()).String(),
			Detail: map[string]string{"name": site.Name, "folder": site.FolderName, "port": portText(site.HostPort)},
		})
	})
	if errors.Is(err, authz.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	redirect(w, r, "/?deleted=1")
}

// siteSubPath returns the page below the request's site to go back to after
// a re-authentication.
func siteSubPath(page string) func(*http.Request) string {
	return func(r *http.Request) string {
		var id uint64
		var err error
		id, err = authz.ParseID(chi.URLParam(r, siteIDParam))
		if err != nil {
			return "/"
		}
		return sitePathOf(id) + "/" + page
	}
}
