package server

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/authz"
)

func TestFileOrderFoldersFirst(t *testing.T) {
	var paths []string = []string{"index.html", "img", "img/logo.png", "css/site.css", "css", "Dockerfile", "about.html", "img/icons", "img/icons/a.svg", "a"}
	var isDir map[string]bool = map[string]bool{"img": true, "css": true, "img/icons": true}
	sort.SliceStable(paths, func(i int, j int) bool { return fileLess(paths[i], paths[j], isDir) })
	var want string = "css,css/site.css,img,img/icons,img/icons/a.svg,img/logo.png,a,about.html,Dockerfile,index.html"
	if got := strings.Join(paths, ","); got != want {
		t.Errorf("order:\n got %s\nwant %s", got, want)
	}
}

func TestChangedBanner(t *testing.T) {
	var built time.Time = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	var site authz.Site
	if got := changedBanner(site, fileListing{}); got != "" {
		t.Errorf("empty folder: %q", got)
	}
	if got := changedBanner(site, fileListing{files: 1}); !strings.Contains(got, "haven't been built") {
		t.Errorf("never built: %q", got)
	}
	site.LastDeployedAt = sql.NullTime{Time: built, Valid: true}
	if got := changedBanner(site, fileListing{files: 1, newest: built.Add(-time.Minute)}); got != "" {
		t.Errorf("unchanged: %q", got)
	}
	if got := changedBanner(site, fileListing{files: 1, newest: built.Add(time.Minute)}); !strings.Contains(got, "2026-12-20 10:00 UTC") {
		t.Errorf("changed: %q", got)
	}
}

func TestUploadRouteHasItsOwnLimits(t *testing.T) {
	for path, want := range map[string]bool{
		"/sites/12/files":        true,
		"/sites/12/files/delete": false,
		"/sites/x/files":         false,
		"/sites/12/files/":       false,
	} {
		if got := isUpload(httptest.NewRequest(http.MethodPost, path, nil)); got != want {
			t.Errorf("POST %s: %v", path, got)
		}
	}
	if isUpload(httptest.NewRequest(http.MethodGet, "/sites/12/files", nil)) {
		t.Error("GET counted as an upload")
	}
}

func TestShownPathAndLimits(t *testing.T) {
	if got := shownPath(strings.Repeat("ä", 200)); len(got) > maxShownPath+len("…") || !strings.HasSuffix(got, "…") {
		t.Errorf("long path: %d bytes", len(got))
	}
	if got := shownPath("a\xffb"); !strings.Contains(got, "not valid UTF-8") {
		t.Errorf("bad UTF-8: %q", got)
	}
	// A minimum of 0 free bytes is a valid setting (no reserve), so it is
	// kept; the other limits get their defaults.
	var limits UploadLimits = UploadLimits{}.withDefaults()
	var want UploadLimits = defaultUploadLimits
	want.MinFreeBytes = 0
	if limits != want {
		t.Errorf("defaults: %+v", limits)
	}
	if limits.maxBody() <= limits.MaxTotalBytes {
		t.Error("body limit leaves no room for the multipart framing")
	}
}

func TestSiteBusy(t *testing.T) {
	var busy *siteBusy = newSiteBusy()
	if !busy.acquire(1) || busy.acquire(1) || !busy.acquire(2) {
		t.Fatal("one holder per site")
	}
	busy.release(1)
	if !busy.acquire(1) {
		t.Error("released site still busy")
	}
}
