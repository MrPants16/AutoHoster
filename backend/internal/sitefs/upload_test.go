package sitefs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// openSite makes a site folder with files and opens it.
func openSite(t *testing.T, files map[string]string) *SiteDir {
	t.Helper()
	var root *Root = mountedRoot(t)
	var err error = root.CreateSite("site")
	if err != nil {
		t.Fatal(err)
	}
	var site *SiteDir
	site, err = root.OpenSite("site")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = site.Close() })
	for name, content := range files {
		if _, err = site.WriteFile(name, strings.NewReader(content), 0); err != nil {
			t.Fatal(err)
		}
	}
	return site
}

// contents lists every file (path=content) and folder (path/) of a site,
// AutoHoster's own entries included, sorted.
func contents(t *testing.T, site *SiteDir) string {
	t.Helper()
	var lines []string
	var err error = fs.WalkDir(site.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		if entry.IsDir() {
			lines = append(lines, name+"/")
			return nil
		}
		var data []byte
		data, walkErr = fs.ReadFile(site.FS(), name)
		if walkErr != nil {
			return walkErr
		}
		lines = append(lines, name+"="+string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, " ")
}

// upload stages files.
func upload(t *testing.T, site *SiteDir, files map[string]string) *Upload {
	t.Helper()
	var staged *Upload
	var err error
	staged, err = site.StartUpload()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err = staged.Add(name, strings.NewReader(files[name]), 0); err != nil {
			t.Fatalf("Add(%s): %v", name, err)
		}
	}
	return staged
}

