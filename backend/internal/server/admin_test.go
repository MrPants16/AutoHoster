package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// concretePath fills a route pattern's parameters with an id.
func concretePath(pattern string) string {
	var parts []string = strings.Split(strings.TrimSuffix(pattern, "/"), "/")
	for index, part := range parts {
		if strings.HasPrefix(part, "{") {
			parts[index] = "1"
		}
	}
	var path string = strings.Join(parts, "/")
	if path == "" {
		return "/"
	}
	return path
}

func TestAdminRoutesAre404ForAnonymous(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var routes []Route
	var err error
	routes, err = server.Routes()
	if err != nil {
		t.Fatal(err)
	}
	var adminRoutes int = 0
	for _, route := range routes {
		if !strings.HasPrefix(route.Pattern, "/admin") {
			continue
		}
		adminRoutes++
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(route.Method, concretePath(route.Pattern), nil))
		// Unsafe methods without a CSRF token may stop at the CSRF check (403);
		// what matters is that nothing reveals or runs the admin route.
		if route.Method == http.MethodGet && response.Code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", route.Method, route.Pattern, response.Code)
		}
		if response.Code != http.StatusNotFound && response.Code != http.StatusForbidden {
			t.Errorf("%s %s: status %d", route.Method, route.Pattern, response.Code)
		}
	}
	if adminRoutes < 8 {
		t.Errorf("found only %d admin routes", adminRoutes)
	}
	// Unknown admin paths look the same.
	if serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/admin/nope", nil)).Code != http.StatusNotFound {
		t.Error("unknown admin path not 404")
	}
}

func TestLoadOwnSiteAnswers404(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var router *chi.Mux = server.dashboard.(*chi.Mux)
	router.Group(func(pages chi.Router) {
		pages.Use(server.loadIdentity)
		pages.Get("/test/sites/{siteID}", func(w http.ResponseWriter, r *http.Request) {
			var ok bool
			_, ok = server.loadOwnSite(w, r)
			if ok {
				_, _ = w.Write([]byte("loaded"))
			}
		})
	})
	// Not logged in, malformed ids, and no database: always 404, never a site.
	for _, path := range []string{"/test/sites/1", "/test/sites/0", "/test/sites/abc", "/test/sites/-1", "/test/sites/01"} {
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "loaded") {
			t.Errorf("%s: status %d", path, response.Code)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	var cases map[uint64]string = map[uint64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 41943040: "40 MiB", 1288490189: "1.2 GiB",
	}
	for size, want := range cases {
		if got := formatBytes(size); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", size, got, want)
		}
	}
}

func TestFormatUptime(t *testing.T) {
	var cases map[time.Duration]string = map[time.Duration]string{
		-time.Second:                 "0 h 0 min",
		3*time.Hour + 12*time.Minute: "3 h 12 min",
		98 * time.Hour:               "4 d 2 h",
	}
	for duration, want := range cases {
		if got := formatUptime(duration); got != want {
			t.Errorf("formatUptime(%s) = %q, want %q", duration, got, want)
		}
	}
}
