// Package cli parses the autohoster command line and runs subcommands.
package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"
	"unicode"

	"filippo.io/age"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/backup"
	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/server"
)

// version is set at build time with -ldflags "-X …/internal/cli.version=…".
var version string = "dev"

// Exit codes.
const (
	exitOK    int = 0
	exitError int = 1
	exitUsage int = 2
	// exitConfig is sysexits' EX_CONFIG; systemd units use
	// RestartPreventExitStatus=78 so bad settings don't cause a restart loop.
	exitConfig int = 78
)

// defaultEnvFile is read from the current folder unless --env-file is given.
const defaultEnvFile string = ".env"

// Invite link lifetimes.
const (
	defaultInviteExpiry time.Duration = 7 * 24 * time.Hour
	minInviteExpiry     time.Duration = accounts.MinInviteLifetime
	maxInviteExpiry     time.Duration = accounts.MaxInviteLifetime
	maxInviteLabelRunes int           = accounts.MaxInviteLabelRunes
)

// Reset link lifetimes.
const (
	minResetExpiry time.Duration = time.Hour
	maxResetExpiry time.Duration = 7 * 24 * time.Hour
)

// cleanupInterval is how often serve deletes expired sessions, half-finished
// logins and unfinished sign-ups.
const cleanupInterval time.Duration = 5 * time.Minute

const usageText string = `AutoHoster: pulls, builds and runs your sites.

Usage:
  autohoster [--env-file PATH] <command> [flags]

Commands:
  serve           Run the dashboard (has no Docker access)
  executor        Run the job executor (the only process with Docker access)
  proxy           Run the port proxy: it owns the sites' ports and sends each
                  one to the site's current container (no Docker access)
  accounts-sql    Print the SQL that creates the MySQL database and accounts
                  (run once: autohoster accounts-sql | sudo mysql)
  migrate         Create or update the tables and the runtime account's grants
  migrate status  List the migrations and whether they are applied
  invite create   Create an invite link (--label NAME [--expires 168h])
  reset create    Create a reset link for an account, admins included
                  (--username NAME [--expires 24h]); its password, 2FA and
                  sessions stop working at once
  backup          Write an encrypted backup to AUTOHOSTER_BACKUP_DIR
  backup check    Check a backup can be restored, without changing anything
                  (--identity KEYFILE FOLDER; needs only AUTOHOSTER_MASTER_KEY)
  restore         Restore a backup into an empty database and data folder
                  (--identity KEYFILE [--ignore-owners] FOLDER)
  version         Print the version
  help            Show this help

Global flags:
  --env-file PATH   Settings file (default ".env" in the current folder).
                    Environment variables with the same name override it.
                    --env-file "" reads no file, only the environment.
`

// app holds what every command needs.
type app struct {
	stdout          io.Writer
	stderr          io.Writer
	environ         []string
	envFile         string
	envFileExplicit bool
}

// Run runs the command line and returns the process exit code.
func Run(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer, environ []string) int {
	var application app = app{stdout: stdout, stderr: stderr, environ: environ}

	var globalFlags *flag.FlagSet = flag.NewFlagSet("autohoster", flag.ContinueOnError)
	globalFlags.SetOutput(io.Discard)
	globalFlags.StringVar(&application.envFile, "env-file", defaultEnvFile, "settings file")
	var err error = globalFlags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, usageText)
		return exitOK
	}
	if err != nil {
		return application.usageError(err.Error())
	}
	globalFlags.Visit(func(setFlag *flag.Flag) {
		if setFlag.Name == "env-file" {
			application.envFileExplicit = true
		}
	})

	var rest []string = globalFlags.Args()
	if len(rest) == 0 {
		_, _ = fmt.Fprint(stderr, usageText)
		return exitUsage
	}

	var commandArgs []string = rest[1:]
	switch rest[0] {
	case "serve":
		return application.runServe(ctx, commandArgs)
	case "executor":
		return application.runExecutor(ctx, commandArgs)
	case "proxy":
		return application.runProxy(ctx, commandArgs)
	case "accounts-sql":
		return application.runAccountsSQL(commandArgs)
	case "migrate":
		return application.runMigrate(ctx, commandArgs)
	case "invite":
		return application.runInvite(ctx, commandArgs)
	case "reset":
		return application.runReset(ctx, commandArgs)
	case "backup":
		return application.runBackup(ctx, commandArgs)
	case "restore":
		return application.runRestore(ctx, commandArgs)
	case "version":
		_, _ = fmt.Fprintf(stdout, "autohoster %s (%s, %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return exitOK
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usageText)
		return exitOK
	default:
		return application.usageError(fmt.Sprintf("unknown command %q", rest[0]))
	}
}