func TestMergeAddsAndOverwrites(t *testing.T) {
	var site *SiteDir = openSite(t, map[string]string{"index.html": "old", "keep.txt": "keep", "css/a.css": "a"})
	var staged *Upload = upload(t, site, map[string]string{"index.html": "new", "css/b.css": "b", "img/x.png": "x"})
	// Nothing changes before Commit.
	if got := contents(t, site); !strings.Contains(got, " index.html=old") || strings.Contains(got, " img/") {
		t.Fatalf("site changed before commit: %s", got)
	}
	var result UploadResult
	var err error
	result, err = staged.Commit(UploadMerge, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 3 || result.Bytes != 5 || result.Stripped != "" {
		t.Errorf("result %+v", result)
	}
	var want string = "css/ css/a.css=a css/b.css=b img/ img/x.png=x index.html=new keep.txt=keep"
	if got := contents(t, site); got != want {
		t.Errorf("after merge:\n got %s\nwant %s", got, want)
	}
}

func TestReplaceAllAndStripTopFolder(t *testing.T) {
	var site *SiteDir = openSite(t, map[string]string{"index.html": "old", "old/x.txt": "x"})
	var staged *Upload = upload(t, site, map[string]string{"mysite/index.html": "new", "mysite/css/a.css": "a"})
	var result UploadResult
	var err error
	result, err = staged.Commit(UploadReplace, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stripped != "mysite" || result.Files != 2 {
		t.Errorf("result %+v", result)
	}
	if got := contents(t, site); got != "css/ css/a.css=a index.html=new" {
		t.Errorf("after replace: %s", got)
	}
}

func TestStripOnlyASingleTopFolder(t *testing.T) {
	var site *SiteDir = openSite(t, nil)
	var staged *Upload = upload(t, site, map[string]string{"a/index.html": "1", "b.txt": "2"})
	var result UploadResult
	var err error
	result, err = staged.Commit(UploadMerge, true)
	if err != nil || result.Stripped != "" {
		t.Fatalf("%+v %v", result, err)
	}
	if got := contents(t, site); got != "a/ a/index.html=1 b.txt=2" {
		t.Errorf("got %s", got)
	}
}

func TestMergeConflictChangesNothing(t *testing.T) {
	var site *SiteDir = openSite(t, map[string]string{"css": "a file", "index.html": "old"})
	var before string = contents(t, site)
	var staged *Upload = upload(t, site, map[string]string{"index.html": "new", "css/a.css": "a"})
	var _, err = staged.Commit(UploadMerge, false)
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Path != "css" {
		t.Fatalf("got %v", err)
	}
	if got := contents(t, site); got != before {
		t.Errorf("site changed:\n got %s\nwant %s", got, before)
	}
	// A file over a folder is a conflict too.
	site = openSite(t, map[string]string{"css/a.css": "a"})
	staged = upload(t, site, map[string]string{"css": "file"})
	if _, err = staged.Commit(UploadMerge, false); !errors.Is(err, ErrConflict) {
		t.Errorf("file over folder: %v", err)
	}
}

func TestConflictInsideOneUpload(t *testing.T) {
	var site *SiteDir = openSite(t, nil)
	var staged *Upload
	var err error
	staged, err = site.StartUpload()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = staged.Abort() }()
	if _, err = staged.Add("a", strings.NewReader("file"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err = staged.Add("a/b.txt", strings.NewReader("x"), 0); !errors.Is(err, ErrConflict) {
		t.Errorf("file then folder: %v", err)
	}
	if _, err = staged.Add("c/d.txt", strings.NewReader("x"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err = staged.Add("c", strings.NewReader("x"), 0); !errors.Is(err, ErrConflict) {
		t.Errorf("folder then file: %v", err)
	}
}

func TestFailedReplaceLeavesOldFiles(t *testing.T) {
	var site *SiteDir = openSite(t, map[string]string{"index.html": "old", "css/a.css": "a", "z.txt": "z"})
	var before string = contents(t, site)
	for _, failOn := range []string{"z.txt", "new.txt"} {
		var staged *Upload = upload(t, site, map[string]string{"index.html": "new", "new.txt": "n"})
		var original = renameEntry
		renameEntry = func(root *os.Root, from string, to string) error {
			if filepath.Base(from) == failOn {
				return errors.New("disk on fire")
			}
			return original(root, from, to)
		}
		var _, err = staged.Commit(UploadReplace, false)
		renameEntry = original
		if err == nil {
			t.Fatalf("fail on %s: no error", failOn)
		}
		if got := contents(t, site); got != before {
			t.Errorf("fail on %s: site not restored:\n got %s\nwant %s", failOn, got, before)
		}
	}
}

func TestAbortAndLeftovers(t *testing.T) {
	var site *SiteDir = openSite(t, map[string]string{"index.html": "old"})
	var staged *Upload = upload(t, site, map[string]string{"index.html": "new"})
	if err := staged.Abort(); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site); got != "index.html=old" {
		t.Errorf("after abort: %s", got)
	}
	if _, err := staged.Add("x", strings.NewReader("x"), 0); !errors.Is(err, ErrUploadFinished) {
		t.Errorf("Add after Abort: %v", err)
	}
	// A staging folder left by a crash is removed once it is old enough.
	var left *Upload = upload(t, site, map[string]string{"a.txt": "a"})
	_ = left.staging.Close()
	var err error = site.CleanLeftovers(time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site); !strings.Contains(got, stagingPrefix) {
		t.Errorf("a fresh staging folder was removed: %s", got)
	}
	if err = site.CleanLeftovers(time.Now().Add(2*time.Hour), time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site); got != "index.html=old" {
		t.Errorf("leftover kept: %s", got)
	}
	// Staging folders are hidden from the file map.
	var during *Upload = upload(t, site, map[string]string{"b.txt": "b"})
	defer func() { _ = during.Abort() }()
	var entries []Entry
	entries, err = site.List(context.Background(), 0)
	if err != nil || len(entries) != 1 || entries[0].Path != "index.html" {
		t.Errorf("List during upload: %+v %v", entries, err)
	}
}

func TestUploadPathsAndLimits(t *testing.T) {
	var site *SiteDir = openSite(t, nil)
	var staged *Upload
	var err error
	staged, err = site.StartUpload()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = staged.Abort() }()
	for _, name := range []string{"../x", "/etc/passwd", ".autohoster-staging-x/a", "a\\b", "a/./b", "<script>.html"} {
		if _, err = staged.Add(name, strings.NewReader("x"), 0); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Add(%q): %v", name, err)
		}
	}
	if _, err = staged.Add("big.bin", strings.NewReader("12345"), 4); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	if staged.Files() != 0 {
		t.Errorf("%d files after refusals", staged.Files())
	}
	var free int64
	free, err = site.FreeBytes()
	if err != nil || free == 0 {
		t.Errorf("FreeBytes: %d %v", free, err)
	}
}
