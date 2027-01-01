package executor

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/portproxy"
	"github.com/mrpants16/autohoster/backend/internal/runtime"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/sitedata"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// Pipeline limits.
const (
	maxLogLines      int   = 20_000 // per deployment; the rest is dropped with a note
	maxLogLineBytes  int   = 4096
	keepImages       int32 = 3 // newest images kept per site, for rollback
	defaultDataMount       = "/data"
)

// Pipeline runs the site jobs (PLANNING.md §5): deploy, rebuild, check,
// start, stop, restart and rollback.
type Pipeline struct {
	DB            *sql.DB
	Docker        *runtime.Docker
	Routes        portproxy.Routes // the port proxy's routes
	Sites         *sitefs.Root
	Data          *sitedata.Store
	Git           gitops.Runner // CAFile and Timeout; Logs and Key are set per site
	Box           *secrets.Box  // opens the sites' deploy keys and variables
	Logger        *slog.Logger
	Now           func() time.Time
	BuildTimeout  time.Duration // git + build
	HealthTimeout time.Duration
	MaxAttempts   uint32 // the executor's; the last attempt marks the deployment failed
}

// HealthHostFor returns the address to health-check sites published on
// bindAddr: loopback for "every interface", else the address itself.
func HealthHostFor(bindAddr netip.Addr) string {
	switch {
	case bindAddr == netip.IPv4Unspecified():
		return "127.0.0.1"
	case bindAddr == netip.IPv6Unspecified():
		return "::1"
	}
	return bindAddr.String()
}

// Handlers returns the job handlers.
func (p *Pipeline) Handlers() map[store.JobsAction]Handler {
	return map[store.JobsAction]Handler{
		store.JobsActionDeploy:   func(ctx context.Context, job Job) error { return p.deploy(ctx, job, true) },
		store.JobsActionRebuild:  func(ctx context.Context, job Job) error { return p.deploy(ctx, job, false) },
		store.JobsActionCheck:    p.check,
		store.JobsActionStart:    func(ctx context.Context, job Job) error { return p.startOrRestart(ctx, job, false) },
		store.JobsActionRestart:  func(ctx context.Context, job Job) error { return p.startOrRestart(ctx, job, true) },
		store.JobsActionStop:     p.stop,
		store.JobsActionRollback: p.rollback,
		store.JobsActionRemove:   p.remove,
	}
}

func (p *Pipeline) queries() *store.Queries { return store.New(p.DB) }

func (p *Pipeline) now() time.Time { return p.Now().UTC() }

// site is a loaded site with its parsed settings.
type site struct {
	row    store.GetSiteForExecutorRow
	config sitetypes.Config
	run    sitetypes.RunSpec
}

// loadSite loads a site that can run. Problems with the site itself are
// permanent: retrying won't change them.
func (p *Pipeline) loadSite(ctx context.Context, siteID uint64) (site, error) {
	var row store.GetSiteForExecutorRow
	var err error
	row, err = p.queries().GetSiteForExecutor(ctx, siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return site{}, Permanent(errors.New("the site no longer exists"))
	}
	if err != nil {
		return site{}, err
	}
	if row.ArchivedAt.Valid || row.OwnerID == nil {
		return site{}, Permanent(errors.New("the site is archived"))
	}
	if row.HostPort == nil {
		return site{}, Permanent(errors.New("the site has no port"))
	}
	var siteType sitetypes.Type = sitetypes.Type(row.SiteType)
	var config sitetypes.Config
	config, err = sitetypes.Parse(siteType, row.TypeConfig)
	if err != nil {
		return site{}, Permanent(err)
	}
	var run sitetypes.RunSpec
	run, err = sitetypes.Run(siteType, config)
	if err != nil {
		return site{}, Permanent(err)
	}
	return site{row: row, config: config, run: run}, nil
}

// gitRunner returns the git runner with the site's deploy key, if it has one.
func (p *Pipeline) gitRunner(s site) (gitops.Runner, error) {
	var key []byte
	var err error
	key, err = sitesecrets.OpenDeployKey(p.Box, s.row.ID, s.row.DeployKey)
	if err != nil {
		return gitops.Runner{}, Permanent(err)
	}
	return p.Git.WithKey(key), nil
}

