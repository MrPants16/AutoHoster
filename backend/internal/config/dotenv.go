package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

// maxDotEnvBytes is the largest .env file that is read.
const maxDotEnvBytes int64 = 1 << 20

// keyPattern is the allowed shape of a key in a .env file.
var keyPattern *regexp.Regexp = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// errDotEnvMissing is returned by readDotEnvFile when the file does not exist.
var errDotEnvMissing error = errors.New("file does not exist")

// readDotEnvFile reads a .env file after checking that other users can't
// read or change it. Error messages never contain values, which may be secrets.
func readDotEnvFile(path string) (map[string]string, error) {
	var file *os.File
	var err error
	file, err = os.Open(path) // #nosec G304 -- the path is chosen by the admin running AutoHoster
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errDotEnvMissing
		}
		return nil, err
	}
	defer func() { _ = file.Close() }()

	var info fs.FileInfo
	info, err = file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	var perm fs.FileMode = info.Mode().Perm()
	if perm&0o007 != 0 {
		return nil, fmt.Errorf("%s can be read or changed by every user on this machine (mode %04o); "+
			"it holds passwords and keys, so run: chmod 600 %s", path, perm, path)
	}
	if perm&0o020 != 0 {
		return nil, fmt.Errorf("%s can be changed by its group (mode %04o); run: chmod 600 %s", path, perm, path)
	}
	if info.Size() > maxDotEnvBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxDotEnvBytes)
	}

	return parseDotEnv(io.LimitReader(file, maxDotEnvBytes), path)
}

// parseDotEnv parses KEY=VALUE lines.
//
//   - Blank lines and lines starting with # are skipped.
//   - Unquoted values end at " #" (a comment) and are trimmed.
//   - 'single quoted' values are taken as they are.
//   - "double quoted" values understand \" \\ and \n.
//   - A key may appear only once. Values can't span lines.
func parseDotEnv(reader io.Reader, source string) (map[string]string, error) {
	var values map[string]string = make(map[string]string)
	var firstLine map[string]int = make(map[string]int)
	var scanner *bufio.Scanner = bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 4096), int(maxDotEnvBytes))
	var lineNumber int = 0

	for scanner.Scan() {
		lineNumber++
		var line string = strings.TrimSuffix(scanner.Text(), "\r")
		if lineNumber == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		var trimmed string = strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		var key string
		var rawValue string
		var found bool
		key, rawValue, found = strings.Cut(trimmed, "=")
		if !found {
			return nil, fmt.Errorf("%s line %d: expected KEY=VALUE", source, lineNumber)
		}
		key = strings.TrimSpace(key)
		if !keyPattern.MatchString(key) {
			return nil, fmt.Errorf("%s line %d: %q is not a valid key (use A-Z, 0-9 and _)", source, lineNumber, key)
		}
		var previous int
		var seen bool
		previous, seen = firstLine[key]
		if seen {
			return nil, fmt.Errorf("%s line %d: %s is set twice (first on line %d)", source, lineNumber, key, previous)
		}

		var value string
		var err error
		value, err = parseDotEnvValue(strings.TrimLeft(rawValue, " \t"))
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %s: %w", source, lineNumber, key, err)
		}
		values[key] = value
		firstLine[key] = lineNumber
	}
	var scanErr error = scanner.Err()
	if scanErr != nil {
		return nil, fmt.Errorf("%s: %w", source, scanErr)
	}
	return values, nil
}

// parseDotEnvValue parses the part after "=".
func parseDotEnvValue(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	switch raw[0] {
	case '\'':
		var end int = strings.IndexByte(raw[1:], '\'')
		if end < 0 {
			return "", errors.New("missing closing '")
		}
		var rest string = raw[end+2:]
		var err error = checkAfterQuote(rest)
		if err != nil {
			return "", err
		}
		return raw[1 : end+1], nil
	case '"':
		var builder strings.Builder
		var index int = 1
		for index < len(raw) {
			var char byte = raw[index]
			if char == '\\' && index+1 < len(raw) {
				var next byte = raw[index+1]
				switch next {
				case '"', '\\':
					builder.WriteByte(next)
				case 'n':
					builder.WriteByte('\n')
				default:
					return "", fmt.Errorf("unknown escape \\%c in double quotes", next)
				}
				index += 2
				continue
			}
			if char == '"' {
				var err error = checkAfterQuote(raw[index+1:])
				if err != nil {
					return "", err
				}
				return builder.String(), nil
			}
			builder.WriteByte(char)
			index++
		}
		return "", errors.New(`missing closing "`)
	default:
		var value string = raw
		var commentAt int = indexComment(value)
		if commentAt >= 0 {
			value = value[:commentAt]
		}
		return strings.TrimSpace(value), nil
	}
}

// checkAfterQuote allows only spaces and an optional comment after a closing quote.
func checkAfterQuote(rest string) error {
	var trimmed string = strings.TrimLeft(rest, " \t")
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return nil
	}
	return errors.New("unexpected text after the closing quote")
}

// indexComment finds " #" or "\t#" in an unquoted value.
func indexComment(value string) int {
	for index := 1; index < len(value); index++ {
		if value[index] == '#' && (value[index-1] == ' ' || value[index-1] == '\t') {
			return index - 1
		}
	}
	return -1
}