// usageError prints a short error plus a hint and returns exitUsage.
func (a *app) usageError(message string) int {
	_, _ = fmt.Fprintf(a.stderr, "autohoster: %s\nRun 'autohoster help' for usage.\n", message)
	return exitUsage
}

// parseNoFlags rejects flags and arguments for commands that take none.
func (a *app) parseNoFlags(name string, args []string) bool {
	var flags *flag.FlagSet = flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var err error = flags.Parse(args)
	if err != nil {
		a.usageError(name + ": " + err.Error())
		return false
	}
	if flags.NArg() > 0 {
		a.usageError(fmt.Sprintf("%s: unexpected argument %q", name, flags.Arg(0)))
		return false
	}
	return true
}

// loadConfig loads and checks the settings for a command, sets up logging
// and prints the summary. On failure it prints the problems and returns the
// exit code to use.
func (a *app) loadConfig(command config.Command) (config.Config, *slog.Logger, int, bool) {
	var options config.LoadOptions = config.LoadOptions{
		EnvFile:         a.envFile,
		EnvFileRequired: a.envFileExplicit,
		Environ:         a.environ,
	}
	var settings config.Config
	var err error
	settings, err = config.Load(options)
	config.UnsetSecretEnv()
	if err != nil {
		_, _ = fmt.Fprintf(a.stderr, "autohoster: %v\n", err)
		return config.Config{}, nil, exitConfig, false
	}

	var warnings []string
	warnings, err = settings.Validate(command)
	if err != nil {
		_, _ = fmt.Fprintf(a.stderr, "autohoster: %v\n", err)
		return config.Config{}, nil, exitConfig, false
	}

	var logger *slog.Logger = newLogger(a.stderr, settings.LogLevel, settings.LogFormat)
	var source string = settings.EnvFile
	if source == "" {
		source = "(no file, environment only)"
	}
	var attrs []any = []any{slog.String("command", string(command)), slog.String("envFile", source)}
	for _, item := range settings.Summary(command) {
		attrs = append(attrs, slog.String(item.Key, item.Value))
	}
	logger.Info("settings loaded", attrs...)
	for _, warning := range warnings {
		logger.Warn(warning)
	}
	return settings, logger, exitOK, true
}

// newLogger creates the slog logger for the chosen level and format.
func newLogger(output io.Writer, level slog.Level, format config.LogFormat) *slog.Logger {
	var options *slog.HandlerOptions = &slog.HandlerOptions{Level: level}
	if format == config.LogFormatJSON {
		return slog.New(slog.NewJSONHandler(output, options))
	}
	return slog.New(slog.NewTextHandler(output, options))
}