// limits reads the admin's limits; nil when none are saved (.env applies).
func (p *Pipeline) limits(ctx context.Context) (*runtime.Limits, error) {
	var saved store.GetLimitSettingsRow
	var err error
	saved, err = p.queries().GetLimitSettings(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &runtime.Limits{
		MemoryBytes: int64(saved.MemoryMib) << 20, NanoCPUs: int64(saved.CpuMilli) * 1_000_000, Pids: int64(saved.Pids),
	}, nil
}

// runtimeSite is the docker adapter's view of a site.
func (p *Pipeline) runtimeSite(ctx context.Context, s site) (runtime.Site, error) {
	var env sitesecrets.Env
	var limits *runtime.Limits
	var dataPath string
	var err error
	dataPath, err = p.Data.Ensure(s.row.ID)
	if err != nil {
		return runtime.Site{}, Permanent(fmt.Errorf("data folder: %w", err))
	}
	var mount string = path.Clean(s.row.DataMountPath)
	if !path.IsAbs(mount) || mount == "/" {
		mount = defaultDataMount
	}
	env, err = sitesecrets.OpenEnv(p.Box, s.row.ID, s.row.EnvVars)
	if err != nil {
		return runtime.Site{}, Permanent(err)
	}
	limits, err = p.limits(ctx)
	if err != nil {
		return runtime.Site{}, err
	}
	return runtime.Site{
		ID: s.row.ID, HostPort: *s.row.HostPort, Run: s.run, DataPath: dataPath, DataMount: mount,
		Env: env.List(), EnvLabel: sitesecrets.EnvFingerprint(s.row.EnvVars), Limits: limits,
	}, nil
}

// healthy returns the health check of a site's container: it asks the
// container itself, not the site's port, which may still be the old one's.
func (p *Pipeline) healthy(s site, logs *logSink) func(context.Context, netip.AddrPort, string) error {
	return func(ctx context.Context, addr netip.AddrPort, containerID string) error {
		if logs != nil {
			logs.system("waiting for the new container to answer on %s (up to %s)", s.row.HealthCheckPath, p.HealthTimeout)
		}
		return runtime.HealthCheck(ctx, addr.Addr().String(), addr.Port(), s.row.HealthCheckPath, p.HealthTimeout,
			func(ctx context.Context) (bool, error) {
				var state dockerapi.ContainerState
				var err error
				state, err = p.Docker.Client().InspectContainer(ctx, containerID)
				if err != nil {
					return false, err
				}
				return state.Running || state.Restarting, nil
			})
	}
}

// deploy runs one deployment: fetch (when fetch is set and the site has a
// repository), build, replace the container, health check, record.
func (p *Pipeline) deploy(ctx context.Context, job Job, fetch bool) (err error) {
	var s site
	s, err = p.loadSite(ctx, job.SiteID)
	if err != nil {
		return err
	}
	var deploymentID uint64
	if job.DeploymentID != nil {
		deploymentID = *job.DeploymentID
	} else {
		var trigger store.DeploymentsTriggerType = store.DeploymentsTriggerTypeManual
		if !fetch {
			trigger = store.DeploymentsTriggerTypeRebuild
		}
		deploymentID, err = p.createDeployment(ctx, s.row.ID, trigger)
		if err != nil {
			return err
		}
		job.DeploymentID = &deploymentID
	}
	return p.runDeployment(ctx, job, s, deploymentID, p.fromSource(s, deploymentID, fetch))
}

// rollback runs the image of an earlier deployment again. The deployment
// of this job was created with that image and its commit.
func (p *Pipeline) rollback(ctx context.Context, job Job) error {
	if job.DeploymentID == nil {
		return Permanent(errors.New("a rollback needs a deployment"))
	}
	var s site
	var err error
	s, err = p.loadSite(ctx, job.SiteID)
	if err != nil {
		return err
	}
	var deployment store.Deployment
	deployment, err = p.queries().GetDeployment(ctx, *job.DeploymentID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (deployment.SiteID != s.row.ID || !deployment.ArtifactRef.Valid) {
		return Permanent(errors.New("the deployment to roll back to no longer exists"))
	}
	if err != nil {
		return err
	}
	return p.runDeployment(ctx, job, s, deployment.ID, func(ctx context.Context, logs *logSink) (prepared, error) {
		logs.system("rolling back to %s", deployment.ArtifactRef.String)
		var exists bool
		var imageErr error
		exists, imageErr = p.Docker.ImageExists(ctx, deployment.ArtifactRef.String)
		if imageErr != nil {
			return prepared{}, imageErr
		}
		if !exists {
			return prepared{}, Permanent(errors.New("the image of that deployment is no longer on this server"))
		}
		// The commit that runs now counts as tried, or the poller would
		// deploy it again within minutes.
		imageErr = p.queries().KeepDeployedAsSeen(ctx, s.row.ID)
		return prepared{image: deployment.ArtifactRef.String, commitSHA: deployment.CommitSha.String}, imageErr
	})
}

// createDeployment inserts a queued deployment.
func (p *Pipeline) createDeployment(ctx context.Context, siteID uint64, trigger store.DeploymentsTriggerType) (uint64, error) {
	var id int64
	var err error
	id, err = p.queries().CreateDeployment(ctx, store.CreateDeploymentParams{SiteID: siteID, TriggerType: trigger, CreatedAt: p.now()})
	if err != nil {
		return 0, err
	}
	return uint64(id), nil // #nosec G115 -- AUTO_INCREMENT ids are positive
}

// prepared is an image ready to run.
type prepared struct {
	image     string
	commitSHA string // "" without a repository
}

// runDeployment is a deployment after its row exists: get the image with
// prepare, switch to it, record.
func (p *Pipeline) runDeployment(ctx context.Context, job Job, s site, deploymentID uint64, prepare func(context.Context, *logSink) (prepared, error)) (err error) {
	var queries *store.Queries = p.queries()
	var logs *logSink = newLogSink(queries, deploymentID, p.now)
	defer logs.close()
	if job.Attempt > 1 {
		logs.system("attempt %d", job.Attempt)
	}
	// Finish the deployment and the site status, whatever happens below.
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("internal error: %v", recovered)
		}
		var done context.Context
		var cancel context.CancelFunc
		done, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err == nil {
			return
		}
		var final bool = IsPermanent(err) || job.Attempt >= p.MaxAttempts || ctx.Err() != nil
		if !final {
			logs.system("failed: %s (will retry)", err)
			_ = queries.SetDeploymentStatus(done, store.SetDeploymentStatusParams{Status: store.DeploymentsStatusQueued, ID: deploymentID})
			return
		}
		logs.system("failed: %s", err)
		_ = queries.FinishDeployment(done, store.FinishDeploymentParams{
			Status: store.DeploymentsStatusFailed, Error: sql.NullString{String: errorText(err), Valid: true},
			Now: sql.NullTime{Time: p.now(), Valid: true}, ID: deploymentID,
		})
		p.settleStatus(done, s.row.ID)
	}()
	var nullNow sql.NullTime = sql.NullTime{Time: p.now(), Valid: true}
	err = queries.SetDeploymentStatus(ctx, store.SetDeploymentStatusParams{Status: store.DeploymentsStatusBuilding, StartedAt: nullNow, ID: deploymentID})
	if err != nil {
		return err
	}
	_, _ = queries.FailUnfinishedDeployments(ctx, store.FailUnfinishedDeploymentsParams{
		Error: sql.NullString{String: "replaced by a newer deployment", Valid: true}, Now: nullNow, SiteID: s.row.ID, BeforeID: deploymentID,
	})
	err = queries.SetSiteStatus(ctx, store.SetSiteStatusParams{Status: store.SitesStatusDeploying, Now: p.now(), ID: s.row.ID})
	if err != nil {
		return err
	}

	// Without the port proxy the new container could never take over: say
	// so before building.
	err = p.Routes.Ready(ctx)
	if err != nil {
		return err
	}
	var ready prepared
	ready, err = prepare(ctx, logs)
	if err != nil {
		return err
	}
	err = queries.SetDeploymentStatus(ctx, store.SetDeploymentStatusParams{Status: store.DeploymentsStatusStarting, ID: deploymentID})
	if err != nil {
		return err
	}

	var target runtime.Site
	target, err = p.runtimeSite(ctx, s)
	if err != nil {
		return err
	}
	logs.system("starting the new container next to the current one")
	var containerID string
	containerID, err = p.Docker.Replace(ctx, target, ready.image, p.Routes, p.healthy(s, logs))
	if errors.Is(err, runtime.ErrRoute) {
		return err // the port proxy's problem, not the site's: retry
	}
	if err != nil {
		return Permanent(err)
	}
	logs.system("healthy; port %d now goes to the new container", target.HostPort)
	var now time.Time = p.now()
	err = queries.FinishDeployment(ctx, store.FinishDeploymentParams{Status: store.DeploymentsStatusHealthy, Now: sql.NullTime{Time: now, Valid: true}, ID: deploymentID})
	if err != nil {
		return err
	}
	err = queries.SetSiteDeployed(ctx, store.SetSiteDeployedParams{DeployedSha: sql.NullString{String: ready.commitSHA, Valid: ready.commitSHA != ""}, Now: sql.NullTime{Time: now, Valid: true}, ID: s.row.ID})
	if err != nil {
		return err
	}
	err = queries.SetSiteRunning(ctx, store.SetSiteRunningParams{
		ContainerID: sql.NullString{String: containerID, Valid: true}, StartedAt: sql.NullTime{Time: now, Valid: true}, Now: now, ID: s.row.ID,
	})
	if err != nil {
		return err
	}
	err = p.pruneImages(ctx, s.row.ID)
	if err != nil {
		p.Logger.Warn("removing old images failed", "site", s.row.ID, "err", err)
	}
	return nil
}

