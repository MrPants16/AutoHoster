package config

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

// testMasterKey is a valid base64 32-byte key used only in tests.
var testMasterKey string = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// testFolders creates folders for SITES_ROOT, DATA_ROOT and BACKUP_DIR.
type testFolders struct {
	sitesRoot string
	dataRoot  string
	backupDir string
}

func newTestFolders(t *testing.T) testFolders {
	t.Helper()
	var root string = t.TempDir()
	var folders testFolders = testFolders{
		sitesRoot: filepath.Join(root, "sites"),
		dataRoot:  filepath.Join(root, "data"),
		backupDir: filepath.Join(root, "backup"),
	}
	for _, path := range []string{folders.sitesRoot, folders.dataRoot, folders.backupDir} {
		var err error = os.Mkdir(path, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}
	return folders
}

// testRecipient is a real post-quantum age public key (age1pq1…).
var testRecipient string = func() string {
	var identity *age.HybridIdentity
	var err error
	identity, err = age.GenerateHybridIdentity()
	if err != nil {
		panic(err)
	}
	return identity.Recipient().String()
}()

// validEnviron returns settings that pass Validate for every command.
func validEnviron(folders testFolders) []string {
	return []string{
		KeyBaseURL + "=https://autohoster.lan",
		KeyDBPassword + "=runtime-password-123456",
		KeyDBMigratePassword + "=migrate-password-123456",
		KeyMasterKey + "=" + testMasterKey,
		KeySitesRoot + "=" + folders.sitesRoot,
		KeyDataRoot + "=" + folders.dataRoot,
		KeyBackupDir + "=" + folders.backupDir,
		KeyBackupAgeRecipient + "=" + testRecipient,
		"PATH=/usr/bin",
	}
}

// writeEnvFile writes a .env file with mode 0600 and returns its path.
func writeEnvFile(t *testing.T, content string) string {
	t.Helper()
	var path string = filepath.Join(t.TempDir(), ".env")
	var err error = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// problemKeys returns the keys named in a config *Error.
func problemKeys(t *testing.T, err error) []string {
	t.Helper()
	var configErr *Error
	if !errors.As(err, &configErr) {
		t.Fatalf("expected *config.Error, got %T: %v", err, err)
	}
	var keys []string
	for _, problem := range configErr.Problems {
		keys = append(keys, problem.Key)
	}
	return keys
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func TestLoadDefaults(t *testing.T) {
	var settings Config
	var err error
	settings, err = Load(LoadOptions{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.ListenAddr != "127.0.0.1:8080" {
		t.Errorf("ListenAddr = %q", settings.ListenAddr)
	}
	if settings.Database.Port != 3306 || settings.Database.Name != "autohoster" {
		t.Errorf("database defaults wrong: %+v", settings.Database)
	}
	if settings.Database.TLS != TLSVerify {
		t.Errorf("TLS should default to verify, got %q", settings.Database.TLS)
	}
	if settings.LogLevel != slog.LevelInfo || settings.LogFormat != LogFormatText {
		t.Errorf("log defaults wrong: %v %v", settings.LogLevel, settings.LogFormat)
	}
	if settings.SitesRoot != "" {
		t.Errorf("SitesRoot must have no default, got %q", settings.SitesRoot)
	}
}

func TestLoadEnvironmentOverridesFile(t *testing.T) {
	var path string = writeEnvFile(t, KeyLogLevel+"=debug\n"+KeyDBName+"=fromfile\n")
	var settings Config
	var err error
	settings, err = Load(LoadOptions{EnvFile: path, Environ: []string{KeyDBName + "=fromenv"}})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.Database.Name != "fromenv" {
		t.Errorf("environment should win, got %q", settings.Database.Name)
	}
	if settings.LogLevel != slog.LevelDebug {
		t.Errorf("file value should be used, got %v", settings.LogLevel)
	}
	if settings.EnvFile != path {
		t.Errorf("EnvFile = %q, want %q", settings.EnvFile, path)
	}
}

func TestLoadEmptyValueUsesDefault(t *testing.T) {
	var path string = writeEnvFile(t, KeyListenAddr+"=\n")
	var settings Config
	var err error
	settings, err = Load(LoadOptions{EnvFile: path})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.ListenAddr != "127.0.0.1:8080" {
		t.Errorf("empty value should use the default, got %q", settings.ListenAddr)
	}
}

func TestLoadMissingFile(t *testing.T) {
	var missing string = filepath.Join(t.TempDir(), "missing.env")
	var err error
	_, err = Load(LoadOptions{EnvFile: missing})
	if err != nil {
		t.Errorf("missing default file should be allowed: %v", err)
	}
	_, err = Load(LoadOptions{EnvFile: missing, EnvFileRequired: true})
	if err == nil {
		t.Error("missing file given with --env-file should be an error")
	}
}

func TestLoadRejectsWorldReadableFile(t *testing.T) {
	var path string = writeEnvFile(t, KeyLogLevel+"=info\n")
	var err error = os.Chmod(path, 0o644) // #nosec G302 -- the test needs a world-readable file
	if err != nil {
		t.Fatal(err)
	}
	_, err = Load(LoadOptions{EnvFile: path})
	if err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("expected a chmod 600 hint, got %v", err)
	}
}

func TestLoadUnknownKeys(t *testing.T) {
	var path string = writeEnvFile(t, "AUTOHOSTER_SITE_ROOT=/typo\nOTHER_TOOL=1\n")
	var err error
	_, err = Load(LoadOptions{EnvFile: path, Environ: []string{"AUTOHOSTER_LOGLEVEL=debug", "HOME=/root"}})
	var keys []string = problemKeys(t, err)
	for _, want := range []string{"AUTOHOSTER_SITE_ROOT", "OTHER_TOOL", "AUTOHOSTER_LOGLEVEL"} {
		if !containsString(keys, want) {
			t.Errorf("expected a problem for %s, got %v", want, keys)
		}
	}
	if containsString(keys, "HOME") {
		t.Error("non-AutoHoster environment variables must be ignored")
	}
}

func TestLoadInvalidValues(t *testing.T) {
	var cases map[string]string = map[string]string{
		KeyBaseURL:            "http://autohoster.lan",
		KeyListenAddr:         "8080",
		KeyWebhookListenAddr:  "example.com:9000",
		KeyTrustedProxies:     "0.0.0.0/0",
		KeyDBHost:             "bad host",
		KeyDBPort:             "70000",
		KeyDBName:             "auto-hoster",
		KeyDBUser:             "user name",
		KeyDBTLS:              "yes",
		KeyDBTLSCAFile:        "relative/ca.pem",
		KeyMasterKey:          base64.StdEncoding.EncodeToString([]byte("too short")),
		KeySitesRoot:          "relative/sites",
		KeyDataRoot:           "/var/lib/../lib/autohoster",
		KeyDockerHost:         "http://127.0.0.1:2375",
		KeyBackupDir:          "/",
		KeyBackupAgeRecipient: "AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
		KeyTLSKeyFile:         "/etc/autohoster/key.pem",
		KeyLogLevel:           "verbose",
		KeyLogFormat:          "xml",
	}
	for key, value := range cases {
		t.Run(key, func(t *testing.T) {
			var err error
			_, err = Load(LoadOptions{Environ: []string{key + "=" + value}})
			var keys []string = problemKeys(t, err)
			if !containsString(keys, key) {
				t.Errorf("expected a problem for %s=%q, got %v", key, value, keys)
			}
		})
	}
}

func TestLoadValidValues(t *testing.T) {
	var cases map[string]string = map[string]string{
		KeyBaseURL:        "http://localhost:8080",
		KeyListenAddr:     ":8080",
		KeyTrustedProxies: "192.168.1.10, 10.0.0.0/24,fd00::/8",
		KeyDockerHost:     "unix:///run/docker-proxy.sock",
		KeyDBHost:         "db.lan",
	}
	for key, value := range cases {
		var err error
		_, err = Load(LoadOptions{Environ: []string{key + "=" + value}})
		if err != nil {
			t.Errorf("%s=%q should be valid: %v", key, value, err)
		}
	}
}

func TestLoadTrustedProxies(t *testing.T) {
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: []string{KeyTrustedProxies + "=192.168.1.10,10.0.0.0/24"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.TrustedProxies) != 2 || settings.TrustedProxies[0].String() != "192.168.1.10/32" {
		t.Errorf("TrustedProxies = %v", settings.TrustedProxies)
	}
	_, err = Load(LoadOptions{Environ: []string{KeyTrustedProxies + "=10.0.0.5/24"}})
	if err == nil || !strings.Contains(err.Error(), "10.0.0.0/24") {
		t.Errorf("expected a hint for host bits, got %v", err)
	}
}

func TestLoadRejectsOverlappingRoots(t *testing.T) {
	var err error
	_, err = Load(LoadOptions{Environ: []string{KeySitesRoot + "=/mnt/nas/hosted", KeyDataRoot + "=/mnt/nas/hosted/data"}})
	if !containsString(problemKeys(t, err), KeyDataRoot) {
		t.Error("DATA_ROOT inside SITES_ROOT must be rejected")
	}
}

func TestLoadRejectsSameDatabaseUsers(t *testing.T) {
	var err error
	_, err = Load(LoadOptions{Environ: []string{KeyDBMigrateUser + "=autohoster"}})
	if !containsString(problemKeys(t, err), KeyDBMigrateUser) {
		t.Error("runtime and migrate users must differ")
	}
}

func TestLoadErrorNeverShowsSecrets(t *testing.T) {
	var badKey string = "not-base64-SECRETVALUE"
	var err error
	_, err = Load(LoadOptions{Environ: []string{KeyMasterKey + "=" + badKey}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("error leaks the key: %v", err)
	}
}

func TestValidateAllCommands(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: validEnviron(folders)})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, command := range []Command{CommandServe, CommandExecutor, CommandProxy, CommandMigrate, CommandAccountsSQL, CommandInviteCreate, CommandResetCreate, CommandBackup} {
		var warnings []string
		warnings, err = settings.Validate(command)
		if err != nil {
			t.Errorf("%s: %v", command, err)
		}
		if len(warnings) > 0 {
			t.Errorf("%s: unexpected warnings %v", command, warnings)
		}
	}
}

func TestValidateRequiredSettings(t *testing.T) {
	var settings Config
	var err error
	settings, err = Load(LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var cases map[Command][]string = map[Command][]string{
		CommandServe:        {KeyBaseURL, KeyDBPassword, KeyMasterKey, KeySitesRoot},
		CommandExecutor:     {KeyDBPassword, KeyMasterKey, KeySitesRoot, KeyDataRoot},
		CommandProxy:        {KeyDBPassword},
		CommandMigrate:      {KeyDBMigratePassword},
		CommandAccountsSQL:  {KeyDBPassword, KeyDBMigratePassword},
		CommandInviteCreate: {KeyBaseURL, KeyDBPassword},
		CommandResetCreate:  {KeyBaseURL, KeyDBPassword},
		CommandBackup:       {KeyDBPassword, KeyMasterKey, KeyDataRoot, KeyBackupDir, KeyBackupAgeRecipient},
		CommandRestore:      {KeyDBMigratePassword, KeyMasterKey, KeyDataRoot},
		CommandBackupCheck:  {KeyMasterKey},
	}
	for command, wantKeys := range cases {
		_, err = settings.Validate(command)
		var keys []string = problemKeys(t, err)
		for _, want := range wantKeys {
			if !containsString(keys, want) {
				t.Errorf("%s: expected %s to be required, got %v", command, want, keys)
			}
		}
	}
}

func TestValidateMissingFolders(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var environ []string = append(validEnviron(folders), KeySitesRoot+"="+filepath.Join(folders.sitesRoot, "missing"))
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: environ})
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.Validate(CommandServe)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("expected a missing folder error, got %v", err)
	}
}

func TestValidateSitesRootMustBeFolder(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var filePath string = filepath.Join(folders.sitesRoot, "file")
	var err error = os.WriteFile(filePath, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var settings Config
	settings, err = Load(LoadOptions{Environ: append(validEnviron(folders), KeySitesRoot+"="+filePath)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.Validate(CommandExecutor)
	if err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Errorf("expected a not-a-folder error, got %v", err)
	}
}

func TestValidateWarnings(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var environ []string = append(validEnviron(folders),
		KeyListenAddr+"=0.0.0.0:8080",
		KeyDBTLS+"=skip-verify",
		KeyDBPassword+"=short",
	)
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: environ})
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warnings, err = settings.Validate(CommandServe)
	if err != nil {
		t.Fatal(err)
	}
	var joined string = strings.Join(warnings, "\n")
	for _, want := range []string{KeyListenAddr, "skip-verify", KeyDBPassword} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected a warning about %s, got %v", want, warnings)
		}
	}
}

