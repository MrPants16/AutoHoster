//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base32"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/auth"
	"github.com/mrpants16/autohoster/backend/internal/cli"
	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
)

// testPassword passes the password rules.
const testPassword string = "plum-orbit-candle-9472"

// testClock is a clock the tests move forward by hand.
type testClock struct {
	mutex sync.Mutex
	now   time.Time
}

func (c *testClock) Now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.now
}

func (c *testClock) Advance(duration time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.now = c.now.Add(duration)
}

// authEnv is a dashboard on a real database, served over TLS (the cookies
// are __Host- cookies, which browsers only send over https).
type authEnv struct {
	t        *testing.T
	database testDatabase
	runtime  *sql.DB
	clock    *testClock
	service  *accounts.Service
	server   *httptest.Server
	routes   *dashboard.Server
	ports    *ports.Service
	// sitesRoot is the dashboard's sites folder (with the mount marker).
	sitesRoot string
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	return newAuthEnvWith(t, nil)
}

// newAuthEnvWith is newAuthEnv with changed dashboard options. The sites
// folder is a temporary folder with the mount marker.
func newAuthEnvWith(t *testing.T, change func(options *dashboard.Options)) *authEnv {
	t.Helper()
	var database testDatabase = newTestDatabase(t)
	database.migrate(t)
	var runtime *sql.DB = database.open(t, db.AccountRuntime)
	var box *secrets.Box
	var err error
	box, err = secrets.NewBox(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var clock *testClock = &testClock{now: time.Now().UTC()}
	var logger *slog.Logger = slog.New(slog.NewTextHandler(testLogWriter{t: t}, nil))
	var service *accounts.Service = accounts.New(accounts.Options{DB: runtime, Box: box, Logger: logger, Now: clock.Now})
	var portService *ports.Service = ports.New(ports.Options{DB: runtime, Policy: ports.NewPolicy(map[uint16]string{8150: "test reserved"}), Now: clock.Now})

	// The listener exists before the server starts, so the base URL (the
	// origin the CSRF check expects) is known up front.
	var testServer *httptest.Server = httptest.NewUnstartedServer(http.NotFoundHandler())
	var sitesRoot string = t.TempDir()
	err = os.WriteFile(filepath.Join(sitesRoot, dashboard.SitesRootMarker), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var options dashboard.Options = dashboard.Options{
		BaseURL:   "https://" + testServer.Listener.Addr().String(),
		CSRFKey:   bytes.Repeat([]byte{5}, 32),
		DB:        runtime,
		SitesRoot: sitesRoot,
		Accounts:  service,
		Queries:   store.New(runtime),
		Ports:     portService,
		SQL:       runtime,
		Box:       box,
		Now:       clock.Now,
		Logger:    logger,
	}
	if change != nil {
		change(&options)
	}
	var server *dashboard.Server
	server, err = dashboard.New(options)
	if err != nil {
		t.Fatal(err)
	}
	testServer.Config.Handler = server.Dashboard()
	testServer.StartTLS()
	t.Cleanup(testServer.Close)
	return &authEnv{t: t, database: database, runtime: runtime, clock: clock, service: service, server: testServer, routes: server, ports: portService, sitesRoot: sitesRoot}
}

// testLogWriter sends log lines to the test's output (shown on failure).
type testLogWriter struct {
	t *testing.T
}

func (w testLogWriter) Write(data []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(data)))
	return len(data), nil
}

// browser keeps cookies and the latest CSRF token, like a real browser tab.
type browser struct {
	t      *testing.T
	env    *authEnv
	client *http.Client
	token  string
}

