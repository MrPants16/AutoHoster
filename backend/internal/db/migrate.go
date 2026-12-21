package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"
)

// migrationFiles holds the SQL migrations, built into the binary.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// mysqlErrNoSuchTable is "Table doesn't exist".
const mysqlErrNoSuchTable uint16 = 1146

// mysqlErrDBAccessDenied is "Access denied for user … to database …": the
// account exists but has no privileges on the database yet.
const mysqlErrDBAccessDenied uint16 = 1044

// NeedsMigrate reports whether err means the runtime account can't use the
// database yet because `autohoster migrate` hasn't run: the tables are
// missing (ErrSchemaOutdated) or the account has no grants yet (migrate
// gives them after creating the tables).
func NeedsMigrate(err error) bool {
	if errors.Is(err, ErrSchemaOutdated) {
		return true
	}
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrDBAccessDenied
}

// ErrSchemaOutdated means the database needs `autohoster migrate`.
var ErrSchemaOutdated error = errors.New("the database schema is not up to date; run: autohoster migrate")

// newProvider creates the goose migration runner.
func newProvider(database *sql.DB, logger *slog.Logger) (*goose.Provider, error) {
	var files fs.FS
	var err error
	files, err = fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	var options []goose.ProviderOption = []goose.ProviderOption{
		goose.WithDisableGlobalRegistry(true),
	}
	if logger != nil {
		options = append(options, goose.WithSlog(logger))
	}
	return goose.NewProvider(goose.DialectMySQL, database, files, options...)
}

// MigrationResult describes one applied migration.
type MigrationResult struct {
	Version int64
	File    string
}

// Migrate applies all pending migrations with the migrate account, then
// gives the runtime account its privileges.
func Migrate(ctx context.Context, migrateDB *sql.DB, databaseName string, runtimeUser string, logger *slog.Logger) ([]MigrationResult, error) {
	var provider *goose.Provider
	var err error
	provider, err = newProvider(migrateDB, logger)
	if err != nil {
		return nil, err
	}
	var results []*goose.MigrationResult
	results, err = provider.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	var applied []MigrationResult
	for _, result := range results {
		applied = append(applied, MigrationResult{Version: result.Source.Version, File: result.Source.Path})
	}
	err = ApplyRuntimeGrants(ctx, migrateDB, databaseName, runtimeUser)
	if err != nil {
		return applied, err
	}
	return applied, nil
}

// MigrateDownAll rolls back every migration. Used by tests only; it deletes
// all data.
func MigrateDownAll(ctx context.Context, migrateDB *sql.DB) error {
	var provider *goose.Provider
	var err error
	provider, err = newProvider(migrateDB, nil)
	if err != nil {
		return err
	}
	_, err = provider.DownTo(ctx, 0)
	return err
}

// MigrationState is one migration and whether it has been applied.
type MigrationState struct {
	Version int64
	File    string
	Applied bool
}

// Status lists every migration and whether it has been applied. It needs the
// migrate account (goose creates its version table if it is missing).
func Status(ctx context.Context, migrateDB *sql.DB) ([]MigrationState, error) {
	var provider *goose.Provider
	var err error
	provider, err = newProvider(migrateDB, nil)
	if err != nil {
		return nil, err
	}
	var statuses []*goose.MigrationStatus
	statuses, err = provider.Status(ctx)
	if err != nil {
		return nil, err
	}
	var states []MigrationState
	for _, status := range statuses {
		states = append(states, MigrationState{
			Version: status.Source.Version,
			File:    status.Source.Path,
			Applied: status.State != goose.StatePending,
		})
	}
	return states, nil
}

// LatestVersion is the newest migration built into this binary, read from
// the file names (00001_name.sql → 1).
func LatestVersion() (int64, error) {
	var entries []fs.DirEntry
	var err error
	entries, err = fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return 0, err
	}
	var latest int64 = 0
	for _, entry := range entries {
		var prefix string
		var found bool
		prefix, _, found = strings.Cut(entry.Name(), "_")
		if !found {
			return 0, fmt.Errorf("migration file %s has no version prefix", entry.Name())
		}
		var version int64
		version, err = strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("migration file %s has no version prefix", entry.Name())
		}
		latest = max(latest, version)
	}
	return latest, nil
}

// CheckSchemaVersion returns ErrSchemaOutdated unless every migration in this
// binary has been applied. It works with the runtime account (read only).
func CheckSchemaVersion(ctx context.Context, database *sql.DB) error {
	var latest int64
	var err error
	latest, err = LatestVersion()
	if err != nil {
		return err
	}
	var current int64
	err = database.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version_id), 0) FROM "+versionTable+" WHERE is_applied = TRUE").Scan(&current)
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrNoSuchTable {
			return ErrSchemaOutdated
		}
		return fmt.Errorf("read schema version: %w", err)
	}
	if current < latest {
		return fmt.Errorf("%w (database is at version %d, this binary needs %d)", ErrSchemaOutdated, current, latest)
	}
	if current > latest {
		return fmt.Errorf("the database schema (version %d) is newer than this binary (version %d); update AutoHoster", current, latest)
	}
	return nil
}