func TestValidateWebhookPortMustDiffer(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: append(validEnviron(folders), KeyWebhookListenAddr+"=0.0.0.0:8080")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.Validate(CommandServe)
	if !containsString(problemKeys(t, err), KeyWebhookListenAddr) {
		t.Error("webhook listener on the dashboard port must be rejected")
	}
}

func TestSummaryHidesSecrets(t *testing.T) {
	var folders testFolders = newTestFolders(t)
	var settings Config
	var err error
	settings, err = Load(LoadOptions{Environ: validEnviron(folders)})
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []Command{CommandServe, CommandExecutor, CommandProxy, CommandMigrate, CommandAccountsSQL, CommandInviteCreate, CommandResetCreate, CommandBackup} {
		var items []SummaryItem = settings.Summary(command)
		if len(items) == 0 {
			t.Errorf("%s: empty summary", command)
		}
		for _, item := range items {
			if strings.Contains(item.Value, "password-123456") || strings.Contains(item.Value, testMasterKey) {
				t.Errorf("%s: summary leaks %s", command, item.Key)
			}
		}
	}
}

func TestEveryCommandHasKeys(t *testing.T) {
	for _, command := range []Command{CommandServe, CommandExecutor, CommandProxy, CommandMigrate, CommandAccountsSQL, CommandInviteCreate, CommandResetCreate, CommandBackup} {
		for _, key := range commandKeys[command] {
			var known bool
			_, known = findKey(key)
			if !known {
				t.Errorf("%s uses unknown key %s", command, key)
			}
		}
	}
}
