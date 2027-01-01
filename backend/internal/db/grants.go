package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// versionTable is goose's table of applied migrations.
const versionTable string = "goose_db_version"

// runtimeGrant lists what the runtime account may do with one table.
type runtimeGrant struct {
	table      string
	privileges string
}

// runtimeGrants is the full list of the runtime account's privileges. Every
// table must be listed (a test checks this). Notably:
//   - admins: read only. Admins are added and removed by hand in MySQL.
//   - audit_log: read and append, never change or delete.
//   - goose_db_version: read only, to check the schema version at startup.
var runtimeGrants []runtimeGrant = []runtimeGrant{
	{table: "users", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "admins", privileges: "SELECT"},
	{table: "invites", privileges: "SELECT, INSERT, UPDATE"},
	{table: "sessions", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "auth_flows", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "settings", privileges: "SELECT, INSERT, UPDATE"},
	{table: "limit_settings", privileges: "SELECT, INSERT, UPDATE"},
	{table: "deploy_key_drafts", privileges: "SELECT, INSERT, DELETE"},
	{table: "sites", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "deployments", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "jobs", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "deploy_logs", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "site_metrics", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "log_watches", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "container_logs", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "proxy_routes", privileges: "SELECT, INSERT, UPDATE, DELETE"},
	{table: "proxy_state", privileges: "SELECT, INSERT, UPDATE"},
	{table: "audit_log", privileges: "SELECT, INSERT"},
	{table: versionTable, privileges: "SELECT"},
}

// RuntimeGrantTables returns the tables that have a runtime grant.
func RuntimeGrantTables() []string {
	var tables []string
	for _, grant := range runtimeGrants {
		tables = append(tables, grant.table)
	}
	return tables
}

var (
	identifierPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	userPattern       *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	hostPattern       *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9.%_:-]{1,255}$`)
)

// mysqlErrNoSuchUser is "You are not allowed to create a user with GRANT",
// returned when the runtime account doesn't exist.
const mysqlErrNoSuchUser uint16 = 1410

// ApplyRuntimeGrants gives the runtime account its privileges on every table.
// It runs with the migrate account (which has GRANT OPTION on the schema),
// after the migrations, so the tables exist. The runtime account must have
// the same host part as the migrate account; both are created by
// `autohoster accounts-sql`. Running it again changes nothing.
func ApplyRuntimeGrants(ctx context.Context, migrateDB *sql.DB, databaseName string, runtimeUser string) error {
	var currentUser string
	var err error = migrateDB.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&currentUser)
	if err != nil {
		return fmt.Errorf("read current MySQL account: %w", err)
	}
	var separator int = strings.LastIndex(currentUser, "@")
	if separator < 0 {
		return fmt.Errorf("unexpected CURRENT_USER() value %q", currentUser)
	}
	var host string = currentUser[separator+1:]

	var account string
	account, err = quoteAccount(runtimeUser, host)
	if err != nil {
		return err
	}
	if !identifierPattern.MatchString(databaseName) {
		return fmt.Errorf("invalid database name %q", databaseName)
	}

	for _, grant := range runtimeGrants {
		var statement string = fmt.Sprintf("GRANT %s ON `%s`.`%s` TO %s", grant.privileges, databaseName, grant.table, account)
		_, err = migrateDB.ExecContext(ctx, statement)
		if err != nil {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrNoSuchUser {
				return fmt.Errorf("MySQL account %s does not exist; create it first with: autohoster accounts-sql | sudo mysql", account)
			}
			return fmt.Errorf("grant on %s to %s: %w", grant.table, account, err)
		}
	}
	return nil
}

// quoteAccount returns 'user'@'host' after checking both parts.
func quoteAccount(user string, host string) (string, error) {
	if !userPattern.MatchString(user) {
		return "", fmt.Errorf("invalid MySQL user name %q", user)
	}
	if !hostPattern.MatchString(host) {
		return "", fmt.Errorf("invalid MySQL host %q", host)
	}
	return "'" + user + "'@'" + host + "'", nil
}