// runServe runs the dashboard until a stop signal arrives.
func (a *app) runServe(ctx context.Context, args []string) int {
	if !a.parseNoFlags("serve", args) {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandServe)
	if !ok {
		return code
	}

	var database *sql.DB
	database, ok = openRuntimeDB(ctx, settings, logger)
	if !ok {
		return exitError
	}
	defer func() { _ = database.Close() }()

	var csrfKey []byte
	var err error
	csrfKey, err = secrets.DeriveKey(settings.MasterKey.Reveal(), csrfKeyPurpose)
	if err != nil {
		logger.Error("derive keys", slog.Any("error", err))
		return exitConfig
	}
	var box *secrets.Box
	box, err = secrets.NewBox(settings.MasterKey.Reveal())
	if err != nil {
		logger.Error("set up encryption", slog.Any("error", err))
		return exitConfig
	}
	var accountService *accounts.Service = accounts.New(accounts.Options{DB: database, Box: box, Logger: logger})
	go accountService.RunCleanup(ctx, cleanupInterval)

	var dashboard *server.Server
	dashboard, err = server.New(server.Options{
		BaseURL:        settings.BaseURL,
		TrustedProxies: settings.TrustedProxies,
		TLSCertFile:    settings.TLSCertFile,
		TLSKeyFile:     settings.TLSKeyFile,
		CSRFKey:        csrfKey,
		DB:             database,
		SitesRoot:      settings.SitesRoot,
		Accounts:       accountService,
		Queries:        store.New(database),
		Ports:          ports.New(ports.Options{DB: database, Policy: PortPolicy(settings)}),
		SQL:            database,
		Git:            gitops.Runner{CAFile: settings.Executor.GitCAFile, KnownHostsFile: settings.Executor.GitKnownHostsFile},
		Box:            box,
		Webhooks:       server.WebhookOptions{ListenAddr: settings.WebhookListenAddr, BaseURL: settings.WebhookBaseURL},
		Uploads: server.UploadLimits{
			MaxFileBytes:  settings.Uploads.MaxFileBytes,
			MaxTotalBytes: settings.Uploads.MaxTotalBytes,
			MaxFiles:      settings.Uploads.MaxFiles,
			MinFreeBytes:  settings.Uploads.MinFreeBytes,
		},
		Logger: logger,
	})
	if err != nil {
		logger.Error("start dashboard", slog.Any("error", err))
		return exitError
	}
	err = dashboard.Run(ctx, settings.ListenAddr, settings.WebhookListenAddr)
	if err != nil {
		logger.Error("dashboard stopped", slog.Any("error", err))
		return exitError
	}
	logger.Info("stopped")
	return exitOK
}

// openRuntimeDB connects with the runtime account and checks that the
// tables are up to date. It logs what went wrong.
func openRuntimeDB(ctx context.Context, settings config.Config, logger *slog.Logger) (*sql.DB, bool) {
	var database *sql.DB
	var err error
	database, err = db.Open(ctx, settings.Database, db.AccountRuntime)
	if err == nil {
		err = db.CheckSchemaVersion(ctx, database)
		if err != nil {
			_ = database.Close()
		}
	}
	if err != nil {
		logger.Error("connect to MySQL", slog.Any("error", err))
		if db.NeedsMigrate(err) {
			logger.Error("the database is not set up or not up to date; run: autohoster migrate")
		}
		return nil, false
	}
	return database, true
}

// csrfKeyPurpose names the key for CSRF tokens derived from the master key.
const csrfKeyPurpose string = "autohoster csrf v1"

// defaultClientHost is the host part of the MySQL accounts: AutoHoster
// connects from the same machine over TCP.
const defaultClientHost string = "127.0.0.1"

