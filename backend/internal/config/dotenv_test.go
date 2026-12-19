package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	var input string = "\uFEFF# comment\n" +
		"\n" +
		"PLAIN=value\n" +
		"SPACED =  padded value  \n" +
		"WITH_COMMENT=abc # trailing comment\n" +
		"HASH_INSIDE=abc#def\n" +
		"SINGLE='keep # and \\n as is'\n" +
		"DOUBLE=\"line\\nnext \\\"quoted\\\" \\\\\" # comment\n" +
		"EMPTY=\n" +
		"WINDOWS=crlf\r\n" +
		"EQUALS=a=b=c\n"
	var values map[string]string
	var err error
	values, err = parseDotEnv(strings.NewReader(input), "test.env")
	if err != nil {
		t.Fatalf("parseDotEnv: %v", err)
	}
	var want map[string]string = map[string]string{
		"PLAIN":        "value",
		"SPACED":       "padded value",
		"WITH_COMMENT": "abc",
		"HASH_INSIDE":  "abc#def",
		"SINGLE":       `keep # and \n as is`,
		"DOUBLE":       "line\nnext \"quoted\" \\",
		"EMPTY":        "",
		"WINDOWS":      "crlf",
		"EQUALS":       "a=b=c",
	}
	if len(values) != len(want) {
		t.Fatalf("got %d keys, want %d: %v", len(values), len(want), values)
	}
	for key, wantValue := range want {
		if values[key] != wantValue {
			t.Errorf("%s = %q, want %q", key, values[key], wantValue)
		}
	}
}

func TestParseDotEnvErrors(t *testing.T) {
	var cases map[string]string = map[string]string{
		"no equals":         "JUSTTEXT\n",
		"lowercase key":     "lower=1\n",
		"duplicate key":     "A=1\nA=2\n",
		"unclosed double":   "A=\"open\n",
		"unclosed single":   "A='open\n",
		"text after quote":  "A=\"x\" y\n",
		"unknown escape":    "A=\"\\t\"\n",
		"key with dash":     "MY-KEY=1\n",
		"key starts digit":  "1KEY=1\n",
		"empty key":         "=value\n",
		"export not wanted": "export A=1\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			var err error
			_, err = parseDotEnv(strings.NewReader(input), "test.env")
			if err == nil {
				t.Fatalf("expected an error for %q", input)
			}
			if !strings.Contains(err.Error(), "test.env line") {
				t.Errorf("error should name the file and line: %v", err)
			}
		})
	}
}

func TestParseDotEnvErrorsNeverShowValues(t *testing.T) {
	var secretValue string = "SuperSecretValue123"
	var inputs []string = []string{
		"A=\"" + secretValue + "\n",
		"A='" + secretValue + "\n",
		"A=\"" + secretValue + "\" junk\n",
		"A=1\nA=" + secretValue + "\n",
	}
	for _, input := range inputs {
		var err error
		_, err = parseDotEnv(strings.NewReader(input), "test.env")
		if err == nil {
			t.Fatalf("expected an error for %q", input)
		}
		if strings.Contains(err.Error(), secretValue) {
			t.Errorf("error leaks the value: %v", err)
		}
	}
}

func TestReadDotEnvFilePermissions(t *testing.T) {
	var dir string = t.TempDir()
	var path string = filepath.Join(dir, ".env")
	var err error = os.WriteFile(path, []byte("AUTOHOSTER_LOG_LEVEL=debug\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var cases []struct {
		mode    os.FileMode
		wantErr bool
	} = []struct {
		mode    os.FileMode
		wantErr bool
	}{
		{mode: 0o600, wantErr: false},
		{mode: 0o400, wantErr: false},
		{mode: 0o640, wantErr: false},
		{mode: 0o644, wantErr: true},
		{mode: 0o604, wantErr: true},
		{mode: 0o660, wantErr: true},
		{mode: 0o602, wantErr: true},
	}
	for _, testCase := range cases {
		err = os.Chmod(path, testCase.mode)
		if err != nil {
			t.Fatal(err)
		}
		_, err = readDotEnvFile(path)
		if testCase.wantErr && err == nil {
			t.Errorf("mode %04o: expected an error", testCase.mode)
		}
		if !testCase.wantErr && err != nil {
			t.Errorf("mode %04o: unexpected error: %v", testCase.mode, err)
		}
	}
}

func TestReadDotEnvFileRejectsFolder(t *testing.T) {
	var dir string = t.TempDir()
	var err error
	_, err = readDotEnvFile(dir)
	if err == nil {
		t.Fatal("expected an error for a folder")
	}
}

// TestEnvExampleMatchesKnownKeys keeps .env.example and the code in step:
// every setting in the file is known and every known setting is in the file.
func TestEnvExampleMatchesKnownKeys(t *testing.T) {
	var path string = filepath.Join("..", "..", "..", ".env.example")
	var file *os.File
	var err error
	file, err = os.Open(path) // #nosec G304 -- fixed path to the repository's .env.example
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = file.Close() }()

	var values map[string]string
	values, err = parseDotEnv(file, path)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for key := range values {
		var known bool
		_, known = findKey(key)
		if !known {
			t.Errorf("%s in .env.example is not a known setting", key)
		}
	}
	for _, spec := range allKeys {
		var present bool
		_, present = values[spec.name]
		if !present {
			t.Errorf("%s is missing from .env.example", spec.name)
		}
		if spec.secret && values[spec.name] != "" {
			t.Errorf("%s must be empty in .env.example", spec.name)
		}
	}
}
