package dockerapi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Mount is a bind mount into a container.
type Mount struct {
	Type     string `json:"Type"` // "bind"
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

// PortBinding publishes a container port on the host.
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// RestartPolicy is the daemon's restart rule for a container.
type RestartPolicy struct {
	Name              string `json:"Name"` // "no", "unless-stopped", "on-failure"
	MaximumRetryCount int    `json:"MaximumRetryCount,omitempty"`
}

// LogConfig is the container's log driver.
type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

// HostConfig holds the isolation settings of a container (PLANNING.md §9.6).
type HostConfig struct {
	PortBindings   map[string][]PortBinding `json:"PortBindings,omitempty"`
	Mounts         []Mount                  `json:"Mounts,omitempty"`
	NetworkMode    string                   `json:"NetworkMode,omitempty"`
	CapDrop        []string                 `json:"CapDrop,omitempty"`
	SecurityOpt    []string                 `json:"SecurityOpt,omitempty"`
	ReadonlyRootfs bool                     `json:"ReadonlyRootfs"`
	Tmpfs          map[string]string        `json:"Tmpfs,omitempty"`
	Memory         int64                    `json:"Memory,omitempty"`
	MemorySwap     int64                    `json:"MemorySwap,omitempty"`
	NanoCPUs       int64                    `json:"NanoCpus,omitempty"`
	PidsLimit      int64                    `json:"PidsLimit,omitempty"`
	RestartPolicy  RestartPolicy            `json:"RestartPolicy"`
	LogConfig      LogConfig                `json:"LogConfig"`
	Init           bool                     `json:"Init"`
	Privileged     bool                     `json:"Privileged"`
}

// ContainerConfig is the body of POST /containers/create.
type ContainerConfig struct {
	Image        string              `json:"Image"`
	Env          []string            `json:"Env,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	User         string              `json:"User,omitempty"`
	HostConfig   HostConfig          `json:"HostConfig"`
}

// CreateContainer creates (doesn't start) a container and returns its id.
func (c *Client) CreateContainer(ctx context.Context, name string, config ContainerConfig) (string, error) {
	if config.HostConfig.Privileged {
		return "", errors.New("docker: privileged containers are never created")
	}
	var query url.Values = url.Values{}
	query.Set("name", name)
	var created struct {
		ID string `json:"Id"`
	}
	var err error = c.doJSON(ctx, http.MethodPost, "/containers/create", query, config, &created)
	return created.ID, err
}

// StartContainer starts a container. Starting a running one is fine.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	var err error = c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
	return ignoreNotModified(err)
}

// StopContainer stops a container, killing it after timeout. Stopping a
// stopped one is fine.
func (c *Client) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	var query url.Values = url.Values{}
	query.Set("t", strconv.Itoa(int(timeout.Seconds())))
	var err error = c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/stop", query, nil, nil)
	return ignoreNotModified(err)
}

// RestartContainer restarts a container.
func (c *Client) RestartContainer(ctx context.Context, id string, timeout time.Duration) error {
	var query url.Values = url.Values{}
	query.Set("t", strconv.Itoa(int(timeout.Seconds())))
	return c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/restart", query, nil, nil)
}

// RenameContainer gives a container a new name.
func (c *Client) RenameContainer(ctx context.Context, id string, name string) error {
	var query url.Values = url.Values{}
	query.Set("name", name)
	return c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/rename", query, nil, nil)
}

// RemoveContainer force-removes a container (anonymous volumes included).
// A missing container is fine.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	var query url.Values = url.Values{}
	query.Set("force", "1")
	query.Set("v", "1")
	var err error = c.doJSON(ctx, http.MethodDelete, "/containers/"+id, query, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// ignoreNotModified treats 304 (already started / stopped) as success.
func ignoreNotModified(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotModified {
		return nil
	}
	return err
}

// ContainerState is the part of GET /containers/{id}/json AutoHoster uses.
type ContainerState struct {
	ID           string
	Image        string
	Running      bool
	Restarting   bool
	Status       string // created, running, exited, …
	ExitCode     int
	StartedAt    time.Time
	RestartCount int
	OOMKilled    bool
	Labels       map[string]string
	NanoCPUs     int64 // CPU limit; 0 = none
}

// containerInspect mirrors the JSON of GET /containers/{id}/json.
type containerInspect struct {
	ID           string `json:"Id"`
	Image        string `json:"Image"`
	RestartCount int    `json:"RestartCount"`
	State        struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		Restarting bool   `json:"Restarting"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		StartedAt  string `json:"StartedAt"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		NanoCPUs int64 `json:"NanoCpus"`
	} `json:"HostConfig"`
}

// InspectContainer returns a container's state; ErrNotFound if it's gone.
func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerState, error) {
	var inspect containerInspect
	var err error = c.doJSON(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, &inspect)
	if err != nil {
		return ContainerState{}, err
	}
	var started time.Time
	started, _ = time.Parse(time.RFC3339Nano, inspect.State.StartedAt)
	return ContainerState{
		ID: inspect.ID, Image: inspect.Image, Running: inspect.State.Running, Restarting: inspect.State.Restarting,
		Status: inspect.State.Status, ExitCode: inspect.State.ExitCode, StartedAt: started,
		RestartCount: inspect.RestartCount, OOMKilled: inspect.State.OOMKilled, Labels: inspect.Config.Labels,
		NanoCPUs: inspect.HostConfig.NanoCPUs,
	}, nil
}

// ContainerSummary is one entry of GET /containers/json.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

// ListContainers returns all containers (running or not) with the labels.
func (c *Client) ListContainers(ctx context.Context, labels map[string]string) ([]ContainerSummary, error) {
	var query url.Values = url.Values{}
	query.Set("all", "1")
	query.Set("filters", labelFilter(labels))
	var containers []ContainerSummary
	var err error = c.doJSON(ctx, http.MethodGet, "/containers/json", query, nil, &containers)
	return containers, err
}

// LogOptions select container log output.
type LogOptions struct {
	Follow     bool
	Tail       int       // lines from the end; 0 = all
	Since      time.Time // only lines after this time; zero = all
	Timestamps bool
}

// Logs streams a container's stdout and stderr (demultiplexed) to stdout
// and stderr until the log ends, or ctx is canceled when following.
func (c *Client) Logs(ctx context.Context, id string, options LogOptions, stdout io.Writer, stderr io.Writer) error {
	var query url.Values = url.Values{}
	query.Set("stdout", "1")
	query.Set("stderr", "1")
	if options.Follow {
		query.Set("follow", "1")
	}
	if options.Tail > 0 {
		query.Set("tail", strconv.Itoa(options.Tail))
	}
	if options.Timestamps {
		query.Set("timestamps", "1")
	}
	if !options.Since.IsZero() {
		query.Set("since", strconv.FormatFloat(float64(options.Since.UnixNano())/1e9, 'f', 9, 64))
	}
	var response *http.Response
	var err error
	response, err = c.do(ctx, request{method: http.MethodGet, path: "/containers/" + id + "/logs", query: query})
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	err = Demultiplex(response.Body, stdout, stderr)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// maxLogFrame caps one multiplexed log frame.
const maxLogFrame uint32 = 1024 * 1024

// Demultiplex splits Docker's multiplexed stream (8-byte header: stream,
// 0, 0, 0, big-endian length) into stdout and stderr.
func Demultiplex(source io.Reader, stdout io.Writer, stderr io.Writer) error {
	var header [8]byte
	for {
		var err error
		_, err = io.ReadFull(source, header[:])
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var size uint32 = binary.BigEndian.Uint32(header[4:])
		if size > maxLogFrame {
			return fmt.Errorf("docker logs: frame of %d bytes", size)
		}
		var target io.Writer = io.Discard
		switch header[0] {
		case 1:
			target = stdout
		case 2:
			target = stderr
		}
		if target == nil {
			target = io.Discard
		}
		_, err = io.CopyN(target, source, int64(size))
		if err != nil {
			return err
		}
	}
}

// Stats is one sample of a container's resource use. CPU use is a pair of
// counters: the caller works out the share between two samples, so one
// call returns at once (one-shot) instead of waiting a second for Docker's
// own second sample.
type Stats struct {
	CPUTotal   uint64 // ns of CPU time the container used, ever
	SystemCPU  uint64 // ns of CPU time of the whole host, ever
	OnlineCPUs uint64
	MemBytes   uint64
	MemLimit   uint64
	NetRxBytes uint64
	NetTxBytes uint64
}

// statsJSON mirrors GET /containers/{id}/stats?stream=0&one-shot=1.
type statsJSON struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs  uint64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

// Stats returns one resource sample of a running container.
func (c *Client) Stats(ctx context.Context, id string) (Stats, error) {
	var query url.Values = url.Values{}
	query.Set("stream", "0")
	query.Set("one-shot", "1")
	var raw statsJSON
	var err error = c.doJSON(ctx, http.MethodGet, "/containers/"+id+"/stats", query, nil, &raw)
	if err != nil {
		return Stats{}, err
	}
	var stats Stats = Stats{
		CPUTotal:   raw.CPUStats.CPUUsage.TotalUsage,
		SystemCPU:  raw.CPUStats.SystemUsage,
		OnlineCPUs: raw.CPUStats.OnlineCPUs,
		MemBytes:   raw.MemoryStats.Usage,
		MemLimit:   raw.MemoryStats.Limit,
	}
	var inactive uint64 = raw.MemoryStats.Stats["inactive_file"]
	if inactive < stats.MemBytes {
		stats.MemBytes -= inactive // what `docker stats` shows
	}
	for _, network := range raw.Networks {
		stats.NetRxBytes += network.RxBytes
		stats.NetTxBytes += network.TxBytes
	}
	return stats, nil
}

// bridgeNameOption names a bridge network's Linux interface.
const bridgeNameOption string = "com.docker.network.bridge.name"

// ErrNetworkMismatch means a network with the name exists but isn't the
// one EnsureNetwork would create (another bridge interface name).
var ErrNetworkMismatch error = errors.New("a Docker network with this name exists but has another bridge interface")

// EnsureNetwork creates a bridge network with the labels unless one with
// that name exists. Containers on it can reach the internet (for package
// installs) but not each other's networks. bridgeName names its Linux
// interface (at most 15 characters), so the host firewall can tell site
// traffic apart (deploy/firewall/autohoster.nft matches "ahs-*").
func (c *Client) EnsureNetwork(ctx context.Context, name string, bridgeName string, labels map[string]string) error {
	if len(bridgeName) == 0 || len(bridgeName) > 15 {
		return fmt.Errorf("bridge interface name %q must be 1–15 characters", bridgeName)
	}
	var existing struct {
		ID      string            `json:"Id"`
		Options map[string]string `json:"Options"`
	}
	var err error = c.doJSON(ctx, http.MethodGet, "/networks/"+name, nil, nil, &existing)
	if err == nil {
		if existing.Options[bridgeNameOption] != bridgeName {
			return fmt.Errorf("network %s: %w", name, ErrNetworkMismatch)
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var body map[string]any = map[string]any{
		"Name":           name,
		"Driver":         "bridge",
		"CheckDuplicate": true,
		"Labels":         labels,
		"Options": map[string]string{
			// No traffic between containers on the same network, and no
			// access to other networks (Docker's default for user networks).
			"com.docker.network.bridge.enable_icc": "false",
			bridgeNameOption:                       bridgeName,
		},
	}
	err = c.doJSON(ctx, http.MethodPost, "/networks/create", nil, body, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
		return nil // created in the meantime
	}
	return err
}

// RemoveNetwork deletes a network; a missing one is fine.
func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	var err error = c.doJSON(ctx, http.MethodDelete, "/networks/"+name, nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
