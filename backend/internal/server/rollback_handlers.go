package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Why a deployment can't be rolled back to.
var (
	errNotKept    error = errors.New("the image of that deployment is no longer kept")
	errAlreadyRun error = errors.New("that version is already the current one")
)

// handleRollback runs an earlier deployment's image again (POST
// /sites/{siteID}/deployments/{deploymentID}/rollback). Like the other
// buttons it only queues a job.
func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var deployment store.GetSiteDeploymentRow
	deployment, ok = s.loadDeployment(w, r, site)
	if !ok {
		return
	}
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
		return
	}
	var status int = http.StatusAccepted
	var message string = "rollback to deployment #" + strconv.FormatUint(deployment.ID, 10) + " queued"
	var err error = s.queueRollback(r.Context(), identity, site, deployment.ID)
	switch {
	case errors.Is(err, errNotKept), errors.Is(err, errAlreadyRun):
		status, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, errJobOpen):
		status, message = http.StatusConflict, "wait until the running job has finished"
	case err != nil:
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var view components.SiteStatusView
	view, err = s.siteStatusView(r.Context(), site)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Message, view.Problem = message, status != http.StatusAccepted
	s.render(w, r, status, components.SiteStatus(view))
}

// queueRollback creates a deployment with the earlier one's image and
// commit, and its job.
func (s *Server) queueRollback(ctx context.Context, identity accounts.Identity, site authz.Site, earlierID uint64) error {
	var now time.Time = s.options.Now().UTC()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var err error = lockForJob(ctx, queries, site.ID, identity.UserID)
		if err != nil {
			return err
		}
		// Read again under the lock: only a job deletes images, and none runs.
		var earlier store.GetSiteDeploymentRow
		earlier, err = queries.GetSiteDeployment(ctx, store.GetSiteDeploymentParams{ID: earlierID, SiteID: site.ID})
		if err != nil {
			return fmt.Errorf("read deployment: %w", err)
		}
		if earlier.Status != store.DeploymentsStatusHealthy || !earlier.ArtifactRef.Valid {
			return errNotKept
		}
		var current store.LatestHealthyDeploymentRow
		current, err = queries.LatestHealthyDeployment(ctx, site.ID)
		if err != nil {
			return fmt.Errorf("read deployments: %w", err)
		}
		if current.ID == earlier.ID || current.ArtifactRef == earlier.ArtifactRef {
			return errAlreadyRun
		}
		var inserted int64
		inserted, err = queries.CreateDeployment(ctx, store.CreateDeploymentParams{
			SiteID: site.ID, CommitSha: earlier.CommitSha, CommitMsg: earlier.CommitMsg,
			TriggerType: store.DeploymentsTriggerTypeRollback, TriggeredBy: &identity.UserID,
			ArtifactRef: earlier.ArtifactRef, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("create deployment: %w", err)
		}
		var id uint64 = uint64(inserted) // #nosec G115 -- AUTO_INCREMENT ids are positive
		_, err = queries.QueueDeploymentJob(ctx, store.QueueDeploymentJobParams{
			SiteID: site.ID, Action: store.JobsActionRollback, DeploymentID: &id, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("queue job: %w", err)
		}
		// Like Start: the rollback starts a stopped site.
		err = queries.SetStoppedByAdmin(ctx, store.SetStoppedByAdminParams{StoppedByAdmin: false, Now: now, ID: site.ID, OwnerID: &identity.UserID})
		if err != nil {
			return fmt.Errorf("update site: %w", err)
		}
		var detail map[string]string = map[string]string{"name": site.Name, "deployment": strconv.FormatUint(earlier.ID, 10)}
		if earlier.CommitSha.Valid {
			detail["commit"] = earlier.CommitSha.String
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: audit.ActionSiteRollback, SiteID: &site.ID, IP: ClientIP(ctx).String(), Detail: detail,
		})
	})
}

// currentDeployment is the deployment a site runs; 0 before the first.
func (s *Server) currentDeployment(ctx context.Context, siteID uint64) (store.LatestHealthyDeploymentRow, error) {
	var current store.LatestHealthyDeploymentRow
	var err error
	current, err = s.options.Queries.LatestHealthyDeployment(ctx, siteID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return current, fmt.Errorf("read deployments: %w", err)
	}
	return current, nil
}