// pruneImages keeps the images of the newest healthy deployments and takes
// the others away from their deployments too, so the page only offers a
// rollback that works.
func (p *Pipeline) pruneImages(ctx context.Context, siteID uint64) error {
	var queries *store.Queries = p.queries()
	var kept []sql.NullString
	var err error
	kept, err = queries.NewestArtifacts(ctx, store.NewestArtifactsParams{SiteID: siteID, Limit: keepImages})
	if err != nil || len(kept) == 0 {
		return err
	}
	err = queries.ClearOldArtifacts(ctx, store.ClearOldArtifactsParams{SiteID: siteID, Kept: kept})
	if err != nil {
		return err
	}
	var tags []string
	for _, tag := range kept {
		tags = append(tags, tag.String)
	}
	var state dockerapi.ContainerState
	state, err = p.Docker.State(ctx, siteID)
	if err != nil {
		return err
	}
	return p.Docker.PruneImages(ctx, siteID, tags, state.Image)
}

// fromSource returns the prepare step that builds the site's folder, after
// updating it from the repository if it has one.
func (p *Pipeline) fromSource(s site, deploymentID uint64, fetch bool) func(context.Context, *logSink) (prepared, error) {
	return func(ctx context.Context, logs *logSink) (prepared, error) {
		return p.build(ctx, s, deploymentID, fetch, logs)
	}
}

