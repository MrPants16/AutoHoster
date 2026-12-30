package dockerapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxBuildLine caps one line of build output.
const maxBuildLine int = 1024 * 1024

// BuildOptions are the settings of one image build.
type BuildOptions struct {
	Tag        string            // e.g. site-12:abc123
	Dockerfile string            // path inside the build context
	Labels     map[string]string // added to the image
	Memory     int64             // memory limit of build containers, bytes; 0 = none
	CPUQuota   int64             // in 1/100000 CPU per 100 ms period; 0 = none
	Pull       bool              // pull newer base images
	// Network is the network the build's containers use (RUN steps);
	// empty = Docker's default bridge.
	Network string
}

// BuildError is a failed build: the error the build reported.
type BuildError struct {
	Message string
}

func (e *BuildError) Error() string {
	return "build failed: " + e.Message
}

// buildMessage is one JSON line of the build stream.
type buildMessage struct {
	Stream      string `json:"stream"`
	Status      string `json:"status"`
	Progress    string `json:"progress"`
	ID          string `json:"id"`
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
	Aux struct {
		ID string `json:"ID"`
	} `json:"aux"`
}

// Build builds an image from a tar build context and writes its output to
// logs line by line. It returns the image id.
func (c *Client) Build(ctx context.Context, buildContext io.Reader, options BuildOptions, logs io.Writer) (string, error) {
	if options.Tag == "" || options.Dockerfile == "" {
		return "", errors.New("docker build: tag and Dockerfile are required")
	}
	var query url.Values = url.Values{}
	query.Set("t", options.Tag)
	query.Set("dockerfile", options.Dockerfile)
	query.Set("rm", "1")
	query.Set("forcerm", "1")
	if options.Pull {
		query.Set("pull", "1")
	}
	if options.Network != "" {
		query.Set("networkmode", options.Network)
	}
	if options.Memory > 0 {
		query.Set("memory", fmt.Sprint(options.Memory))
		query.Set("memswap", fmt.Sprint(options.Memory))
	}
	if options.CPUQuota > 0 {
		query.Set("cpuperiod", "100000")
		query.Set("cpuquota", fmt.Sprint(options.CPUQuota))
	}
	if len(options.Labels) > 0 {
		var labels []byte
		labels, _ = json.Marshal(options.Labels)
		query.Set("labels", string(labels))
	}
	var response *http.Response
	var err error
	response, err = c.do(ctx, request{
		method: http.MethodPost, path: "/build", query: query,
		body: buildContext, contentType: "application/x-tar",
	})
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	var scanner *bufio.Scanner = bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), maxBuildLine)
	var imageID string
	for scanner.Scan() {
		var message buildMessage
		if json.Unmarshal(scanner.Bytes(), &message) != nil {
			continue
		}
		if message.Error != "" || message.ErrorDetail.Message != "" {
			var text string = message.ErrorDetail.Message
			if text == "" {
				text = message.Error
			}
			writeLines(logs, text)
			return "", &BuildError{Message: text}
		}
		if message.Aux.ID != "" {
			imageID = message.Aux.ID
		}
		switch {
		case message.Stream != "":
			writeLines(logs, message.Stream)
		case message.Status != "" && message.Progress == "":
			var line string = message.Status
			if message.ID != "" {
				line = message.ID + ": " + line
			}
			writeLines(logs, line)
		}
	}
	err = scanner.Err()
	if err != nil {
		return "", fmt.Errorf("docker build: reading output: %w", err)
	}
	if imageID == "" {
		// Older daemons don't send aux; look the tag up.
		var image ImageInfo
		image, err = c.InspectImage(ctx, options.Tag)
		if err != nil {
			return "", fmt.Errorf("docker build: no image id reported: %w", err)
		}
		imageID = image.ID
	}
	return imageID, nil
}

// writeLines writes text to w, one line at a time, without empty lines.
func writeLines(w io.Writer, text string) {
	if w == nil {
		return
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			continue
		}
		_, _ = io.WriteString(w, line+"\n")
	}
}

// ImageInfo is the part of an image AutoHoster uses.
type ImageInfo struct {
	ID       string            `json:"Id"`
	RepoTags []string          `json:"RepoTags"`
	Created  int64             `json:"Created"`
	Labels   map[string]string `json:"Labels"`
	Size     int64             `json:"Size"`
}

// imageInspect is GET /images/{name}/json.
type imageInspect struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
	Size     int64    `json:"Size"`
	Config   struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

// InspectImage returns one image by tag or id.
func (c *Client) InspectImage(ctx context.Context, name string) (ImageInfo, error) {
	var inspect imageInspect
	var err error = c.doJSON(ctx, http.MethodGet, "/images/"+name+"/json", nil, nil, &inspect)
	if err != nil {
		return ImageInfo{}, err
	}
	return ImageInfo{ID: inspect.ID, RepoTags: inspect.RepoTags, Size: inspect.Size, Labels: inspect.Config.Labels}, nil
}

// ListImages returns the images that carry all the given labels.
func (c *Client) ListImages(ctx context.Context, labels map[string]string) ([]ImageInfo, error) {
	var query url.Values = url.Values{}
	query.Set("filters", labelFilter(labels))
	var images []ImageInfo
	var err error = c.doJSON(ctx, http.MethodGet, "/images/json", query, nil, &images)
	return images, err
}

// RemoveImage deletes an image by tag or id. Images still used by a
// container are left (the daemon refuses with 409).
func (c *Client) RemoveImage(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodDelete, "/images/"+name, nil, nil, nil)
}
