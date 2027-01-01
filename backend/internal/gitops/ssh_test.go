package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
	"github.com/mrpants16/autohoster/backend/test/gitssh"
)

// TestDeployKeys clones over SSH with a deploy key, and checks that a wrong
// key and an unknown host are refused with their own errors.
func TestDeployKeys(t *testing.T) {
	var err error
	_, err = exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	var work string = t.TempDir()
	plainGit(t, work, "init", "-q", "-b", "main")
	plainGit(t, work, "config", "user.name", "t")
	plainGit(t, work, "config", "user.email", "t@example.invalid")
	err = os.WriteFile(filepath.Join(work, "index.html"), []byte("private"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	plainGit(t, work, "add", ".")
	plainGit(t, work, "commit", "-q", "-m", "first")
	var root string = t.TempDir()
	plainGit(t, root, "clone", "-q", "--bare", work, "private.git")
	var server *gitssh.Server = gitssh.Start(t, root)
	var key sitesecrets.DeployKey
	key, err = sitesecrets.NewDeployKey()
	if err != nil {
		t.Fatal(err)
	}
	var other sitesecrets.DeployKey
	other, _ = sitesecrets.NewDeployKey()
	server.Allow(t, key.Public)

	var ctx context.Context = context.Background()
	var url string = server.URL + "/private.git"
	var runner Runner
	_, err = runner.RemoteHead(ctx, url, "main")
	if !errors.Is(err, ErrNeedsKey) {
		t.Errorf("without a key: %v", err)
	}
	_, err = runner.WithKey(key.Private).RemoteHead(ctx, url, "main")
	if !errors.Is(err, ErrUnknownHost) || !IsSetupError(err) {
		t.Errorf("unknown host: %v", err)
	}
	runner.KnownHostsFile = filepath.Join(t.TempDir(), "known_hosts")
	err = os.WriteFile(runner.KnownHostsFile, []byte(server.KnownHosts), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.WithKey(other.Private).RemoteHead(ctx, url, "main")
	if !errors.Is(err, ErrKeyRefused) || !IsSetupError(err) {
		t.Errorf("wrong key: %v", err)
	}
	var branch string
	branch, err = runner.WithKey(key.Private).DefaultBranch(ctx, url)
	if err != nil || branch != "main" {
		t.Errorf("default branch: %q %v", branch, err)
	}
	var target string = t.TempDir()
	var commit Commit
	commit, err = runner.WithKey(key.Private).Clone(ctx, target, url, "main")
	if err != nil || commit.Subject != "first" {
		t.Fatalf("clone: %+v %v", commit, err)
	}
	var config []byte
	config, err = os.ReadFile(filepath.Join(target, ".git", "config")) // #nosec G304 -- test path
	if err != nil || strings.Contains(string(config), "deploy_key") {
		t.Errorf("the key's path must not stay in the checkout: %v\n%s", err, config)
	}
	commit, err = runner.WithKey(key.Private).Update(ctx, target, url, "main")
	if err != nil || commit.Subject != "first" {
		t.Errorf("update: %+v %v", commit, err)
	}
	_, err = runner.WithKey(key.Private).RemoteHead(ctx, server.URL+"/missing.git", "main")
	if err == nil {
		t.Error("a missing repository was found")
	}
}
