// Package config loads AutoHoster's settings from a .env file and the
// environment, and checks them before anything starts.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
)

// Command is a subcommand of the autohoster binary. Each command needs a
// different set of settings.
type Command string

// The commands that read settings.
const (
	CommandServe        Command = "serve"
	CommandExecutor     Command = "executor"
	CommandProxy        Command = "proxy"
	CommandMigrate      Command = "migrate"
	CommandAccountsSQL  Command = "accounts-sql"
	CommandInviteCreate Command = "invite create"
	CommandResetCreate  Command = "reset create"
	CommandBackup       Command = "backup"
	CommandRestore      Command = "restore"
	CommandBackupCheck  Command = "backup check"
)

// TLSMode says how AutoHoster connects to MySQL.
type TLSMode string

// The MySQL TLS modes.
const (
	// TLSVerify uses TLS and checks the server certificate (the default).
	TLSVerify TLSMode = "verify"
	// TLSSkipVerify uses TLS without checking the certificate (local dev only).
	TLSSkipVerify TLSMode = "skip-verify"
	// TLSOff sends everything unencrypted (only for MySQL on the same machine).
	TLSOff TLSMode = "off"
)

// LogFormat is the log output format.
type LogFormat string

// The log formats.
const (
	LogFormatText LogFormat = "text"
	LogFormatJSON LogFormat = "json"
)

// masterKeyBytes is the length of the AES-256 master key.
const masterKeyBytes int = 32

// minPasswordLength is the length below which a database password gets a warning.
const minPasswordLength int = 16

