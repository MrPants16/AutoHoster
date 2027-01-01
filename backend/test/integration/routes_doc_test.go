//go:build integration

package integration

import (
	"bufio"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Access levels of ROUTES.md (§0 "Access levels").
const (
	levelPublic  string = "public"
	levelPending string = "pending"
	levelUser    string = "user"
	levelAdmin   string = "admin"
)

// docRoute is one route as ROUTES.md defines it.
type docRoute struct {
	method string
	path   string // as written, without the query string
	key    string // method + normalized path, comparable with the router
	level  string
	reauth bool // always needs a recent re-authentication
	later  bool // a later phase: must not exist yet
	line   int
}

var (
	routeInBackticks *regexp.Regexp = regexp.MustCompile("`(GET|POST|PUT|PATCH|DELETE) (/[^`]*)`")
	levelInBackticks *regexp.Regexp = regexp.MustCompile("`(public|pending|user|admin)`")
	pathParameter    *regexp.Regexp = regexp.MustCompile(`\{[^}]*\}|\*`)
)

// routeKey normalizes a route for comparison: no query string, parameters
// as {}, no trailing slash ("/static/*" and "/static/{file}" are the same).
func routeKey(method string, path string) string {
	path, _, _ = strings.Cut(path, "?")
	path = pathParameter.ReplaceAllString(path, "{}")
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	return method + " " + path
}

// parseRoutesDoc reads the dashboard routes out of ROUTES.md. A route is
// defined by a "###" heading or by a table row that starts with it; its
// access level is the heading's, the row's Access column, or its
// section's. Sections 7 (a summary of §2–6) and 8 (the webhook listener)
// are skipped.
func parseRoutesDoc(t *testing.T, path string) []docRoute {
	t.Helper()
	var file *os.File
	var err error
	file, err = os.Open(path) // #nosec G304 -- the repository's ROUTES.md
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var routes []docRoute
	var sectionLevel string
	var skipSection bool
	var subsectionLater bool
	var scanner *bufio.Scanner = bufio.NewScanner(file)
	var number int = 0
	for scanner.Scan() {
		number++
		var line string = scanner.Text()
		if strings.HasPrefix(line, "## ") {
			skipSection = strings.HasPrefix(line, "## 7.") || strings.HasPrefix(line, "## 8.") || strings.HasPrefix(line, "## 0.")
			sectionLevel = ""
			var match []string = levelInBackticks.FindStringSubmatch(line)
			if match != nil {
				sectionLevel = match[1]
			}
			subsectionLater = false
			continue
		}
		if skipSection {
			continue
		}
		var heading bool = strings.HasPrefix(line, "### ")
		var row bool = strings.HasPrefix(line, "| `")
		if heading {
			subsectionLater = strings.Contains(line, "Phase ")
		}
		if !heading && !row {
			continue
		}
		var level string = sectionLevel
		var reauth bool
		var later bool
		if heading {
			var _, after, found = strings.Cut(line, " — ")
			if !found {
				continue
			}
			var match []string = levelInBackticks.FindStringSubmatch(after)
			if match != nil {
				level = match[1]
			}
			reauth = strings.Contains(after, "+ `reauth`") && !strings.Contains(after, "(+ `reauth`")
			later = strings.Contains(after, "Phase ")
		} else {
			var cells []string = strings.Split(line, "|")
			if len(cells) > 2 {
				var access string = strings.TrimSpace(cells[2])
				var base, rest, _ = strings.Cut(access, " + ")
				if base == levelAdmin || base == levelUser || base == levelPublic {
					level = base
					reauth = rest == "reauth"
				}
			}
			later = subsectionLater || strings.Contains(cells[1], "(Phase ")
		}
		for _, match := range routeInBackticks.FindAllStringSubmatch(strings.SplitN(line, " — ", 2)[0], -1) {
			if row && !strings.HasPrefix(line, "| `"+match[1]) {
				break
			}
			var routePath string
			routePath, _, _ = strings.Cut(match[2], "?")
			routes = append(routes, docRoute{
				method: match[1], path: routePath, key: routeKey(match[1], match[2]),
				level: level, reauth: reauth, later: later, line: number,
			})
			if row {
				break // only the row's first cell defines a route
			}
		}
	}
	if err = scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return routes
}