func (e *authEnv) newBrowser() *browser {
	var jar *cookiejar.Jar
	var err error
	jar, err = cookiejar.New(nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var client http.Client = *e.server.Client()
	client.Jar = jar
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &browser{t: e.t, env: e, client: &client}
}

// response is what a request returned.
type response struct {
	status int
	header http.Header
	body   string
}

func (r response) location() string {
	return r.header.Get("Location")
}

var csrfFieldPattern *regexp.Regexp = regexp.MustCompile(`name="csrfToken" value="([^"]+)"`)

func (b *browser) do(request *http.Request) response {
	b.t.Helper()
	var result *http.Response
	var err error
	result, err = b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	var body []byte
	body, err = io.ReadAll(result.Body)
	_ = result.Body.Close()
	if err != nil {
		b.t.Fatal(err)
	}
	var match []string = csrfFieldPattern.FindStringSubmatch(string(body))
	if match != nil {
		b.token = html.UnescapeString(match[1])
	}
	return response{status: result.StatusCode, header: result.Header, body: string(body)}
}

func (b *browser) get(path string) response {
	b.t.Helper()
	var request *http.Request
	var err error
	request, err = http.NewRequest(http.MethodGet, b.env.server.URL+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do(request)
}

// post sends a form with the current CSRF token, as the page's form would.
func (b *browser) post(path string, form url.Values) response {
	b.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if b.token != "" && !form.Has("csrfToken") {
		form.Set("csrfToken", b.token)
	}
	var request *http.Request
	var err error
	request, err = http.NewRequest(http.MethodPost, b.env.server.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", b.env.server.URL)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	return b.do(request)
}

// expect fails the test unless the response has the status (and, if set,
// the redirect target and a piece of text).
func expect(t *testing.T, what string, got response, status int, location string, contains string) {
	t.Helper()
	if got.status != status {
		t.Fatalf("%s: status %d, want %d\n%s", what, got.status, status, got.body)
	}
	if location != "" && got.location() != location {
		t.Fatalf("%s: location %q, want %q", what, got.location(), location)
	}
	if contains != "" && !strings.Contains(got.body, contains) {
		t.Fatalf("%s: body lacks %q\n%s", what, contains, got.body)
	}
}

var secretTextPattern *regexp.Regexp = regexp.MustCompile(`class="secret-text mono">([A-Z2-7 ]+)<`)

// totpSecretFrom reads the 2FA secret shown on an enrollment page.
func totpSecretFrom(t *testing.T, body string) []byte {
	t.Helper()
	if !strings.Contains(body, `<svg class="qr-code"`) {
		t.Fatal("enrollment page has no QR code")
	}
	var match []string = secretTextPattern.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("no secret on the enrollment page:\n%s", body)
	}
	var secret []byte
	var err error
	secret, err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(match[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// code returns the current 2FA code, and moves the clock to the next time
// step first so a code is never reused.
func (e *authEnv) code(secret []byte) string {
	e.clock.Advance(30 * time.Second)
	return auth.GenerateTOTP(secret, e.clock.Now())
}

// wrongCode is a code that is not valid right now.
func (e *authEnv) wrongCode(secret []byte) string {
	var current string = auth.GenerateTOTP(secret, e.clock.Now())
	for _, candidate := range []string{"000000", "111111", "222222"} {
		if candidate != current && candidate != auth.GenerateTOTP(secret, e.clock.Now().Add(-30*time.Second)) && candidate != auth.GenerateTOTP(secret, e.clock.Now().Add(30*time.Second)) {
			return candidate
		}
	}
	return "333333"
}

// newInvite creates an invite link token.
func (e *authEnv) newInvite(label string, lifetime time.Duration) string {
	e.t.Helper()
	var token string
	var err error
	token, _, err = e.service.CreateInvite(context.Background(), label, lifetime, nil, accounts.Client{IP: "cli"})
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// signUp registers an account through the web pages and returns its 2FA
// secret. The browser is logged in afterwards.
func (e *authEnv) signUp(b *browser, username string) []byte {
	e.t.Helper()
	var invite string = e.newInvite("for "+username, accounts.DefaultInviteLifetime)
	expect(e.t, "register page", b.get("/register?invite="+url.QueryEscape(invite)), http.StatusOK, "", "Create your AutoHoster account")
	expect(e.t, "register", b.post("/register", url.Values{"invite": {invite}, "username": {username}, "password": {testPassword}, "passwordRepeat": {testPassword}}),
		http.StatusSeeOther, "/register/2fa", "")
	var page response = b.get("/register/2fa")
	expect(e.t, "enroll page", page, http.StatusOK, "", "Set up two-factor authentication")
	var secret []byte = totpSecretFrom(e.t, page.body)
	expect(e.t, "confirm 2FA", b.post("/register/2fa", url.Values{"code": {e.code(secret)}}), http.StatusSeeOther, "/", "")
	return secret
}

// logIn logs a browser in with username, password and code.
func (e *authEnv) logIn(b *browser, username string, password string, secret []byte) {
	e.t.Helper()
	expect(e.t, "login page", b.get("/login"), http.StatusOK, "", "Log in")
	expect(e.t, "login", b.post("/login", url.Values{"username": {username}, "password": {password}}), http.StatusSeeOther, "/login/2fa", "")
	expect(e.t, "code page", b.get("/login/2fa"), http.StatusOK, "", "Two-factor code")
	expect(e.t, "code", b.post("/login/2fa", url.Values{"code": {e.code(secret)}}), http.StatusSeeOther, "/", "")
}

func TestInviteRegisterLoginLogout(t *testing.T) {
	var env *authEnv = newAuthEnv(t)

	// The first invite comes from the command line.
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var code int = cli.Run(context.Background(), []string{"--env-file", "", "invite", "create", "--label", "Sam"}, &stdout, &stderr,
		serveEnviron(t, env.database, freeLocalAddr(t), t.TempDir()))
	if code != 0 {
		t.Fatalf("invite create: code %d\n%s", code, stderr.String())
	}
	var link *url.URL
	var err error
	link, err = url.Parse(strings.TrimSpace(stdout.String()))
	if err != nil || link.Path != "/register" || link.Query().Get("invite") == "" {
		t.Fatalf("invite create printed %q", stdout.String())
	}
	var invite string = link.Query().Get("invite")

	var tab *browser = env.newBrowser()
	expect(t, "register page", tab.get("/register?invite="+url.QueryEscape(invite)), http.StatusOK, "", "Sam")

	// Live username check.
	expect(t, "free name", tab.post("/register/check/username", url.Values{"invite": {invite}, "username": {"sam"}}), http.StatusOK, "", "available")
	expect(t, "bad name", tab.post("/register/check/username", url.Values{"invite": {invite}, "username": {"S A M"}}), http.StatusOK, "", "field-error")
	expect(t, "check without invite", tab.post("/register/check/username", url.Values{"invite": {"nope"}, "username": {"sam"}}), http.StatusNotFound, "", "")

	// Form errors keep the form.
	expect(t, "short password", tab.post("/register", url.Values{"invite": {invite}, "username": {"sam"}, "password": {"short"}, "passwordRepeat": {"short"}}),
		http.StatusUnprocessableEntity, "", "field-error")
	expect(t, "register", tab.post("/register", url.Values{"invite": {invite}, "username": {"sam"}, "password": {testPassword}, "passwordRepeat": {testPassword}}),
		http.StatusSeeOther, "/register/2fa", "")
	var page response = tab.get("/register/2fa")
	var secret []byte = totpSecretFrom(t, page.body)
	expect(t, "wrong code", tab.post("/register/2fa", url.Values{"code": {env.wrongCode(secret)}}), http.StatusUnprocessableEntity, "", "Invalid code.")
	var firstCode string = env.code(secret)
	expect(t, "confirm 2FA", tab.post("/register/2fa", url.Values{"code": {firstCode}}), http.StatusSeeOther, "/", "")

	// Logged in; the new account may create no sites yet.
	expect(t, "home", tab.get("/"), http.StatusOK, "", "No sites yet.")
	expect(t, "account", tab.get("/account"), http.StatusOK, "", "this session")
	var row struct {
		maxSites uint32
		status   string
	}
	err = env.runtime.QueryRow("SELECT max_sites, status FROM users WHERE username = 'sam'").Scan(&row.maxSites, &row.status)
	if err != nil || row.maxSites != 0 || row.status != "active" {
		t.Errorf("new account: %+v, %v", row, err)
	}

	// The invite is used up.
	expect(t, "used invite", env.newBrowser().get("/register?invite="+url.QueryEscape(invite)), http.StatusNotFound, "", "not valid")

	// Log out.
	expect(t, "logout", tab.post("/logout", nil), http.StatusSeeOther, "/login", "")
	expect(t, "home after logout", tab.get("/"), http.StatusSeeOther, "/login", "")
	tab.get("/login")

	// Wrong password and unknown account look the same.
	var wrong response = tab.post("/login", url.Values{"username": {"sam"}, "password": {"wrong-password-123"}})
	var unknown response = tab.post("/login", url.Values{"username": {"nobody"}, "password": {"wrong-password-123"}})
	expect(t, "wrong password", wrong, http.StatusUnprocessableEntity, "", "Invalid username or password.")
	expect(t, "unknown user", unknown, http.StatusUnprocessableEntity, "", "Invalid username or password.")

	// The 2FA code used at sign-up can't be used again.
	expect(t, "login", tab.post("/login", url.Values{"username": {"sam"}, "password": {testPassword}}), http.StatusSeeOther, "/login/2fa", "")
	tab.get("/login/2fa")
	expect(t, "replayed code", tab.post("/login/2fa", url.Values{"code": {firstCode}}), http.StatusUnprocessableEntity, "", "Invalid code.")
	expect(t, "fresh code", tab.post("/login/2fa", url.Values{"code": {env.code(secret)}}), http.StatusSeeOther, "/", "")
	expect(t, "home again", tab.get("/"), http.StatusOK, "", "sam")

	// The audit log has the account's events.
	var audit response = tab.get("/audit")
	expect(t, "audit", audit, http.StatusOK, "", "login_ok")
	for _, action := range []string{"register", "logout", "login_fail"} {
		if !strings.Contains(audit.body, action) {
			t.Errorf("audit log lacks %s", action)
		}
	}
	expect(t, "audit filter", tab.get("/audit?action=logout"), http.StatusOK, "", "logout")
	// (">login_ok<" is also in the filter's option list; look at the cells.)
	if strings.Contains(tab.get("/audit?action=logout").body, `<td class="mono">login_ok</td>`) {
		t.Error("audit filter shows other actions")
	}
}

func TestCSRFOnAuthForms(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var tab *browser = env.newBrowser()
	var secret []byte = env.signUp(tab, "sam")
	_ = secret
	tab.get("/account")

	// No token, a made-up token, or a token from before the login: refused.
	expect(t, "no token", tab.post("/logout", url.Values{"csrfToken": {""}}), http.StatusForbidden, "", "")
	expect(t, "bad token", tab.post("/logout", url.Values{"csrfToken": {"AAAA"}}), http.StatusForbidden, "", "")
	var other *browser = env.newBrowser()
	other.get("/login")
	expect(t, "token of another browser", tab.post("/logout", url.Values{"csrfToken": {other.token}}), http.StatusForbidden, "", "")

	// Another origin is refused even with the right token.
	var request *http.Request
	var err error
	request, err = http.NewRequest(http.MethodPost, env.server.URL+"/logout", strings.NewReader(url.Values{"csrfToken": {tab.token}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://evil.test")
	expect(t, "other origin", tab.do(request), http.StatusForbidden, "", "")

	// Still logged in after all of that.
	expect(t, "still logged in", tab.get("/"), http.StatusOK, "", "sam")
	expect(t, "logout", tab.post("/logout", nil), http.StatusSeeOther, "/login", "")
}

func TestLoginLockoutAndRateLimit(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var tab *browser = env.newBrowser()
	var secret []byte = env.signUp(tab, "sam")
	_ = secret
	var ctx context.Context = context.Background()
	var client accounts.Client = accounts.Client{IP: "192.0.2.1"}

	for attempt := 0; attempt < 5; attempt++ {
		var err error
		_, err = env.service.Login(ctx, "sam", "wrong-password-123", client)
		if !errors.Is(err, accounts.ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	// Locked: even the right password is refused, with the same error.
	var err error
	_, err = env.service.Login(ctx, "sam", testPassword, client)
	if !errors.Is(err, accounts.ErrInvalidCredentials) {
		t.Fatalf("locked account logged in: %v", err)
	}
	env.clock.Advance(61 * time.Second)
	_, err = env.service.Login(ctx, "sam", testPassword, client)
	if err != nil {
		t.Fatalf("after the lockout: %v", err)
	}

	// The login form is rate limited per account name.
	var limited bool = false
	var other *browser = env.newBrowser()
	other.get("/login")
	for attempt := 0; attempt < 8 && !limited; attempt++ {
		var result response = other.post("/login", url.Values{"username": {"Victim"}, "password": {"wrong-password-123"}})
		if result.status == http.StatusTooManyRequests {
			limited = true
			if result.header.Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
		}
	}
	if !limited {
		t.Error("login form never rate limited")
	}
}

func TestTooManyWrongCodes(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var secret []byte = env.signUp(env.newBrowser(), "sam")
	var ctx context.Context = context.Background()
	var client accounts.Client = accounts.Client{IP: "192.0.2.1"}
	var flow string
	var err error
	flow, err = env.service.Login(ctx, "sam", testPassword, client)
	if err != nil {
		var detail string
		_ = env.runtime.QueryRow("SELECT CAST(detail AS CHAR) FROM audit_log ORDER BY id DESC LIMIT 1").Scan(&detail)
		t.Fatalf("%v (%s)", err, detail)
	}
	for attempt := 0; attempt < 5; attempt++ {
		_, err = env.service.ConfirmLogin(ctx, flow, env.wrongCode(secret), client)
		if !errors.Is(err, accounts.ErrInvalidCode) && !errors.Is(err, accounts.ErrTooManyCodes) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	_, err = env.service.ConfirmLogin(ctx, flow, env.code(secret), client)
	if !errors.Is(err, accounts.ErrTooManyCodes) && !errors.Is(err, accounts.ErrFlowExpired) {
		t.Fatalf("right code after 5 wrong ones: %v", err)
	}

	// Wrong codes count towards the lockout too.
	_, err = env.service.Login(ctx, "sam", testPassword, client)
	if !errors.Is(err, accounts.ErrInvalidCredentials) {
		t.Fatalf("login after 5 wrong codes should be locked: %v", err)
	}
	env.clock.Advance(61 * time.Second)

	// A login step also expires after 5 minutes.
	flow, err = env.service.Login(ctx, "sam", testPassword, client)
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(6 * time.Minute)
	_, err = env.service.ConfirmLogin(ctx, flow, env.code(secret), client)
	if !errors.Is(err, accounts.ErrFlowExpired) {
		t.Fatalf("expired login step: %v", err)
	}
}

func TestExpiredAndRacedInvites(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var ctx context.Context = context.Background()

	var expired string = env.newInvite("soon gone", time.Hour)
	env.clock.Advance(61 * time.Minute)
	expect(t, "expired invite", env.newBrowser().get("/register?invite="+url.QueryEscape(expired)), http.StatusNotFound, "", "not valid")
	var err error
	_, err = env.service.Register(ctx, expired, "late", testPassword, testPassword)
	if !errors.Is(err, accounts.ErrInvalidInvite) {
		t.Errorf("register with expired invite: %v", err)
	}

	// Two people start with the same invite; only the first to confirm wins.
	var shared string = env.newInvite("shared", time.Hour)
	var first *browser = env.newBrowser()
	var second *browser = env.newBrowser()
	var enrollSecrets [2][]byte
	for index, tab := range []*browser{first, second} {
		var username string = []string{"first", "second"}[index]
		tab.get("/register?invite=" + url.QueryEscape(shared))
		expect(t, "register "+username, tab.post("/register", url.Values{"invite": {shared}, "username": {username}, "password": {testPassword}, "passwordRepeat": {testPassword}}),
			http.StatusSeeOther, "/register/2fa", "")
		enrollSecrets[index] = totpSecretFrom(t, tab.get("/register/2fa").body)
	}
	expect(t, "first confirms", first.post("/register/2fa", url.Values{"code": {env.code(enrollSecrets[0])}}), http.StatusSeeOther, "/", "")
	expect(t, "second confirms", second.post("/register/2fa", url.Values{"code": {env.code(enrollSecrets[1])}}), http.StatusNotFound, "", "not valid")
	var count int
	err = env.runtime.QueryRow("SELECT COUNT(*) FROM users WHERE username = 'second'").Scan(&count)
	if err != nil || count != 0 {
		t.Errorf("losing sign-up not deleted: %d, %v", count, err)
	}
}

func TestSessionTimeouts(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var tab *browser = env.newBrowser()
	var secret []byte = env.signUp(tab, "sam")

	// Idle for more than 30 minutes: logged out.
	env.clock.Advance(31 * time.Minute)
	expect(t, "idle session", tab.get("/"), http.StatusSeeOther, "/login", "")

	// Active all the time: still logged out after 12 hours.
	env.logIn(tab, "sam", testPassword, secret)
	var start time.Time = env.clock.Now()
	// Requests every 20 minutes keep it from going idle ...
	for env.clock.Now().Sub(start)+20*time.Minute < accounts.SessionMaxAge {
		env.clock.Advance(20 * time.Minute)
		expect(t, "active session", tab.get("/"), http.StatusOK, "", "sam")
	}
	// ... but not past 12 hours (idle here is only 21 minutes).
	env.clock.Advance(21 * time.Minute)
	expect(t, "session too old", tab.get("/"), http.StatusSeeOther, "/login", "")
}

func TestReauthAndNewTOTPDevice(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var tab *browser = env.newBrowser()
	var oldSecret []byte = env.signUp(tab, "sam")
	tab.get("/account")

	// A login doesn't count as re-authentication.
	expect(t, "needs reauth", tab.post("/account/2fa/reset", nil), http.StatusUnauthorized, "", "Confirm it")
	expect(t, "wrong password", tab.post("/reauth", url.Values{"next": {"/account"}, "password": {"wrong-password-123"}}), http.StatusUnprocessableEntity, "", "Wrong password or code.")
	// next can't point to another site.
	expect(t, "reauth", tab.post("/reauth", url.Values{"next": {"//evil.test/"}, "password": {testPassword}}), http.StatusSeeOther, "/", "")
	tab.get("/account")
	var page response = tab.post("/account/2fa/reset", nil)
	expect(t, "new device page", page, http.StatusOK, "", "Set up 2FA on a new device")
	var newSecret []byte = totpSecretFrom(t, page.body)
	expect(t, "wrong code", tab.post("/account/2fa/confirm", url.Values{"code": {env.wrongCode(newSecret)}}), http.StatusUnprocessableEntity, "", "Invalid code.")
	expect(t, "confirm", tab.post("/account/2fa/confirm", url.Values{"code": {env.code(newSecret)}}), http.StatusSeeOther, "/account?done=2fa", "")

	// The confirmation lasts 5 minutes.
	env.clock.Advance(6 * time.Minute)
	tab.get("/account")
	expect(t, "reauth expired", tab.post("/account/2fa/reset", nil), http.StatusUnauthorized, "", "")
	// Re-authenticating with a code works too.
	expect(t, "reauth with code", tab.post("/reauth", url.Values{"next": {"/account"}, "code": {env.code(newSecret)}}), http.StatusSeeOther, "/account", "")

	// Only the new device works for logins.
	tab.post("/logout", nil)
	tab.get("/login")
	tab.post("/login", url.Values{"username": {"sam"}, "password": {testPassword}})
	tab.get("/login/2fa")
	expect(t, "old device", tab.post("/login/2fa", url.Values{"code": {env.code(oldSecret)}}), http.StatusUnprocessableEntity, "", "Invalid code.")
	expect(t, "new device", tab.post("/login/2fa", url.Values{"code": {env.code(newSecret)}}), http.StatusSeeOther, "/", "")
}

func TestPasswordChangeAndSessions(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var laptop *browser = env.newBrowser()
	var secret []byte = env.signUp(laptop, "sam")
	var phone *browser = env.newBrowser()
	env.logIn(phone, "sam", testPassword, secret)
	var tablet *browser = env.newBrowser()
	env.logIn(tablet, "sam", testPassword, secret)

	// Log out one session by its public ID, then all others.
	var account response = laptop.get("/account")
	var revokeLinks []string = regexp.MustCompile(`action="(/account/sessions/[A-Za-z0-9_-]+/revoke)"`).FindAllString(account.body, -1)
	if len(revokeLinks) != 2 {
		t.Fatalf("expected 2 other sessions, found %d", len(revokeLinks))
	}
	var firstRevoke string = strings.TrimSuffix(strings.TrimPrefix(revokeLinks[0], `action="`), `"`)
	expect(t, "revoke one", laptop.post(firstRevoke, nil), http.StatusSeeOther, "/account?done=session", "")
	expect(t, "revoke unknown", laptop.post("/account/sessions/AAAAAAAAAAAAAAAAAAAAAA/revoke", nil), http.StatusNotFound, "", "")
	var stillIn int = 0
	for _, tab := range []*browser{phone, tablet} {
		if tab.get("/").status == http.StatusOK {
			stillIn++
		}
	}
	if stillIn != 1 {
		t.Errorf("%d other sessions left after revoking one, want 1", stillIn)
	}
	laptop.get("/account")
	expect(t, "revoke all", laptop.post("/account/sessions/revoke-all", nil), http.StatusSeeOther, "/account?done=sessions", "")
	for _, tab := range []*browser{phone, tablet} {
		expect(t, "revoked session", tab.get("/"), http.StatusSeeOther, "/login", "")
	}

	// Changing the password ends the other sessions too.
	env.logIn(phone, "sam", testPassword, secret)
	laptop.get("/account")
	var newPassword string = "violet-harbor-lamp-5831"
	expect(t, "wrong current", laptop.post("/account/password", url.Values{"currentPassword": {"wrong-password-123"}, "newPassword": {newPassword}, "newPasswordRepeat": {newPassword}}),
		http.StatusUnprocessableEntity, "", "The current password is wrong.")
	expect(t, "change", laptop.post("/account/password", url.Values{"currentPassword": {testPassword}, "newPassword": {newPassword}, "newPasswordRepeat": {newPassword}}),
		http.StatusSeeOther, "/account?done=password", "")
	expect(t, "notice", laptop.get("/account?done=password"), http.StatusOK, "", "Your password was changed.")
	expect(t, "phone logged out", phone.get("/"), http.StatusSeeOther, "/login", "")
	expect(t, "laptop still in", laptop.get("/"), http.StatusOK, "", "sam")
	env.logIn(phone, "sam", newPassword, secret)
}

func TestResetLink(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")

	var environ []string = serveEnviron(t, env.database, freeLocalAddr(t), t.TempDir())
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var code int = cli.Run(context.Background(), []string{"--env-file", "", "reset", "create", "--username", "nobody"}, &stdout, &stderr, environ)
	if code == 0 || stdout.Len() != 0 {
		t.Errorf("reset for unknown account: code %d, stdout %q", code, stdout.String())
	}
	stdout.Reset()
	code = cli.Run(context.Background(), []string{"--env-file", "", "reset", "create", "--username", "sam"}, &stdout, &stderr, environ)
	if code != 0 {
		t.Fatalf("reset create: code %d\n%s", code, stderr.String())
	}
	var link *url.URL
	var err error
	link, err = url.Parse(strings.TrimSpace(stdout.String()))
	if err != nil || link.Path != "/reset" || link.Query().Get("token") == "" {
		t.Fatalf("reset create printed %q", stdout.String())
	}
	var token string = link.Query().Get("token")

	// The reset ends every session and the old password.
	expect(t, "session ended", tab.get("/"), http.StatusSeeOther, "/login", "")
	tab.get("/login")
	expect(t, "old password", tab.post("/login", url.Values{"username": {"sam"}, "password": {testPassword}}), http.StatusUnprocessableEntity, "", "Invalid username or password.")

	expect(t, "reset page", tab.get("/reset?token="+url.QueryEscape(token)), http.StatusOK, "", "sam")
	expect(t, "mismatch", tab.post("/reset", url.Values{"token": {token}, "password": {testPassword}, "passwordRepeat": {"something-else-123"}}), http.StatusUnprocessableEntity, "", "field-error")
	var newPassword string = "copper-meadow-kite-6620"
	expect(t, "new password", tab.post("/reset", url.Values{"token": {token}, "password": {newPassword}, "passwordRepeat": {newPassword}}), http.StatusSeeOther, "/reset/2fa", "")
	var page response = tab.get("/reset/2fa")
	expect(t, "reset enroll", page, http.StatusOK, "", "Set up two-factor authentication again")
	var secret []byte = totpSecretFrom(t, page.body)
	expect(t, "reset confirm", tab.post("/reset/2fa", url.Values{"code": {env.code(secret)}}), http.StatusSeeOther, "/", "")
	expect(t, "logged in", tab.get("/"), http.StatusOK, "", "sam")

	// The link works once.
	expect(t, "used link", env.newBrowser().get("/reset?token="+url.QueryEscape(token)), http.StatusNotFound, "", "not valid")
	var other *browser = env.newBrowser()
	env.logIn(other, "sam", newPassword, secret)

	// Links expire.
	var expiring string
	expiring, _, err = env.service.CreateResetLink(context.Background(), "sam", time.Hour, nil, accounts.Client{IP: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(61 * time.Minute)
	expect(t, "expired link", env.newBrowser().get("/reset?token="+url.QueryEscape(expiring)), http.StatusNotFound, "", "not valid")
}

func TestAuditVisibility(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	var userTab *browser = env.newBrowser()
	env.signUp(userTab, "sam")
	env.database.rootExec(t, "INSERT INTO admins (user_id) SELECT id FROM users WHERE username = 'alice'")

	// The admin's next request sees the role (it's read with the session).
	expect(t, "admin badge", adminTab.get("/account"), http.StatusOK, "", "Admin")
	adminTab.get("/account")
	adminTab.post("/account/sessions/revoke-all", nil) // an own-only event of alice

	var adminView response = adminTab.get("/audit")
	expect(t, "admin audit", adminView, http.StatusOK, "", `<td class="mono">sam</td>`)
	if !strings.Contains(adminView.body, `<td class="mono">sessions_revoke_all</td>`) {
		t.Error("the admin doesn't see their own entries")
	}
	var userView response = userTab.get("/audit")
	expect(t, "user audit", userView, http.StatusOK, "", "register")
	if strings.Contains(userView.body, "alice") || strings.Contains(userView.body, `<td class="mono">sessions_revoke_all</td>`) {
		t.Error("a user sees another account's audit entries")
	}
	if strings.Contains(userView.body, "<th scope=\"col\">Account</th>") {
		t.Error("the user's audit page has the account column")
	}
}

func TestCleanup(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var ctx context.Context = context.Background()
	var invite string = env.newInvite("never finished", accounts.DefaultInviteLifetime)
	var err error
	_, err = env.service.Register(ctx, invite, "halfway", testPassword, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")

	env.clock.Advance(61 * time.Minute)
	err = env.service.Cleanup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var counts struct {
		halfway  int
		sam      int
		sessions int
		flows    int
	}
	_ = env.runtime.QueryRow("SELECT COUNT(*) FROM users WHERE username = 'halfway'").Scan(&counts.halfway)
	_ = env.runtime.QueryRow("SELECT COUNT(*) FROM users WHERE username = 'sam'").Scan(&counts.sam)
	_ = env.runtime.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&counts.sessions)
	_ = env.runtime.QueryRow("SELECT COUNT(*) FROM auth_flows").Scan(&counts.flows)
	if counts.halfway != 0 || counts.sam != 1 || counts.sessions != 0 || counts.flows != 0 {
		t.Errorf("after cleanup: %+v", counts)
	}
	// The name is free again, and the invite still works.
	expect(t, "invite still valid", env.newBrowser().get("/register?invite="+url.QueryEscape(invite)), http.StatusOK, "", "Create your AutoHoster account")
}
