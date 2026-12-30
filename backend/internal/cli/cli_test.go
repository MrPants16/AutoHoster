package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/ports"
)

// runResult holds what one Run call printed and returned.
type runResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(ctx context.Context, environ []string, args ...string) runResult {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var code int = Run(ctx, args, &stdout, &stderr, environ)
	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// noEnvFile is the --env-file value that reads no file, so tests ignore any real .env.
const noEnvFile string = ""

// testRecipient makes a post-quantum age public key.
func testRecipient(t *testing.T) string {
	t.Helper()
	var identity *age.HybridIdentity
	var err error
	identity, err = age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return identity.Recipient().String()
}

// validEnviron returns settings that pass every command's checks.
func validEnviron(t *testing.T) []string {
	t.Helper()
	var root string = t.TempDir()
	var sitesRoot string = filepath.Join(root, "sites")
	var dataRoot string = filepath.Join(root, "data")
	var backupDir string = filepath.Join(root, "backup")
	for _, path := range []string{sitesRoot, dataRoot, backupDir} {
		var err error = os.Mkdir(path, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}
	return []string{
		"AUTOHOSTER_BASE_URL=https://autohoster.lan",
		"AUTOHOSTER_DB_PASSWORD=runtime-password-123456",
		"AUTOHOSTER_DB_MIGRATE_PASSWORD=migrate-password-123456",
		"AUTOHOSTER_MASTER_KEY=" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"AUTOHOSTER_SITES_ROOT=" + sitesRoot,
		"AUTOHOSTER_DATA_ROOT=" + dataRoot,
		"AUTOHOSTER_BACKUP_DIR=" + backupDir,
		"AUTOHOSTER_BACKUP_AGE_RECIPIENT=" + testRecipient(t),
	}
}

func TestHelpAndVersion(t *testing.T) {
	var ctx context.Context = context.Background()
	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
		var result runResult = runCLI(ctx, nil, args...)
		if result.code != exitOK || !strings.Contains(result.stdout, "Usage:") {
			t.Errorf("%v: code %d, stdout %q", args, result.code, result.stdout)
		}
	}
	var result runResult = runCLI(ctx, nil, "version")
	if result.code != exitOK || !strings.HasPrefix(result.stdout, "autohoster ") {
		t.Errorf("version: code %d, stdout %q", result.code, result.stdout)
	}
}

func TestUsageErrors(t *testing.T) {
	var ctx context.Context = context.Background()
	var cases [][]string = [][]string{
		{},
		{"nope"},
		{"--unknown-flag", "serve"},
		{"serve", "extra"},
		{"migrate", "--force"},
		{"migrate", "sideways"},
		{"migrate", "status", "extra"},
		{"accounts-sql", "extra"},
		{"accounts-sql", "--nope"},
		{"invite"},
		{"invite", "delete"},
		{"invite", "create"},
		{"invite", "create", "--label", "   "},
		{"invite", "create", "--label", strings.Repeat("a", 101)},
		{"invite", "create", "--label", "bad\x07label"},
		{"invite", "create", "--label", "Sam", "--expires", "10m"},
		{"invite", "create", "--label", "Sam", "--expires", "800h"},
		{"reset"},
		{"reset", "create"},
		{"reset", "create", "--username", "  "},
		{"reset", "create", "--username", "sam", "--expires", "10m"},
		{"reset", "create", "--username", "sam", "--expires", "200h"},
		{"reset", "create", "--username", "sam", "extra"},
	}
	for _, args := range cases {
		var result runResult = runCLI(ctx, nil, args...)
		if result.code != exitUsage {
			t.Errorf("%q: code %d, want %d (stderr %q)", args, result.code, exitUsage, result.stderr)
		}
	}
}

func TestConfigErrorExitCode(t *testing.T) {
	var ctx context.Context = context.Background()
	var result runResult = runCLI(ctx, nil, "--env-file", filepath.Join(t.TempDir(), "missing.env"), "serve")
	if result.code != exitConfig {
		t.Errorf("missing --env-file: code %d, want %d", result.code, exitConfig)
	}

	result = runCLI(ctx, nil, "--env-file", noEnvFile, "serve")
	if result.code != exitConfig || !strings.Contains(result.stderr, "AUTOHOSTER_SITES_ROOT") {
		t.Errorf("missing settings: code %d, stderr %q", result.code, result.stderr)
	}
}

func TestServeFailsWithoutDatabase(t *testing.T) {
	// Port 1 is closed, so the connection is refused at once.
	var environ []string = append(validEnviron(t), "AUTOHOSTER_DB_PORT=1", "AUTOHOSTER_DB_TLS=off")
	var result runResult = runCLI(context.Background(), environ, "--env-file", noEnvFile, "serve")
	if result.code != exitError || !strings.Contains(result.stderr, "connect to MySQL") {
		t.Errorf("code %d, stderr %q", result.code, result.stderr)
	}
	if strings.Contains(result.stderr, "runtime-password-123456") {
		t.Error("output leaks the database password")
	}
	if !strings.Contains(result.stderr, "AUTOHOSTER_SITES_ROOT=") {
		t.Errorf("settings summary missing: %q", result.stderr)
	}
}

// TestExecutorFailsWithoutDatabase: the executor needs MySQL before it
// touches Docker. (Stopping on a signal is tested with a real database in
// test/integration/executor_test.go.)
func TestExecutorFailsWithoutDatabase(t *testing.T) {
	var environ []string = append(validEnviron(t), "AUTOHOSTER_DB_PORT=1", "AUTOHOSTER_DB_TLS=off")
	var result runResult = runCLI(context.Background(), environ, "--env-file", noEnvFile, "executor")
	if result.code != exitError || !strings.Contains(result.stderr, "connect to MySQL") {
		t.Errorf("code %d, stderr %q", result.code, result.stderr)
	}
}

func TestAccountCommandsFailWithoutDatabase(t *testing.T) {
	var environ []string = append(validEnviron(t), "AUTOHOSTER_DB_PORT=1", "AUTOHOSTER_DB_TLS=off")
	var cases [][]string = [][]string{
		{"invite", "create", "--label", "Sam"},
		{"reset", "create", "--username", "sam"},
	}
	for _, args := range cases {
		var fullArgs []string = append([]string{"--env-file", noEnvFile}, args...)
		var result runResult = runCLI(context.Background(), environ, fullArgs...)
		if result.code != exitError || !strings.Contains(result.stderr, "connect to MySQL") {
			t.Errorf("%v: code %d, stderr %q", args, result.code, result.stderr)
		}
		if result.stdout != "" {
			t.Errorf("%v: printed a link without a database: %q", args, result.stdout)
		}
	}
}

func TestBackupFailsWithoutDatabase(t *testing.T) {
	// Port 1 is closed, so the connection is refused at once.
	var environ []string = append(validEnviron(t), "AUTOHOSTER_DB_PORT=1", "AUTOHOSTER_DB_TLS=off")
	var result runResult = runCLI(context.Background(), environ, "--env-file", noEnvFile, "backup")
	if result.code != exitError || !strings.Contains(result.stderr, "connect to MySQL") {
		t.Errorf("code %d, stderr %q", result.code, result.stderr)
	}
}

func TestBackupCheckAndRestoreArguments(t *testing.T) {
	var cases []struct {
		args []string
		want string
	} = []struct {
		args []string
		want string
	}{
		{[]string{"backup", "check"}, "--identity KEYFILE is required"},
		{[]string{"backup", "check", "--identity", "key.txt"}, "exactly one backup folder"},
		{[]string{"backup", "check", "--ignore-owners", "--identity", "key.txt", "dir"}, "flag provided but not defined"},
		{[]string{"restore", "dir"}, "--identity KEYFILE is required"},
		{[]string{"restore", "--identity", "key.txt", "a", "b"}, "exactly one backup folder"},
		{[]string{"backup", "extra"}, "backup"},
	}
	for _, testCase := range cases {
		var fullArgs []string = append([]string{"--env-file", noEnvFile}, testCase.args...)
		var result runResult = runCLI(context.Background(), validEnviron(t), fullArgs...)
		if result.code != exitUsage || !strings.Contains(result.stderr, testCase.want) {
			t.Errorf("%v: code %d, stderr %q", testCase.args, result.code, result.stderr)
		}
	}
}

func TestBackupCheckNeedsTheRightKey(t *testing.T) {
	var keyFile string = filepath.Join(t.TempDir(), "key.txt")
	var identity *age.HybridIdentity
	var err error
	identity, err = age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(keyFile, []byte(identity.String()+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Only the master key is needed (it checks the manifest's signature).
	var result runResult = runCLI(context.Background(), nil, "--env-file", "", "backup", "check", "--identity", keyFile, t.TempDir())
	if result.code != exitConfig || !strings.Contains(result.stderr, "AUTOHOSTER_MASTER_KEY") {
		t.Errorf("no master key: code %d, stderr %q", result.code, result.stderr)
	}
	var environ []string = []string{"AUTOHOSTER_MASTER_KEY=" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))}
	result = runCLI(context.Background(), environ, "--env-file", "", "backup", "check", "--identity", keyFile, t.TempDir())
	if result.code != exitError || !strings.Contains(result.stderr, "manifest.json") {
		t.Errorf("empty folder: code %d, stderr %q", result.code, result.stderr)
	}
	result = runCLI(context.Background(), environ, "--env-file", "", "backup", "check", "--identity", filepath.Join(t.TempDir(), "missing"), t.TempDir())
	if result.code != exitError || !strings.Contains(result.stderr, "key file") {
		t.Errorf("missing key: code %d, stderr %q", result.code, result.stderr)
	}
}

func TestRestoreNeedsRootForOwners(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	var result runResult = runCLI(context.Background(), validEnviron(t), "--env-file", noEnvFile, "restore", "--identity", "key.txt", t.TempDir())
	if result.code != exitError || !strings.Contains(result.stderr, "needs root") {
		t.Errorf("code %d, stderr %q", result.code, result.stderr)
	}
}

func TestEnvFileIsRead(t *testing.T) {
	var environ []string = validEnviron(t)
	var envFile string = filepath.Join(t.TempDir(), ".env")
	var content string = strings.Join(environ, "\n") + "\nAUTOHOSTER_LOG_FORMAT=json\n"
	var err error = os.WriteFile(envFile, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	// The canceled context stops the executor right after the settings
	// are loaded (it can't reach MySQL); only the log format matters here.
	var result runResult = runCLI(ctx, nil, "--env-file", envFile, "executor")
	if !strings.Contains(result.stderr, `"msg":"settings loaded"`) {
		t.Errorf("expected JSON logs from the file setting, got %q", result.stderr)
	}
}

func TestMigrateFailsWithoutDatabase(t *testing.T) {
	// Port 1 is closed, so the connection is refused at once.
	var environ []string = append(validEnviron(t), "AUTOHOSTER_DB_PORT=1", "AUTOHOSTER_DB_TLS=off")
	var result runResult = runCLI(context.Background(), environ, "--env-file", noEnvFile, "migrate")
	if result.code != exitError || !strings.Contains(result.stderr, "connect to MySQL") {
		t.Errorf("code %d, stderr %q", result.code, result.stderr)
	}
	if strings.Contains(result.stderr, "migrate-password-123456") {
		t.Error("error output leaks the password")
	}
}

func TestAccountsSQL(t *testing.T) {
	var environ []string = validEnviron(t)
	var result runResult = runCLI(context.Background(), environ, "--env-file", noEnvFile, "accounts-sql", "--client-host", "%")
	if result.code != exitOK {
		t.Fatalf("code %d, stderr %q", result.code, result.stderr)
	}
	for _, want := range []string{
		"CREATE DATABASE IF NOT EXISTS `autohoster`",
		"CREATE USER IF NOT EXISTS 'autohoster_migrate'@'%' IDENTIFIED BY 'migrate-password-123456' REQUIRE SSL;",
		"ALTER USER 'autohoster'@'%' IDENTIFIED BY 'runtime-password-123456' REQUIRE SSL;",
		"WITH GRANT OPTION;",
	} {
		if !strings.Contains(result.stdout, want) {
			t.Errorf("missing %q in:\n%s", want, result.stdout)
		}
	}
	if strings.Contains(result.stderr, "password-123456") {
		t.Error("stderr (the log) leaks a password")
	}

	result = runCLI(context.Background(), append(environ, "AUTOHOSTER_DB_TLS=off"), "--env-file", noEnvFile, "accounts-sql")
	if !strings.Contains(result.stdout, "@'127.0.0.1' IDENTIFIED BY 'runtime-password-123456' REQUIRE NONE;") {
		t.Errorf("expected REQUIRE NONE and the default host, got:\n%s", result.stdout)
	}

	result = runCLI(context.Background(), append(environ, "AUTOHOSTER_DB_PASSWORD=it's-a-long-password"), "--env-file", noEnvFile, "accounts-sql")
	if result.code != exitConfig || result.stdout != "" {
		t.Errorf("a password with a quote must be refused: code %d, stdout %q", result.code, result.stdout)
	}
}

func TestPortPolicyDeniesOwnPorts(t *testing.T) {
	var settings config.Config = config.Config{
		ListenAddr:        "127.0.0.1:8080",
		WebhookListenAddr: "0.0.0.0:8443",
		DockerHost:        "tcp://127.0.0.1:2385",
		Database:          config.Database{Port: 3307},
	}
	var policy ports.Policy = PortPolicy(settings)
	for _, port := range []uint16{8080, 8443, 2385, 3307, 22, 3306} {
		if _, denied := policy.Denied(port); !denied {
			t.Errorf("port %d not deny-listed", port)
		}
	}
}
