package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// Labels on everything AutoHoster creates in Docker.
const (
	LabelManaged = "autohoster.managed"
	LabelSite    = "autohoster.site"
	LabelPort    = "autohoster.port"
	LabelLimits  = "autohoster.limits"
	LabelEnv     = "autohoster.env" // changes when the site's variables do; says nothing about them
)

// Limits are the admin's per-site resource limits (PLANNING.md §9.10).
type Limits struct {
	MemoryBytes      int64
	NanoCPUs         int64
	Pids             int64
	BuildMemoryBytes int64
	BindAddr         netip.Addr // where site ports are published
}

// fingerprint changes when the limits change, so containers are recreated.
func (l Limits) fingerprint() string {
	// n2: the container is on its ahs-<id> network; containers from before
	// (on site-<id>-net) are recreated at their next start.
	return fmt.Sprintf("m%d-c%d-p%d-n2", l.MemoryBytes, l.NanoCPUs, l.Pids)
}

// Site is what the docker adapter needs to run a site.
type Site struct {
	ID        uint64
	HostPort  uint16
	Run       sitetypes.RunSpec
	DataPath  string   // host folder mounted at DataMount
	DataMount string   // usually /data
	Env       []string // the owner's variables, NAME=value
	EnvLabel  string   // changes when Env does ("" = none)
	// Limits are the admin's limits; nil = the adapter's own (.env).
	Limits *Limits
}

// ContainerName is the site's container.
func ContainerName(siteID uint64) string { return "site-" + strconv.FormatUint(siteID, 10) }

// previousName holds the old container during a deploy.
func previousName(siteID uint64) string { return ContainerName(siteID) + "-previous" }

// NetworkName is the site's own network. Its bridge interface has the same
// name, so the host firewall can match every site's traffic with "ahs-*"
// (AutoHoster site). Interface names have at most 15 characters, which
// leaves 11 digits for the id.
func NetworkName(siteID uint64) string { return "ahs-" + strconv.FormatUint(siteID, 10) }

// legacyNetworkName is the site network of AutoHoster before Step 15; it is
// removed once the site runs on its new network.
func legacyNetworkName(siteID uint64) string { return ContainerName(siteID) + "-net" }

// Build network: the network of image builds' RUN steps. Its bridge is
// also "ahs-…", so builds get the same firewall rules as sites (internet
// yes, your LAN, NAS, MySQL and the dashboard no).
const (
	BuildNetwork string = "autohoster-build"
	BuildBridge  string = "ahs-build"
)

// ImageRepo is the image name of a site; tags are the commit or a time.
func ImageRepo(siteID uint64) string { return ContainerName(siteID) }

// ImageTag returns site-{id}:{sha12} for a commit or
// site-{id}:local-<UTC time> for a site without repository.
func ImageTag(siteID uint64, commitSHA string, now time.Time) string {
	if commitSHA != "" {
		if len(commitSHA) > 12 {
			commitSHA = commitSHA[:12]
		}
		return ImageRepo(siteID) + ":" + commitSHA
	}
	return ImageRepo(siteID) + ":local-" + now.UTC().Format("20060102-150405")
}

// siteLabels are the labels of a site's Docker objects.
func siteLabels(siteID uint64) map[string]string {
	return map[string]string{LabelManaged: "true", LabelSite: strconv.FormatUint(siteID, 10)}
}

// Docker runs sites as containers.
type Docker struct {
	client *dockerapi.Client
	limits Limits
}

// NewDocker returns the adapter.
func NewDocker(client *dockerapi.Client, limits Limits) *Docker {
	return &Docker{client: client, limits: limits}
}

// Client returns the Docker client (for the version check at start).
func (d *Docker) Client() *dockerapi.Client {
	return d.client
}

// Build builds an image from a build context produced by writeContext.
func (d *Docker) Build(ctx context.Context, siteID uint64, tag string, dockerfile string, writeContext func(io.Writer) error, logs io.Writer) (string, error) {
	var reader *io.PipeReader
	var writer *io.PipeWriter
	reader, writer = io.Pipe()
	go func() {
		writer.CloseWithError(writeContext(writer))
	}()
	defer func() { _ = reader.Close() }()
	var err error = d.client.EnsureNetwork(ctx, BuildNetwork, BuildBridge, map[string]string{LabelManaged: "true"})
	if err != nil {
		return "", fmt.Errorf("create the build network: %w", err)
	}
	return d.client.Build(ctx, reader, dockerapi.BuildOptions{
		Tag:        tag,
		Dockerfile: dockerfile,
		Labels:     siteLabels(siteID),
		Memory:     d.limits.BuildMemoryBytes,
		Network:    BuildNetwork,
	}, logs)
}

