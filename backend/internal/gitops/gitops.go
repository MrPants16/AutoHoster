// Package gitops runs git for the executor (PLANNING.md §5, §9.4, §9.5):
// never through a shell, always with an argument list and "--" before
// user-supplied values, only https and ssh, no hooks, no prompts, a timeout
// on every command.
package gitops

import (
	"bufio"
	"bytes"
	"context"
	_ "embed" // the pinned host keys
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	ErrTimeout       error = errors.New("the repository didn't answer in time")
	ErrKeyRefused    error = errors.New("the git host refused the deploy key: add the site's public key to the repository (read-only is enough)")
	ErrUnknownHost   error = errors.New("the git host's SSH key isn't known here, or it changed: an admin has to add it to the file in AUTOHOSTER_GIT_KNOWN_HOSTS_FILE")
)

// pinnedHosts are the host keys of the public git hosts.
//
//go:embed known_hosts
var pinnedHosts []byte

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
	PrivateKey []byte // OpenSSH private key
}

// Runner runs git commands.
type Runner struct {
	Key     *SSHKey       // nil for https repositories
	Timeout time.Duration // per command; DefaultTimeout when 0
	Logs    io.Writer     // receives git's progress output, line by line
	CAFile  string        // extra CA bundle for https (a self-hosted git server with its own CA)
	// KnownHostsFile has the SSH host keys of other git hosts than the
	// pinned ones. Host keys are always checked; an unknown host is refused.
	KnownHostsFile string
}

// WithKey returns the runner with a deploy key (nil or empty: none).
func (r Runner) WithKey(privateKey []byte) Runner {
	r.Key = nil
	if len(privateKey) > 0 {
		r.Key = &SSHKey{PrivateKey: privateKey}
	}
	return r
}

// writeKnownHosts writes the accepted host keys for one command.
func (r Runner) writeKnownHosts(file string) error {
	var known []byte = bytes.Clone(pinnedHosts)
	if r.KnownHostsFile != "" {
		var extra []byte
		var err error
		extra, err = os.ReadFile(r.KnownHostsFile)
		if err != nil {
			return fmt.Errorf("known hosts: %w", err)
		}
		known = append(append(known, '\n'), extra...)
	}
	return os.WriteFile(file, known, 0o600) // #nosec G703 -- a file in the command's own temporary folder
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
		var keyFile string = filepath.Join(home, "deploy_key")
		var hostsFile string = filepath.Join(home, "known_hosts")
		err = os.WriteFile(keyFile, r.Key.PrivateKey, 0o600)
		if err == nil {
			err = r.writeKnownHosts(hostsFile)
		}
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+strings.Join([]string{
			"ssh", "-F", "/dev/null", "-i", keyFile, "-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + hostsFile,
			"-o", "GlobalKnownHostsFile=/dev/null", "-o", "UpdateHostKeys=no", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20",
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
		return fmt.Errorf("git %s (%s): %w", args[0], timeout, ErrTimeout)
	}
	if err != nil {
		return gitError(args[0], err, tail.String(), tail.last())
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
		return "", fmt.Errorf("git %s (%s): %w", args[0], timeout, ErrTimeout)
	}
	if err != nil {
		return "", gitError(args[0], err, stderr.String(), stderr.last())
	}
	return stdout.String(), nil
}

// gitError explains a failed git command; SSH's two common failures get
// their own errors.
func gitError(command string, err error, output string, last string) error {
	switch {
	case strings.Contains(output, "Host key verification failed"):
		return ErrUnknownHost
	case strings.Contains(output, "Permission denied (publickey"):
		return ErrKeyRefused
	}
	return fmt.Errorf("git %s: %w: %s", command, err, last)
}

// IsSetupError reports an error that only a change to the site, its key or
// the server's settings fixes, so retrying is pointless.
func IsSetupError(err error) bool {
	return errors.Is(err, ErrNoBranch) || errors.Is(err, ErrInvalidURL) || errors.Is(err, ErrInvalidBranch) ||
		errors.Is(err, ErrNeedsKey) || errors.Is(err, ErrKeyRefused) || errors.Is(err, ErrUnknownHost)
}

// Explain says in one sentence, for the site's owner, why a repository
// can't be used. It never shows what the remote host sent.
func Explain(err error) string {
	switch {
	case errors.Is(err, ErrNoBranch):
		return "the branch doesn't exist in the repository"
	case errors.Is(err, ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout.Error()
	case IsSetupError(err):
		for _, known := range []error{ErrInvalidURL, ErrInvalidBranch, ErrNeedsKey, ErrKeyRefused, ErrUnknownHost} {
			if errors.Is(err, known) {
				return known.Error()
			}
		}
	}
	return "the repository can't be reached; check its address, and for a private one that its deploy key is added"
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

// Limits of Peek.
const (
	peekTimeout   time.Duration = 15 * time.Second
	peekMaxBytes  int64         = 64 << 20 // downloaded, for servers that ignore the filter
	peekMaxFiles  int           = 5000
	peekFileBytes int           = 48 << 10
)

// Peek lists the files of a branch's newest commit and reads the named ones
// (those that exist and are small), to suggest a site type. Nothing is
// checked out: only the file list is downloaded, and then the few files.
func (r Runner) Peek(ctx context.Context, repoURL string, branch string, read []string) ([]string, map[string]string, error) {
	var err error = r.check(repoURL)
	if err != nil {
		return nil, nil, err
	}
	var dir string
	dir, err = os.MkdirTemp("", "autohoster-peek-")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, peekTimeout)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if folderBytes(dir) > peekMaxBytes {
				cancel()
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	var problem = func(cause error) error {
		if ctx.Err() != nil {
			return fmt.Errorf("git: %w", ErrTimeout) // or too large
		}
		return cause
	}
	r.Logs = nil
	err = r.run(ctx, "", "clone", "--quiet", "--no-checkout", "--no-tags", "--single-branch", "--depth", "1", "--filter=blob:none",
		"--no-recurse-submodules", "--branch", branch, "--", repoURL, dir)
	if err != nil {
		if strings.Contains(err.Error(), "Remote branch") && strings.Contains(err.Error(), "not found") {
			return nil, nil, ErrNoBranch
		}
		return nil, nil, problem(err)
	}
	var listing string
	listing, err = r.output(ctx, dir, peekTimeout, "ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return nil, nil, problem(err)
	}
	// Only the end of a very long list is kept, so its first entry may be
	// half a name. The root files matter most and are listed on their own.
	var root string
	root, err = r.output(ctx, dir, peekTimeout, "ls-tree", "-z", "--name-only", "HEAD")
	if err != nil {
		return nil, nil, problem(err)
	}
	var files []string
	var known map[string]bool = map[string]bool{}
	for _, name := range strings.Split(root+listing, "\x00") {
		if name != "" && !known[name] && len(files) < peekMaxFiles {
			known[name] = true
			files = append(files, name)
		}
	}
	var contents map[string]string = map[string]string{}
	for _, name := range read {
		if !known[name] {
			continue
		}
		var text string
		text, err = r.output(ctx, dir, peekTimeout, "cat-file", "blob", "HEAD:"+name)
		if err == nil && len(text) <= peekFileBytes {
			contents[name] = text
		}
	}
	return files, contents, problem(nil)
}

// folderBytes adds up the files of a folder.
func folderBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // a file git just moved away: ignore it
		}
		var info fs.FileInfo
		info, err = entry.Info()
		if err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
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
