package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/web"
)

const testOrigin string = "https://autohoster.test"

// fakeDB is a Pinger whose answer the test chooses.
type fakeDB struct {
	err error
}

func (f *fakeDB) PingContext(context.Context) error {
	return f.err
}

// testServer builds a server with a test-only POST route, so the CSRF checks
// can be exercised before real forms exist.
func testServer(t *testing.T, database Pinger, sitesRoot string) (*Server, *bytes.Buffer) {
	t.Helper()
	var logs *bytes.Buffer = &bytes.Buffer{}
	var server *Server
	var err error
	server, err = New(Options{
		BaseURL:        testOrigin,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")},
		CSRFKey:        bytes.Repeat([]byte{9}, 32),
		DB:             database,
		SitesRoot:      sitesRoot,
		// No database: only anonymous requests and malformed tokens are
		// tested here; the rest is in test/integration.
		Accounts: accounts.New(accounts.Options{Logger: slog.New(slog.DiscardHandler)}),
		Logger:   slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	var router *chi.Mux = server.dashboard.(*chi.Mux)
	router.Group(func(pages chi.Router) {
		pages.Use((&csrfProtector{key: server.options.CSRFKey, origin: testOrigin}).middleware(server.renderError))
		pages.Post("/test/echo", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("changed"))
		})
		pages.Get("/test/panic", func(_ http.ResponseWriter, _ *http.Request) {
			panic("boom: secret detail")
		})
	})
	return server, logs
}

func serve(handler http.Handler, request *http.Request) *httptest.ResponseRecorder {
	var recorder *httptest.ResponseRecorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	for _, path := range []string{"/", "/login", "/missing", "/static/app.css"} {
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, path, nil))
		var header http.Header = response.Header()
		var want map[string]string = map[string]string{
			"Content-Security-Policy":      contentSecurityPolicy,
			"X-Content-Type-Options":       "nosniff",
			"X-Frame-Options":              "DENY",
			"Referrer-Policy":              "same-origin",
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Resource-Policy": "same-origin",
			"Strict-Transport-Security":    hstsValue,
			"Cache-Control":                "no-store",
			"Permissions-Policy":           permissionsPolicy,
		}
		for name, value := range want {
			if header.Get(name) != value {
				t.Errorf("%s: %s = %q, want %q", path, name, header.Get(name), value)
			}
		}
	}
}

func TestCSPIsStrict(t *testing.T) {
	for _, forbidden := range []string{"unsafe-inline", "unsafe-eval", "*", "http:", "https:"} {
		if strings.Contains(contentSecurityPolicy, forbidden) {
			t.Errorf("CSP contains %q", forbidden)
		}
	}
	for _, required := range []string{"default-src 'self'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'", "object-src 'none'"} {
		if !strings.Contains(contentSecurityPolicy, required) {
			t.Errorf("CSP lacks %q", required)
		}
	}
}

