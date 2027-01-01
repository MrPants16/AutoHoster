// Package autodeploy decides whether a new commit, reported by a webhook
// (internal/webhook) or found by the poller (internal/poller), deploys a
// site, and queues the deploy.
package autodeploy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Result is what Queue did.
type Result int

// Results.
const (
	// Ignored: automatic deploys are off, another branch, a stopped site, or
	// a commit that is already deployed.
	Ignored Result = iota
	// Queued: a deploy was queued.
	Queued
	// Waiting: a deploy is already queued and will fetch this commit.
	Waiting
)

// Push is a new commit on a branch.
type Push struct {
	SiteID  uint64
	Trigger store.DeploymentsTriggerType // webhook or poll
	Branch  string
	Commit  string // full commit id
}

// Queue queues a deploy for a push, unless the site doesn't want it. The
// site row is locked meanwhile, so a webhook and the poller reporting the
// same commit queue one deploy.
//
// A stopped site stays stopped: its owner (or an admin) stopped it, and a
// deploy would start it. A commit the poller finds is skipped when a deploy
// already tried it, so a commit that doesn't build isn't tried forever and
// a rolled-back site stays rolled back. A webhook is an explicit push (or
// "Redeliver"), so it only skips the deployed commit.
func Queue(ctx context.Context, database *sql.DB, now time.Time, push Push) (Result, error) {
	var tx *sql.Tx
	var err error
	tx, err = database.BeginTx(ctx, nil)
	if err != nil {
		return Ignored, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var queries *store.Queries = store.New(tx)
	var site store.LockSiteForAutoDeployRow
	site, err = queries.LockSiteForAutoDeploy(ctx, push.SiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return Ignored, nil
	}
	if err != nil {
		return Ignored, fmt.Errorf("lock site: %w", err)
	}
	if !site.AutoDeploy || site.Status == store.SitesStatusStopped || site.Branch.String != push.Branch ||
		(site.DeployedSha.Valid && site.DeployedSha.String == push.Commit) ||
		(push.Trigger == store.DeploymentsTriggerTypePoll && site.SeenSha.Valid && site.SeenSha.String == push.Commit) {
		return Ignored, nil
	}
	var waiting bool
	waiting, err = queries.PendingDeployExists(ctx, push.SiteID)
	if err != nil {
		return Ignored, fmt.Errorf("read jobs: %w", err)
	}
	if waiting {
		return Waiting, nil
	}
	now = now.UTC()
	var inserted int64
	inserted, err = queries.CreateDeployment(ctx, store.CreateDeploymentParams{
		SiteID: push.SiteID, CommitSha: sql.NullString{String: push.Commit, Valid: true}, TriggerType: push.Trigger, CreatedAt: now,
	})
	if err != nil {
		return Ignored, fmt.Errorf("create deployment: %w", err)
	}
	var deploymentID uint64 = uint64(inserted) // #nosec G115 -- AUTO_INCREMENT ids are positive
	_, err = queries.QueueDeploymentJob(ctx, store.QueueDeploymentJobParams{
		SiteID: push.SiteID, Action: store.JobsActionDeploy, DeploymentID: &deploymentID, CreatedAt: now,
	})
	if err != nil {
		return Ignored, fmt.Errorf("queue job: %w", err)
	}
	err = tx.Commit()
	if err != nil {
		return Ignored, fmt.Errorf("commit: %w", err)
	}
	return Queued, nil
}
