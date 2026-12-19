// Package db opens MySQL connections, runs the schema migrations and keeps
// the runtime account's privileges in step with the schema.
package db

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/mrpants16/autohoster/backend/internal/config"
)

// Account selects which MySQL account a connection uses.
type Account int

// The two MySQL accounts AutoHoster uses.
const (
	// AccountRuntime is used by serve and executor: data only, no schema changes.
	AccountRuntime Account = iota
	// AccountMigrate is used by `autohoster migrate` to change the schema.
	AccountMigrate
)

// Connection settings shared by every connection.
const (
	connectTimeout  time.Duration = 10 * time.Second
	ioTimeout       time.Duration = 60 * time.Second
	pingTimeout     time.Duration = 10 * time.Second
	maxOpenConns    int           = 20
	maxIdleConns    int           = 10
	connMaxLifetime time.Duration = 5 * time.Minute
	connMaxIdleTime time.Duration = time.Minute
	// sqlMode makes MySQL reject bad data instead of silently changing it.
	sqlMode string = "'TRADITIONAL,ONLY_FULL_GROUP_BY'"
	// collation matches the tables' default.
	collation string = "utf8mb4_0900_ai_ci"
)

// Open connects to MySQL with the given account and checks the connection.
// The connection uses UTC, strict SQL mode and TLS as configured. It never
// allows several statements in one query.
func Open(ctx context.Context, settings config.Database, account Account) (*sql.DB, error) {
	var connectorConfig *mysql.Config
	var err error
	connectorConfig, err = mysqlConfig(settings, account)
	if err != nil {
		return nil, err
	}
	var connector driver.Connector
	connector, err = mysql.NewConnector(connectorConfig)
	if err != nil {
		return nil, fmt.Errorf("mysql settings: %w", err)
	}

	var database *sql.DB = sql.OpenDB(connector)
	database.SetMaxOpenConns(maxOpenConns)
	database.SetMaxIdleConns(maxIdleConns)
	database.SetConnMaxLifetime(connMaxLifetime)
	database.SetConnMaxIdleTime(connMaxIdleTime)

	var pingCtx context.Context
	var cancel context.CancelFunc
	pingCtx, cancel = context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	err = database.PingContext(pingCtx)
	if err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("connect to MySQL at %s as %s: %w", connectorConfig.Addr, connectorConfig.User, err)
	}
	return database, nil
}

// mysqlConfig builds the driver settings. The password is only placed in
// the driver config, never in a DSN string that could end up in a log.
func mysqlConfig(settings config.Database, account Account) (*mysql.Config, error) {
	var connectorConfig *mysql.Config = mysql.NewConfig()
	connectorConfig.Net = "tcp"
	connectorConfig.Addr = net.JoinHostPort(settings.Host, strconv.Itoa(int(settings.Port)))
	connectorConfig.DBName = settings.Name

	switch account {
	case AccountRuntime:
		connectorConfig.User = settings.User
		connectorConfig.Passwd = string(settings.Password.Reveal())
	case AccountMigrate:
		connectorConfig.User = settings.MigrateUser
		connectorConfig.Passwd = string(settings.MigratePassword.Reveal())
	default:
		return nil, fmt.Errorf("unknown database account %d", account)
	}
	if connectorConfig.User == "" || connectorConfig.Passwd == "" {
		return nil, errors.New("database user and password must be set")
	}

	connectorConfig.ParseTime = true
	connectorConfig.Loc = time.UTC
	connectorConfig.Collation = collation
	connectorConfig.Timeout = connectTimeout
	connectorConfig.ReadTimeout = ioTimeout
	connectorConfig.WriteTimeout = ioTimeout
	connectorConfig.MultiStatements = false
	connectorConfig.InterpolateParams = false
	connectorConfig.Params = map[string]string{
		"time_zone": "'+00:00'",
		"sql_mode":  sqlMode,
	}

	var err error
	connectorConfig.TLS, err = tlsConfig(settings)
	if err != nil {
		return nil, err
	}
	return connectorConfig, nil
}

// tlsConfig returns the TLS settings for the configured mode.
func tlsConfig(settings config.Database) (*tls.Config, error) {
	switch settings.TLS {
	case config.TLSVerify:
		var result *tls.Config = &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: settings.Host,
		}
		if settings.TLSCAFile != "" {
			var pemBytes []byte
			var err error
			pemBytes, err = os.ReadFile(settings.TLSCAFile)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", config.KeyDBTLSCAFile, err)
			}
			var pool *x509.CertPool = x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pemBytes) {
				return nil, fmt.Errorf("%s contains no PEM certificates", config.KeyDBTLSCAFile)
			}
			result.RootCAs = pool
		}
		return result, nil
	case config.TLSSkipVerify:
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // #nosec G402 -- chosen with AUTOHOSTER_DB_TLS=skip-verify (local dev); a warning is logged
		}, nil
	case config.TLSOff:
		return nil, nil
	}
	return nil, fmt.Errorf("unknown TLS mode %q", settings.TLS)
}
