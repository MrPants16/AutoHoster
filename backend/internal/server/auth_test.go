package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPagesNeedLogin(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	for _, path := range []string{"/", "/account", "/audit"} {
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/login" {
			t.Errorf("%s: status %d, location %q", path, response.Code, response.Header().Get("Location"))
		}
	}
	// htmx requests get HX-Redirect instead of a 303 it would follow itself.
	var request *http.Request = httptest.NewRequest(http.MethodGet, "/account", nil)
	request.Header.Set("HX-Request", "true")
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), request)
	if response.Code != http.StatusOK || response.Header().Get("HX-Redirect") != "/login" {
		t.Errorf("htmx: status %d, HX-Redirect %q", response.Code, response.Header().Get("HX-Redirect"))
	}
}

func TestMalformedSessionCookieIsDropped(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var request *http.Request = httptest.NewRequest(http.MethodGet, "/login", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "not-a-token", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), request)
	if response.Code != http.StatusOK {
		t.Fatalf("status %d", response.Code)
	}
	var cleared bool = false
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == sessionCookieName && cookie.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("bad session cookie not cleared")
	}
}

func TestLoginCodeNeedsFlow(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var request *http.Request = httptest.NewRequest(http.MethodGet, "/login/2fa", nil)
	request.AddCookie(&http.Cookie{Name: flowCookieName, Value: "bogus", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	var response *httptest.ResponseRecorder = serve(server.Dashboard(), request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/login" {
		t.Errorf("status %d, location %q", response.Code, response.Header().Get("Location"))
	}
}

func TestInviteAndResetLinksChecked(t *testing.T) {
	var server *Server
	server, _ = testServer(t, &fakeDB{}, "")
	var cases []struct {
		path string
		want string
	} = []struct {
		path string
		want string
	}{
		{"/register", "invite-only"},
		{"/register?invite=nope", "invite link is not valid"},
		{"/reset", "reset link is not valid"},
		{"/reset?token=nope", "reset link is not valid"},
		{"/register/2fa", "Open your invite link again"},
		{"/reset/2fa", "Open your reset link again"},
	}
	for _, testCase := range cases {
		var response *httptest.ResponseRecorder = serve(server.Dashboard(), httptest.NewRequest(http.MethodGet, testCase.path, nil))
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), testCase.want) {
			t.Errorf("%s: status %d, body lacks %q", testCase.path, response.Code, testCase.want)
		}
		if inlineCode.MatchString(response.Body.String()) {
			t.Errorf("%s: inline code", testCase.path)
		}
	}
}

func TestSafeNext(t *testing.T) {
	var cases map[string]string = map[string]string{
		"/account":             "/account",
		"/sites/3?tab=env":     "/sites/3?tab=env",
		"":                     "/",
		"https://evil.test/":   "/",
		"//evil.test/":         "/",
		"/\\evil.test":         "/",
		"/ok\r\nSet-Cookie: x": "/",
		"javascript:alert(1)":  "/",
		"account":              "/",
	}
	for input, want := range cases {
		var got string = safeNext(input)
		if got != want {
			t.Errorf("safeNext(%q) = %q, want %q", input, got, want)
		}
	}
}
