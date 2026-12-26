// Package dockerapi is a small client for the Docker Engine API, limited to
// the calls the executor needs (PLANNING.md §9.6). Every request is checked
// against an allow-list before it is sent, in addition to the
// docker-socket-proxy in front of the daemon. Only the executor uses it.
//
// It replaces the official SDK on purpose: the SDK's dependency tree is
// large (including OpenTelemetry), while AutoHoster needs about fifteen
// endpoints.
package dockerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// APIVersion is the Engine API version used for every call (Docker 25+).
const APIVersion string = "v1.44"

// maxErrorBody caps how much of an error response is read.
const maxErrorBody int64 = 64 * 1024

// ErrNotFound is returned for 404 answers (no such container, image, network).
var ErrNotFound error = errors.New("docker: not found")

// ErrNotAllowed is returned for a call that isn't on the allow-list.
var ErrNotAllowed error = errors.New("docker: API call not allowed")

// APIError is a non-2xx answer from the daemon.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("docker: %d %s", e.Status, e.Message)
}

// Is makes errors.Is(err, ErrNotFound) work for 404 answers.
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// idPattern matches container, image and network names and ids as
// AutoHoster uses them (site-12, site-12:abc, sha256:…).
const idPattern string = `[A-Za-z0-9][A-Za-z0-9_.:-]{0,190}`

// allowedCall is one entry of the allow-list.
type allowedCall struct {
	method string
	path   *regexp.Regexp
}

// allowList is every call this client may make. Paths are without the
// version prefix.
var allowList []allowedCall = []allowedCall{
	{http.MethodGet, regexp.MustCompile(`^/_ping$`)},
	{http.MethodGet, regexp.MustCompile(`^/version$`)},
	{http.MethodPost, regexp.MustCompile(`^/build$`)},
	{http.MethodGet, regexp.MustCompile(`^/images/json$`)},
	{http.MethodGet, regexp.MustCompile(`^/images/` + idPattern + `/json$`)},
	{http.MethodDelete, regexp.MustCompile(`^/images/` + idPattern + `$`)},
	{http.MethodGet, regexp.MustCompile(`^/containers/json$`)},
	{http.MethodPost, regexp.MustCompile(`^/containers/create$`)},
	{http.MethodGet, regexp.MustCompile(`^/containers/` + idPattern + `/json$`)},
	{http.MethodGet, regexp.MustCompile(`^/containers/` + idPattern + `/logs$`)},
	{http.MethodGet, regexp.MustCompile(`^/containers/` + idPattern + `/stats$`)},
	{http.MethodPost, regexp.MustCompile(`^/containers/` + idPattern + `/(start|stop|restart|rename)$`)},
	{http.MethodDelete, regexp.MustCompile(`^/containers/` + idPattern + `$`)},
	{http.MethodGet, regexp.MustCompile(`^/networks/` + idPattern + `$`)},
	{http.MethodPost, regexp.MustCompile(`^/networks/create$`)},
	{http.MethodDelete, regexp.MustCompile(`^/networks/` + idPattern + `$`)},
}

// allowed reports whether method and path are on the allow-list.
func allowed(method string, path string) bool {
	for _, call := range allowList {
		if call.method == method && call.path.MatchString(path) {
			return true
		}
	}
	return false
}

// Client talks to one Docker daemon (or socket proxy).
type Client struct {
	http    *http.Client
	baseURL string
}

// New returns a client for host: tcp://host:port (the socket proxy) or
// unix:///path/to/docker.sock.
func New(host string) (*Client, error) {
	var parsed *url.URL
	var err error
	parsed, err = url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("docker host: %w", err)
	}
	var transport *http.Transport = &http.Transport{
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0, // builds and log streams answer slowly
		DisableCompression:    true,
		Proxy:                 nil, // never through an HTTP proxy
	}
	var baseURL string
	switch parsed.Scheme {
	case "tcp":
		if parsed.Host == "" {
			return nil, errors.New("docker host: tcp://host:port needs a host")
		}
		baseURL = "http://" + parsed.Host
		var dialer net.Dialer = net.Dialer{Timeout: 10 * time.Second}
		transport.DialContext = dialer.DialContext
	case "unix":
		if parsed.Path == "" {
			return nil, errors.New("docker host: unix:// needs a socket path")
		}
		var socket string = parsed.Path
		baseURL = "http://docker"
		transport.DialContext = func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			var dialer net.Dialer = net.Dialer{Timeout: 10 * time.Second}
			return dialer.DialContext(ctx, "unix", socket)
		}
	default:
		return nil, fmt.Errorf("docker host: unsupported scheme %q", parsed.Scheme)
	}
	return &Client{http: &http.Client{Transport: transport}, baseURL: baseURL}, nil
}

// Close releases idle connections.
func (c *Client) Close() {
	c.http.CloseIdleConnections()
}

// request is one API call.
type request struct {
	method      string
	path        string
	query       url.Values
	body        io.Reader
	contentType string
	headers     map[string]string
}

// do sends a request after the allow-list check. The caller closes the
// body of a 2xx response; other answers become an *APIError.
func (c *Client) do(ctx context.Context, req request) (*http.Response, error) {
	if !allowed(req.method, req.path) {
		return nil, fmt.Errorf("%w: %s %s", ErrNotAllowed, req.method, req.path)
	}
	var target string = c.baseURL + "/" + APIVersion + req.path
	if len(req.query) > 0 {
		target += "?" + req.query.Encode()
	}
	var httpRequest *http.Request
	var err error
	httpRequest, err = http.NewRequestWithContext(ctx, req.method, target, req.body)
	if err != nil {
		return nil, err
	}
	if req.contentType != "" {
		httpRequest.Header.Set("Content-Type", req.contentType)
	}
	for name, value := range req.headers {
		httpRequest.Header.Set(name, value)
	}
	var response *http.Response
	response, err = c.http.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("docker: %s %s: %w", req.method, req.path, err)
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return response, nil
	}
	defer func() { _ = response.Body.Close() }()
	var body []byte
	body, _ = io.ReadAll(io.LimitReader(response.Body, maxErrorBody))
	var message struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &message) != nil || message.Message == "" {
		message.Message = strings.TrimSpace(string(body))
	}
	return nil, &APIError{Status: response.StatusCode, Message: message.Message}
}

// doJSON sends a request with an optional JSON body and decodes a JSON
// answer into out (when out isn't nil).
func (c *Client) doJSON(ctx context.Context, method string, path string, query url.Values, in any, out any) error {
	var req request = request{method: method, path: path, query: query}
	if in != nil {
		var encoded []byte
		var err error
		encoded, err = json.Marshal(in)
		if err != nil {
			return err
		}
		req.body = bytes.NewReader(encoded)
		req.contentType = "application/json"
	}
	var response *http.Response
	var err error
	response, err = c.do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil
	}
	return json.NewDecoder(response.Body).Decode(out)
}

// Ping checks that the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// Version is the part of GET /version AutoHoster shows.
type Version struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Os         string `json:"Os"`
	Arch       string `json:"Arch"`
}

// Version returns the daemon's version.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var version Version
	var err error = c.doJSON(ctx, http.MethodGet, "/version", nil, nil, &version)
	return version, err
}

// labelFilter encodes a filters= query for label=value pairs.
func labelFilter(labels map[string]string) string {
	var values []string = make([]string, 0, len(labels))
	for key, value := range labels {
		values = append(values, key+"="+value)
	}
	var encoded []byte
	encoded, _ = json.Marshal(map[string][]string{"label": values})
	return string(encoded)
}