func TestNoHSTSOverHTTP(t *testing.T) {
	var server *Server
	var err error
	server, err = New(Options{
		BaseURL:  "http://localhost:8080",
		CSRFKey:  bytes.Repeat([]byte{1}, 32),
		Accounts: accounts.New(accounts.Options{}),
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS sent for an http:// base URL")
	}
}

// inlineCode finds anything the CSP would block or that breaks the
// "no inline code" rule: style attributes, <style>, inline <script>, on*= handlers.
var inlineCode *regexp.Regexp = regexp.MustCompile(`(?i)\sstyle=|<style|<script(?:\s[^>]*)?>[^<]|\son[a-z]+=|javascript:`)

func TestLoginPageRenders(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/login", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status %d", response.Code)
	}
	if response.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("content type %q", response.Header().Get("Content-Type"))
	}
	var body string = response.Body.String()
	for _, want := range []string{
		"<!doctype html>",
		"<title>Log in · AutoHoster</title>",
		`href="` + web.AssetPath("tokens.css") + `"`,
		`href="` + web.AssetPath("app.css") + `"`,
		`src="` + web.AssetPath("htmx.min.js") + `"`,
		`name="htmx-config"`,
		"&#34;allowEval&#34;:false",
		"&#34;includeIndicatorStyles&#34;:false",
		"&#34;historyCacheSize&#34;:0",
		"hx-headers=",
		`action="/login"`,
		`name="csrfToken"`,
		`autocomplete="current-password"`,
	} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
			t.Errorf("page lacks %q", want)
		}
	}
	if inlineCode.MatchString(body) {
		t.Errorf("page contains inline code: %q", inlineCode.FindString(body))
	}
	// The CSRF token in hx-headers must be the one for the cookie we got.
	var cookie *http.Cookie = csrfCookie(t, response)
	var token string = extractToken(t, body)
	var secret []byte
	var ok bool
	secret, ok = readSecret(&http.Request{Header: http.Header{"Cookie": {cookie.String()}}})
	if !ok || !(&csrfProtector{key: bytes.Repeat([]byte{9}, 32)}).validToken(secret, nil, token) {
		t.Error("page token doesn't match the cookie")
	}
}

func TestErrorPagesAreGeneric(t *testing.T) {
	var server *Server
	var logs *bytes.Buffer
	server, logs = testServer(t, &fakeDB{}, "")

	var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/no/such/page", nil))
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "Page not found.") {
		t.Errorf("404: %d %q", response.Code, response.Body.String())
	}
	if inlineCode.MatchString(response.Body.String()) {
		t.Error("error page contains inline code")
	}

	response = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/test/panic", nil))
	if response.Code != http.StatusInternalServerError {
		t.Errorf("panic: status %d", response.Code)
	}
	if strings.Contains(response.Body.String(), "boom") || strings.Contains(response.Body.String(), "goroutine") {
		t.Error("500 page shows panic details")
	}
	if !strings.Contains(logs.String(), "boom: secret detail") || !strings.Contains(logs.String(), "stack=") {
		t.Error("panic not logged with its stack")
	}

	var request *http.Request = httptest.NewRequest(http.MethodGet, "/no/such/page", nil)
	request.Header.Set("HX-Request", "true")
	response = serve(server.Dashboard(), request)
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "<html") || !strings.Contains(response.Body.String(), "Page not found.") {
		t.Errorf("htmx 404 should be a fragment: %q", response.Body.String())
	}

	response = serve(server.Dashboard(), httptest.NewRequest(http.MethodDelete, "/", nil))
	if response.Code != http.StatusForbidden && response.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE /: status %d", response.Code)
	}
}

func TestStaticFiles(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	for _, name := range []string{"app.css", "tokens.css", "htmx.min.js", "htmx-sse.js"} {
		var path string = web.AssetPath(name)
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, response.Code)
			continue
		}
		if response.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: Cache-Control %q", path, response.Header().Get("Cache-Control"))
		}
		var wantType string = "text/css; charset=utf-8"
		if strings.HasSuffix(name, ".js") {
			wantType = "text/javascript; charset=utf-8"
		}
		if response.Header().Get("Content-Type") != wantType {
			t.Errorf("%s: Content-Type %q", path, response.Header().Get("Content-Type"))
		}
		if response.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s sets a cookie", path)
		}
		// A repeat visit with the ETag gets 304.
		var request *http.Request = httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("If-None-Match", response.Header().Get("ETag"))
		if serve(server.Dashboard(), request).Code != http.StatusNotModified {
			t.Errorf("%s: no 304 for a matching ETag", path)
		}
	}
	for _, path := range []string{"/static/app.css", "/static/app.0000000000000000.css", "/static/", "/static/../go.mod", "/static/htmx.LICENSE"} {
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, response.Code)
		}
	}
}

func csrfCookie(t *testing.T, response *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			return cookie
		}
	}
	t.Fatal("no CSRF cookie set")
	return nil
}

var tokenPattern *regexp.Regexp = regexp.MustCompile(`X-CSRF-Token&#34;:&#34;([A-Za-z0-9_-]+)&#34;`)