// runAccountsSQL prints the statements that create the database and both
// MySQL accounts, for a MySQL administrator to run.
func (a *app) runAccountsSQL(args []string) int {
	var flags *flag.FlagSet = flag.NewFlagSet("accounts-sql", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var clientHost string
	flags.StringVar(&clientHost, "client-host", defaultClientHost,
		"where AutoHoster connects from, as MySQL sees it (an IP, or % for anywhere)")
	var err error = flags.Parse(args)
	if err != nil {
		return a.usageError("accounts-sql: " + err.Error())
	}
	if flags.NArg() > 0 {
		return a.usageError(fmt.Sprintf("accounts-sql: unexpected argument %q", flags.Arg(0)))
	}
	if isTerminal(a.stdout) {
		_, _ = fmt.Fprintln(a.stderr, "autohoster: accounts-sql prints the database passwords, so it won't write to the screen.\n"+
			"Pipe it into MySQL:  autohoster accounts-sql | sudo mysql\n"+
			"or save it to review: autohoster accounts-sql > accounts.sql && chmod 600 accounts.sql")
		return exitUsage
	}

	var settings config.Config
	var code int
	var ok bool
	settings, _, code, ok = a.loadConfig(config.CommandAccountsSQL)
	if !ok {
		return code
	}
	var statements []string
	statements, err = db.AccountsSQL(db.AccountsParams{
		DatabaseName:    settings.Database.Name,
		RuntimeUser:     settings.Database.User,
		RuntimePassword: string(settings.Database.Password.Reveal()),
		MigrateUser:     settings.Database.MigrateUser,
		MigratePassword: string(settings.Database.MigratePassword.Reveal()),
		ClientHost:      clientHost,
		RequireTLS:      settings.Database.TLS != config.TLSOff,
	})
	if err != nil {
		_, _ = fmt.Fprintf(a.stderr, "autohoster: %v\n", err)
		return exitConfig
	}
	_, _ = fmt.Fprint(a.stdout, db.FormatAccountsSQL(statements, settings.Database.Name))
	return exitOK
}

// runMigrate applies the migrations ("migrate" or "migrate up") or lists
// them ("migrate status"), using the migrate account.
func (a *app) runMigrate(ctx context.Context, args []string) int {
	var action string = "up"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = args[0]
		args = args[1:]
	}
	if action != "up" && action != "status" {
		return a.usageError(fmt.Sprintf("migrate: unknown action %q (use up or status)", action))
	}
	if !a.parseNoFlags("migrate "+action, args) {
		return exitUsage
	}

	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandMigrate)
	if !ok {
		return code
	}
	var database *sql.DB
	var err error
	database, err = db.Open(ctx, settings.Database, db.AccountMigrate)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	defer func() { _ = database.Close() }()

	if action == "status" {
		var states []db.MigrationState
		states, err = db.Status(ctx, database)
		if err != nil {
			logger.Error(err.Error())
			return exitError
		}
		for _, state := range states {
			var mark string = "pending"
			if state.Applied {
				mark = "applied"
			}
			_, _ = fmt.Fprintf(a.stdout, "%05d  %-8s %s\n", state.Version, mark, state.File)
		}
		return exitOK
	}

	var results []db.MigrationResult
	results, err = db.Migrate(ctx, database, settings.Database.Name, settings.Database.User, logger)
	for _, result := range results {
		logger.Info("migration applied", slog.Int64("version", result.Version), slog.String("file", result.File))
	}
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	var latest int64
	latest, err = db.LatestVersion()
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	logger.Info("database is up to date", slog.Int64("version", latest), slog.Int("appliedNow", len(results)),
		slog.String("runtimeAccount", settings.Database.User))
	return exitOK
}

