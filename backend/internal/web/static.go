// Package web holds the dashboard's static files (CSS, vendored htmx) and its
// templ components.
//
// Static files are built into the binary and served under names that contain
// a hash of their content (app.css → app.3f2a1b9c0d4e5f60.css). A changed
// file gets a new name, so browsers may cache every file forever.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StaticPrefix is the URL path static files are served under.
const StaticPrefix string = "/static/"

// hashLength is how many hex characters of the SHA-256 go into a file name.
const hashLength int = 16

// staticCacheControl lets browsers keep a file forever: its name changes
// whenever its content does.
const staticCacheControl string = "public, max-age=31536000, immutable"

//go:embed static/*.css static/*.js
var staticFiles embed.FS

// staticContentTypes lists the only file types that are served. Anything
// else in static/ is refused when the files are loaded.
var staticContentTypes map[string]string = map[string]string{
	".css": "text/css; charset=utf-8",
	".js":  "text/javascript; charset=utf-8",
}

// asset is one static file.
type asset struct {
	content     []byte
	contentType string
	etag        string
}

// Assets maps file names to their hashed names and serves them.
type Assets struct {
	hashedNames map[string]string // "app.css" → "app.<hash>.css"
	byHashed    map[string]asset  // "app.<hash>.css" → file
}

// loadedAssets is built once from the embedded files.
var loadedAssets func() (*Assets, error) = sync.OnceValues(func() (*Assets, error) {
	return newAssets(staticFiles, "static")
})

// LoadAssets returns the embedded static files. The result is shared.
func LoadAssets() (*Assets, error) {
	return loadedAssets()
}

// newAssets reads every file in dir and gives it a hashed name.
func newAssets(files fs.FS, dir string) (*Assets, error) {
	var assets *Assets = &Assets{
		hashedNames: make(map[string]string),
		byHashed:    make(map[string]asset),
	}
	var entries []fs.DirEntry
	var err error
	entries, err = fs.ReadDir(files, dir)
	if err != nil {
		return nil, fmt.Errorf("web: read static files: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return nil, fmt.Errorf("web: static/%s: folders are not supported", entry.Name())
		}
		var name string = entry.Name()
		var extension string = path.Ext(name)
		var contentType string
		var known bool
		contentType, known = staticContentTypes[extension]
		if !known {
			return nil, fmt.Errorf("web: static/%s: file type %q is not served", name, extension)
		}
		var content []byte
		content, err = fs.ReadFile(files, dir+"/"+name)
		if err != nil {
			return nil, fmt.Errorf("web: read static/%s: %w", name, err)
		}
		var sum [sha256.Size]byte = sha256.Sum256(content)
		var hash string = hex.EncodeToString(sum[:])[:hashLength]
		var hashedName string = strings.TrimSuffix(name, extension) + "." + hash + extension
		assets.hashedNames[name] = hashedName
		assets.byHashed[hashedName] = asset{content: content, contentType: contentType, etag: `"` + hash + `"`}
	}
	return assets, nil
}

// Path returns the URL of a static file, e.g. Path("app.css") →
// "/static/app.3f2a1b9c0d4e5f60.css". It panics for a file that doesn't
// exist: that is a bug in a template, and the tests render every template.
func (a *Assets) Path(name string) string {
	var hashedName string
	var ok bool
	hashedName, ok = a.hashedNames[name]
	if !ok {
		panic("web: unknown static file " + strconv.Quote(name))
	}
	return StaticPrefix + hashedName
}

// ServeHTTP serves GET/HEAD /static/<hashed name>. Unknown names, including
// a file's plain name without the hash, answer 404.
func (a *Assets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var hashedName string = strings.TrimPrefix(r.URL.Path, StaticPrefix)
	var file asset
	var ok bool
	file, ok = a.byHashed[hashedName]
	if !ok || hashedName == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	var header http.Header = w.Header()
	header.Set("Content-Type", file.contentType)
	header.Set("Cache-Control", staticCacheControl)
	header.Set("ETag", file.etag)
	// ServeContent handles HEAD, If-None-Match and ranges. The zero modtime
	// leaves Last-Modified out; the ETag is enough.
	http.ServeContent(w, r, hashedName, time.Time{}, bytes.NewReader(file.content))
}

// AssetPath is Path on the embedded files, for templates.
func AssetPath(name string) string {
	var assets *Assets
	var err error
	assets, err = LoadAssets()
	if err != nil {
		panic(err)
	}
	return assets.Path(name)
}
