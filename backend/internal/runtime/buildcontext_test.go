package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

func TestWriteContext(t *testing.T) {
	var root string = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, sitefs.Marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var sites *sitefs.Root
	sites, _ = sitefs.New(root)
	if err := sites.CreateSite("blog"); err != nil {
		t.Fatal(err)
	}
	var site string = filepath.Join(root, "blog")
	var outside string = t.TempDir()
	var mustWrite = func(name string, content string, mode os.FileMode) {
		var full string = filepath.Join(site, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("index.html", "hi", 0o600)
	mustWrite("bin/run.sh", "#!/bin/sh", 0o700)
	mustWrite(".git/config", "[remote] url = https://token@example.invalid", 0o600)
	mustWrite(".autohoster-dockerfile", "FROM evil", 0o600)
	mustWrite("assets/.autohoster-x", "reserved", 0o600)
	for name, target := range map[string]string{
		"inside-link": "index.html",
		"up-link":     "../other-site/secret",
		"abs-link":    "/etc/passwd",
		"out-link":    outside,
		"bin/ok-link": "../index.html",
	} {
		if err := os.Symlink(target, filepath.Join(site, name)); err != nil {
			t.Fatal(err)
		}
	}
	var dir *sitefs.SiteDir
	var err error
	dir, err = sites.OpenSite("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	var plan sitetypes.BuildPlan
	plan, err = sitetypes.Plan(sitetypes.Static, sitetypes.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	var skipped bytes.Buffer
	err = WriteContext(context.Background(), dir, plan, &archive, &skipped)
	if err != nil {
		t.Fatal(err)
	}
	var reader *tar.Reader = tar.NewReader(&archive)
	var names []string
	var headers map[string]*tar.Header = map[string]*tar.Header{}
	var contents map[string]string = map[string]string{}
	for {
		var header *tar.Header
		header, err = reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		headers[header.Name] = header
		var content []byte
		content, _ = io.ReadAll(reader)
		contents[header.Name] = string(content)
	}
	sort.Strings(names)
	var want []string = []string{
		".autohoster-dockerfile", ".autohoster-nginx.conf", "site/", "site/assets/", "site/bin/",
		"site/bin/ok-link", "site/bin/run.sh", "site/index.html", "site/inside-link",
	}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Errorf("archive:\n got  %v\n want %v", names, want)
	}
	if contents[".autohoster-dockerfile"] != plan.Generated {
		t.Error("the site's own .autohoster-dockerfile replaced the generated one")
	}
	if headers["site/bin/run.sh"].Mode != 0o755 || headers["site/index.html"].Mode != 0o644 {
		t.Errorf("modes: %o %o", headers["site/bin/run.sh"].Mode, headers["site/index.html"].Mode)
	}
	if headers["site/index.html"].Uid != 0 || headers["site/index.html"].Uname != "" {
		t.Error("host owner leaked into the archive")
	}
	for _, link := range []string{"up-link", "abs-link", "out-link"} {
		if !strings.Contains(skipped.String(), link) {
			t.Errorf("%s not reported as left out: %q", link, skipped.String())
		}
	}
}

func TestImageTag(t *testing.T) {
	if tag := ImageTag(12, "0123456789abcdef0123456789abcdef01234567", 7, testTime); tag != "site-12:0123456789ab-7" {
		t.Errorf("commit tag %q", tag)
	}
	if tag := ImageTag(12, "", 7, testTime); tag != "site-12:local-20261226-101500" {
		t.Errorf("local tag %q", tag)
	}
}

var testTime time.Time = time.Date(2026, 12, 26, 10, 15, 0, 0, time.UTC)