// isTerminal reports whether a writer is an interactive terminal.
func isTerminal(writer io.Writer) bool {
	var file *os.File
	var ok bool
	file, ok = writer.(*os.File)
	if !ok {
		return false
	}
	var info os.FileInfo
	var err error
	info, err = file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// runInvite handles "invite create": it prints a one-time sign-up link.
// This is how the first account is made.
func (a *app) runInvite(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "create" {
		return a.usageError("usage: autohoster invite create --label NAME [--expires 168h]")
	}
	var flags *flag.FlagSet = flag.NewFlagSet("invite create", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var label string
	var expires time.Duration
	flags.StringVar(&label, "label", "", "who the invite is for (shown to admins only)")
	flags.DurationVar(&expires, "expires", defaultInviteExpiry, "how long the link works")
	var err error = flags.Parse(args[1:])
	if err != nil {
		return a.usageError("invite create: " + err.Error())
	}
	if flags.NArg() > 0 {
		return a.usageError(fmt.Sprintf("invite create: unexpected argument %q", flags.Arg(0)))
	}
	err = validateInviteLabel(label)
	if err != nil {
		return a.usageError("invite create: --label " + err.Error())
	}
	if expires < minInviteExpiry || expires > maxInviteExpiry {
		return a.usageError(fmt.Sprintf("invite create: --expires must be between %s and %s", minInviteExpiry, maxInviteExpiry))
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandInviteCreate)
	if !ok {
		return code
	}
	var database *sql.DB
	database, ok = openRuntimeDB(ctx, settings, logger)
	if !ok {
		return exitError
	}
	defer func() { _ = database.Close() }()

	var accountService *accounts.Service = accounts.New(accounts.Options{DB: database, Logger: logger})
	var token string
	var expiresAt time.Time
	token, expiresAt, err = accountService.CreateInvite(ctx, strings.TrimSpace(label), expires, nil, accounts.Client{IP: audit.SourceCLI})
	if err != nil {
		logger.Error("create invite", slog.Any("error", err))
		return exitError
	}
	logger.Info("invite created; the link works once", slog.String("label", strings.TrimSpace(label)), slog.String("expires", expiresAt.Format(time.RFC3339)))
	_, _ = fmt.Fprintln(a.stdout, settings.BaseURL+"/register?invite="+token)
	return exitOK
}

// runReset handles "reset create": it clears an account's password, 2FA
// and sessions and prints a one-time link to set them up again. Unlike the
// dashboard, it also works for admins (it needs shell access to the server).
func (a *app) runReset(ctx context.Context, args []string) int {
	var usage string = "usage: autohoster reset create --username NAME [--expires 24h]"
	if len(args) == 0 || args[0] != "create" {
		return a.usageError(usage)
	}
	var flags *flag.FlagSet = flag.NewFlagSet("reset create", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var username string
	var expires time.Duration
	flags.StringVar(&username, "username", "", "the account to reset")
	flags.DurationVar(&expires, "expires", accounts.DefaultResetLifetime, "how long the link works")
	var err error = flags.Parse(args[1:])
	if err != nil {
		return a.usageError("reset create: " + err.Error())
	}
	if flags.NArg() > 0 {
		return a.usageError(fmt.Sprintf("reset create: unexpected argument %q", flags.Arg(0)))
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return a.usageError("reset create: --username is required")
	}
	if expires < minResetExpiry || expires > maxResetExpiry {
		return a.usageError(fmt.Sprintf("reset create: --expires must be between %s and %s", minResetExpiry, maxResetExpiry))
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandResetCreate)
	if !ok {
		return code
	}
	var database *sql.DB
	database, ok = openRuntimeDB(ctx, settings, logger)
	if !ok {
		return exitError
	}
	defer func() { _ = database.Close() }()

	var accountService *accounts.Service = accounts.New(accounts.Options{DB: database, Logger: logger})
	var token string
	var expiresAt time.Time
	token, expiresAt, err = accountService.CreateResetLink(ctx, username, expires, nil, accounts.Client{IP: audit.SourceCLI})
	if errors.Is(err, accounts.ErrNotFound) {
		logger.Error("no active account with this username", slog.String("username", username))
		return exitError
	}
	if err != nil {
		logger.Error("create reset link", slog.Any("error", err))
		return exitError
	}
	logger.Info("reset link created; the account's password, 2FA and sessions no longer work", slog.String("username", username), slog.String("expires", expiresAt.Format(time.RFC3339)))
	_, _ = fmt.Fprintln(a.stdout, settings.BaseURL+"/reset?token="+token)
	return exitOK
}

// runBackup writes an encrypted backup (ROADMAP Step 15), or checks one
// with "backup check".
func (a *app) runBackup(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "check" {
		return a.runBackupCheck(args[1:])
	}
	if !a.parseNoFlags("backup", args) {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandBackup)
	if !ok {
		return code
	}
	var database *sql.DB
	var err error
	database, err = db.Open(ctx, settings.Database, db.AccountRuntime)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	defer func() { _ = database.Close() }()
	var started time.Time = time.Now()
	var result backup.Result
	var macKey []byte
	macKey, ok = manifestKey(settings, logger)
	if !ok {
		return exitError
	}
	result, err = backup.Run(ctx, backup.Options{
		DB:        database,
		DataRoot:  settings.DataRoot,
		Dir:       settings.BackupDir,
		Recipient: settings.BackupAgeRecipient,
		MACKey:    macKey,
		Keep:      settings.BackupKeep,
		Logger:    logger,
	})
	if err != nil {
		logger.Error("backup failed; nothing was written", slog.Any("error", err))
		return exitError
	}
	if !result.Manifest.PostQuantum {
		logger.Warn(backupKeyWarning)
	}
	if result.Manifest.Data.Skipped > 0 {
		logger.Warn("some entries were skipped (sockets, pipes, devices, files that changed while read, or folders that aren't a site's)",
			slog.Int("skipped", result.Manifest.Data.Skipped))
	}
	logger.Info("backup written",
		slog.String("path", result.Path),
		slog.Int64("schemaVersion", result.Manifest.SchemaVersion),
		slog.Int64("databaseBytes", result.Manifest.Files[backup.DatabaseFile].Bytes),
		slog.Int64("dataBytes", result.Manifest.Files[backup.DataFile].Bytes),
		slog.Int("sites", result.Manifest.Data.Sites),
		slog.Int("files", result.Manifest.Data.Files),
		slog.Int("removedOld", len(result.Removed)),
		slog.Duration("took", time.Since(started).Round(time.Millisecond)))
	return exitOK
}

// backupKeyWarning is logged when backups use a classic age key.
const backupKeyWarning string = "the backup key is a classic X25519 key: a future quantum computer could decrypt backups kept until then. " +
	"Make a post-quantum key pair with age-keygen (age 1.4 or newer; the public key starts with age1pq1) and put it in " + config.KeyBackupAgeRecipient

// manifestKey derives the key that signs backup manifests.
func manifestKey(settings config.Config, logger *slog.Logger) ([]byte, bool) {
	var key []byte
	var err error
	key, err = secrets.DeriveKey(settings.MasterKey.Reveal(), backup.MACPurpose)
	if err != nil {
		logger.Error(err.Error())
		return nil, false
	}
	return key, true
}

// backupArgs parses --identity KEYFILE [extra flags] FOLDER.
type backupArgs struct {
	identityFile string
	ignoreOwners bool
	folder       string
}

// parseBackupArgs parses the flags of "backup check" and "restore".
func (a *app) parseBackupArgs(name string, args []string, allowIgnoreOwners bool) (backupArgs, bool) {
	var parsed backupArgs
	var flags *flag.FlagSet = flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&parsed.identityFile, "identity", "", "age private key file")
	if allowIgnoreOwners {
		flags.BoolVar(&parsed.ignoreOwners, "ignore-owners", false, "restore files as the current user")
	}
	var err error = flags.Parse(args)
	if err != nil {
		a.usageError(name + ": " + err.Error())
		return parsed, false
	}
	if parsed.identityFile == "" {
		a.usageError(name + ": --identity KEYFILE is required (the age private key that matches AUTOHOSTER_BACKUP_AGE_RECIPIENT)")
		return parsed, false
	}
	if flags.NArg() != 1 {
		a.usageError(name + ": give exactly one backup folder")
		return parsed, false
	}
	parsed.folder = flags.Arg(0)
	return parsed, true
}

// readIdentities reads an age private key file.
func readIdentities(path string) ([]age.Identity, error) {
	var file *os.File
	var err error
	file, err = os.Open(path) // #nosec G304 -- the key file named by the admin
	if err != nil {
		return nil, fmt.Errorf("open the key file: %w", err)
	}
	defer func() { _ = file.Close() }()
	var identities []age.Identity
	identities, err = age.ParseIdentities(file)
	if err != nil {
		return nil, fmt.Errorf("read the key file: %w", err)
	}
	return identities, nil
}

// runBackupCheck decrypts and reads a backup without writing anything.
func (a *app) runBackupCheck(args []string) int {
	var parsed backupArgs
	var ok bool
	parsed, ok = a.parseBackupArgs("backup check", args, false)
	if !ok {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	settings, logger, code, ok = a.loadConfig(config.CommandBackupCheck)
	if !ok {
		return code
	}
	var macKey []byte
	macKey, ok = manifestKey(settings, logger)
	if !ok {
		return exitError
	}
	var identities []age.Identity
	var err error
	identities, err = readIdentities(parsed.identityFile)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	var result backup.CheckResult
	result, err = backup.Check(parsed.folder, identities, macKey)
	if err != nil {
		logger.Error("the backup can't be restored", slog.Any("error", err))
		return exitError
	}
	if !result.Manifest.PostQuantum {
		logger.Warn(backupKeyWarning)
	}
	_, _ = fmt.Fprintf(a.stdout, "backup OK: created %s, schema version %d, %d SQL statements, %d sites, %d files, %d bytes of data\n",
		result.Manifest.Created.Format(time.RFC3339), result.Manifest.SchemaVersion, result.Statements,
		result.Data.Sites, result.Data.Files, result.Data.Bytes)
	return exitOK
}

// runRestore restores a backup into an empty database and an empty data
// folder, then gives the runtime account its grants and brings the schema
// up to this binary's version.
func (a *app) runRestore(ctx context.Context, args []string) int {
	var parsed backupArgs
	var ok bool
	parsed, ok = a.parseBackupArgs("restore", args, true)
	if !ok {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	settings, logger, code, ok = a.loadConfig(config.CommandRestore)
	if !ok {
		return code
	}
	var keepOwners bool = !parsed.ignoreOwners
	if keepOwners && os.Geteuid() != 0 {
		logger.Error("restore needs root to give the files their owners back (sudo); use --ignore-owners only for a test restore")
		return exitError
	}
	var identities []age.Identity
	var err error
	identities, err = readIdentities(parsed.identityFile)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	var macKey []byte
	macKey, ok = manifestKey(settings, logger)
	if !ok {
		return exitError
	}
	var manifest backup.Manifest
	manifest, err = backup.ReadManifest(parsed.folder, macKey)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	var latest int64
	latest, err = db.LatestVersion()
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	if manifest.SchemaVersion > latest {
		logger.Error(fmt.Sprintf("the backup's schema (version %d) is newer than this binary (version %d); restore with the AutoHoster version that wrote it", manifest.SchemaVersion, latest))
		return exitError
	}
	var database *sql.DB
	database, err = db.Open(ctx, settings.Database, db.AccountMigrate)
	if err != nil {
		logger.Error(err.Error())
		return exitError
	}
	defer func() { _ = database.Close() }()
	var result backup.RestoreResult
	result, err = backup.Restore(ctx, backup.RestoreOptions{
		Path:       parsed.folder,
		Identities: identities,
		DB:         database,
		DataRoot:   settings.DataRoot,
		KeepOwners: keepOwners,
		MACKey:     macKey,
	})
	if err != nil {
		logger.Error("restore failed", slog.Any("error", err))
		return exitError
	}
	logger.Info("backup restored", slog.Int("statements", result.Statements), slog.Int("sites", result.Data.Sites),
		slog.Int("files", result.Data.Files), slog.Int64("bytes", result.Data.Bytes))
	// The same as "autohoster migrate": newer migrations, then the grants.
	var results []db.MigrationResult
	results, err = db.Migrate(ctx, database, settings.Database.Name, settings.Database.User, logger)
	for _, migration := range results {
		logger.Info("migration applied", slog.Int64("version", migration.Version), slog.String("file", migration.File))
	}
	if err != nil {
		logger.Error("the backup is restored, but updating the schema failed; fix the error and run autohoster migrate", slog.Any("error", err))
		return exitError
	}
	logger.Info("restore complete; start the executor, then serve. Images and containers aren't in backups: deploy (or rebuild) every site once")
	return exitOK
}

// PortPolicy is the port deny-list for these settings: the base ports plus
// AutoHoster's own (dashboard, webhook listener, MySQL, Docker API), so no
// site is ever given one of them.
func PortPolicy(settings config.Config) ports.Policy {
	return ports.NewPolicy(map[uint16]string{
		ports.PortOf(settings.ListenAddr):        "AutoHoster dashboard",
		ports.PortOf(settings.WebhookListenAddr): "AutoHoster webhooks",
		settings.Database.Port:                   "MySQL",
		ports.PortOf(settings.DockerHost):        "Docker API",
	})
}

// validateInviteLabel checks the label of an invite link.
func validateInviteLabel(label string) error {
	var trimmed string = strings.TrimSpace(label)
	if trimmed == "" {
		return errors.New("is required")
	}
	if len([]rune(trimmed)) > maxInviteLabelRunes {
		return fmt.Errorf("may be at most %d characters", maxInviteLabelRunes)
	}
	for _, char := range trimmed {
		if unicode.IsControl(char) {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}