// build updates the site folder and builds its image.
func (p *Pipeline) build(ctx context.Context, s site, deploymentID uint64, fetch bool, logs *logSink) (prepared, error) {
	var queries *store.Queries = p.queries()
	var err error
	var buildCtx context.Context
	var cancelBuild context.CancelFunc
	buildCtx, cancelBuild = context.WithTimeout(ctx, p.BuildTimeout)
	defer cancelBuild()

	var dir *sitefs.SiteDir
	dir, err = p.Sites.OpenSite(s.row.FolderName)
	if errors.Is(err, sitefs.ErrNotMounted) {
		return prepared{}, err // the NAS may come back: retry
	}
	if err != nil {
		return prepared{}, Permanent(fmt.Errorf("site folder: %w", err))
	}
	defer func() { _ = dir.Close() }()

	var commitSHA string
	if s.row.RepoUrl.Valid {
		var commit gitops.Commit
		commit, err = p.checkout(buildCtx, s, dir, fetch, logs)
		if err != nil {
			return prepared{}, err
		}
		commitSHA = commit.SHA
		err = queries.SetDeploymentCommit(ctx, store.SetDeploymentCommitParams{
			CommitSha: sql.NullString{String: commit.SHA, Valid: true}, CommitMsg: sql.NullString{String: commit.Subject, Valid: commit.Subject != ""}, ID: deploymentID,
		})
		if err != nil {
			return prepared{}, err
		}
		err = queries.SetSiteSeen(ctx, store.SetSiteSeenParams{SeenSha: sql.NullString{String: commit.SHA, Valid: true}, ID: s.row.ID})
		if err != nil {
			return prepared{}, err
		}
		logs.system("commit %s %s", shortSHA(commit.SHA), commit.Subject)
	} else {
		logs.system("no repository: building the folder as it is")
	}

	var siteType sitetypes.Type = sitetypes.Type(s.row.SiteType)
	var plan sitetypes.BuildPlan
	plan, err = sitetypes.Plan(siteType, s.config)
	if err != nil {
		return prepared{}, Permanent(err)
	}
	err = checkInputs(dir, siteType, s.config)
	if err != nil {
		return prepared{}, Permanent(err)
	}
	var tag string = runtime.ImageTag(s.row.ID, commitSHA, deploymentID, p.now())
	logs.system("building %s", tag)
	_, err = p.Docker.Build(buildCtx, s.row.ID, tag, plan.Dockerfile, func(w io.Writer) error {
		return runtime.WriteContext(buildCtx, dir, plan, w, logs.systemWriter())
	}, logs)
	if err != nil {
		var buildErr *dockerapi.BuildError
		if errors.As(err, &buildErr) || errors.Is(err, runtime.ErrContextTooLarge) {
			return prepared{}, Permanent(err)
		}
		if buildCtx.Err() == context.DeadlineExceeded {
			return prepared{}, Permanent(fmt.Errorf("the build took longer than %s", p.BuildTimeout))
		}
		return prepared{}, err
	}
	err = queries.SetDeploymentArtifact(ctx, store.SetDeploymentArtifactParams{ArtifactRef: sql.NullString{String: tag, Valid: true}, ID: deploymentID})
	if err != nil {
		return prepared{}, err
	}
	return prepared{image: tag, commitSHA: commitSHA}, nil
}