func extractToken(t *testing.T, body string) string {
	t.Helper()
	var match []string = tokenPattern.FindStringSubmatch(body)
	if match == nil {
		t.Fatal("no CSRF token in the page")
	}
	return match[1]
}

func TestCSRFCookieAttributes(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/login", nil))
	var cookie *http.Cookie = csrfCookie(t, response)
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Errorf("cookie attributes: %+v", cookie)
	}
	// With the cookie already set, it isn't sent again.
	var request *http.Request = httptest.NewRequest(http.MethodGet, "/login", nil)
	request.AddCookie(cookie)
	if serve(server.Dashboard(), request).Header().Get("Set-Cookie") != "" {
		t.Error("cookie set again although the browser has one")
	}
}

func TestCSRFChecks(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var first *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/login", nil))
	var cookie *http.Cookie = csrfCookie(t, first)
	var token string = extractToken(t, first.Body.String())

	var otherResponse *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/login", nil))
	var otherCookie *http.Cookie = csrfCookie(t, otherResponse)

	type csrfCase struct {
		name       string
		cookie     *http.Cookie
		origin     string
		fetchSite  string
		header     string
		form       string
		wantStatus int
	}
	var cases []csrfCase = []csrfCase{
		{name: "header token", cookie: cookie, origin: testOrigin, header: token, wantStatus: http.StatusOK},
		{name: "form token", cookie: cookie, origin: testOrigin, form: "csrfToken=" + url.QueryEscape(token), wantStatus: http.StatusOK},
		{name: "fetch metadata same-origin", cookie: cookie, origin: testOrigin, fetchSite: "same-origin", header: token, wantStatus: http.StatusOK},
		{name: "origin case-insensitive", cookie: cookie, origin: "HTTPS://AUTOHOSTER.TEST", header: token, wantStatus: http.StatusOK},
		{name: "no token", cookie: cookie, origin: testOrigin, wantStatus: http.StatusForbidden},
		{name: "wrong token", cookie: cookie, origin: testOrigin, header: changedFirstChar(token), wantStatus: http.StatusForbidden},
		{name: "token of another browser", cookie: otherCookie, origin: testOrigin, header: token, wantStatus: http.StatusForbidden},
		{name: "no cookie", origin: testOrigin, header: token, wantStatus: http.StatusForbidden},
		{name: "no origin", cookie: cookie, header: token, wantStatus: http.StatusForbidden},
		{name: "other origin", cookie: cookie, origin: "https://evil.test", header: token, wantStatus: http.StatusForbidden},
		{name: "origin with other port", cookie: cookie, origin: testOrigin + ":8443", header: token, wantStatus: http.StatusForbidden},
		{name: "null origin", cookie: cookie, origin: "null", header: token, wantStatus: http.StatusForbidden},
		{name: "cross-site fetch", cookie: cookie, origin: testOrigin, fetchSite: "cross-site", header: token, wantStatus: http.StatusForbidden},
		{name: "same-site fetch", cookie: cookie, origin: testOrigin, fetchSite: "same-site", header: token, wantStatus: http.StatusForbidden},
	}
	for _, testCase := range cases {
		var body io.Reader = http.NoBody
		if testCase.form != "" {
			body = strings.NewReader(testCase.form)
		}
		var request *http.Request = httptest.NewRequest(http.MethodPost, "/test/echo", body)
		if testCase.form != "" {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if testCase.cookie != nil {
			request.AddCookie(testCase.cookie)
		}
		if testCase.origin != "" {
			request.Header.Set("Origin", testCase.origin)
		}
		if testCase.fetchSite != "" {
			request.Header.Set("Sec-Fetch-Site", testCase.fetchSite)
		}
		if testCase.header != "" {
			request.Header.Set(csrfHeaderName, testCase.header)
		}
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), request)
		if response.Code != testCase.wantStatus {
			t.Errorf("%s: status %d, want %d", testCase.name, response.Code, testCase.wantStatus)
		}
		if testCase.wantStatus == http.StatusOK && response.Body.String() != "changed" {
			t.Errorf("%s: handler did not run", testCase.name)
		}
		if testCase.wantStatus != http.StatusOK && strings.Contains(response.Body.String(), "changed") {
			t.Errorf("%s: handler ran although the check failed", testCase.name)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var first *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, "/login", nil))
	var cookie *http.Cookie = csrfCookie(t, first)
	var token string = extractToken(t, first.Body.String())

	var big string = "csrfToken=" + token + "&pad=" + strings.Repeat("a", int(defaultBodyLimit))
	// Declared too large: refused before reading.
	var request *http.Request = httptest.NewRequest(http.MethodPost, "/test/echo", strings.NewReader(big))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", testOrigin)
	request.AddCookie(cookie)
	if serve(server.Dashboard(), request).Code != http.StatusRequestEntityTooLarge {
		t.Error("declared oversize body not refused with 413")
	}
	// Length not declared (chunked): refused while reading.
	request = httptest.NewRequest(http.MethodPost, "/test/echo", io.MultiReader(strings.NewReader(big)))
	request.ContentLength = -1
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", testOrigin)
	request.AddCookie(cookie)
	if serve(server.Dashboard(), request).Code != http.StatusRequestEntityTooLarge {
		t.Error("streamed oversize body not refused with 413")
	}
}

