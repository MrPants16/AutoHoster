package gitops

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net/http/cgi" // #nosec G504 -- test-only git server; the CVE is for Go < 1.6.3
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRepoURL(t *testing.T) {
	var good map[string]RepoKind = map[string]RepoKind{
		"https://github.com/owner/repo.git":      KindHTTPS,
		"https://git.example.com:8443/a/b":       KindHTTPS,
		"ssh://git@github.com/owner/repo.git":    KindSSH,
		"ssh://git@git.example.com:2222/a/b.git": KindSSH,
		"git@github.com:owner/repo.git":          KindSSH,
	}
	for raw, want := range good {
		var kind RepoKind
		var err error
		kind, err = ValidateRepoURL(raw)
		if err != nil || kind != want {
			t.Errorf("%s: kind %d, err %v", raw, kind, err)
		}
	}
	var bad []string = []string{
		"", "http://github.com/a/b", "file:///etc", "/srv/repo", "../repo", "ext::sh -c touch% /tmp/x",
		"https://user:token@github.com/a/b", "https://token@github.com/a/b", "ssh://git:pw@host/a",
		"https://github.com/a/b?x=1", "https://github.com/a/b#frag", "https://github.com/../etc",
		"git@github.com:-oProxyCommand=x", "-uhttps://x/y", "git@host:/abs", "git@-host:a/b",
		"https://-oProxy/a", "https://host/a b", "https://host/a;b", "https://[::1]/a",
		"git@host:a/../../b", "ssh://-oProxyCommand=x/a", "https://host",
		"https://host/" + strings.Repeat("a", 600),
	}
	for _, raw := range bad {
		var err error
		_, err = ValidateRepoURL(raw)
		if err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

func TestValidateBranch(t *testing.T) {
	var ctx context.Context = context.Background()
	for _, branch := range []string{"main", "release/1.2", "feature_x", "v2"} {
		if ValidateBranch(ctx, branch) != nil {
			t.Errorf("%q refused", branch)
		}
	}
	for _, branch := range []string{"", "-main", "--upload-pack=x", "a..b", "a b", "a~1", "a^", "a:b", "a/", "a.lock", "a//b", ".a", "a/.b", "a.", "a@{1}", "a\\b"} {
		if ValidateBranch(ctx, branch) == nil {
			t.Errorf("%q accepted", branch)
		}
	}
}

// gitServer serves bare repositories under root over https with
// `git http-backend`.
func gitServer(t *testing.T) (string, string, string) {
	t.Helper()
	var gitPath string
	var err error
	gitPath, err = exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	var root string = t.TempDir()
	var handler *cgi.Handler = &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	var server *httptest.Server = httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	var certificate *tls.Certificate = &server.TLS.Certificates[0]
	var caFile string = filepath.Join(t.TempDir(), "ca.pem")
	err = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// httptest certificates are for 127.0.0.1 and example.com.
	return server.URL, root, caFile
}

// plainGit runs git for test setup (local file access allowed here).
func plainGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var cmd *exec.Cmd = exec.Command("git", args...) // #nosec G204 -- test setup with fixed git arguments
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null")
	var out []byte
	var err error
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCloneUpdateAndRemoteHead(t *testing.T) {
	var baseURL string
	var root string
	var caFile string
	baseURL, root, caFile = gitServer(t)
	var work string = t.TempDir()
	plainGit(t, work, "init", "-q", "-b", "main")
	plainGit(t, work, "config", "core.hooksPath", "/dev/null")
	var mustWrite = func(name string, content string) {
		var err error = os.WriteFile(filepath.Join(work, name), []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("index.html", "v1")
	mustWrite(".gitignore", "local.env\n")
	plainGit(t, work, "add", ".")
	plainGit(t, work, "commit", "-q", "-m", "first version")
	plainGit(t, root, "clone", "-q", "--bare", work, "site.git")
	plainGit(t, filepath.Join(root, "site.git"), "config", "http.receivepack", "false")
	var repoURL string = baseURL + "/site.git"

	var logs bytes.Buffer
	var runner Runner = Runner{CAFile: caFile, Logs: &logs}
	var ctx context.Context = context.Background()
	var checkout string = filepath.Join(t.TempDir(), "blog")
	var commit Commit
	var err error
	commit, err = runner.Clone(ctx, checkout, repoURL, "main")
	if err != nil {
		t.Fatalf("clone: %v\n%s", err, logs.String())
	}
	if commit.Subject != "first version" || commit.SHA != plainGit(t, work, "rev-parse", "HEAD") {
		t.Errorf("clone commit %+v", commit)
	}

	// A new commit, an untracked file and an ignored file in the checkout.
	mustWrite("index.html", "v2")
	plainGit(t, work, "commit", "-q", "-am", "second version")
	plainGit(t, work, "push", "-q", filepath.Join(root, "site.git"), "main")
	var err2 error = os.WriteFile(filepath.Join(checkout, "stray.txt"), []byte("x"), 0o600)
	if err2 != nil {
		t.Fatal(err2)
	}
	err2 = os.WriteFile(filepath.Join(checkout, "local.env"), []byte("KEEP=1"), 0o600)
	if err2 != nil {
		t.Fatal(err2)
	}
	var remote string
	remote, err = runner.RemoteHead(ctx, repoURL, "main")
	if err != nil || remote != plainGit(t, work, "rev-parse", "HEAD") {
		t.Fatalf("remote head %q, %v", remote, err)
	}
	commit, err = runner.Update(ctx, checkout, repoURL, "main")
	if err != nil || commit.SHA != remote || commit.Subject != "second version" {
		t.Fatalf("update: %+v, %v", commit, err)
	}
	var content []byte
	content, _ = os.ReadFile(filepath.Join(checkout, "index.html")) // #nosec G304 -- test file
	if string(content) != "v2" {
		t.Errorf("index.html = %q after update", content)
	}
	if _, err = os.Stat(filepath.Join(checkout, "stray.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("untracked file survived the update")
	}
	if _, err = os.Stat(filepath.Join(checkout, "local.env")); err != nil {
		t.Error("ignored file was removed")
	}

	// A changed remote in .git/config is overwritten by the URL we pass.
	plainGit(t, checkout, "remote", "set-url", "origin", "https://evil.invalid/x.git")
	_, err = runner.Update(ctx, checkout, repoURL, "main")
	if err != nil {
		t.Errorf("update after a changed remote: %v", err)
	}

	var branch string
	branch, err = runner.DefaultBranch(ctx, repoURL)
	if err != nil || branch != "main" {
		t.Errorf("default branch %q, %v", branch, err)
	}
	_, err = runner.RemoteHead(ctx, repoURL, "nope")
	if !errors.Is(err, ErrNoBranch) {
		t.Errorf("missing branch: %v", err)
	}
	_, err = runner.Clone(ctx, filepath.Join(t.TempDir(), "x"), repoURL, "nope")
	if !errors.Is(err, ErrNoBranch) {
		t.Errorf("clone of a missing branch: %v", err)
	}
	// Without the CA file the certificate is refused.
	_, err = Runner{}.RemoteHead(ctx, repoURL, "main")
	if err == nil {
		t.Error("untrusted certificate accepted")
	}
	// SSH without a key, and bad URLs, never start git.
	_, err = runner.RemoteHead(ctx, "git@github.com:a/b.git", "main")
	if !errors.Is(err, ErrNeedsKey) {
		t.Errorf("ssh without key: %v", err)
	}
	_, err = runner.Clone(ctx, t.TempDir(), "file://"+root+"/site.git", "main")
	if !errors.Is(err, ErrInvalidURL) {
		t.Errorf("file URL: %v", err)
	}
	var plainHTTP string = strings.Replace(repoURL, "https://", "http://", 1)
	_, err = runner.RemoteHead(ctx, plainHTTP, "main")
	if !errors.Is(err, ErrInvalidURL) {
		t.Errorf("http URL: %v", err)
	}
}

func TestHooksNeverRun(t *testing.T) {
	var baseURL string
	var root string
	var caFile string
	baseURL, root, caFile = gitServer(t)
	var work string = t.TempDir()
	plainGit(t, work, "init", "-q", "-b", "main")
	var err error = os.WriteFile(filepath.Join(work, "a"), []byte("a"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	plainGit(t, work, "add", ".")
	plainGit(t, work, "commit", "-q", "-m", "a")
	plainGit(t, root, "clone", "-q", "--bare", work, "r.git")
	var checkout string = filepath.Join(t.TempDir(), "c")
	var runner Runner = Runner{CAFile: caFile}
	_, err = runner.Clone(context.Background(), checkout, baseURL+"/r.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	// Someone with NAS access plants a hook; the next update must not run it.
	var marker string = filepath.Join(t.TempDir(), "hook-ran")
	var hook string = "#!/bin/sh\ntouch " + marker + "\n"
	for _, name := range []string{"post-checkout", "post-merge", "reference-transaction"} {
		err = os.WriteFile(filepath.Join(checkout, ".git", "hooks", name), []byte(hook), 0o700) // #nosec G306 -- test hook must be executable
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = runner.Update(context.Background(), checkout, baseURL+"/r.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(marker); err == nil {
		t.Fatal("a hook ran")
	}
}