// checkout clones the repository into an empty site folder, or updates it.
func (p *Pipeline) checkout(ctx context.Context, s site, dir *sitefs.SiteDir, fetch bool, logs *logSink) (gitops.Commit, error) {
	var runner gitops.Runner
	var err error
	runner, err = p.gitRunner(s)
	if err != nil {
		return gitops.Commit{}, err
	}
	runner.Logs = logs
	var sitePath string
	sitePath, err = p.Sites.SitePath(s.row.FolderName)
	if err != nil {
		return gitops.Commit{}, Permanent(err)
	}
	var info fs.FileInfo
	info, err = dir.Lstat(".git")
	var commit gitops.Commit
	switch {
	case errors.Is(err, fs.ErrNotExist):
		var entries []sitefs.Entry
		entries, err = dir.List(ctx, 1)
		if err != nil {
			return gitops.Commit{}, err
		}
		if len(entries) > 0 {
			return gitops.Commit{}, Permanent(errors.New("the site folder has files but is not a git checkout; empty it or remove the repository from the site"))
		}
		logs.system("cloning %s (branch %s)", s.row.RepoUrl.String, s.row.Branch.String)
		commit, err = runner.Clone(ctx, sitePath, s.row.RepoUrl.String, s.row.Branch.String)
	case err != nil:
		return gitops.Commit{}, err
	case !info.IsDir():
		return gitops.Commit{}, Permanent(errors.New(".git in the site folder is not a folder"))
	case fetch:
		logs.system("fetching %s (branch %s)", s.row.RepoUrl.String, s.row.Branch.String)
		commit, err = runner.Update(ctx, sitePath, s.row.RepoUrl.String, s.row.Branch.String)
	default:
		commit, err = runner.Head(ctx, sitePath)
	}
	if gitops.IsSetupError(err) {
		return gitops.Commit{}, Permanent(err)
	}
	return commit, err
}

// checkInputs gives a clear error for missing files before a build fails
// with Docker's message.
func checkInputs(dir *sitefs.SiteDir, siteType sitetypes.Type, config sitetypes.Config) error {
	var required []string
	switch siteType {
	case sitetypes.PythonGunicorn, sitetypes.PythonUvicorn:
		required = []string{config.RequirementsFile}
	case sitetypes.NodeJS:
		required = []string{"package.json"}
	case sitetypes.CustomDockerfile:
		required = []string{config.DockerfilePath}
	case sitetypes.PHP:
		if config.ComposerInstall {
			required = []string{"composer.json"}
		}
	}
	if siteType == sitetypes.PHP || siteType == sitetypes.Static {
		if config.WebRoot != "." && config.BuildCommand == "" {
			var info fs.FileInfo
			var err error
			info, err = dir.Lstat(config.WebRoot)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("the web root folder %s does not exist in the site folder", config.WebRoot)
			}
		}
	}
	for _, name := range required {
		var info fs.FileInfo
		var err error
		info, err = dir.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s is missing in the site folder", name)
		}
	}
	return nil
}

