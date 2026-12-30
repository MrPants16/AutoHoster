package backup

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxStatementBytes caps one statement of a dump (a dump never writes
// more than insertBatchBytes plus one row).
const maxStatementBytes int = 64 << 20

// ErrNotADump means the file doesn't start like a dump of DumpDatabase.
var ErrNotADump error = errors.New("not an AutoHoster database dump")

// LoadDump runs a dump written by DumpDatabase against the connection's
// database, on one connection (the dump's SET statements hold for the
// session). Statements end with a semicolon at the end of a line; lines
// starting with "--" between statements are comments.
func LoadDump(ctx context.Context, database *sql.DB, r io.Reader) (int, error) {
	var reader *bufio.Reader = bufio.NewReaderSize(r, 1<<16)
	var first string
	var err error
	first, err = reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, dumpHeader) {
		return 0, ErrNotADump
	}
	var conn *sql.Conn
	conn, err = database.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var statement strings.Builder
	var count int = 0
	var complete bool = false
	for {
		var line string
		line, err = reader.ReadString('\n')
		if errors.Is(err, io.EOF) && line == "" {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return count, fmt.Errorf("read dump: %w", err)
		}
		if statement.Len() == 0 && (strings.HasPrefix(line, "--") || strings.TrimSpace(line) == "") {
			if strings.HasPrefix(line, "-- end of dump") {
				complete = true
			}
			continue
		}
		statement.WriteString(line)
		if statement.Len() > maxStatementBytes {
			return count, fmt.Errorf("statement %d is larger than %d bytes", count+1, maxStatementBytes)
		}
		var trimmed string = strings.TrimRight(line, "\n")
		if !strings.HasSuffix(trimmed, ";") {
			continue
		}
		var text string = strings.TrimSuffix(strings.TrimRight(statement.String(), "\n"), ";")
		statement.Reset()
		_, err = conn.ExecContext(ctx, text)
		if err != nil {
			return count, fmt.Errorf("statement %d (%s): %w", count+1, statementStart(text), err)
		}
		count++
	}
	if statement.Len() > 0 {
		return count, errors.New("the dump ends in the middle of a statement")
	}
	if !complete {
		return count, errors.New("the dump is cut off (no end marker)")
	}
	return count, nil
}

// statementStart is the beginning of a statement, for error messages
// (never the values).
func statementStart(text string) string {
	var end int = strings.IndexAny(text, "(\n")
	if end < 0 || end > 80 {
		end = min(len(text), 80)
	}
	return strings.TrimSpace(text[:end])
}