func TestRateLimit(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var limited bool = false
	for index := 0; index < dashboardRateLimit.Burst+5; index++ {
		var request *http.Request = httptest.NewRequest(http.MethodGet, "/missing", nil)
		request.RemoteAddr = "192.0.2.50:1234"
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), request)
		if response.Code == http.StatusTooManyRequests {
			limited = true
			if response.Header().Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
			break
		}
	}
	if !limited {
		t.Error("never rate limited")
	}
	// Another client is not affected.
	var request *http.Request = httptest.NewRequest(http.MethodGet, "/missing", nil)
	request.RemoteAddr = "192.0.2.51:1234"
	if serve(server.Dashboard(), request).Code == http.StatusTooManyRequests {
		t.Error("other client limited too")
	}
}

func TestResolveClientIP(t *testing.T) {
	var trusted []netip.Prefix = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("fd00::/64")}
	var cases []struct {
		remote string
		xff    []string
		want   string
	} = []struct {
		remote string
		xff    []string
		want   string
	}{
		{remote: "192.0.2.1:5000", want: "192.0.2.1"},
		{remote: "192.0.2.1:5000", xff: []string{"203.0.113.9"}, want: "192.0.2.1"}, // untrusted peer: header ignored
		{remote: "10.0.0.5:5000", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{remote: "10.0.0.5:5000", xff: []string{"1.1.1.1, 203.0.113.9"}, want: "203.0.113.9"},    // forged left entry ignored
		{remote: "10.0.0.5:5000", xff: []string{"203.0.113.9, 10.0.0.7"}, want: "203.0.113.9"},   // two proxies
		{remote: "10.0.0.5:5000", xff: []string{"203.0.113.9", "10.0.0.7"}, want: "203.0.113.9"}, // two header lines
		{remote: "10.0.0.5:5000", xff: []string{"garbage"}, want: "10.0.0.5"},
		{remote: "10.0.0.5:5000", xff: []string{"203.0.113.9, garbage"}, want: "10.0.0.5"},
		{remote: "10.0.0.5:5000", xff: []string{"10.0.0.6"}, want: "10.0.0.6"},
		{remote: "10.0.0.5:5000", want: "10.0.0.5"},
		{remote: "[fd00::1]:5000", xff: []string{"2001:db8::5"}, want: "2001:db8::5"},
		{remote: "[::ffff:10.0.0.5]:5000", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{remote: "not an address", want: "invalid IP"},
	}
	for _, testCase := range cases {
		var got netip.Addr = resolveClientIP(testCase.remote, testCase.xff, trusted)
		if got.String() != testCase.want {
			t.Errorf("remote %s, xff %v: got %s, want %s", testCase.remote, testCase.xff, got, testCase.want)
		}
	}
}

func TestHealthz(t *testing.T) {
	var sitesRoot string = t.TempDir()
	var database *fakeDB = &fakeDB{}
	var server *Server
	server, _ = testServer(t, database, sitesRoot)
	var check func(string, map[string]string) *httptest.ResponseRecorder = func(remote string, header map[string]string) *httptest.ResponseRecorder {
		var request *http.Request = httptest.NewRequest(http.MethodGet, "/healthz", nil)
		request.RemoteAddr = remote
		for name, value := range header {
			request.Header.Set(name, value)
		}
		return serve(server.Dashboard(), request)
	}

	var response *httptest.ResponseRecorder = check("127.0.0.1:4000", nil)
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != "nas\n" {
		t.Errorf("no marker: %d %q", response.Code, response.Body.String())
	}
	var err error = os.WriteFile(filepath.Join(sitesRoot, SitesRootMarker), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	response = check("127.0.0.1:4000", nil)
	if response.Code != http.StatusOK || response.Body.String() != "ok\n" {
		t.Errorf("healthy: %d %q", response.Code, response.Body.String())
	}
	response = check("[::1]:4000", nil)
	if response.Code != http.StatusOK {
		t.Errorf("IPv6 loopback: %d", response.Code)
	}
	database.err = errors.New("connection refused")
	response = check("127.0.0.1:4000", nil)
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != "db\n" {
		t.Errorf("db down: %d %q", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "refused") {
		t.Error("healthz leaks error details")
	}
	// Not from this machine, or through a proxy: looks like it doesn't exist.
	if check("192.0.2.1:4000", nil).Code != http.StatusNotFound {
		t.Error("remote client reached /healthz")
	}
	if check("127.0.0.1:4000", map[string]string{"X-Forwarded-For": "192.0.2.1"}).Code != http.StatusNotFound {
		t.Error("proxied request reached /healthz")
	}
}

func TestWebhookListenerAnswers404(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	for _, path := range []string{"/", "/hooks/1", "/healthz", web.AssetPath("app.css")} {
		var response *httptest.ResponseRecorder = serve(server.Webhook(), httptest.NewRequest(http.MethodPost, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", path, response.Code)
		}
		if response.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: security headers missing", path)
		}
	}
}

func TestRunServesAndStops(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var done chan error = make(chan error, 1)

	// Find two free ports.
	var dashboardAddr string = freeAddr(t)
	var webhookAddr string = freeAddr(t)
	go func() {
		done <- server.Run(ctx, dashboardAddr, webhookAddr)
	}()

	var client *http.Client = &http.Client{Timeout: 2 * time.Second}
	var dashboardStatus int = waitForStatus(t, client, "http://"+dashboardAddr+"/")
	var webhookStatus int = waitForStatus(t, client, "http://"+webhookAddr+"/")
	if dashboardStatus != http.StatusOK || webhookStatus != http.StatusNotFound {
		t.Errorf("dashboard %d, webhook %d", dashboardStatus, webhookStatus)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	var listener *httptest.Server = httptest.NewServer(http.NotFoundHandler())
	var addr string = listener.Listener.Addr().String()
	listener.Close()
	return addr
}

func waitForStatus(t *testing.T, client *http.Client, address string) int {
	t.Helper()
	var deadline time.Time = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var response *http.Response
		var err error
		response, err = client.Get(address)
		if err == nil {
			_ = response.Body.Close()
			return response.StatusCode
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never answered", address)
	return 0
}

// changedFirstChar returns the token with a different first character, so
// it is always wrong (changing the last character to a fixed letter left it
// unchanged whenever it already ended in that letter).
func changedFirstChar(token string) string {
	if token[0] == 'A' {
		return "B" + token[1:]
	}
	return "A" + token[1:]
}