// settleStatus sets the site's status from its container after a failure.
func (p *Pipeline) settleStatus(ctx context.Context, siteID uint64) {
	var status store.SitesStatus = store.SitesStatusDown
	var state dockerapi.ContainerState
	var err error
	state, err = p.Docker.State(ctx, siteID)
	if err == nil && state.Running {
		status = store.SitesStatusUp
	}
	_ = p.queries().SetSiteStatus(ctx, store.SetSiteStatusParams{Status: status, Now: p.now(), ID: siteID})
}

// check deploys if the branch moved (the "Check for update" button).
func (p *Pipeline) check(ctx context.Context, job Job) error {
	var s site
	var err error
	s, err = p.loadSite(ctx, job.SiteID)
	if err != nil {
		return err
	}
	if !s.row.RepoUrl.Valid {
		return Permanent(errors.New("the site has no repository; use Rebuild"))
	}
	var runner gitops.Runner
	runner, err = p.gitRunner(s)
	if err != nil {
		return err
	}
	var remote string
	remote, err = runner.RemoteHead(ctx, s.row.RepoUrl.String, s.row.Branch.String)
	if gitops.IsSetupError(err) {
		return Permanent(err)
	}
	if err != nil {
		return err
	}
	if s.row.DeployedSha.Valid && s.row.DeployedSha.String == remote {
		p.Logger.Info("site is up to date", "site", s.row.ID, "commit", shortSHA(remote))
		return nil
	}
	var deploymentID uint64
	deploymentID, err = p.createDeployment(ctx, s.row.ID, store.DeploymentsTriggerTypeManual)
	if err != nil {
		return err
	}
	job.DeploymentID = &deploymentID
	return p.runDeployment(ctx, job, s, deploymentID, p.fromSource(s, deploymentID, true))
}

