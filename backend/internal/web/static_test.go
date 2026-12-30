package web

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

var hashedNamePattern *regexp.Regexp = regexp.MustCompile(`^/static/[a-z-]+(\.min)?\.[0-9a-f]{16}\.(css|js)$`)

func TestEmbeddedAssets(t *testing.T) {
	var assets *Assets
	var err error
	assets, err = LoadAssets()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tokens.css", "app.css", "htmx.min.js", "htmx-sse.js", "app.js"} {
		var path string = assets.Path(name)
		if !hashedNamePattern.MatchString(path) {
			t.Errorf("%s → %s: not a hashed name", name, path)
		}
	}
	if len(assets.byHashed) != 5 {
		t.Errorf("%d static files embedded, want exactly 5", len(assets.byHashed))
	}
}

func TestHashChangesWithContent(t *testing.T) {
	var first *Assets
	var second *Assets
	var err error
	first, err = newAssets(fstest.MapFS{"s/a.css": {Data: []byte("a{}")}}, "s")
	if err != nil {
		t.Fatal(err)
	}
	second, err = newAssets(fstest.MapFS{"s/a.css": {Data: []byte("b{}")}}, "s")
	if err != nil {
		t.Fatal(err)
	}
	if first.Path("a.css") == second.Path("a.css") {
		t.Error("different content, same name")
	}
}

func TestUnknownFileTypesAreRefused(t *testing.T) {
	var err error
	_, err = newAssets(fstest.MapFS{"s/secret.env": {Data: []byte("x")}}, "s")
	if err == nil || !strings.Contains(err.Error(), "not served") {
		t.Errorf("got %v", err)
	}
}

func TestPathPanicsForUnknownFile(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic for an unknown file")
		}
	}()
	AssetPath("missing.css")
}

func TestHtmxConfigIsValidJSON(t *testing.T) {
	var parsed map[string]any
	var err error = json.Unmarshal([]byte(HtmxConfig), &parsed)
	if err != nil {
		t.Fatalf("htmx config is not JSON: %v", err)
	}
	for _, want := range []string{`"allowEval":false`, `"allowScriptTags":false`, `"includeIndicatorStyles":false`, `"selfRequestsOnly":true`, `"historyCacheSize":0`} {
		if !strings.Contains(HtmxConfig, want) {
			t.Errorf("htmx config lacks %s", want)
		}
	}
}
