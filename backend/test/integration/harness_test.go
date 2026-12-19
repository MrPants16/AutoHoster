//go:build integration

// Package integration tests AutoHoster against a real MySQL server.
//
// Run with `make test-integration`. The tests start a throwaway MySQL
// container with Docker, or use an existing server when TEST_MYSQL_ROOT_DSN is
// set (e.g. root:password@tcp(127.0.0.1:3306)/). Every test gets its own
// database and MySQL accounts, created with the same SQL as
// `autohoster accounts-sql`, and removed afterwards.
package integration

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/db"
)

// mysqlImage is the MySQL version the tests run against.
const mysqlImage string = "mysql:8.4"

// startupTimeout is how long MySQL may take to become ready.
const startupTimeout time.Duration = 3 * time.Minute

// server is the MySQL server shared by all tests in this package.
var server mysqlServer

// mysqlServer holds the address and root login of the test server.
type mysqlServer struct {
	host         string
	port         uint16
	rootUser     string
	rootPassword string
	containerID  string
}

func TestMain(m *testing.M) {
	var err error
	server, err = startServer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration tests: %v\n", err)
		os.Exit(1)
	}
	var code int = m.Run()
	server.stop()
	os.Exit(code)
}

// startServer uses TEST_MYSQL_ROOT_DSN or starts a MySQL container.
func startServer() (mysqlServer, error) {
	var dsn string = os.Getenv("TEST_MYSQL_ROOT_DSN")
	if dsn != "" {
		var parsed *mysql.Config
		var err error
		parsed, err = mysql.ParseDSN(dsn)
		if err != nil {
			return mysqlServer{}, fmt.Errorf("TEST_MYSQL_ROOT_DSN: %w", err)
		}
		var host string
		var portText string
		host, portText, err = net.SplitHostPort(parsed.Addr)
		if err != nil {
			return mysqlServer{}, fmt.Errorf("TEST_MYSQL_ROOT_DSN address: %w", err)
		}
		var port uint64
		port, err = strconv.ParseUint(portText, 10, 16)
		if err != nil {
			return mysqlServer{}, fmt.Errorf("TEST_MYSQL_ROOT_DSN port: %w", err)
		}
		var existing mysqlServer = mysqlServer{host: host, port: uint16(port), rootUser: parsed.User, rootPassword: parsed.Passwd}
		return existing, existing.waitReady()
	}

	var started mysqlServer = mysqlServer{host: "127.0.0.1", rootUser: "root", rootPassword: randomHex(16)}
	var output []byte
	var err error
	output, err = exec.Command("docker", "run", "--detach", "--rm",
		"--env", "MYSQL_ROOT_PASSWORD="+started.rootPassword,
		"--publish", "127.0.0.1::3306",
		mysqlImage).Output()
	if err != nil {
		return mysqlServer{}, fmt.Errorf("start MySQL container (is Docker running?): %w", err)
	}
	started.containerID = strings.TrimSpace(string(output))

	output, err = exec.Command("docker", "port", started.containerID, "3306/tcp").Output()
	if err != nil {
		started.stop()
		return mysqlServer{}, fmt.Errorf("read container port: %w", err)
	}
	var portText string
	_, portText, err = net.SplitHostPort(strings.TrimSpace(strings.Split(string(output), "\n")[0]))
	if err != nil {
		started.stop()
		return mysqlServer{}, fmt.Errorf("parse container port %q: %w", output, err)
	}
	var port uint64
	port, err = strconv.ParseUint(portText, 10, 16)
	if err != nil {
		started.stop()
		return mysqlServer{}, err
	}
	started.port = uint16(port)

	err = started.waitReady()
	if err != nil {
		started.stop()
		return mysqlServer{}, err
	}
	return started, nil
}

// waitReady waits until root can log in and run a query.
func (s mysqlServer) waitReady() error {
	var deadline time.Time = time.Now().Add(startupTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		var root *sql.DB
		var err error
		root, err = s.openRoot("")
		if err == nil {
			err = root.Ping()
			if err == nil {
				// The MySQL image restarts the server once after its first
				// setup; make sure we are past that.
				var version string
				err = root.QueryRow("SELECT VERSION()").Scan(&version)
			}
			_ = root.Close()
		}
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(time.Second)
	}
	return fmt.Errorf("MySQL did not become ready: %w", lastErr)
}

// stop removes the container if this package started one.
func (s mysqlServer) stop() {
	if s.containerID != "" {
		_ = exec.Command("docker", "rm", "--force", s.containerID).Run()
	}
}

