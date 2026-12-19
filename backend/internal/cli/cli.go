// Package cli parses the autohoster command line and runs subcommands.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/mrpants16/autohoster/backend/internal/config"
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
	minInviteExpiry     time.Duration = time.Hour
	maxInviteExpiry     time.Duration = 30 * 24 * time.Hour
	maxInviteLabelRunes int           = 100
)

const usageText string = `AutoHoster: pulls, builds and runs your sites.

Usage:
  autohoster [--env-file PATH] <command> [flags]

Commands:
  serve           Run the dashboard (has no Docker access)
  executor        Run the job executor (the only process with Docker access)
  migrate         Apply database migrations
  invite create   Create an invite link (--label NAME [--expires 168h])
  backup          Write an encrypted backup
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
	case "migrate":
		return application.runMigrate(commandArgs)
	case "invite":
		return application.runInvite(commandArgs)
	case "backup":
		return application.runBackup(commandArgs)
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

// runServe starts the dashboard. Until ROADMAP Step 4 it only checks the
// settings and waits for a stop signal.
func (a *app) runServe(ctx context.Context, args []string) int {
	if !a.parseNoFlags("serve", args) {
		return exitUsage
	}
	var logger *slog.Logger
	var code int
	var ok bool
	_, logger, code, ok = a.loadConfig(config.CommandServe)
	if !ok {
		return code
	}
	logger.Info("the dashboard is not built yet (ROADMAP Step 4); waiting for a stop signal")
	<-ctx.Done()
	logger.Info("stopped")
	return exitOK
}

// runExecutor starts the job executor. Until ROADMAP Step 9 it only checks
// the settings and waits for a stop signal.
func (a *app) runExecutor(ctx context.Context, args []string) int {
	if !a.parseNoFlags("executor", args) {
		return exitUsage
	}
	var logger *slog.Logger
	var code int
	var ok bool
	_, logger, code, ok = a.loadConfig(config.CommandExecutor)
	if !ok {
		return code
	}
	logger.Info("the executor is not built yet (ROADMAP Step 9); waiting for a stop signal")
	<-ctx.Done()
	logger.Info("stopped")
	return exitOK
}

// runMigrate applies database migrations (ROADMAP Step 2).
func (a *app) runMigrate(args []string) int {
	if !a.parseNoFlags("migrate", args) {
		return exitUsage
	}
	return a.notBuiltYet(config.CommandMigrate, "migrations", 2)
}

// runInvite handles "invite create" (ROADMAP Step 5).
func (a *app) runInvite(args []string) int {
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
	return a.notBuiltYet(config.CommandInviteCreate, "invite links", 5)
}

// runBackup writes an encrypted backup (ROADMAP Step 15).
func (a *app) runBackup(args []string) int {
	if !a.parseNoFlags("backup", args) {
		return exitUsage
	}
	return a.notBuiltYet(config.CommandBackup, "backups", 15)
}

// notBuiltYet checks the settings for a one-shot command that does nothing
// yet, then fails so no script mistakes it for success.
func (a *app) notBuiltYet(command config.Command, feature string, step int) int {
	var logger *slog.Logger
	var code int
	var ok bool
	_, logger, code, ok = a.loadConfig(command)
	if !ok {
		return code
	}
	logger.Error(fmt.Sprintf("%s are not built yet (ROADMAP Step %d); nothing was changed", feature, step))
	return exitError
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
