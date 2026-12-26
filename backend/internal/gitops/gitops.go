// Package gitops runs git for the executor (PLANNING.md §5, §9.4, §9.5):
// never through a shell, always with an argument list and "--" before
// user-supplied values, only https and ssh, no hooks, no prompts, a timeout
// on every command.
package gitops

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Limits.
const (
	MaxRepoURLBytes   int           = 512 // sites.repo_url
	MaxBranchBytes    int           = 255 // sites.branch
	DefaultTimeout    time.Duration = 5 * time.Minute
	lsRemoteTimeout   time.Duration = 30 * time.Second
	maxCapturedOutput int           = 64 * 1024
)

// Errors.
var (
	ErrInvalidURL    error = errors.New("repository URL must be https://host/path, ssh://git@host/path or git@host:path, without a password or token")
	ErrInvalidBranch error = errors.New("not a valid branch name")
	ErrNoBranch      error = errors.New("the branch does not exist in the repository")
	ErrNeedsKey      error = errors.New("an SSH repository needs a deploy key")
)

// scpPattern is the git@host:path form (user and host strictly limited, the
// path may not start with "-" or "/").
var scpPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}@[A-Za-z0-9][A-Za-z0-9.-]{0,252}:[A-Za-z0-9_~][A-Za-z0-9_.~/-]{0,400}$`)

// hostPattern limits URL hosts (no IPv6 literals or odd characters).
var hostPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)

// pathPattern limits URL paths.
var pathPattern *regexp.Regexp = regexp.MustCompile(`^/[A-Za-z0-9_.~/-]{1,400}$`)

// RepoKind says how a repository is reached.
type RepoKind int

// Repository kinds.
const (
	KindHTTPS RepoKind = iota + 1
	KindSSH
)

// ValidateRepoURL checks a repository URL (PLANNING.md §9.4): https://,
// ssh:// or git@host:path; no file://, ext::, local paths, credentials in
// the URL, query strings or fragments.
func ValidateRepoURL(raw string) (RepoKind, error) {
	if raw == "" || len(raw) > MaxRepoURLBytes || strings.ContainsAny(raw, " \t\r\n\\\"'`$;&|<>") {
		return 0, ErrInvalidURL
	}
	if scpPattern.MatchString(raw) {
		if strings.Contains(raw, "..") {
			return 0, ErrInvalidURL
		}
		return KindSSH, nil
	}
	var parsed *url.URL
	var err error
	parsed, err = url.Parse(raw)
	if err != nil || parsed.User != nil && parsed.Scheme != "ssh" {
		return 0, ErrInvalidURL
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" || strings.Contains(parsed.Path, "..") {
		return 0, ErrInvalidURL
	}
	if !hostPattern.MatchString(parsed.Host) || !pathPattern.MatchString(parsed.Path) {
		return 0, ErrInvalidURL
	}
	switch parsed.Scheme {
	case "https":
		return KindHTTPS, nil
	case "ssh":
		if parsed.User != nil {
			var _, hasPassword = parsed.User.Password()
			if hasPassword || !regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`).MatchString(parsed.User.Username()) {
				return 0, ErrInvalidURL
			}
		}
		return KindSSH, nil
	}
	return 0, ErrInvalidURL
}

// branchPattern is a conservative subset of git's ref rules; ValidateBranch
// also asks git itself.
var branchPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)

// ValidateBranch checks a branch name: a safe character set, then
// `git check-ref-format --branch`.
func ValidateBranch(ctx context.Context, branch string) error {
	if branch == "" || len(branch) > MaxBranchBytes || !branchPattern.MatchString(branch) ||
		strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") || strings.Contains(branch, "/.") {
		return ErrInvalidBranch
	}
	var runner Runner = Runner{}
	var err error
	_, err = runner.output(ctx, "", 10*time.Second, "check-ref-format", "--branch", branch)
	if err != nil {
		return ErrInvalidBranch
	}
	return nil
}

// SSHKey is a deploy key for one command.
type SSHKey struct {
	PrivateKey     []byte // OpenSSH private key
	KnownHostsFile string // managed known_hosts; host keys are checked strictly
}

// Runner runs git commands.
type Runner struct {
	Key     *SSHKey       // nil for https repositories
	Timeout time.Duration // per command; DefaultTimeout when 0
	Logs    io.Writer     // receives git's progress output, line by line
	CAFile  string        // extra CA bundle for https (a self-hosted git server with its own CA)
}

// baseArgs disable everything a repository or the machine could use to run
// code or reach other protocols.
func (r Runner) baseArgs(dir string) []string {
	var args []string = []string{
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.ssh.allow=always",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.askPass=",
		"-c", "credential.helper=",
		"-c", "submodule.recurse=false",
		"-c", "http.followRedirects=false",
		"-c", "transfer.fsckObjects=true",
	}
	if r.CAFile != "" {
		args = append(args, "-c", "http.sslCAInfo="+r.CAFile)
	}
	if dir != "" {
		// The NAS may report another owner; trust exactly this folder.
		args = append(args, "-c", "safe.directory="+dir, "-C", dir)
	}
	return args
}

// command builds the git command with a clean environment.
func (r Runner) command(ctx context.Context, dir string, args []string) (*exec.Cmd, func(), error) {
	var full []string = append(r.baseArgs(dir), args...)
	var cmd *exec.Cmd = exec.CommandContext(ctx, "git", full...) // #nosec G204 -- fixed binary, argument list, no shell
	var home string
	var err error
	home, err = os.MkdirTemp("", "autohoster-git-")
	if err != nil {
		return nil, nil, err
	}
	var cleanup func() = func() { _ = os.RemoveAll(home) }
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ASKPASS=/bin/false",
		"SSH_ASKPASS=/bin/false",
		"GIT_PROTOCOL_FROM_USER=0",
	}
	if r.Key != nil {
		if r.Key.KnownHostsFile == "" || !filepath.IsAbs(r.Key.KnownHostsFile) {
			cleanup()
			return nil, nil, errors.New("deploy key without a known_hosts file")
		}
		var keyFile string = filepath.Join(home, "deploy_key")
		err = os.WriteFile(keyFile, r.Key.PrivateKey, 0o600)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+strings.Join([]string{
			"ssh", "-F", "/dev/null", "-i", keyFile, "-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + r.Key.KnownHostsFile,
			"-o", "BatchMode=yes", "-o", "ConnectTimeout=20",
		}, " "))
	} else {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=/bin/false")
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd, cleanup, nil
}

// run runs git, streaming its output to Logs.
func (r Runner) run(ctx context.Context, dir string, args ...string) error {
	var timeout time.Duration = r.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	var cleanup func()
	var err error
	cmd, cleanup, err = r.command(ctx, dir, args)
	if err != nil {
		return err
	}
	defer cleanup()
	var tail tailBuffer
	var output io.Writer = &tail
	if r.Logs != nil {
		output = io.MultiWriter(&tail, lineWriter{target: r.Logs})
	}
	cmd.Stdout = output
	cmd.Stderr = output
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("git %s: timed out after %s", args[0], timeout)
	}
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, tail.last())
	}
	return nil
}

// output runs git and returns its stdout.
func (r Runner) output(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	var cleanup func()
	var err error
	cmd, cleanup, err = r.command(ctx, dir, args)
	if err != nil {
		return "", err
	}
	defer cleanup()
	var stdout tailBuffer
	var stderr tailBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("git %s: timed out after %s", args[0], timeout)
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, stderr.last())
	}
	return stdout.String(), nil
}

// Commit is the deployed commit.
type Commit struct {
	SHA     string
	Subject string
}

// Clone clones branch of repoURL into dir, which must exist and be empty
// (shallow: only the latest commit).
func (r Runner) Clone(ctx context.Context, dir string, repoURL string, branch string) (Commit, error) {
	var err error = r.check(repoURL)
	if err != nil {
		return Commit{}, err
	}
	err = r.run(ctx, "", "clone", "--progress", "--no-tags", "--single-branch", "--depth", "1",
		"--no-recurse-submodules", "--branch", branch, "--", repoURL, dir)
	if err != nil {
		if strings.Contains(err.Error(), "Remote branch") && strings.Contains(err.Error(), "not found") {
			return Commit{}, ErrNoBranch
		}
		return Commit{}, err
	}
	return r.Head(ctx, dir)
}

// Update fetches branch and resets the working tree to it, removing
// untracked files that aren't ignored (PLANNING.md §5 step 3).
func (r Runner) Update(ctx context.Context, dir string, repoURL string, branch string) (Commit, error) {
	var err error = r.check(repoURL)
	if err != nil {
		return Commit{}, err
	}
	// The remote URL comes from the database, not from .git/config, so a
	// changed file on the NAS can't redirect fetches.
	err = r.run(ctx, dir, "remote", "set-url", "--", "origin", repoURL)
	if err != nil {
		return Commit{}, err
	}
	var ref string = "refs/remotes/origin/" + branch
	err = r.run(ctx, dir, "fetch", "--progress", "--no-tags", "--depth", "1", "--no-recurse-submodules", "--force",
		"origin", "--", "+refs/heads/"+branch+":"+ref)
	if err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return Commit{}, ErrNoBranch
		}
		return Commit{}, err
	}
	err = r.run(ctx, dir, "reset", "--hard", "--no-recurse-submodules", ref, "--")
	if err != nil {
		return Commit{}, err
	}
	err = r.run(ctx, dir, "clean", "-ffd", "--quiet")
	if err != nil {
		return Commit{}, err
	}
	return r.Head(ctx, dir)
}

// Head returns the checked-out commit.
func (r Runner) Head(ctx context.Context, dir string) (Commit, error) {
	var out string
	var err error
	out, err = r.output(ctx, dir, 30*time.Second, "log", "-1", "--no-show-signature", "--format=%H%n%s", "--")
	if err != nil {
		return Commit{}, err
	}
	var sha string
	var subject string
	sha, subject, _ = strings.Cut(strings.TrimRight(out, "\n"), "\n")
	if !shaPattern.MatchString(sha) {
		return Commit{}, fmt.Errorf("git log: unexpected output %q", sha)
	}
	return Commit{SHA: sha, Subject: truncate(subject, 255)}, nil
}

// shaPattern is a full SHA-1 commit id.
var shaPattern *regexp.Regexp = regexp.MustCompile(`^[0-9a-f]{40}$`)

// RemoteHead returns the commit branch points to on the remote, without
// fetching (for the "check" job and the poller).
func (r Runner) RemoteHead(ctx context.Context, repoURL string, branch string) (string, error) {
	var err error = r.check(repoURL)
	if err != nil {
		return "", err
	}
	var out string
	out, err = r.output(ctx, "", lsRemoteTimeout, "ls-remote", "--heads", "--", repoURL, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		var sha string
		var ref string
		var found bool
		sha, ref, found = strings.Cut(line, "\t")
		if found && ref == "refs/heads/"+branch && shaPattern.MatchString(sha) {
			return sha, nil
		}
	}
	return "", ErrNoBranch
}

// DefaultBranch asks the remote for its default branch (the target of HEAD)
// without fetching, for the "Host a site" form.
func (r Runner) DefaultBranch(ctx context.Context, repoURL string) (string, error) {
	var err error = r.check(repoURL)
	if err != nil {
		return "", err
	}
	var out string
	out, err = r.output(ctx, "", lsRemoteTimeout, "ls-remote", "--symref", "--", repoURL, "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		var target string
		var found bool
		target, found = strings.CutPrefix(line, "ref: refs/heads/")
		if !found {
			continue
		}
		var branch string
		branch, _, found = strings.Cut(target, "\tHEAD")
		if found && branchPattern.MatchString(branch) {
			return branch, nil
		}
	}
	return "", ErrNoBranch
}

// check refuses an invalid URL or an SSH URL without a key.
func (r Runner) check(repoURL string) error {
	var kind RepoKind
	var err error
	kind, err = ValidateRepoURL(repoURL)
	if err != nil {
		return err
	}
	if kind == KindSSH && r.Key == nil {
		return ErrNeedsKey
	}
	return nil
}

// truncate cuts s to at most n bytes on a UTF-8 boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// tailBuffer keeps the last maxCapturedOutput bytes written to it.
type tailBuffer struct {
	data []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > maxCapturedOutput {
		t.data = t.data[len(t.data)-maxCapturedOutput:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.data) }

// last returns the last non-empty line, for error messages.
func (t *tailBuffer) last() string {
	var lines []string = strings.Split(strings.TrimSpace(strings.ReplaceAll(string(t.data), "\r", "\n")), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// lineWriter turns git's \r progress updates into separate lines and drops
// repeated percentage updates.
type lineWriter struct {
	target io.Writer
}

func (l lineWriter) Write(p []byte) (int, error) {
	var scanner *bufio.Scanner = bufio.NewScanner(bytes.NewReader(bytes.ReplaceAll(p, []byte("\r"), []byte("\n"))))
	for scanner.Scan() {
		var line string = strings.TrimSpace(scanner.Text())
		if line == "" || (strings.Contains(line, "%") && !strings.Contains(line, "100%") && !strings.Contains(line, "done")) {
			continue
		}
		_, _ = io.WriteString(l.target, line+"\n")
	}
	return len(p), nil
}
