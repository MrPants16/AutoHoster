// Package backup writes and restores AutoHoster's backups (PLANNING.md
// §3.2): a dump of the MySQL database and a copy of the sites' persistent
// data folders, each compressed and encrypted with age to a public key
// before it is written. The server only ever has the public key, so its
// backups can't be read with anything found on it. Site folders on the NAS
// are not part of it (the NAS snapshots them), and neither is the master
// key, which is kept apart from the backups on purpose.
package backup

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Dump limits.
const (
	// insertBatchRows and insertBatchBytes cap one INSERT statement, well
	// below MySQL's default max_allowed_packet (64 MiB).
	insertBatchRows  int = 500
	insertBatchBytes int = 1 << 20
	// dumpHeader starts every dump; LoadDump refuses files without it.
	dumpHeader string = "-- AutoHoster database dump v1"
)

// statementEnd ends every statement of a dump: a semicolon at the end of a
// line. No value contains one at a line end: every string is written as a
// hex literal.
const statementEnd string = ";\n"

// DumpDatabase writes every table of the connection's database as SQL: the
// CREATE TABLE statements (with their AUTO_INCREMENT counters, so ids are
// never handed out twice after a restore) and the rows. All tables are
// read in one consistent snapshot, so the dump never holds half of a
// transaction. The runtime account is enough: it may SELECT every table.
func DumpDatabase(ctx context.Context, database *sql.DB, now time.Time, w io.Writer) error {
	var conn *sql.Conn
	var err error
	conn, err = database.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()
	// Times are read and written in UTC, the same as every AutoHoster
	// connection.
	_, err = conn.ExecContext(ctx, "SET time_zone = '+00:00'")
	if err != nil {
		return fmt.Errorf("set time zone: %w", err)
	}
	_, err = conn.ExecContext(ctx, "SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	if err != nil {
		return fmt.Errorf("set isolation level: %w", err)
	}
	_, err = conn.ExecContext(ctx, "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY")
	if err != nil {
		return fmt.Errorf("start snapshot: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }()

	var tables []string
	tables, err = listTables(ctx, conn)
	if err != nil {
		return err
	}
	var out *bufio.Writer = bufio.NewWriterSize(w, 1<<16)
	var header string = dumpHeader + ", " + now.UTC().Format(time.RFC3339) + "\n" +
		"SET NAMES utf8mb4" + statementEnd +
		"SET FOREIGN_KEY_CHECKS = 0" + statementEnd +
		"SET UNIQUE_CHECKS = 0" + statementEnd +
		"SET time_zone = '+00:00'" + statementEnd +
		"SET SQL_MODE = CONCAT(@@SESSION.sql_mode, ',NO_AUTO_VALUE_ON_ZERO')" + statementEnd
	_, err = out.WriteString(header)
	if err != nil {
		return err
	}
	for _, table := range tables {
		err = dumpTable(ctx, conn, table, out)
		if err != nil {
			return fmt.Errorf("dump table %s: %w", table, err)
		}
	}
	_, err = out.WriteString("SET UNIQUE_CHECKS = 1" + statementEnd + "SET FOREIGN_KEY_CHECKS = 1" + statementEnd + "-- end of dump\n")
	if err != nil {
		return err
	}
	return out.Flush()
}

// listTables returns the base tables of the current database.
func listTables(ctx context.Context, conn *sql.Conn) ([]string, error) {
	var rows *sql.Rows
	var err error
	rows, err = conn.QueryContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		err = rows.Scan(&name)
		if err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

// quoteIdentifier quotes a table or column name.
func quoteIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// dumpTable writes one table's CREATE TABLE and its rows.
func dumpTable(ctx context.Context, conn *sql.Conn, table string, out *bufio.Writer) error {
	var name string
	var create string
	var err error = conn.QueryRowContext(ctx, "SHOW CREATE TABLE "+quoteIdentifier(table)).Scan(&name, &create)
	if err != nil {
		return fmt.Errorf("read its definition: %w", err)
	}
	if strings.Contains(create, statementEnd) || strings.HasSuffix(create, ";") {
		return errors.New("its definition contains a statement end")
	}
	_, err = out.WriteString("\nDROP TABLE IF EXISTS " + quoteIdentifier(table) + statementEnd + create + statementEnd)
	if err != nil {
		return err
	}

	var rows *sql.Rows
	rows, err = conn.QueryContext(ctx, "SELECT * FROM "+quoteIdentifier(table)) // #nosec G202 -- a table name from information_schema, quoted
	if err != nil {
		return fmt.Errorf("read rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var columns []*sql.ColumnType
	columns, err = rows.ColumnTypes()
	if err != nil {
		return err
	}
	var names []string = make([]string, 0, len(columns))
	for _, column := range columns {
		names = append(names, quoteIdentifier(column.Name()))
	}
	var insertStart string = "INSERT INTO " + quoteIdentifier(table) + " (" + strings.Join(names, ", ") + ") VALUES\n"
	var values []any = make([]any, len(columns))
	var pointers []any = make([]any, len(columns))
	for index := range values {
		pointers[index] = &values[index]
	}
	var batch strings.Builder
	var batchRows int = 0
	var flush func() error = func() error {
		if batchRows == 0 {
			return nil
		}
		var _, writeErr = out.WriteString(insertStart + batch.String() + statementEnd)
		batch.Reset()
		batchRows = 0
		return writeErr
	}
	for rows.Next() {
		err = rows.Scan(pointers...)
		if err != nil {
			return err
		}
		if batchRows > 0 {
			batch.WriteString(",\n")
		}
		batch.WriteByte('(')
		for index, value := range values {
			if index > 0 {
				batch.WriteString(", ")
			}
			var literal string
			literal, err = sqlLiteral(value, columns[index].DatabaseTypeName())
			if err != nil {
				return fmt.Errorf("column %s: %w", columns[index].Name(), err)
			}
			batch.WriteString(literal)
		}
		batch.WriteByte(')')
		batchRows++
		if batchRows >= insertBatchRows || batch.Len() >= insertBatchBytes {
			err = flush()
			if err != nil {
				return err
			}
		}
	}
	err = rows.Err()
	if err != nil {
		return err
	}
	return flush()
}

// binaryTypes are the column types whose bytes are written as plain hex
// (anything else that is text is written as utf8mb4 hex).
var binaryTypes map[string]bool = map[string]bool{
	"BINARY": true, "VARBINARY": true, "BLOB": true, "TINYBLOB": true, "MEDIUMBLOB": true, "LONGBLOB": true,
	"BIT": true, "GEOMETRY": true,
}

// numericTypes are written as they come, after a check that they are
// plain numbers.
var numericTypes map[string]bool = map[string]bool{
	"TINYINT": true, "SMALLINT": true, "MEDIUMINT": true, "INT": true, "BIGINT": true,
	"UNSIGNED TINYINT": true, "UNSIGNED SMALLINT": true, "UNSIGNED MEDIUMINT": true, "UNSIGNED INT": true, "UNSIGNED BIGINT": true,
	"DECIMAL": true, "FLOAT": true, "DOUBLE": true, "YEAR": true,
}

// sqlLiteral writes one value so that MySQL reads back exactly the same:
// numbers as they are, text as a utf8mb4 hex literal, bytes as a hex
// literal. Hex means no quoting rules can be got wrong and no value can
// end a statement.
func sqlLiteral(value any, databaseType string) (string, error) {
	switch typed := value.(type) {
	case nil:
		return "NULL", nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case uint64:
		return strconv.FormatUint(typed, 10), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(typed), 'g', -1, 32), nil
	case bool:
		if typed {
			return "1", nil
		}
		return "0", nil
	case time.Time:
		return "'" + typed.Format("2006-01-02 15:04:05.999999") + "'", nil
	case string:
		return textLiteral([]byte(typed), databaseType)
	case []byte:
		return textLiteral(typed, databaseType)
	}
	return "", fmt.Errorf("unexpected value type %T", value)
}

// textLiteral writes bytes read from a column.
func textLiteral(value []byte, databaseType string) (string, error) {
	if numericTypes[databaseType] {
		if !plainNumber(value) {
			return "", fmt.Errorf("%s value %q is not a number", databaseType, value)
		}
		return string(value), nil
	}
	if len(value) == 0 {
		if binaryTypes[databaseType] {
			return "X''", nil
		}
		return "''", nil
	}
	if binaryTypes[databaseType] {
		return "0x" + hex.EncodeToString(value), nil
	}
	return "_utf8mb4 0x" + hex.EncodeToString(value), nil
}

// plainNumber accepts what MySQL prints for numbers.
func plainNumber(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, char := range value {
		var ok bool = (char >= '0' && char <= '9') || char == '-' || char == '+' || char == '.' || char == 'e' || char == 'E'
		if !ok {
			return false
		}
	}
	return true
}
