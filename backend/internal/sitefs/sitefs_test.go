package sitefs

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// mountedRoot makes a sites root with the marker file.
func mountedRoot(t *testing.T) *Root {
	t.Helper()
	var dir string = t.TempDir()
	var err error = os.WriteFile(filepath.Join(dir, Marker), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var root *Root
	root, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestNewNeedsAbsolutePath(t *testing.T) {
	for _, path := range []string{"", "relative/sites", "./sites"} {
		if _, err := New(path); err == nil {
			t.Errorf("New(%q) accepted", path)
		}
	}
}

func TestValidateFolderName(t *testing.T) {
	for _, name := range []string{"blog", "a", "my-site-2", "0x", strings.Repeat("a", 63)} {
		if err := ValidateFolderName(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	for _, name := range []string{"", "..", ".", "../etc", "a/b", "Blog", "-blog", "blog_1", "blog.", " blog", "blög", strings.Repeat("a", 64), ".autohoster-root", "a\x00b"} {
		if err := ValidateFolderName(name); !errors.Is(err, ErrInvalidFolderName) {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestSitePathStaysInside(t *testing.T) {
	var root *Root = mountedRoot(t)
	var path string
	var err error
	path, err = root.SitePath("blog")
	if err != nil || path != filepath.Join(root.Path(), "blog") {
		t.Errorf("SitePath: %q, %v", path, err)
	}
	for _, name := range []string{"..", "../x", "/etc", "a/../../x"} {
		if _, err = root.SitePath(name); err == nil {
			t.Errorf("SitePath(%q) accepted", name)
		}
	}
}

func TestNothingRunsWithoutTheMarker(t *testing.T) {
	var dir string = t.TempDir()
	var root *Root
	var err error
	root, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.CheckMounted(); !errors.Is(err, ErrNotMounted) {
		t.Errorf("CheckMounted without marker: %v", err)
	}
	if err = root.CreateSite("blog"); !errors.Is(err, ErrNotMounted) {
		t.Errorf("CreateSite without marker: %v", err)
	}
	if _, err = root.OpenSite("blog"); !errors.Is(err, ErrNotMounted) {
		t.Errorf("OpenSite without marker: %v", err)
	}
	if _, err = root.FolderExists("blog"); !errors.Is(err, ErrNotMounted) {
		t.Errorf("FolderExists without marker: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("something was written into the unmounted folder: %v", entries)
	}
	// A marker that is a folder or a symlink doesn't count.
	if err = os.Mkdir(filepath.Join(dir, Marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = root.CheckMounted(); !errors.Is(err, ErrNotMounted) {
		t.Errorf("marker folder accepted: %v", err)
	}
	var other string = t.TempDir()
	if err = os.WriteFile(filepath.Join(other, Marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var linked string = t.TempDir()
	if err = os.Symlink(filepath.Join(other, Marker), filepath.Join(linked, Marker)); err != nil {
		t.Fatal(err)
	}
	root, _ = New(linked)
	if err = root.CheckMounted(); !errors.Is(err, ErrNotMounted) {
		t.Errorf("marker symlink accepted: %v", err)
	}
	// A missing sites root is "not mounted" too.
	root, _ = New(filepath.Join(dir, "missing"))
	if err = root.CheckMounted(); !errors.Is(err, ErrNotMounted) {
		t.Errorf("missing root: %v", err)
	}
}

func TestCreateAndOpenSite(t *testing.T) {
	var root *Root = mountedRoot(t)
	var err error = root.CreateSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	if err = root.CreateSite("blog"); !errors.Is(err, ErrFolderExists) {
		t.Errorf("second CreateSite: %v", err)
	}
	var exists bool
	exists, err = root.FolderExists("blog")
	if err != nil || !exists {
		t.Errorf("FolderExists: %v, %v", exists, err)
	}
	exists, err = root.FolderExists("shop")
	if err != nil || exists {
		t.Errorf("FolderExists(shop): %v, %v", exists, err)
	}
	if _, err = root.OpenSite("shop"); !errors.Is(err, ErrNoFolder) {
		t.Errorf("OpenSite(missing): %v", err)
	}
	if err = os.WriteFile(filepath.Join(root.Path(), "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = root.OpenSite("file"); !errors.Is(err, ErrNotAFolder) {
		t.Errorf("OpenSite(file): %v", err)
	}
	var site *SiteDir
	site, err = root.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = site.Close() }()
	if site.Folder() != "blog" {
		t.Errorf("Folder() = %q", site.Folder())
	}
}

func TestSiteFolderSymlinkIsRefused(t *testing.T) {
	var root *Root = mountedRoot(t)
	if err := root.CreateSite("victim"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root.Path(), "victim", "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A "site folder" that points at another site's folder, or outside.
	if err := os.Symlink("victim", filepath.Join(root.Path(), "attacker")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(root.Path(), "etc-link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"attacker", "etc-link"} {
		if _, err := root.OpenSite(name); !errors.Is(err, ErrNotAFolder) {
			t.Errorf("OpenSite(%s): %v", name, err)
		}
	}
}

func TestValidatePath(t *testing.T) {
	var good []string = []string{
		"index.html", "css/site.css", "a b/c (1)+.txt", "Über/naïve.md", ".env", ".git/config",
		strings.Repeat("a", 255), strings.Repeat("a/", 15) + "b",
	}
	for _, name := range good {
		if err := ValidatePath(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	var bad []string = []string{
		"", "/etc/passwd", "../x", "a/../../x", "a/./b", ".", "..", "a//b", "a/", "a\\b",
		"a\x00b", "a\nb", "a\x7fb", "<script>.html", "a;b", "a*b", "a:b", "x\xff",
		strings.Repeat("a", 256), strings.Repeat("a/", 16) + "b", strings.Repeat("abcd/", 205),
		".autohoster-root", "css/.autohoster-tmp-1",
	}
	for _, name := range bad {
		if err := ValidatePath(name); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestFilesCantEscapeTheSiteFolder(t *testing.T) {
	var root *Root = mountedRoot(t)
	for _, name := range []string{"blog", "other"} {
		if err := root.CreateSite(name); err != nil {
			t.Fatal(err)
		}
	}
	var outside string = t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "target.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var blogPath string = filepath.Join(root.Path(), "blog")
	// A repo can contain symlinks; these point outside the site folder.
	for name, target := range map[string]string{"out": outside, "sibling": "../other", "abs": "/etc"} {
		if err := os.Symlink(target, filepath.Join(blogPath, name)); err != nil {
			t.Fatal(err)
		}
	}
	var site *SiteDir
	var err error
	site, err = root.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = site.Close() }()

	for _, name := range []string{"out/target.txt", "sibling/x.txt", "abs/passwd"} {
		if _, err = site.WriteFile(name, strings.NewReader("pwned"), 0); err == nil {
			t.Errorf("WriteFile(%s) went through a symlink", name)
		}
	}
	if _, err = fs.ReadFile(site.FS(), "abs/hostname"); err == nil {
		t.Error("read through a symlink to /etc")
	}
	if _, err = site.Remove("out/target.txt"); err == nil {
		t.Error("removed a file through a symlink")
	}
	var data []byte
	data, err = os.ReadFile(filepath.Join(outside, "target.txt")) // #nosec G304 -- the test's own temp folder
	if err != nil || string(data) != "keep" {
		t.Errorf("outside file changed: %q, %v", data, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root.Path(), "other")); len(entries) != 0 {
		t.Errorf("sibling site changed: %v", entries)
	}
	// Removing the symlink removes only the link.
	var removed int
	if removed, err = site.Remove("out"); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	if _, err = os.Stat(filepath.Join(outside, "target.txt")); err != nil {
		t.Errorf("removing the link removed its target: %v", err)
	}
	// Invalid paths never reach the disk.
	for _, name := range []string{"../escape.txt", "/tmp/escape.txt", ".autohoster-root"} {
		if _, err = site.WriteFile(name, strings.NewReader("x"), 0); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("WriteFile(%q): %v", name, err)
		}
		if _, err = site.Remove(name); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Remove(%q): %v", name, err)
		}
	}
	if _, err = os.Stat(filepath.Join(root.Path(), "escape.txt")); err == nil {
		t.Error("escape.txt was written outside the site folder")
	}
}

func TestWriteFileIsAtomicAndLimited(t *testing.T) {
	var root *Root = mountedRoot(t)
	if err := root.CreateSite("blog"); err != nil {
		t.Fatal(err)
	}
	var site *SiteDir
	var err error
	site, err = root.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = site.Close() }()

	var written int64
	written, err = site.WriteFile("css/site.css", strings.NewReader("body{}"), 100)
	if err != nil || written != 6 {
		t.Fatalf("WriteFile: %d, %v", written, err)
	}
	var info fs.FileInfo
	info, err = os.Stat(filepath.Join(root.Path(), "blog", "css", "site.css"))
	if err != nil || info.Mode().Perm()&0o111 != 0 {
		t.Errorf("file mode: %v, %v", info, err)
	}
	// Too large: the old content stays, no temp file is left behind.
	_, err = site.WriteFile("css/site.css", bytes.NewReader(make([]byte, 101)), 100)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	var data []byte
	data, err = os.ReadFile(filepath.Join(root.Path(), "blog", "css", "site.css"))
	if err != nil || string(data) != "body{}" {
		t.Errorf("content after a refused write: %q, %v", data, err)
	}
	var names []string
	var raw []os.DirEntry
	raw, err = os.ReadDir(filepath.Join(root.Path(), "blog", "css"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range raw {
		names = append(names, entry.Name())
	}
	if len(names) != 1 {
		t.Errorf("files left in css/: %v", names)
	}
	if _, err = site.WriteFile("css", strings.NewReader("x"), 0); !errors.Is(err, ErrIsFolder) {
		t.Errorf("file over a folder: %v", err)
	}
	if err = site.MkdirAll("img/icons"); err != nil {
		t.Errorf("MkdirAll: %v", err)
	}

	var entries []Entry
	entries, err = site.List(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	if strings.Join(paths, ",") != "css,css/site.css,img,img/icons" {
		t.Errorf("List: %v", paths)
	}
	if _, err = site.List(context.Background(), 2); err == nil {
		t.Error("List ignored maxEntries")
	}
	if _, err = site.List(context.Background(), 2); !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("List over the limit: %v", err)
	}
	var removed int
	if removed, err = site.Remove("css"); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	if _, err = site.Remove("css"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remove(missing): %v", err)
	}
}

func TestListMarksSpecialFiles(t *testing.T) {
	var root *Root = mountedRoot(t)
	if err := root.CreateSite("blog"); err != nil {
		t.Fatal(err)
	}
	var blogPath string = filepath.Join(root.Path(), "blog")
	if err := os.Symlink("/etc", filepath.Join(blogPath, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(blogPath, "pipe"), 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	var site *SiteDir
	var err error
	site, err = root.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = site.Close() }()
	var entries []Entry
	entries, err = site.List(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries: %+v (a symlink was followed?)", entries)
	}
	for _, entry := range entries {
		if !entry.Special || entry.IsDir || entry.Size != 0 {
			t.Errorf("%s: %+v", entry.Path, entry)
		}
	}
}

func TestRemoveEmptySiteKeepsFiles(t *testing.T) {
	var root *Root = mountedRoot(t)
	if err := root.CreateSite("empty"); err != nil {
		t.Fatal(err)
	}
	if err := root.RemoveEmptySite("empty"); err != nil {
		t.Fatalf("empty folder not removed: %v", err)
	}
	if err := root.CreateSite("full"); err != nil {
		t.Fatal(err)
	}
	var path string
	var err error
	path, err = root.SitePath("full")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "index.html"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = root.RemoveEmptySite("full"); err == nil {
		t.Error("a folder with files was removed")
	}
	if _, err = os.Stat(filepath.Join(path, "index.html")); err != nil {
		t.Errorf("file gone: %v", err)
	}
}

func TestReadSmallFile(t *testing.T) {
	var root *Root = mountedRoot(t)
	if err := root.CreateSite("blog"); err != nil {
		t.Fatal(err)
	}
	var path string
	var err error
	path, err = root.SitePath("blog")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "big"), bytes.Repeat([]byte{'x'}, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("/etc/passwd", filepath.Join(path, "link")); err != nil {
		t.Fatal(err)
	}
	var dir *SiteDir
	dir, err = root.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	var content []byte
	content, err = dir.ReadSmallFile("Dockerfile", 64)
	if err != nil || string(content) != "FROM scratch\n" {
		t.Errorf("read %q, %v", content, err)
	}
	if _, err = dir.ReadSmallFile("big", 64); !errors.Is(err, ErrTooLarge) {
		t.Errorf("large file: %v", err)
	}
	if _, err = dir.ReadSmallFile("link", 64); !errors.Is(err, ErrNotFound) {
		t.Errorf("symlink followed: %v", err)
	}
	if _, err = dir.ReadSmallFile("missing", 64); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing file: %v", err)
	}
	if _, err = dir.ReadSmallFile("../blog/Dockerfile", 64); err == nil {
		t.Error("path with .. accepted")
	}
}