// limitsOf returns a site's limits. Only memory, CPU and processes can
// differ from the adapter's.
func (d *Docker) limitsOf(site Site) Limits {
	var limits Limits = d.limits
	if site.Limits != nil {
		limits.MemoryBytes = site.Limits.MemoryBytes
		limits.NanoCPUs = site.Limits.NanoCPUs
		limits.Pids = site.Limits.Pids
	}
	return limits
}

// containerConfig is the isolated container of a site (PLANNING.md §9.6).
func (d *Docker) containerConfig(site Site, image string) dockerapi.ContainerConfig {
	var containerPort string = strconv.Itoa(int(site.Run.ContainerPort)) + "/tcp"
	var labels map[string]string = siteLabels(site.ID)
	labels[LabelPort] = strconv.Itoa(int(site.HostPort))
	var limits Limits = d.limitsOf(site)
	labels[LabelLimits] = limits.fingerprint()
	if site.EnvLabel != "" {
		labels[LabelEnv] = site.EnvLabel
	}
	var mounts []dockerapi.Mount
	if site.DataPath != "" {
		mounts = append(mounts, dockerapi.Mount{Type: "bind", Source: site.DataPath, Target: site.DataMount})
	}
	return dockerapi.ContainerConfig{
		Image:        image,
		Env:          site.Env,
		Labels:       labels,
		ExposedPorts: map[string]struct{}{containerPort: {}},
		HostConfig: dockerapi.HostConfig{
			PortBindings: map[string][]dockerapi.PortBinding{
				containerPort: {{HostIP: d.limits.BindAddr.String(), HostPort: strconv.Itoa(int(site.HostPort))}},
			},
			Mounts:         mounts,
			NetworkMode:    NetworkName(site.ID),
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: site.Run.ReadOnlyRoot,
			Tmpfs:          site.Run.Tmpfs,
			Memory:         limits.MemoryBytes,
			MemorySwap:     limits.MemoryBytes, // no swap on top
			NanoCPUs:       limits.NanoCPUs,
			PidsLimit:      limits.Pids,
			RestartPolicy:  dockerapi.RestartPolicy{Name: "unless-stopped"},
			LogConfig:      dockerapi.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			Init:           true,
		},
	}
}

// Replace runs image as the site's container. The old container is kept
// (stopped, renamed) until the new one passes its health check; if it
// doesn't, the old one is put back. Phase 1 has a short downtime while
// they swap; Phase 3 adds blue-green through the port proxy.
func (d *Docker) Replace(ctx context.Context, site Site, image string, healthy func(context.Context) error) (string, error) {
	var err error = d.client.EnsureNetwork(ctx, NetworkName(site.ID), NetworkName(site.ID), siteLabels(site.ID))
	if err != nil {
		return "", fmt.Errorf("create the site's network: %w", err)
	}
	var name string = ContainerName(site.ID)
	var previous string = previousName(site.ID)
	// Leftover from an interrupted deploy.
	err = d.client.RemoveContainer(ctx, previous)
	if err != nil {
		return "", err
	}
	var hadOld bool = false
	var old dockerapi.ContainerState
	old, err = d.client.InspectContainer(ctx, name)
	switch {
	case err == nil:
		hadOld = true
		err = d.client.StopContainer(ctx, name, 20*time.Second)
		if err != nil {
			return "", fmt.Errorf("stop the old container: %w", err)
		}
		err = d.client.RenameContainer(ctx, name, previous)
		if err != nil {
			return "", fmt.Errorf("rename the old container: %w", err)
		}
	case !errors.Is(err, dockerapi.ErrNotFound):
		return "", err
	}
	var restoreOld = func(cause error) error {
		if !hadOld {
			return cause
		}
		var cleanup context.Context
		var cancel context.CancelFunc
		cleanup, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = d.client.RemoveContainer(cleanup, name)
		var restoreErr error = d.client.RenameContainer(cleanup, previous, name)
		if restoreErr == nil && old.Running {
			restoreErr = d.client.StartContainer(cleanup, name)
		}
		if restoreErr != nil {
			return fmt.Errorf("%w (putting the old container back also failed: %w)", cause, restoreErr)
		}
		return fmt.Errorf("%w; the previous version is running again", cause)
	}
	var id string
	id, err = d.client.CreateContainer(ctx, name, d.containerConfig(site, image))
	if err != nil {
		return "", restoreOld(fmt.Errorf("create the container: %w", err))
	}
	err = d.client.StartContainer(ctx, id)
	if err == nil && healthy != nil {
		err = healthy(ctx)
	}
	if err != nil {
		return "", restoreOld(err)
	}
	if hadOld {
		_ = d.client.RemoveContainer(ctx, previous)
	}
	// Gone once no container uses it (a no-op for sites made after Step 15).
	_ = d.client.RemoveNetwork(ctx, legacyNetworkName(site.ID))
	return id, nil
}

