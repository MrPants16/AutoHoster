package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// newDataRoot makes a private data root.
func newDataRoot(t *testing.T) string {
	t.Helper()
	var root string = filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// write creates a file with a mode under root.
func write(t *testing.T, root string, name string, content string, mode fs.FileMode) {
	t.Helper()
	var full string = filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { // #nosec G301 -- test data with typical site modes
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func TestDataRoundTrip(t *testing.T) {
	var source string = newDataRoot(t)
	write(t, source, "12/app.db", "sqlite", 0o600)
	write(t, source, "12/uploads/a b.txt", "hello", 0o644)
	write(t, source, "13/empty", "", 0o640)
	if err := os.MkdirAll(filepath.Join(source, "13/cache/deep"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../app.db", filepath.Join(source, "12/uploads/link")); err != nil {
		t.Fatal(err)
	}
	// A link that points out of the site: stored as a link, never followed.
	if err := os.Symlink("/etc/passwd", filepath.Join(source, "13/escape")); err != nil {
		t.Fatal(err)
	}
	// Not a site's folder: skipped.
	write(t, source, "notes.txt", "x", 0o600)
	var modified time.Time = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(source, "12/app.db"), modified, modified); err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	var stats DataStats
	var err error
	stats, err = WriteData(context.Background(), source, &archive)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Sites != 2 || stats.Files != 3 || stats.Bytes != int64(len("sqlite")+len("hello")) || stats.Skipped != 1 {
		t.Errorf("stats %+v", stats)
	}
	if bytes.Contains(archive.Bytes(), []byte("root:x:0:0")) {
		t.Error("the archive contains /etc/passwd")
	}

	var target string = newDataRoot(t)
	stats, err = ExtractData(bytes.NewReader(archive.Bytes()), target, os.Geteuid() == 0)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Sites != 2 || stats.Files != 3 {
		t.Errorf("restored %+v", stats)
	}
	var content []byte
	content, err = os.ReadFile(filepath.Join(target, "12/uploads/a b.txt")) // #nosec G304 -- the test's own folder
	if err != nil || string(content) != "hello" {
		t.Errorf("content %q (%v)", content, err)
	}
	var info fs.FileInfo
	info, err = os.Stat(filepath.Join(target, "12/app.db"))
	if err != nil || info.Mode().Perm() != 0o600 || !info.ModTime().Equal(modified) {
		t.Errorf("app.db %v %v (%v)", info.Mode(), info.ModTime(), err)
	}
	info, err = os.Stat(filepath.Join(target, "13/cache"))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o750 {
		t.Errorf("cache folder %v (%v)", info, err)
	}
	var link string
	link, err = os.Readlink(filepath.Join(target, "13/escape"))
	if err != nil || link != "/etc/passwd" {
		t.Errorf("link %q (%v)", link, err)
	}
	if _, err = os.Stat(filepath.Join(target, "notes.txt")); err == nil {
		t.Error("a non-site file was restored")
	}

	// Never into a folder that already has something.
	_, err = ExtractData(bytes.NewReader(archive.Bytes()), target, false)
	if !errors.Is(err, ErrDataRootNotEmpty) {
		t.Errorf("second restore: %v", err)
	}
}

func TestDataRootMustBePrivate(t *testing.T) {
	var root string = newDataRoot(t)
	if err := os.Chmod(root, 0o755); err != nil { // #nosec G302 -- checks that a non-private data folder is refused
		t.Fatal(err)
	}
	var _, err = WriteData(context.Background(), root, &bytes.Buffer{})
	if !errors.Is(err, ErrDataRootNotPrivate) {
		t.Errorf("err %v", err)
	}
}

// craft builds a tar from entries, for archives WriteData never writes.
func craft(t *testing.T, entries []tar.Header, contents map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	var writer *tar.Writer = tar.NewWriter(&buffer)
	for _, header := range entries {
		var content string = contents[header.Name]
		header.Size = int64(len(content))
		header.Mode = 0o644
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestExtractRefusesUnsafeArchives(t *testing.T) {
	var outside string = t.TempDir()
	var cases map[string][]tar.Header = map[string][]tar.Header{
		"parent":       {{Name: "../evil", Typeflag: tar.TypeReg}},
		"inner parent": {{Name: "12/../../evil", Typeflag: tar.TypeReg}},
		"absolute":     {{Name: "/tmp/evil", Typeflag: tar.TypeReg}},
		"no site":      {{Name: "evil", Typeflag: tar.TypeReg}},
		"site zero":    {{Name: "0/evil", Typeflag: tar.TypeReg}},
		"leading zero": {{Name: "012/evil", Typeflag: tar.TypeReg}},
		"dot":          {{Name: "12/./evil", Typeflag: tar.TypeReg}},
	}
	for name, entries := range cases {
		var root string = newDataRoot(t)
		var _, err = ExtractData(bytes.NewReader(craft(t, entries, nil)), root, false)
		if err == nil || !strings.Contains(err.Error(), "unsafe name") {
			t.Errorf("%s: err %v", name, err)
		}
	}

	// A link out of the data root, then a file "through" it: the link is
	// only made after all files, so the file lands inside, and creating the
	// link then fails because the name is taken.
	var root string = newDataRoot(t)
	var entries []tar.Header = []tar.Header{
		{Name: "12/out", Typeflag: tar.TypeSymlink, Linkname: outside},
		{Name: "12/out/evil", Typeflag: tar.TypeReg},
	}
	var _, err = ExtractData(bytes.NewReader(craft(t, entries, map[string]string{"12/out/evil": "x"})), root, false)
	if err == nil {
		t.Error("link over an existing folder was accepted")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "evil")); statErr == nil {
		t.Fatal("a file was written outside the data root")
	}

	// The same file twice is never overwritten.
	root = newDataRoot(t)
	entries = []tar.Header{{Name: "12/a", Typeflag: tar.TypeReg}, {Name: "12/a", Typeflag: tar.TypeReg}}
	_, err = ExtractData(bytes.NewReader(craft(t, entries, map[string]string{"12/a": "x"})), root, false)
	if err == nil {
		t.Error("a duplicate entry overwrote a file")
	}
}

func TestSQLLiteral(t *testing.T) {
	var cases []struct {
		value any
		kind  string
		want  string
	} = []struct {
		value any
		kind  string
		want  string
	}{
		{nil, "VARCHAR", "NULL"},
		{[]byte("42"), "UNSIGNED BIGINT", "42"},
		{[]byte("-1.5e3"), "DOUBLE", "-1.5e3"},
		{[]byte("it's;\n"), "TEXT", "_utf8mb4 0x697427733b0a"},
		{[]byte{0, 255}, "VARBINARY", "0x00ff"},
		{[]byte{}, "BLOB", "X''"},
		{[]byte{}, "VARCHAR", "''"},
		{int64(-7), "INT", "-7"},
		{time.Date(2026, 12, 30, 3, 17, 0, 123456000, time.UTC), "DATETIME", "'2026-12-30 03:17:00.123456'"},
	}
	for _, testCase := range cases {
		var got string
		var err error
		got, err = sqlLiteral(testCase.value, testCase.kind)
		if err != nil || got != testCase.want {
			t.Errorf("%v (%s) = %q (%v), want %q", testCase.value, testCase.kind, got, err, testCase.want)
		}
	}
	if _, err := sqlLiteral([]byte("1; DROP TABLE users"), "INT"); err == nil {
		t.Error("a non-number in a number column was written as is")
	}
}

func TestPrune(t *testing.T) {
	var dir string = t.TempDir()
	var now time.Time = time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	var names []string = []string{
		"autohoster-20261225T030000Z", "autohoster-20261226T030000Z", "autohoster-20261227T030000Z",
		"autohoster-20261228T030000Z", "autohoster-20261229T030000Z",
		".autohoster-20261228T030000Z.partial", ".autohoster-20261230T020000Z.partial",
		"keep-me", "autohoster-latest",
	}
	for _, name := range names {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var removed []string
	var err error
	removed, err = prune(dir, 3, "autohoster-20261229T030000Z", now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"autohoster-20261226T030000Z", "autohoster-20261225T030000Z"}) {
		t.Errorf("removed %v", removed)
	}
	var left []string
	var entries []fs.DirEntry
	entries, _ = os.ReadDir(dir)
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	var want []string = []string{
		".autohoster-20261230T020000Z.partial", "autohoster-20261227T030000Z", "autohoster-20261228T030000Z",
		"autohoster-20261229T030000Z", "autohoster-latest", "keep-me",
	}
	if !slices.Equal(left, want) {
		t.Errorf("left %v\nwant %v", left, want)
	}
}

func TestManifestMustBeSigned(t *testing.T) {
	var key []byte = bytes.Repeat([]byte{7}, 32)
	var dir string = t.TempDir()
	var manifest Manifest = Manifest{
		Format: manifestFormat, Created: time.Date(2026, 12, 30, 2, 47, 0, 0, time.UTC), SchemaVersion: 7,
		Files: map[string]FileInfo{DatabaseFile: {Bytes: 10, SHA256: "aa"}, DataFile: {Bytes: 20, SHA256: "bb"}},
	}
	var err error
	manifest.MAC, err = manifestMAC(manifest, key)
	if err != nil {
		t.Fatal(err)
	}
	var writeManifest func(m Manifest) = func(m Manifest) {
		var encoded []byte
		encoded, err = json.Marshal(m)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, ManifestFile), encoded, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(manifest)
	if _, err = ReadManifest(dir, key); err != nil {
		t.Errorf("signed manifest: %v", err)
	}
	if _, err = ReadManifest(dir, bytes.Repeat([]byte{8}, 32)); !errors.Is(err, ErrNotAuthentic) {
		t.Errorf("another master key: %v", err)
	}
	// Someone with the public key made a backup and changed a checksum.
	var forged Manifest = manifest
	forged.Files = map[string]FileInfo{DatabaseFile: {Bytes: 10, SHA256: "cc"}, DataFile: {Bytes: 20, SHA256: "bb"}}
	writeManifest(forged)
	if _, err = ReadManifest(dir, key); !errors.Is(err, ErrNotAuthentic) {
		t.Errorf("changed checksum: %v", err)
	}
	forged = manifest
	forged.MAC = ""
	writeManifest(forged)
	if _, err = ReadManifest(dir, key); !errors.Is(err, ErrNotAuthentic) {
		t.Errorf("no MAC: %v", err)
	}
	if _, err = ReadManifest(dir, nil); err == nil {
		t.Error("read without a key")
	}
}

func TestParseRecipient(t *testing.T) {
	var identity *age.HybridIdentity
	var err error
	identity, err = age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var postQuantum bool
	if _, postQuantum, err = parseRecipient(identity.Recipient().String()); err != nil || !postQuantum {
		t.Errorf("post-quantum key: %v %v", postQuantum, err)
	}
	if _, _, err = parseRecipient(identity.String()); err == nil {
		t.Error("a private key was taken as the recipient")
	}
	if _, _, err = parseRecipient(identity.Recipient().String() + "\n" + identity.Recipient().String()); err == nil {
		t.Error("two keys were accepted")
	}
}
