package dockerapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowList(t *testing.T) {
	type allowCase struct {
		method string
		path   string
		want   bool
	}
	var cases []allowCase = []allowCase{
		{http.MethodGet, "/_ping", true},
		{http.MethodPost, "/build", true},
		{http.MethodPost, "/containers/create", true},
		{http.MethodPost, "/containers/site-12/start", true},
		{http.MethodDelete, "/containers/site-12", true},
		{http.MethodGet, "/containers/site-12/logs", true},
		{http.MethodDelete, "/images/site-12:abc123", true},
		{http.MethodPost, "/networks/create", true},
		// Never allowed: exec, attach, archive (file copy), commit, swarm,
		// volumes, plugins, system prune, pulls/pushes, privileged updates.
		{http.MethodPost, "/containers/site-12/exec", false},
		{http.MethodPost, "/containers/site-12/attach", false},
		{http.MethodPut, "/containers/site-12/archive", false},
		{http.MethodGet, "/containers/site-12/archive", false},
		{http.MethodPost, "/containers/site-12/update", false},
		{http.MethodPost, "/commit", false},
		{http.MethodPost, "/images/create", false},
		{http.MethodPost, "/images/site-12/push", false},
		{http.MethodPost, "/volumes/create", false},
		{http.MethodPost, "/plugins/pull", false},
		{http.MethodPost, "/containers/prune", false},
		{http.MethodGet, "/containers/../exec", false},
		{http.MethodPost, "/containers/a/b/start", false},
		{http.MethodGet, "/swarm", false},
	}
	for _, testCase := range cases {
		var got bool = allowed(testCase.method, testCase.path)
		if got != testCase.want {
			t.Errorf("%s %s: allowed=%v, want %v", testCase.method, testCase.path, got, testCase.want)
		}
	}
}

func TestDoRefusesCallsOffTheList(t *testing.T) {
	var hits int
	var server *httptest.Server = httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()
	var client *Client
	var err error
	client, err = New("tcp://" + strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var response *http.Response
	response, err = client.do(context.Background(), request{method: http.MethodPost, path: "/containers/x/exec"})
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, ErrNotAllowed) || hits != 0 {
		t.Fatalf("exec: err %v, %d requests sent", err, hits)
	}
	_, err = client.CreateContainer(context.Background(), "site-1", ContainerConfig{Image: "x", HostConfig: HostConfig{Privileged: true}})
	if err == nil || hits != 0 {
		t.Fatalf("privileged container: err %v, %d requests sent", err, hits)
	}
}

func TestErrorsAndVersionPrefix(t *testing.T) {
	var paths []string
	var server *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/" + APIVersion + "/containers/gone/json":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such container: gone"}`)
		case "/" + APIVersion + "/containers/site-1/start":
			w.WriteHeader(http.StatusNotModified)
		case "/" + APIVersion + "/containers/gone":
			w.WriteHeader(http.StatusNotFound)
		case "/" + APIVersion + "/build":
			_, _ = io.WriteString(w, `{"stream":"Step 1/2 : FROM x\n"}`+"\n"+`{"stream":"\n"}`+"\n"+`{"errorDetail":{"message":"pip failed"},"error":"pip failed"}`+"\n")
		}
	}))
	defer server.Close()
	var client *Client
	var err error
	client, err = New("tcp://" + strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context = context.Background()
	_, err = client.InspectContainer(ctx, "gone")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "No such container") {
		t.Errorf("inspect missing: %v", err)
	}
	if client.StartContainer(ctx, "site-1") != nil {
		t.Error("304 on start should be success")
	}
	if client.RemoveContainer(ctx, "gone") != nil {
		t.Error("removing a missing container should be success")
	}
	var logs bytes.Buffer
	_, err = client.Build(ctx, strings.NewReader(""), BuildOptions{Tag: "site-1:x", Dockerfile: "Dockerfile"}, &logs)
	var buildErr *BuildError
	if !errors.As(err, &buildErr) || buildErr.Message != "pip failed" {
		t.Errorf("build error: %v", err)
	}
	if logs.String() != "Step 1/2 : FROM x\npip failed\n" {
		t.Errorf("build log: %q", logs.String())
	}
	for _, path := range paths {
		if !strings.Contains(path, " /"+APIVersion+"/") {
			t.Errorf("request without version prefix: %s", path)
		}
	}
}

func TestDemultiplex(t *testing.T) {
	var stream bytes.Buffer
	var frame = func(kind byte, text string) {
		var header [8]byte
		header[0] = kind
		binary.BigEndian.PutUint32(header[4:], uint32(len(text))) // #nosec G115 -- short test strings
		stream.Write(header[:])
		stream.WriteString(text)
	}
	frame(1, "out one\n")
	frame(2, "err one\n")
	frame(1, "out two\n")
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var err error = Demultiplex(&stream, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "out one\nout two\n" || stderr.String() != "err one\n" {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	var huge [8]byte
	huge[0] = 1
	binary.BigEndian.PutUint32(huge[4:], maxLogFrame+1)
	if Demultiplex(bytes.NewReader(huge[:]), io.Discard, io.Discard) == nil {
		t.Error("oversized frame accepted")
	}
}

func TestNewRejectsOtherSchemes(t *testing.T) {
	for _, host := range []string{"http://127.0.0.1:2375", "ssh://host", "tcp://", "unix://"} {
		var err error
		_, err = New(host)
		if err == nil {
			t.Errorf("%s accepted", host)
		}
	}
}