// startOrRestart starts (or restarts) the site's container and sends the
// site's port to it. A container with old limits or variables, or none at
// all, is replaced from the same (or the last healthy) image.
func (p *Pipeline) startOrRestart(ctx context.Context, job Job, restart bool) error {
	var s site
	var err error
	s, err = p.loadSite(ctx, job.SiteID)
	if err != nil {
		return err
	}
	var target runtime.Site
	target, err = p.runtimeSite(ctx, s)
	if err != nil {
		return err
	}
	err = p.Routes.Ready(ctx)
	if err == nil {
		err = p.Docker.Recover(ctx, s.row.ID, p.Routes)
	}
	if err != nil {
		return err
	}
	var queries *store.Queries = p.queries()
	var state dockerapi.ContainerState
	state, err = p.Docker.State(ctx, s.row.ID)
	var containerID string
	switch {
	case err == nil && p.Docker.UpToDate(state, target):
		containerID = state.ID
		if restart {
			err = p.Docker.Restart(ctx, s.row.ID)
		} else {
			err = p.Docker.Start(ctx, s.row.ID)
		}
		if err == nil {
			var addr netip.AddrPort
			addr, _ = runtime.ContainerAddr(s.row.ID, state)
			err = p.healthy(s, nil)(ctx, addr, state.ID)
			if err == nil {
				err = p.Routes.Switch(ctx, s.row.ID, target.HostPort, addr.String())
			}
		}
	case err == nil || errors.Is(err, dockerapi.ErrNotFound):
		var image string = state.Image
		if image == "" {
			var artifact sql.NullString
			artifact, err = queries.LatestHealthyArtifact(ctx, s.row.ID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !artifact.Valid {
				return Permanent(errors.New("the site has not been deployed yet; deploy or rebuild it first"))
			}
			if err != nil {
				return err
			}
			image = artifact.String
		}
		containerID, err = p.Docker.Replace(ctx, target, image, p.Routes, p.healthy(s, nil))
	}
	if err != nil {
		var settle context.Context
		var cancel context.CancelFunc
		settle, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		p.settleStatus(settle, s.row.ID)
		if errors.Is(err, dockerapi.ErrNotFound) && strings.Contains(strings.ToLower(err.Error()), "no such image") {
			// After a restore from backup (images aren't backed up) or a
			// manual docker image prune.
			return Permanent(errors.New("the site's image isn't on this server (restored from a backup, or removed); deploy or rebuild the site"))
		}
		var apiErr *dockerapi.APIError
		if errors.Is(err, runtime.ErrRoute) {
			return err
		}
		if errors.As(err, &apiErr) || strings.Contains(err.Error(), "health check") || strings.Contains(err.Error(), "stopped right after") {
			return Permanent(err)
		}
		return err
	}
	var now time.Time = p.now()
	return queries.SetSiteRunning(ctx, store.SetSiteRunningParams{
		ContainerID: sql.NullString{String: containerID, Valid: true}, StartedAt: sql.NullTime{Time: now, Valid: true}, Now: now, ID: s.row.ID,
	})
}

// stop closes the site's port and stops its container.
func (p *Pipeline) stop(ctx context.Context, job Job) error {
	var row store.GetSiteForExecutorRow
	var err error
	row, err = p.queries().GetSiteForExecutor(ctx, job.SiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return Permanent(errors.New("the site no longer exists"))
	}
	if err != nil {
		return err
	}
	err = p.Docker.Recover(ctx, row.ID, p.Routes)
	if err != nil {
		return err
	}
	err = p.Routes.Remove(ctx, row.ID)
	if err != nil {
		return err
	}
	err = p.Docker.Stop(ctx, row.ID)
	if err != nil {
		return err
	}
	return p.queries().SetSiteStopped(ctx, store.SetSiteStoppedParams{Now: p.now(), ID: row.ID})
}

// remove takes away an archived site's container, network and images. The
// site's files and data folder stay (PLANNING.md §11), so it can be built
// again if an admin restores it. A site that isn't archived is never
// touched.
func (p *Pipeline) remove(ctx context.Context, job Job) error {
	var err error
	_, err = p.queries().GetArchivedSite(ctx, job.SiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return Permanent(errors.New("the site is not archived"))
	}
	if err != nil {
		return err
	}
	err = p.Routes.Remove(ctx, job.SiteID)
	if err != nil {
		return err
	}
	err = p.Docker.Remove(ctx, job.SiteID)
	if err != nil {
		return err
	}
	return p.Docker.PruneImages(ctx, job.SiteID, nil, "")
}

// shortSHA is the first 12 characters of a commit id.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// logSink writes build output to deploy_logs, line by line.
type logSink struct {
	mutex        sync.Mutex
	queries      *store.Queries
	deploymentID uint64
	now          func() time.Time
	partial      bytes.Buffer
	lines        int
	full         bool
}

func newLogSink(queries *store.Queries, deploymentID uint64, now func() time.Time) *logSink {
	return &logSink{queries: queries, deploymentID: deploymentID, now: now}
}

// Write takes build output (stdout stream).
func (l *logSink) Write(data []byte) (int, error) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.partial.Write(data)
	for {
		var line []byte
		var rest []byte
		var found bool
		line, rest, found = bytes.Cut(l.partial.Bytes(), []byte("\n"))
		if !found {
			break
		}
		l.add(store.DeployLogsStreamStdout, string(line))
		var remaining []byte = append([]byte(nil), rest...)
		l.partial.Reset()
		l.partial.Write(remaining)
	}
	return len(data), nil
}

// system writes an AutoHoster line.
func (l *logSink) system(format string, args ...any) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.add(store.DeployLogsStreamSystem, fmt.Sprintf(format, args...))
}

// systemWriter turns writes into system lines.
func (l *logSink) systemWriter() io.Writer {
	return systemLines{sink: l}
}

type systemLines struct{ sink *logSink }

func (s systemLines) Write(data []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		s.sink.system("%s", line)
	}
	return len(data), nil
}

// close writes a partial last line.
func (l *logSink) close() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.partial.Len() > 0 {
		l.add(store.DeployLogsStreamStdout, l.partial.String())
		l.partial.Reset()
	}
}

// add stores one line (the caller holds the mutex).
func (l *logSink) add(stream store.DeployLogsStream, line string) {
	line = strings.TrimRight(line, "\r ")
	if line == "" || l.full {
		return
	}
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "�")
	}
	if len(line) > maxLogLineBytes {
		line = truncateUTF8(line, maxLogLineBytes) + " …"
	}
	l.lines++
	if l.lines > maxLogLines {
		l.full = true
		stream = store.DeployLogsStreamSystem
		line = fmt.Sprintf("log cut after %d lines", maxLogLines)
	}
	// A log line that can't be stored must not fail the deployment.
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = l.queries.AddDeployLog(ctx, store.AddDeployLogParams{DeploymentID: l.deploymentID, Stream: stream, Line: line, CreatedAt: l.now()})
}

// truncateUTF8 cuts s to at most n bytes on a rune boundary.
func truncateUTF8(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
