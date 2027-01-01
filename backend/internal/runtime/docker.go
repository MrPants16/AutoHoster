package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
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
	LabelSlot    = "autohoster.slot" // which of the site's two internal addresses it listens on
	LabelLimits  = "autohoster.limits"
	LabelEnv     = "autohoster.env" // changes when the site's variables do; says nothing about them
)

// Limits are the admin's per-site resource limits (PLANNING.md §9.10).
type Limits struct {
	MemoryBytes      int64
	NanoCPUs         int64
	Pids             int64
	BuildMemoryBytes int64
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

// nextName is the new container while the old one still serves the site.
func nextName(siteID uint64) string { return ContainerName(siteID) + "-next" }

// previousName held the old container during a deploy before Phase 3; one
// may be left from a deploy that was interrupted then.
func previousName(siteID uint64) string { return ContainerName(siteID) + "-previous" }

// Internal addresses. Every site has two addresses of its own on this
// machine's loopback network, one per slot, so a new container can start
// next to the old one. Only the port proxy connects to them. The port is
// below 1024: no ordinary program on the server can take it first.
const (
	internalPort  uint16 = 1000
	internalSlots uint64 = 2
	// maxInternal is how many addresses 127.64.0.0/10 has.
	maxInternal uint64 = 1 << 22
)

// InternalAddr is the address of a site's slot (0 or 1) in 127.64.0.0/10.
func InternalAddr(siteID uint64, slot uint64) (netip.AddrPort, error) {
	var index uint64 = siteID*internalSlots + slot
	if slot >= internalSlots || siteID >= maxInternal/internalSlots {
		return netip.AddrPort{}, fmt.Errorf("site %d has no internal address", siteID)
	}
	var addr netip.Addr = netip.AddrFrom4([4]byte{127, byte(64 + index>>16), byte(index >> 8), byte(index)}) // #nosec G115 -- index < 2^22
	return netip.AddrPortFrom(addr, internalPort), nil
}

// ContainerAddr is the internal address of a site's container; ok is false
// for a container from before the port proxy, which has the site's port
// itself.
func ContainerAddr(siteID uint64, state dockerapi.ContainerState) (netip.AddrPort, bool) {
	var slot uint64
	var err error
	slot, err = strconv.ParseUint(state.Labels[LabelSlot], 10, 8)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var addr netip.AddrPort
	addr, err = InternalAddr(siteID, slot)
	return addr, err == nil
}

// Router is the port proxy's side of a switch (portproxy.Routes).
type Router interface {
	// Current is the site's port and target; "" if it has no route.
	Current(ctx context.Context, siteID uint64) (uint16, string, error)
	// Switch sends the port to target and returns once it does.
	Switch(ctx context.Context, siteID uint64, port uint16, target string) error
	// Drain waits for the requests on the site's earlier target.
	Drain(ctx context.Context, siteID uint64)
	Remove(ctx context.Context, siteID uint64) error
}

// ErrRoute marks a switch that failed in the port proxy, not in the site.
var ErrRoute error = errors.New("the site's port could not be switched")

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

// ImageTag returns site-{id}:{sha12}-{deployment} for a commit or
// site-{id}:local-<UTC time> for a site without repository. Each
// deployment has its own tag, so a rollback gets exactly its image.
func ImageTag(siteID uint64, commitSHA string, deploymentID uint64, now time.Time) string {
	if commitSHA != "" {
		if len(commitSHA) > 12 {
			commitSHA = commitSHA[:12]
		}
		return ImageRepo(siteID) + ":" + commitSHA + "-" + strconv.FormatUint(deploymentID, 10)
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

// containerConfig is the isolated container of a site (PLANNING.md §9.6),
// published on one of its internal addresses only.
func (d *Docker) containerConfig(site Site, image string, slot uint64, addr netip.AddrPort) dockerapi.ContainerConfig {
	var containerPort string = strconv.Itoa(int(site.Run.ContainerPort)) + "/tcp"
	var labels map[string]string = siteLabels(site.ID)
	labels[LabelSlot] = strconv.FormatUint(slot, 10)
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
				containerPort: {{HostIP: addr.Addr().String(), HostPort: strconv.Itoa(int(addr.Port()))}},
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

// Replace runs image as the site's container without a gap (blue-green):
// the new container starts next to the old one, and only when it passes
// its health check does the port proxy switch to it. Requests still
// running on the old one may finish, then it is removed. If anything goes
// wrong before the switch, the old one simply keeps running.
//
// A container from before Phase 3 has the site's port itself, so it is
// stopped a moment before the switch.
func (d *Docker) Replace(ctx context.Context, site Site, image string, router Router, healthy func(ctx context.Context, addr netip.AddrPort, containerID string) error) (string, error) {
	var err error = d.client.EnsureNetwork(ctx, NetworkName(site.ID), NetworkName(site.ID), siteLabels(site.ID))
	if err != nil {
		return "", fmt.Errorf("create the site's network: %w", err)
	}
	err = d.Recover(ctx, site.ID, router)
	if err != nil {
		return "", err
	}
	var old dockerapi.ContainerState
	old, err = d.State(ctx, site.ID)
	var hadOld bool = err == nil
	if err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
		return "", err
	}
	var oldPort uint16
	var oldTarget string
	oldPort, oldTarget, err = router.Current(ctx, site.ID)
	if err != nil {
		return "", fmt.Errorf("read the route: %w", err)
	}
	var oldAddr netip.AddrPort
	var hasSlot bool
	oldAddr, hasSlot = ContainerAddr(site.ID, old)
	var ownsPort bool = hadOld && !hasSlot
	var slot uint64 = 0
	if hasSlot && old.Labels[LabelSlot] == "0" {
		slot = 1
	}
	var addr netip.AddrPort
	addr, err = InternalAddr(site.ID, slot)
	if err != nil {
		return "", err
	}

	var name string = nextName(site.ID)
	// undo takes the new container away and puts things back.
	var undo = func(cause error, switched bool) error {
		var cleanup context.Context
		var cancel context.CancelFunc
		cleanup, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		var restoreErr error
		if switched {
			if oldTarget != "" {
				restoreErr = router.Switch(cleanup, site.ID, oldPort, oldTarget)
			} else {
				restoreErr = router.Remove(cleanup, site.ID)
			}
			if ownsPort && old.Running {
				// The proxy lets go of the port within a moment.
				restoreErr = errors.Join(restoreErr, d.startWithRetry(cleanup, site.ID))
			}
		}
		_ = d.client.RemoveContainer(cleanup, name)
		if restoreErr != nil {
			return fmt.Errorf("%w (going back to the previous version also failed: %w)", cause, restoreErr)
		}
		if hadOld && old.Running {
			return fmt.Errorf("%w; the previous version keeps running", cause)
		}
		return cause
	}
	var id string
	id, err = d.client.CreateContainer(ctx, name, d.containerConfig(site, image, slot, addr))
	if err != nil {
		return "", undo(fmt.Errorf("create the container: %w", err), false)
	}
	err = d.client.StartContainer(ctx, id)
	if err == nil && healthy != nil {
		err = healthy(ctx, addr, id)
	}
	if err != nil {
		return "", undo(err, false)
	}
	if ownsPort && old.Running {
		err = d.Stop(ctx, site.ID)
		if err != nil {
			return "", undo(fmt.Errorf("stop the old container: %w", err), true)
		}
	}
	err = router.Switch(ctx, site.ID, site.HostPort, addr.String())
	if err != nil {
		return "", undo(fmt.Errorf("%w: %w", ErrRoute, err), true)
	}
	// The new version serves the site now: finish even if ctx ends.
	if hadOld && old.Running && oldAddr.IsValid() {
		router.Drain(ctx, site.ID)
	}
	var finish context.Context
	var cancelFinish context.CancelFunc
	finish, cancelFinish = context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancelFinish()
	err = d.promote(finish, site.ID)
	if err != nil {
		return "", err
	}
	return id, nil
}

// startWithRetry starts a site's container, trying again while its port is
// still taken.
func (d *Docker) startWithRetry(ctx context.Context, siteID uint64) error {
	var err error
	for range 10 {
		err = d.Start(ctx, siteID)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(500 * time.Millisecond):
		}
	}
	return err
}

// promote stops and removes the old container and gives the new one its
// name.
func (d *Docker) promote(ctx context.Context, siteID uint64) error {
	_ = d.Stop(ctx, siteID) // a chance to shut down; removing it kills it
	var err error = d.client.RemoveContainer(ctx, ContainerName(siteID))
	if err != nil {
		return fmt.Errorf("remove the old container: %w", err)
	}
	err = d.client.RenameContainer(ctx, nextName(siteID), ContainerName(siteID))
	if err != nil {
		return fmt.Errorf("rename the new container: %w", err)
	}
	// Gone once no container uses it (a no-op for sites made after Step 15).
	_ = d.client.RemoveNetwork(ctx, legacyNetworkName(siteID))
	return nil
}

// Recover tidies up after a Replace that was cut off (the executor or the
// server stopped): if the proxy already sends the site to the new
// container, the switch is finished, otherwise the new one is removed.
func (d *Docker) Recover(ctx context.Context, siteID uint64, router Router) error {
	var next dockerapi.ContainerState
	var err error
	next, err = d.client.InspectContainer(ctx, nextName(siteID))
	if err == nil {
		var target string
		_, target, err = router.Current(ctx, siteID)
		if err != nil {
			return fmt.Errorf("read the route: %w", err)
		}
		var addr netip.AddrPort
		var ok bool
		addr, ok = ContainerAddr(siteID, next)
		if ok && target == addr.String() {
			return d.promote(ctx, siteID)
		}
		return d.client.RemoveContainer(ctx, nextName(siteID))
	}
	if !errors.Is(err, dockerapi.ErrNotFound) {
		return err
	}
	// The same for a deploy from before Phase 3.
	_, err = d.State(ctx, siteID)
	if errors.Is(err, dockerapi.ErrNotFound) {
		err = d.client.RenameContainer(ctx, previousName(siteID), ContainerName(siteID))
		if errors.Is(err, dockerapi.ErrNotFound) {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	return d.client.RemoveContainer(ctx, previousName(siteID))
}

// State returns the site's container; dockerapi.ErrNotFound if there is none.
func (d *Docker) State(ctx context.Context, siteID uint64) (dockerapi.ContainerState, error) {
	return d.client.InspectContainer(ctx, ContainerName(siteID))
}

// UpToDate reports whether a container is behind the port proxy and
// matches the site's variables and the current limits (otherwise it must be
// replaced, not just restarted).
func (d *Docker) UpToDate(state dockerapi.ContainerState, site Site) bool {
	var _, behindProxy = ContainerAddr(site.ID, state)
	return behindProxy && state.Labels[LabelLimits] == d.limitsOf(site).fingerprint() && state.Labels[LabelEnv] == site.EnvLabel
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
	for _, name := range []string{nextName(siteID), previousName(siteID)} {
		err = d.client.RemoveContainer(ctx, name)
		if err != nil {
			return err
		}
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

// PruneImages deletes a site's images except the kept tags (for rollback)
// and the image in use. An image with several tags loses the others.
func (d *Docker) PruneImages(ctx context.Context, siteID uint64, keep []string, inUse string) error {
	var images []dockerapi.ImageInfo
	var err error
	images, err = d.client.ListImages(ctx, siteLabels(siteID))
	if err != nil {
		return err
	}
	for _, image := range images {
		var drop []string
		var kept bool = false
		for _, tag := range image.RepoTags {
			switch {
			case slices.Contains(keep, tag):
				kept = true
			case tag != "<none>:<none>":
				drop = append(drop, tag)
			}
		}
		if image.ID == inUse && !kept {
			continue
		}
		if len(drop) == 0 && !kept {
			drop = []string{image.ID}
		}
		for _, name := range drop {
			err = d.client.RemoveImage(ctx, name)
			if err != nil && !stillUsed(err) && !errors.Is(err, dockerapi.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

// stillUsed reports the daemon's refusal to delete an image in use.
func stillUsed(err error) bool {
	var apiErr *dockerapi.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict
}

// ImageExists reports whether an image is on this server.
func (d *Docker) ImageExists(ctx context.Context, name string) (bool, error) {
	var _, err = d.client.InspectImage(ctx, name)
	if errors.Is(err, dockerapi.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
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