// openRoot opens a root connection (TLS without certificate check, like the
// self-signed certificate of the MySQL image).
func (s mysqlServer) openRoot(databaseName string) (*sql.DB, error) {
	var rootConfig *mysql.Config = mysql.NewConfig()
	rootConfig.Net = "tcp"
	rootConfig.Addr = net.JoinHostPort(s.host, strconv.Itoa(int(s.port)))
	rootConfig.User = s.rootUser
	rootConfig.Passwd = s.rootPassword
	rootConfig.DBName = databaseName
	rootConfig.ParseTime = true
	rootConfig.Loc = time.UTC
	rootConfig.Timeout = 5 * time.Second
	rootConfig.TLS = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} // #nosec G402 -- throwaway test server
	var connector driver.Connector
	var err error
	connector, err = mysql.NewConnector(rootConfig)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

// testDatabase is one test's own database and accounts.
type testDatabase struct {
	settings config.Database
	root     *sql.DB
}

// newTestDatabase creates a database and both accounts for one test, using
// the same statements as `autohoster accounts-sql`.
func newTestDatabase(t *testing.T) testDatabase {
	t.Helper()
	var suffix string = randomHex(6)
	var settings config.Database = config.Database{
		Host:            server.host,
		Port:            server.port,
		Name:            "ahit_" + suffix,
		User:            "ahrt_" + suffix,
		Password:        config.NewSecret([]byte(randomHex(16))),
		MigrateUser:     "ahmig_" + suffix,
		MigratePassword: config.NewSecret([]byte(randomHex(16))),
		TLS:             config.TLSSkipVerify,
	}
	var statements []string
	var err error
	statements, err = db.AccountsSQL(db.AccountsParams{
		DatabaseName:    settings.Name,
		RuntimeUser:     settings.User,
		RuntimePassword: string(settings.Password.Reveal()),
		MigrateUser:     settings.MigrateUser,
		MigratePassword: string(settings.MigratePassword.Reveal()),
		ClientHost:      "%",
		RequireTLS:      true,
	})
	if err != nil {
		t.Fatalf("AccountsSQL: %v", err)
	}

	var root *sql.DB
	root, err = server.openRoot("")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		_, err = root.Exec(statement)
		if err != nil {
			t.Fatalf("setup statement failed: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = root.Exec("DROP DATABASE IF EXISTS `" + settings.Name + "`")
		_, _ = root.Exec("DROP USER IF EXISTS '" + settings.User + "'@'%', '" + settings.MigrateUser + "'@'%'")
		_ = root.Close()
	})
	return testDatabase{settings: settings, root: root}
}

// open connects with one of AutoHoster's accounts.
func (d testDatabase) open(t *testing.T, account db.Account) *sql.DB {
	t.Helper()
	var database *sql.DB
	var err error
	database, err = db.Open(context.Background(), d.settings, account)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// migrate applies all migrations and the runtime grants.
func (d testDatabase) migrate(t *testing.T) {
	t.Helper()
	var migrateDB *sql.DB = d.open(t, db.AccountMigrate)
	var err error
	_, err = db.Migrate(context.Background(), migrateDB, d.settings.Name, d.settings.User, nil)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
}

// rootExec runs a statement as root inside the test database.
func (d testDatabase) rootExec(t *testing.T, statement string, args ...any) sql.Result {
	t.Helper()
	var conn *sql.Conn
	var err error
	conn, err = d.root.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(context.Background(), "USE `"+d.settings.Name+"`")
	if err != nil {
		t.Fatal(err)
	}
	var result sql.Result
	result, err = conn.ExecContext(context.Background(), statement, args...)
	if err != nil {
		t.Fatalf("root: %s: %v", statement, err)
	}
	return result
}

// MySQL error numbers used in the tests.
const (
	errAccessDenied      uint16 = 1045 // login refused
	errDBAccessDenied    uint16 = 1044 // no privileges on the database
	errTableAccessDenied uint16 = 1142 // command denied for a table
	errRowIsReferenced   uint16 = 1451 // foreign key blocks a delete
	errCheckViolated     uint16 = 3819 // CHECK constraint
)

// requireMySQLError fails unless err is a MySQL error with one of the numbers.
func requireMySQLError(t *testing.T, err error, numbers ...uint16) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected MySQL error %v, got success", numbers)
	}
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		t.Fatalf("expected MySQL error %v, got %T: %v", numbers, err, err)
	}
	for _, number := range numbers {
		if mysqlErr.Number == number {
			return
		}
	}
	t.Fatalf("expected MySQL error %v, got %d: %s", numbers, mysqlErr.Number, mysqlErr.Message)
}

// randomHex returns n random bytes as hex.
func randomHex(n int) string {
	var buffer []byte = make([]byte, n)
	_, _ = rand.Read(buffer)
	return hex.EncodeToString(buffer)
}