var (
	dbNamePattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	dbUserPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	dbHostPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9.:\-\[\]]{1,253}$`)
)

// Database holds the MySQL connection settings.
type Database struct {
	Host            string
	Port            uint16
	Name            string
	User            string
	Password        Secret
	MigrateUser     string
	MigratePassword Secret
	TLS             TLSMode
	TLSCAFile       string
}

// Config holds every setting after parsing.
type Config struct {
	// EnvFile is the .env file the settings came from ("" if none was read).
	EnvFile string

	BaseURL           string
	ListenAddr        string
	WebhookListenAddr string
	WebhookBaseURL    string // public address of the webhook listener; "" = not known
	TrustedProxies    []netip.Prefix
	// TLSCertFile and TLSKeyFile make the dashboard serve HTTPS itself
	// (both or neither).
	TLSCertFile string
	TLSKeyFile  string

	Database Database

	MasterKey Secret

	SitesRoot string
	DataRoot  string

	DockerHost string

	// Executor holds the executor's settings (ROADMAP Steps 9–10).
	Executor Executor

	// Uploads holds the limits of the Files panel (ROADMAP Step 12).
	Uploads Uploads

	BackupDir          string
	BackupAgeRecipient string
	// BackupKeep is how many backups are kept in BackupDir.
	BackupKeep int

	LogLevel  slog.Level
	LogFormat LogFormat

	// values holds the raw text of every setting, used for the summary.
	values map[string]string
}

// Executor holds the executor's settings.
type Executor struct {
	Workers       int        // jobs run at the same time
	SiteBindAddr  netip.Addr // address the sites' ports are published on
	SiteMemoryMB  int        // memory limit per site container
	SiteCPUs      float64    // CPU limit per site container
	SitePids      int        // process limit per site container
	BuildMemoryMB int        // memory limit of build steps
	BuildTimeout  time.Duration
	HealthTimeout time.Duration
	GitCAFile     string // extra CA bundle for a self-hosted git server
	// GitKnownHostsFile has SSH host keys of git hosts other than GitHub,
	// GitLab and Bitbucket.
	GitKnownHostsFile string
	// MonitorInterval is how often every site's status and usage are read.
	MonitorInterval time.Duration
	// MetricsRetention is how long usage samples are kept.
	MetricsRetention time.Duration
}

// bytesPerMB converts the *_MB settings.
const bytesPerMB int64 = 1 << 20

// Uploads holds the limits of the Files panel (PLANNING.md §9.9).
type Uploads struct {
	MaxFileBytes  int64 // largest single file
	MaxTotalBytes int64 // largest upload (all files together)
	MaxFiles      int   // most files in one upload
	MinFreeBytes  int64 // space that must stay free on the NAS after an upload
}

// Problem is one invalid or missing setting.
type Problem struct {
	Key     string
	Message string
}

// Error lists every problem found, so they can all be fixed at once.
type Error struct {
	Source   string
	Problems []Problem
}

// Error formats the problems as a readable list.
func (e *Error) Error() string {
	var builder strings.Builder
	builder.WriteString("invalid settings")
	if e.Source != "" {
		builder.WriteString(" (from ")
		builder.WriteString(e.Source)
		builder.WriteString(" and the environment)")
	}
	builder.WriteString(":")
	for _, problem := range e.Problems {
		builder.WriteString("\n  - ")
		if problem.Key != "" {
			builder.WriteString(problem.Key)
			builder.WriteString(": ")
		}
		builder.WriteString(problem.Message)
	}
	return builder.String()
}

// LoadOptions says where to read settings from.
type LoadOptions struct {
	// EnvFile is the path of the .env file. Empty means: don't read a file.
	EnvFile string
	// EnvFileRequired makes a missing .env file an error.
	EnvFileRequired bool
	// Environ is the process environment as KEY=VALUE (os.Environ()).
	// AUTOHOSTER_* values here override the .env file.
	Environ []string
}

// Load reads the .env file and the environment and parses every setting
// that is set. It checks the format of each value; Validate checks which
// settings a command needs.
func Load(options LoadOptions) (Config, error) {
	var config Config = Config{values: make(map[string]string)}
	var problems []Problem

	if options.EnvFile != "" {
		var fileValues map[string]string
		var err error
		fileValues, err = readDotEnvFile(options.EnvFile)
		switch {
		case errors.Is(err, errDotEnvMissing):
			if options.EnvFileRequired {
				return Config{}, fmt.Errorf("settings file %s does not exist", options.EnvFile)
			}
		case err != nil:
			return Config{}, err
		default:
			config.EnvFile = options.EnvFile
			for key, value := range fileValues {
				var known bool
				_, known = findKey(key)
				if !known {
					problems = append(problems, Problem{Key: key, Message: "unknown setting in " + options.EnvFile + " (typo?)"})
					continue
				}
				config.values[key] = value
			}
		}
	}

	for _, entry := range options.Environ {
		var key string
		var value string
		var found bool
		key, value, found = strings.Cut(entry, "=")
		if !found || !strings.HasPrefix(key, keyPrefix) {
			continue
		}
		var known bool
		_, known = findKey(key)
		if !known {
			problems = append(problems, Problem{Key: key, Message: "unknown setting in the environment (typo?)"})
			continue
		}
		config.values[key] = value
	}

	for _, spec := range allKeys {
		if strings.TrimSpace(config.values[spec.name]) == "" {
			config.values[spec.name] = spec.defaultValue
		}
	}

	problems = append(problems, config.parse()...)
	if len(problems) > 0 {
		slices.SortStableFunc(problems, func(a Problem, b Problem) int { return strings.Compare(a.Key, b.Key) })
		return Config{}, &Error{Source: config.EnvFile, Problems: problems}
	}
	return config, nil
}

// UnsetSecretEnv removes secret settings from this process's environment
// after loading, so programs started later (git, docker compose) don't
// inherit them.
func UnsetSecretEnv() {
	for _, name := range SecretKeyNames() {
		_ = os.Unsetenv(name)
	}
}

// parse converts the raw values into typed fields.
func (c *Config) parse() []Problem {
	var problems []Problem
	var add func(key string, err error) = func(key string, err error) {
		if err != nil {
			problems = append(problems, Problem{Key: key, Message: err.Error()})
		}
	}
	var err error

	c.BaseURL, err = parseBaseURL(c.values[KeyBaseURL])
	add(KeyBaseURL, err)
	c.ListenAddr, err = parseListenAddr(c.values[KeyListenAddr])
	add(KeyListenAddr, err)
	c.WebhookListenAddr, err = parseListenAddr(c.values[KeyWebhookListenAddr])
	add(KeyWebhookListenAddr, err)
	if c.values[KeyWebhookBaseURL] != "" {
		c.WebhookBaseURL, err = parseWebhookBaseURL(c.values[KeyWebhookBaseURL])
		add(KeyWebhookBaseURL, err)
	}
	c.TrustedProxies, err = parseTrustedProxies(c.values[KeyTrustedProxies])
	add(KeyTrustedProxies, err)
	c.TLSCertFile, err = parsePath(c.values[KeyTLSCertFile])
	add(KeyTLSCertFile, err)
	c.TLSKeyFile, err = parsePath(c.values[KeyTLSKeyFile])
	add(KeyTLSKeyFile, err)
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		add(KeyTLSKeyFile, fmt.Errorf("set both %s and %s, or neither", KeyTLSCertFile, KeyTLSKeyFile))
	}

	c.Database.Host, err = parseMatch(c.values[KeyDBHost], dbHostPattern, "must be a host name or IP address")
	add(KeyDBHost, err)
	c.Database.Port, err = parsePort(c.values[KeyDBPort])
	add(KeyDBPort, err)
	c.Database.Name, err = parseMatch(c.values[KeyDBName], dbNamePattern, "may only use A-Z, a-z, 0-9 and _ (max 64)")
	add(KeyDBName, err)
	c.Database.User, err = parseMatch(c.values[KeyDBUser], dbUserPattern, "may only use A-Z, a-z, 0-9, _ . - (max 32)")
	add(KeyDBUser, err)
	c.Database.MigrateUser, err = parseMatch(c.values[KeyDBMigrateUser], dbUserPattern, "may only use A-Z, a-z, 0-9, _ . - (max 32)")
	add(KeyDBMigrateUser, err)
	c.Database.Password = NewSecret([]byte(c.values[KeyDBPassword]))
	c.Database.MigratePassword = NewSecret([]byte(c.values[KeyDBMigratePassword]))
	if c.Database.User != "" && c.Database.User == c.Database.MigrateUser {
		add(KeyDBMigrateUser, errors.New("must be a different MySQL account than "+KeyDBUser))
	}
	c.Database.TLS, err = parseTLSMode(c.values[KeyDBTLS])
	add(KeyDBTLS, err)
	c.Database.TLSCAFile, err = parsePath(c.values[KeyDBTLSCAFile])
	add(KeyDBTLSCAFile, err)
	if c.Database.TLSCAFile != "" && c.Database.TLS != TLSVerify {
		add(KeyDBTLSCAFile, fmt.Errorf("is only used when %s=%s", KeyDBTLS, TLSVerify))
	}

	c.MasterKey, err = parseMasterKey(c.values[KeyMasterKey])
	add(KeyMasterKey, err)

	c.SitesRoot, err = parsePath(c.values[KeySitesRoot])
	add(KeySitesRoot, err)
	c.DataRoot, err = parsePath(c.values[KeyDataRoot])
	add(KeyDataRoot, err)
	if c.SitesRoot != "" && c.DataRoot != "" && pathsOverlap(c.SitesRoot, c.DataRoot) {
		add(KeyDataRoot, fmt.Errorf("must not be inside %s or contain it (site data stays on this server's own disk)", KeySitesRoot))
	}

	c.DockerHost, err = parseDockerHost(c.values[KeyDockerHost])
	add(KeyDockerHost, err)
	c.Executor.Workers, err = parseIntRange(c.values[KeyExecutorWorkers], 1, 16)
	add(KeyExecutorWorkers, err)
	c.Executor.SiteBindAddr, err = parseBindAddr(c.values[KeySiteBindAddr])
	add(KeySiteBindAddr, err)
	c.Executor.SiteMemoryMB, err = parseIntRange(c.values[KeySiteMemoryMB], 32, 262144)
	add(KeySiteMemoryMB, err)
	c.Executor.SiteCPUs, err = parseCPUs(c.values[KeySiteCPUs])
	add(KeySiteCPUs, err)
	c.Executor.SitePids, err = parseIntRange(c.values[KeySitePids], 16, 65536)
	add(KeySitePids, err)
	c.Executor.BuildMemoryMB, err = parseIntRange(c.values[KeyBuildMemoryMB], 256, 262144)
	add(KeyBuildMemoryMB, err)
	var minutes int
	minutes, err = parseIntRange(c.values[KeyBuildTimeoutMin], 1, 240)
	add(KeyBuildTimeoutMin, err)
	c.Executor.BuildTimeout = time.Duration(minutes) * time.Minute
	var seconds int
	seconds, err = parseIntRange(c.values[KeyHealthTimeoutSec], 5, 600)
	add(KeyHealthTimeoutSec, err)
	c.Executor.HealthTimeout = time.Duration(seconds) * time.Second
	seconds, err = parseIntRange(c.values[KeyMonitorIntervalSec], 5, 60)
	add(KeyMonitorIntervalSec, err)
	c.Executor.MonitorInterval = time.Duration(seconds) * time.Second
	var days int
	days, err = parseIntRange(c.values[KeyMetricsRetentionDays], 1, 90)
	add(KeyMetricsRetentionDays, err)
	c.Executor.MetricsRetention = time.Duration(days) * 24 * time.Hour
	c.Executor.GitCAFile, err = parsePath(c.values[KeyGitCAFile])
	add(KeyGitCAFile, err)
	c.Executor.GitKnownHostsFile, err = parsePath(c.values[KeyGitKnownHostsFile])
	add(KeyGitKnownHostsFile, err)

	var megabytes int
	megabytes, err = parseIntRange(c.values[KeyUploadMaxFileMB], 1, 102400)
	add(KeyUploadMaxFileMB, err)
	c.Uploads.MaxFileBytes = int64(megabytes) * bytesPerMB
	megabytes, err = parseIntRange(c.values[KeyUploadMaxTotalMB], 1, 1048576)
	add(KeyUploadMaxTotalMB, err)
	c.Uploads.MaxTotalBytes = int64(megabytes) * bytesPerMB
	if err == nil && c.Uploads.MaxFileBytes > c.Uploads.MaxTotalBytes {
		add(KeyUploadMaxFileMB, fmt.Errorf("must not be larger than %s", KeyUploadMaxTotalMB))
	}
	c.Uploads.MaxFiles, err = parseIntRange(c.values[KeyUploadMaxFiles], 1, 100000)
	add(KeyUploadMaxFiles, err)
	megabytes, err = parseIntRange(c.values[KeyUploadMinFreeMB], 0, 1048576)
	add(KeyUploadMinFreeMB, err)
	c.Uploads.MinFreeBytes = int64(megabytes) * bytesPerMB

	c.BackupDir, err = parsePath(c.values[KeyBackupDir])
	add(KeyBackupDir, err)
	c.BackupAgeRecipient, err = parseAgeRecipient(c.values[KeyBackupAgeRecipient])
	add(KeyBackupAgeRecipient, err)
	c.BackupKeep, err = parseIntRange(c.values[KeyBackupKeep], 1, 365)
	add(KeyBackupKeep, err)

	c.LogLevel, err = parseLogLevel(c.values[KeyLogLevel])
	add(KeyLogLevel, err)
	c.LogFormat, err = parseLogFormat(c.values[KeyLogFormat])
	add(KeyLogFormat, err)

	return problems
}

// Validate checks that everything the command needs is set and that the
// folders and files it uses exist. It returns warnings for settings that
// work but are risky.
func (c Config) Validate(command Command) ([]string, error) {
	var problems []Problem
	var warnings []string
	var require func(key string, isSet bool) = func(key string, isSet bool) {
		if !isSet {
			problems = append(problems, Problem{Key: key, Message: "is required for " + string(command)})
		}
	}
	var requireDir func(key string, path string) = func(key string, path string) {
		require(key, path != "")
		if path == "" {
			return
		}
		var err error = checkDir(path)
		if err != nil {
			problems = append(problems, Problem{Key: key, Message: err.Error()})
		}
	}
	var usesRuntimeDB bool = command != CommandMigrate && command != CommandAccountsSQL && command != CommandRestore && command != CommandBackupCheck

	switch command {
	case CommandServe:
		require(KeyBaseURL, c.BaseURL != "")
		require(KeyMasterKey, c.MasterKey.IsSet())
		requireDir(KeySitesRoot, c.SitesRoot)
		if c.WebhookListenAddr != "" && samePort(c.ListenAddr, c.WebhookListenAddr) {
			problems = append(problems, Problem{Key: KeyWebhookListenAddr, Message: "must use a different port than " + KeyListenAddr})
		}
		if listensOnAllInterfaces(c.ListenAddr) {
			warnings = append(warnings, KeyListenAddr+" listens on every network interface; make sure the firewall only lets your LAN/VPN reach it")
		}
		for _, file := range [][2]string{{KeyTLSCertFile, c.TLSCertFile}, {KeyTLSKeyFile, c.TLSKeyFile}} {
			if file[1] == "" {
				continue
			}
			var err error = checkFile(file[1])
			if err != nil {
				problems = append(problems, Problem{Key: file[0], Message: err.Error()})
			}
		}
		if c.TLSCertFile == "" && len(c.TrustedProxies) == 0 && !loopbackOnly(c.ListenAddr) {
			warnings = append(warnings, "the dashboard serves plain HTTP on a network address: set "+KeyTLSCertFile+" and "+KeyTLSKeyFile+
				", or put it behind your HTTPS reverse proxy and set "+KeyTrustedProxies)
		}
	case CommandExecutor:
		require(KeyMasterKey, c.MasterKey.IsSet())
		requireDir(KeySitesRoot, c.SitesRoot)
		requireDir(KeyDataRoot, c.DataRoot)
	case CommandProxy:
		// Only the database.
	case CommandMigrate:
		require(KeyDBMigratePassword, c.Database.MigratePassword.IsSet())
		if len(c.Database.MigratePassword.Reveal()) > 0 && len(c.Database.MigratePassword.Reveal()) < minPasswordLength {
			warnings = append(warnings, fmt.Sprintf("%s is shorter than %d characters", KeyDBMigratePassword, minPasswordLength))
		}
	case CommandAccountsSQL:
		require(KeyDBPassword, c.Database.Password.IsSet())
		require(KeyDBMigratePassword, c.Database.MigratePassword.IsSet())
	case CommandInviteCreate, CommandResetCreate:
		require(KeyBaseURL, c.BaseURL != "")
	case CommandBackup:
		require(KeyMasterKey, c.MasterKey.IsSet())
		requireDir(KeyDataRoot, c.DataRoot)
		requireDir(KeyBackupDir, c.BackupDir)
		require(KeyBackupAgeRecipient, c.BackupAgeRecipient != "")
	case CommandRestore:
		require(KeyMasterKey, c.MasterKey.IsSet())
		require(KeyDBMigratePassword, c.Database.MigratePassword.IsSet())
		requireDir(KeyDataRoot, c.DataRoot)
	case CommandBackupCheck:
		require(KeyMasterKey, c.MasterKey.IsSet())
	default:
		return nil, fmt.Errorf("unknown command %q", command)
	}

	if usesRuntimeDB {
		require(KeyDBPassword, c.Database.Password.IsSet())
		if len(c.Database.Password.Reveal()) > 0 && len(c.Database.Password.Reveal()) < minPasswordLength {
			warnings = append(warnings, fmt.Sprintf("%s is shorter than %d characters", KeyDBPassword, minPasswordLength))
		}
	}
	if (command == CommandServe || command == CommandExecutor) && c.Executor.GitKnownHostsFile != "" {
		var err error = checkFile(c.Executor.GitKnownHostsFile)
		if err != nil {
			problems = append(problems, Problem{Key: KeyGitKnownHostsFile, Message: err.Error()})
		}
	}
	if c.Database.TLSCAFile != "" {
		var err error = checkFile(c.Database.TLSCAFile)
		if err != nil {
			problems = append(problems, Problem{Key: KeyDBTLSCAFile, Message: err.Error()})
		}
	}
	switch c.Database.TLS {
	case TLSSkipVerify:
		warnings = append(warnings, KeyDBTLS+"=skip-verify does not check the MySQL certificate; use it only for the local dev database")
	case TLSOff:
		warnings = append(warnings, KeyDBTLS+"=off sends database traffic unencrypted; use it only when MySQL runs on this machine")
	case TLSVerify:
	}

	if len(problems) > 0 {
		return warnings, &Error{Source: c.EnvFile, Problems: problems}
	}
	return warnings, nil
}

// SummaryItem is one line of the settings summary.
type SummaryItem struct {
	Key   string
	Value string
}

// Summary lists the settings a command uses. Secrets show only whether they
// are set.
func (c Config) Summary(command Command) []SummaryItem {
	var items []SummaryItem
	for _, key := range commandKeys[command] {
		var spec keySpec
		spec, _ = findKey(key)
		var value string = c.values[key]
		switch {
		case spec.secret && value != "":
			value = "(set)"
		case value == "":
			value = "(not set)"
		}
		items = append(items, SummaryItem{Key: key, Value: value})
	}
	return items
}

// parseBaseURL checks the address people open the dashboard at.
func parseBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var parsed *url.URL
	var err error
	parsed, err = url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return "", errors.New("must be a full address like https://autohoster.lan")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("must be only scheme and host (and port), without a path, user, query or #")
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return "", errors.New("must use https:// (http:// is only allowed for localhost)")
		}
	default:
		return "", errors.New("must start with https://")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// parseWebhookBaseURL checks the address git hosts send webhooks to. Plain
// http:// is fine on a LAN: deliveries are signed and hold no secret.
func parseWebhookBaseURL(raw string) (string, error) {
	var parsed *url.URL
	var err error
	parsed, err = url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", errors.New("must be a full address like https://hooks.example.com")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("must be only scheme and host (and port), without a path, user, query or #")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// parseListenAddr checks a host:port to listen on.
func parseListenAddr(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var host string
	var portText string
	var err error
	host, portText, err = net.SplitHostPort(raw)
	if err != nil {
		return "", errors.New("must be host:port, e.g. 127.0.0.1:8080 or :8080")
	}
	if host != "" && host != "localhost" {
		var parseErr error
		_, parseErr = netip.ParseAddr(host)
		if parseErr != nil {
			return "", errors.New("host must be an IP address, localhost or empty (all interfaces)")
		}
	}
	_, err = parsePort(portText)
	if err != nil {
		return "", err
	}
	return raw, nil
}

// parsePort parses a TCP port number (1–65535).
func parsePort(raw string) (uint16, error) {
	var port uint64
	var err error
	port, err = strconv.ParseUint(raw, 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("must be a port number from 1 to 65535")
	}
	return uint16(port), nil
}

// parseTrustedProxies parses a comma-separated list of IPs and CIDR ranges.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for part := range strings.SplitSeq(raw, ",") {
		var item string = strings.TrimSpace(part)
		if item == "" {
			continue
		}
		var prefix netip.Prefix
		var err error
		if strings.Contains(item, "/") {
			prefix, err = netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("%q is not an IP address or CIDR range", item)
			}
			if prefix != prefix.Masked() {
				return nil, fmt.Errorf("%q has host bits set; did you mean %s?", item, prefix.Masked())
			}
		} else {
			var addr netip.Addr
			addr, err = netip.ParseAddr(item)
			if err != nil {
				return nil, fmt.Errorf("%q is not an IP address or CIDR range", item)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%q would trust every address", item)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

// parseMatch checks a value against a pattern. Empty is allowed here.
func parseMatch(raw string, pattern *regexp.Regexp, message string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !pattern.MatchString(raw) {
		return "", errors.New(message)
	}
	return raw, nil
}

// parseTLSMode parses the MySQL TLS mode.
func parseTLSMode(raw string) (TLSMode, error) {
	var mode TLSMode = TLSMode(raw)
	switch mode {
	case TLSVerify, TLSSkipVerify, TLSOff:
		return mode, nil
	}
	return "", fmt.Errorf("must be %s, %s or %s", TLSVerify, TLSSkipVerify, TLSOff)
}

// parseAgeRecipient checks an age public key: post-quantum (age1pq1…,
// what age-keygen 1.4 makes) or classic X25519 (age1…). Never a private key.
func parseAgeRecipient(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.HasPrefix(strings.ToUpper(raw), "AGE-SECRET-KEY-") {
		return "", errors.New("is a private key; put only the public key (age1…) here and keep the private key off this server")
	}
	var recipients []age.Recipient
	var err error
	recipients, err = age.ParseRecipients(strings.NewReader(raw)) //nolint:staticcheck // classic keys stay accepted (Ubuntu 24.04 ships age 1.1.1); backups warn about them
	if err != nil || len(recipients) != 1 || strings.ContainsAny(raw, "\n#") {
		return "", errors.New("must be one age public key (age1pq1… or age1…)")
	}
	return raw, nil
}

// parseMasterKey decodes the base64 master key and checks its length.
func parseMasterKey(raw string) (Secret, error) {
	if raw == "" {
		return Secret{}, nil
	}
	var key []byte
	var err error
	key, err = base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) != masterKeyBytes {
		return Secret{}, fmt.Errorf("must be %d random bytes in base64; create one with: openssl rand -base64 %d", masterKeyBytes, masterKeyBytes)
	}
	var allZero bool = true
	for _, value := range key {
		if value != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return Secret{}, errors.New("must be random, not all zeros")
	}
	return NewSecret(key), nil
}

// parsePath checks that a path is absolute and already clean.
func parsePath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !filepath.IsAbs(raw) {
		return "", errors.New("must be an absolute path (starting with /)")
	}
	if filepath.Clean(raw) != raw {
		return "", fmt.Errorf("must be written plainly as %s", filepath.Clean(raw))
	}
	if raw == string(filepath.Separator) {
		return "", errors.New("must not be /")
	}
	return raw, nil
}

// parseIntRange parses a whole number between low and high.
func parseIntRange(raw string, low int, high int) (int, error) {
	var value int
	var err error
	value, err = strconv.Atoi(raw)
	if err != nil || value < low || value > high {
		return 0, fmt.Errorf("must be a whole number from %d to %d", low, high)
	}
	return value, nil
}

// parseCPUs parses a CPU limit such as 0.5 or 2.
func parseCPUs(raw string) (float64, error) {
	var value float64
	var err error
	value, err = strconv.ParseFloat(raw, 64)
	if err != nil || value < 0.1 || value > 256 {
		return 0, errors.New("must be a number of CPUs from 0.1 to 256, e.g. 1 or 0.5")
	}
	return value, nil
}

// parseBindAddr parses the IP address the sites' ports are published on.
func parseBindAddr(raw string) (netip.Addr, error) {
	var addr netip.Addr
	var err error
	addr, err = netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, errors.New("must be an IP address, e.g. 0.0.0.0 (all interfaces) or the LAN address the reverse proxy connects to")
	}
	return addr, nil
}

// parseDockerHost checks the address of the docker-socket-proxy.
func parseDockerHost(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var parsed *url.URL
	var err error
	parsed, err = url.Parse(raw)
	if err != nil {
		return "", errors.New("must be tcp://host:port or unix:///path")
	}
	switch parsed.Scheme {
	case "tcp":
		var portText string
		_, portText, err = net.SplitHostPort(parsed.Host)
		if err != nil || parsed.Path != "" {
			return "", errors.New("must be tcp://host:port, e.g. tcp://127.0.0.1:2375")
		}
		_, err = parsePort(portText)
		if err != nil {
			return "", err
		}
	case "unix":
		if parsed.Host != "" || !filepath.IsAbs(parsed.Path) {
			return "", errors.New("must be unix:///absolute/path")
		}
	default:
		return "", errors.New("must start with tcp:// or unix://")
	}
	return raw, nil
}

// parseLogLevel parses debug, info, warn or error.
func parseLogLevel(raw string) (slog.Level, error) {
	switch raw {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, errors.New("must be debug, info, warn or error")
}

// parseLogFormat parses text or json.
func parseLogFormat(raw string) (LogFormat, error) {
	var format LogFormat = LogFormat(raw)
	switch format {
	case LogFormatText, LogFormatJSON:
		return format, nil
	}
	return "", errors.New("must be text or json")
}

// checkDir checks that a path exists and is a folder.
func checkDir(path string) error {
	var info fs.FileInfo
	var err error
	info, err = os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("folder %s does not exist", path)
	}
	if err != nil {
		return fmt.Errorf("can't open %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", path)
	}
	return nil
}

// checkFile checks that a path exists and is a regular file.
func checkFile(path string) error {
	var info fs.FileInfo
	var err error
	info, err = os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("file %s does not exist", path)
	}
	if err != nil {
		return fmt.Errorf("can't open %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

// pathsOverlap reports whether one clean absolute path is inside the other.
func pathsOverlap(first string, second string) bool {
	var separator string = string(filepath.Separator)
	return first == second ||
		strings.HasPrefix(first, second+separator) ||
		strings.HasPrefix(second, first+separator)
}

// samePort reports whether two listen addresses use the same port.
func samePort(first string, second string) bool {
	var firstPort string
	var secondPort string
	_, firstPort, _ = net.SplitHostPort(first)
	_, secondPort, _ = net.SplitHostPort(second)
	return firstPort != "" && firstPort == secondPort
}

// listensOnAllInterfaces reports whether an address binds every interface.
func listensOnAllInterfaces(addr string) bool {
	var host string
	var err error
	host, _, err = net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	var ip netip.Addr
	ip, err = netip.ParseAddr(host)
	return err == nil && ip.IsUnspecified()
}

// loopbackOnly reports whether a listen address is reachable only from this
// machine.
func loopbackOnly(addr string) bool {
	var host string
	var err error
	host, _, err = net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return isLoopbackHost(host)
}

// isLoopbackHost reports whether a host name is this machine.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	var ip netip.Addr
	var err error
	ip, err = netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