// State returns the site's container; dockerapi.ErrNotFound if there is none.
func (d *Docker) State(ctx context.Context, siteID uint64) (dockerapi.ContainerState, error) {
	return d.client.InspectContainer(ctx, ContainerName(siteID))
}

// UpToDate reports whether a container matches the site's port, variables
// and the current limits (otherwise it must be recreated, not just
// restarted).
func (d *Docker) UpToDate(state dockerapi.ContainerState, site Site) bool {
	return state.Labels[LabelPort] == strconv.Itoa(int(site.HostPort)) &&
		state.Labels[LabelLimits] == d.limitsOf(site).fingerprint() && state.Labels[LabelEnv] == site.EnvLabel
}

// Start starts the site's container.
func (d *Docker) Start(ctx context.Context, siteID uint64) error {
	return d.client.StartContainer(ctx, ContainerName(siteID))
}

// Stop stops the site's container (it stays stopped after a reboot).
func (d *Docker) Stop(ctx context.Context, siteID uint64) error {
	var err error = d.client.StopContainer(ctx, ContainerName(siteID), 20*time.Second)
	if errors.Is(err, dockerapi.ErrNotFound) {
		return nil
	}
	return err
}

// Restart restarts the site's container.
func (d *Docker) Restart(ctx context.Context, siteID uint64) error {
	return d.client.RestartContainer(ctx, ContainerName(siteID), 20*time.Second)
}

// Remove deletes the site's container and network (images stay).
func (d *Docker) Remove(ctx context.Context, siteID uint64) error {
	var err error = d.client.RemoveContainer(ctx, ContainerName(siteID))
	if err != nil {
		return err
	}
	err = d.client.RemoveContainer(ctx, previousName(siteID))
	if err != nil {
		return err
	}
	err = d.client.RemoveNetwork(ctx, legacyNetworkName(siteID))
	if err != nil {
		return err
	}
	return d.client.RemoveNetwork(ctx, NetworkName(siteID))
}

// Logs streams the container's output with timestamps: tail lines (or the
// lines after since), then, with follow, new lines until the container
// stops or ctx is canceled.
func (d *Docker) Logs(ctx context.Context, siteID uint64, tail int, since time.Time, follow bool, stdout io.Writer, stderr io.Writer) error {
	return d.client.Logs(ctx, ContainerName(siteID), dockerapi.LogOptions{Follow: follow, Tail: tail, Since: since, Timestamps: true}, stdout, stderr)
}

// Stats returns one resource sample of the site's running container.
func (d *Docker) Stats(ctx context.Context, siteID uint64) (dockerapi.Stats, error) {
	return d.client.Stats(ctx, ContainerName(siteID))
}

// PruneImages keeps the newest keep images of a site (for rollback,
// Phase 3) plus the one in use, and deletes the rest.
func (d *Docker) PruneImages(ctx context.Context, siteID uint64, keep int, inUse string) error {
	var images []dockerapi.ImageInfo
	var err error
	images, err = d.client.ListImages(ctx, siteLabels(siteID))
	if err != nil {
		return err
	}
	sort.Slice(images, func(i, j int) bool { return images[i].Created > images[j].Created })
	for index, image := range images {
		if index < keep || image.ID == inUse {
			continue
		}
		err = d.client.RemoveImage(ctx, image.ID)
		if err != nil && !stillUsed(err) && !errors.Is(err, dockerapi.ErrNotFound) {
			return err
		}
	}
	return nil
}

// stillUsed reports the daemon's refusal to delete an image in use.
func stillUsed(err error) bool {
	var apiErr *dockerapi.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict
}

// HealthCheck asks http://host:port/path until it answers with a status
// below 400, the container stops, or timeout passes.
func HealthCheck(ctx context.Context, host string, port uint16, path string, timeout time.Duration, running func(context.Context) (bool, error)) error {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	var target string = "http://" + netip.AddrPortFrom(netip.MustParseAddr(host), port).String() + path
	var client *http.Client = &http.Client{
		Timeout: 5 * time.Second,
		// The site's own redirects (to https, to a login page) count as an answer.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
	}
	var deadline time.Time = time.Now().Add(timeout)
	var last string
	for {
		var request *http.Request
		var err error
		request, err = http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		request.Header.Set("User-Agent", "AutoHoster health check")
		var response *http.Response
		response, err = client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
			_ = response.Body.Close()
			if response.StatusCode < 400 {
				return nil
			}
			last = "status " + strconv.Itoa(response.StatusCode)
		} else {
			last = "no answer"
		}
		if running != nil {
			var isRunning bool
			isRunning, err = running(ctx)
			if err == nil && !isRunning {
				return errors.New("the container stopped right after starting (see the container log)")
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("health check of %s failed after %s: %s", path, timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
