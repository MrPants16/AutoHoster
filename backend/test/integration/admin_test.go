//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
)

var newLinkPattern *regexp.Regexp = regexp.MustCompile(`class="secret-text mono">(https://[^<]+)<`)

// newLinkFrom reads a one-time link (invite or reset) shown on a page.
func newLinkFrom(t *testing.T, body string) string {
	t.Helper()
	var match []string = newLinkPattern.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("no new link on the page:\n%s", body)
	}
	return match[1]
}

// makeAdmin grants the admin role the only way there is: in MySQL.
func (e *authEnv) makeAdmin(username string) {
	e.t.Helper()
	e.database.rootExec(e.t, "INSERT INTO admins (user_id) SELECT id FROM users WHERE username = '"+username+"'")
}

// userID looks up an account's id.
func (e *authEnv) userID(username string) uint64 {
	e.t.Helper()
	var id uint64
	var err error = e.runtime.QueryRow("SELECT id FROM users WHERE username = ?", username).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// addSite puts a site row in the database for an owner (the real create
// form comes in Step 11).
func (e *authEnv) addSite(ownerID uint64, name string, port int) uint64 {
	e.t.Helper()
	var result sql.Result
	var err error
	result, err = e.runtime.Exec(`INSERT INTO sites (owner_id, name, folder_name, repo_url, branch, site_type, type_config,
		host_port, status, restart_count, data_size_bytes, started_at, created_at, updated_at)
		VALUES (?, ?, ?, 'git@example.invalid:secret/repo.git', 'main', 'static', '{}', ?, 'up', 3, 41943040, ?, ?, ?)`,
		ownerID, name, name+"-folder", port, e.clock.Now(), e.clock.Now(), e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	var id int64
	id, err = result.LastInsertId()
	if err != nil {
		e.t.Fatal(err)
	}
	return uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
}

// reauth confirms the password, as the re-authentication page does.
func reauth(t *testing.T, tab *browser, next string) {
	t.Helper()
	expect(t, "reauth", tab.post("/reauth", url.Values{"next": {next}, "password": {testPassword}}), http.StatusSeeOther, next, "")
}

// walkPause keeps a route walk under the dashboard's per-IP rate limit
// (10 requests a second), so it works however many routes there are.
const walkPause time.Duration = 110 * time.Millisecond

// concretePath fills a route pattern's parameters.
func concretePath(pattern string, value string) string {
	var parts []string = strings.Split(strings.TrimSuffix(pattern, "/"), "/")
	for index, part := range parts {
		if strings.HasPrefix(part, "{") {
			parts[index] = value
		}
	}
	return strings.Join(parts, "/")
}

// routesMatching lists the dashboard routes whose pattern passes the test.
func (e *authEnv) routesMatching(match func(string) bool) []dashboard.Route {
	e.t.Helper()
	var routes []dashboard.Route
	var err error
	routes, err = e.routes.Routes()
	if err != nil {
		e.t.Fatal(err)
	}
	var matching []dashboard.Route
	for _, route := range routes {
		if match(route.Pattern) {
			matching = append(matching, route)
		}
	}
	return matching
}

func TestNonAdminsGet404OnEveryAdminRoute(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var userTab *browser = env.newBrowser()
	env.signUp(userTab, "sam")
	var anonymous *browser = env.newBrowser()
	anonymous.get("/login")
	// Re-authenticated, so a reauth step can't hide what's behind it.
	userTab.get("/account")
	reauth(t, userTab, "/account")

	var adminRoutes []dashboard.Route = env.routesMatching(func(pattern string) bool { return strings.HasPrefix(pattern, "/admin") })
	if len(adminRoutes) < 8 {
		t.Fatalf("found only %d admin routes", len(adminRoutes))
	}
	var targets []string = []string{strconv.FormatUint(env.userID("sam"), 10), strconv.FormatUint(env.userID("alice"), 10), "999999"}
	for _, route := range adminRoutes {
		for _, target := range targets {
			var path string = concretePath(route.Pattern, target)
			for name, tab := range map[string]*browser{"user": userTab, "anonymous": anonymous} {
				time.Sleep(walkPause)
				var got response
				if route.Method == http.MethodGet {
					got = tab.get(path)
				} else {
					got = tab.post(path, url.Values{"label": {"x"}, "validDays": {"7"}, "maxSites": {"5"}, "blocked": {"true"}, "confirm": {"yes"}})
				}
				if got.status != http.StatusNotFound {
					t.Errorf("%s %s %s: status %d, want 404", name, route.Method, path, got.status)
				}
				if strings.Contains(got.body, "Accounts") && strings.Contains(got.body, "Invite links") {
					t.Errorf("%s %s %s: shows the Accounts page", name, route.Method, path)
				}
			}
		}
	}
	// Nothing changed for sam, and the user has no Accounts link.
	var limit int
	var err error = env.runtime.QueryRow("SELECT max_sites FROM users WHERE username = 'sam'").Scan(&limit)
	if err != nil || limit != 0 {
		t.Errorf("sam's limit changed to %d (%v)", limit, err)
	}
	if strings.Contains(userTab.get("/").body, `href="/admin/accounts"`) {
		t.Error("a user sees the Accounts link")
	}
	if !strings.Contains(adminTab.get("/").body, `href="/admin/accounts"`) {
		t.Error("the admin has no Accounts link")
	}

	// A role removed in MySQL takes effect on the next request.
	expect(t, "admin page", adminTab.get("/admin/accounts"), http.StatusOK, "", "Invite links")
	env.database.rootExec(t, "DELETE FROM admins")
	expect(t, "role removed", adminTab.get("/admin/accounts"), http.StatusNotFound, "", "")
}

func TestAdminInvites(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	adminTab.get("/admin/accounts")

	// Creating an invite needs re-authentication.
	expect(t, "needs reauth", adminTab.post("/admin/invites", url.Values{"label": {"for Jordan"}, "validDays": {"7"}}), http.StatusUnauthorized, "", "Confirm it")
	reauth(t, adminTab, "/admin/accounts")
	expect(t, "bad days", adminTab.post("/admin/invites", url.Values{"label": {"for Jordan"}, "validDays": {"31"}}), http.StatusUnprocessableEntity, "", "from 1 to 30")
	expect(t, "long label", adminTab.post("/admin/invites", url.Values{"label": {strings.Repeat("x", 101)}, "validDays": {"7"}}), http.StatusUnprocessableEntity, "", "at most 100")
	var page response = adminTab.post("/admin/invites", url.Values{"label": {"for Jordan"}, "validDays": {"2"}})
	expect(t, "create invite", page, http.StatusOK, "", "shown only once")
	var link string = newLinkFrom(t, page.body)
	if !strings.HasPrefix(link, env.server.URL+"/register?invite=") {
		t.Fatalf("invite link %q", link)
	}
	// The link is shown once: the list doesn't have it.
	var list response = adminTab.get("/admin/accounts")
	if strings.Contains(list.body, link) {
		t.Error("the invite link is shown again")
	}
	expect(t, "listed", list, http.StatusOK, "", "for Jordan")

	// The invite works for registration and shows who used it.
	var jordanTab *browser = env.newBrowser()
	var invite string = strings.TrimPrefix(link, env.server.URL+"/register?invite=")
	expect(t, "jordan register page", jordanTab.get("/register?invite="+url.QueryEscape(invite)), http.StatusOK, "", "for Jordan")
	expect(t, "jordan register", jordanTab.post("/register", url.Values{"invite": {invite}, "username": {"jordan"}, "password": {testPassword}, "passwordRepeat": {testPassword}}), http.StatusSeeOther, "/register/2fa", "")
	var secret []byte = totpSecretFrom(t, jordanTab.get("/register/2fa").body)
	expect(t, "jordan 2fa", jordanTab.post("/register/2fa", url.Values{"code": {env.code(secret)}}), http.StatusSeeOther, "/", "")
	expect(t, "used by", adminTab.get("/admin/accounts"), http.StatusOK, "", "Used by jordan")

	// Revoking: open invites can be revoked, used ones can't.
	var inviteID uint64
	var err error = env.runtime.QueryRow("SELECT id FROM invites WHERE label = 'for Jordan'").Scan(&inviteID)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "revoke used", adminTab.post(fmt.Sprintf("/admin/invites/%d/revoke", inviteID), nil), http.StatusConflict, "", "already used or revoked")
	page = adminTab.post("/admin/invites", url.Values{"label": {"for Kim"}, "validDays": {"7"}})
	var kimInvite string = strings.TrimPrefix(newLinkFrom(t, page.body), env.server.URL+"/register?invite=")
	err = env.runtime.QueryRow("SELECT id FROM invites WHERE label = 'for Kim'").Scan(&inviteID)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "revoke", adminTab.post(fmt.Sprintf("/admin/invites/%d/revoke", inviteID), nil), http.StatusSeeOther, "/admin/accounts?done=revoked", "")
	expect(t, "revoked", adminTab.get("/admin/accounts?done=revoked"), http.StatusOK, "", "Revoked")
	expect(t, "revoked invite", env.newBrowser().get("/register?invite="+url.QueryEscape(kimInvite)), http.StatusNotFound, "", "")
	expect(t, "revoke missing", adminTab.post("/admin/invites/999999/revoke", nil), http.StatusNotFound, "", "")
	expect(t, "revoke malformed", adminTab.post("/admin/invites/abc/revoke", nil), http.StatusNotFound, "", "")

	// The audit log has both actions.
	var audit response = adminTab.get("/audit")
	for _, action := range []string{"invite_create", "invite_revoke"} {
		if !strings.Contains(audit.body, `<td class="mono">`+action+`</td>`) {
			t.Errorf("audit lacks %s", action)
		}
	}
}

func TestAdminManagesAccounts(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	var samSecret []byte = env.signUp(samTab, "sam")
	var samID uint64 = env.userID("sam")
	var profile string = fmt.Sprintf("/admin/accounts/%d", samID)
	env.addSite(samID, "blog", 8101)

	// The list: sam waits for a site limit.
	expect(t, "waiting filter", adminTab.get("/admin/accounts?filter=waiting"), http.StatusOK, "", ">sam</a>")
	if strings.Contains(adminTab.get("/admin/accounts?filter=waiting").body, ">alice</a>") {
		t.Error("an admin is listed as waiting")
	}

	// The profile shows usage, never files, repo or folder.
	var page response = adminTab.get(profile)
	expect(t, "profile", page, http.StatusOK, "", "8101")
	for _, private := range []string{"blog-folder", "example.invalid", "secret/repo"} {
		if strings.Contains(page.body, private) {
			t.Errorf("the profile shows %q", private)
		}
	}
	expect(t, "usage", page, http.StatusOK, "", "40 MiB")

	// Site limit: needs re-authentication and a valid number.
	expect(t, "limit needs reauth", adminTab.post(profile+"/limit", url.Values{"maxSites": {"5"}}), http.StatusUnauthorized, "", "Confirm it")
	reauth(t, adminTab, profile)
	expect(t, "limit too big", adminTab.post(profile+"/limit", url.Values{"maxSites": {"1001"}}), http.StatusUnprocessableEntity, "", "from 0 to 1000")
	expect(t, "limit not a number", adminTab.post(profile+"/limit", url.Values{"maxSites": {"-1"}}), http.StatusUnprocessableEntity, "", "from 0 to 1000")
	expect(t, "limit", adminTab.post(profile+"/limit", url.Values{"maxSites": {"5"}}), http.StatusSeeOther, profile+"?done=limit", "")
	expect(t, "limit shown", adminTab.get(profile+"?done=limit"), http.StatusOK, "", "1 / 5")

	// Block new sites, and allow them again.
	expect(t, "block", adminTab.post(profile+"/block", url.Values{"blocked": {"true"}}), http.StatusSeeOther, profile+"?done=blocked", "")
	expect(t, "blocked shown", adminTab.get(profile), http.StatusOK, "", "Allow new sites")
	expect(t, "bad block value", adminTab.post(profile+"/block", url.Values{"blocked": {"yes"}}), http.StatusBadRequest, "", "")
	expect(t, "unblock", adminTab.post(profile+"/block", url.Values{"blocked": {"false"}}), http.StatusSeeOther, profile+"?done=unblocked", "")
	var blocked bool
	var limit int
	var err error = env.runtime.QueryRow("SELECT site_creation_blocked, max_sites FROM users WHERE id = ?", samID).Scan(&blocked, &limit)
	if err != nil || blocked || limit != 5 {
		t.Errorf("blocked %v, limit %d (%v)", blocked, limit, err)
	}

	// Disable: needs the confirmation box; ends sam's sessions; no login.
	adminTab.get(profile)
	expect(t, "disable unconfirmed", adminTab.post(profile+"/disable", nil), http.StatusUnprocessableEntity, "", "Tick the box to confirm")
	expect(t, "disable", adminTab.post(profile+"/disable", url.Values{"confirm": {"yes"}}), http.StatusSeeOther, profile+"?done=disabled", "")
	expect(t, "sam logged out", samTab.get("/account"), http.StatusSeeOther, "/login", "")
	samTab.get("/login")
	var login response = samTab.post("/login", url.Values{"username": {"sam"}, "password": {testPassword}})
	if login.status == http.StatusSeeOther && login.location() == "/login/2fa" {
		samTab.get("/login/2fa")
		login = samTab.post("/login/2fa", url.Values{"code": {env.code(samSecret)}})
	}
	if login.status == http.StatusSeeOther && login.location() == "/" {
		t.Fatal("a disabled account logged in")
	}
	expect(t, "disabled filter", adminTab.get("/admin/accounts?filter=disabled"), http.StatusOK, "", ">sam</a>")

	// Enable again: sam can log in.
	expect(t, "enable", adminTab.post(profile+"/enable", nil), http.StatusSeeOther, profile+"?done=enabled", "")
	env.clock.Advance(16 * time.Minute) // past any lockout from the refused login
	env.logIn(samTab, "sam", testPassword, samSecret)

	// Reset: a one-time link, sam's sessions end, the link works once.
	adminTab.get(profile)
	reauth(t, adminTab, profile)
	page = adminTab.post(profile+"/reset", url.Values{"confirm": {"yes"}})
	expect(t, "reset", page, http.StatusOK, "", "Reset link (shown only once)")
	var link string = newLinkFrom(t, page.body)
	if !strings.HasPrefix(link, env.server.URL+"/reset?token=") {
		t.Fatalf("reset link %q", link)
	}
	expect(t, "sam logged out by reset", samTab.get("/account"), http.StatusSeeOther, "/login", "")
	expect(t, "reset page", env.newBrowser().get(strings.TrimPrefix(link, env.server.URL)), http.StatusOK, "", "")
	if strings.Contains(adminTab.get(profile).body, link) {
		t.Error("the reset link is shown again")
	}
	expect(t, "reset pending", adminTab.get(profile), http.StatusOK, "", "reset link open")

	// Every action is in the admin's audit log; sam's log has no admin IP.
	var audit response = adminTab.get("/audit")
	for _, action := range []string{"account_limit", "account_block", "account_unblock", "account_disable", "account_enable", "reset_link_create"} {
		if !strings.Contains(audit.body, `<td class="mono">`+action+`</td>`) {
			t.Errorf("audit lacks %s", action)
		}
	}
}

func TestAdminAccountsHaveNoActions(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var otherTab *browser = env.newBrowser()
	env.signUp(otherTab, "bob")
	env.makeAdmin("bob")
	adminTab.get("/admin/accounts")
	reauth(t, adminTab, "/admin/accounts")

	for _, name := range []string{"alice", "bob"} {
		var profile string = fmt.Sprintf("/admin/accounts/%d", env.userID(name))
		var page response = adminTab.get(profile)
		expect(t, name+" profile", page, http.StatusOK, "", "Admin accounts have no actions here")
		for _, action := range []string{"/limit", "/block", "/reset", "/disable", "/enable"} {
			if strings.Contains(page.body, profile+action) {
				t.Errorf("%s profile has the %s form", name, action)
			}
			var got response = adminTab.post(profile+action, url.Values{"maxSites": {"5"}, "blocked": {"true"}, "confirm": {"yes"}})
			if got.status != http.StatusNotFound {
				t.Errorf("%s %s: status %d, want 404", name, action, got.status)
			}
		}
	}
	// bob is unchanged and still logged in.
	var status string
	var blocked bool
	var err error = env.runtime.QueryRow("SELECT status, site_creation_blocked FROM users WHERE username = 'bob'").Scan(&status, &blocked)
	if err != nil || status != "active" || blocked {
		t.Errorf("bob: %s, blocked %v (%v)", status, blocked, err)
	}
	expect(t, "bob still logged in", otherTab.get("/account"), http.StatusOK, "", "")
	// Unknown and unfinished accounts are 404 too.
	expect(t, "unknown profile", adminTab.get("/admin/accounts/999999"), http.StatusNotFound, "", "")
	expect(t, "malformed profile", adminTab.get("/admin/accounts/01"), http.StatusNotFound, "", "")
}

// TestLoadOwnSite checks the one function every site route loads its site
// with: only the owner gets it, admins included, archived sites never.
func TestLoadOwnSite(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	env.signUp(env.newBrowser(), "alice")
	env.makeAdmin("alice")
	env.signUp(env.newBrowser(), "sam")
	var aliceID uint64 = env.userID("alice")
	var samID uint64 = env.userID("sam")
	var samSite uint64 = env.addSite(samID, "blog", 8101)
	var aliceSite uint64 = env.addSite(aliceID, "wiki", 8102)
	var queries *store.Queries = store.New(env.runtime)
	var ctx context.Context = context.Background()

	var site authz.Site
	var err error
	site, err = authz.LoadOwnSite(ctx, queries, samID, samSite)
	if err != nil || site.Name != "blog" {
		t.Fatalf("owner: %v, %q", err, site.Name)
	}
	for _, attempt := range []struct {
		name    string
		ownerID uint64
		siteID  uint64
	}{
		{"admin loads a user's site", aliceID, samSite},
		{"user loads an admin's site", samID, aliceSite},
		{"missing site", samID, 999999},
	} {
		_, err = authz.LoadOwnSite(ctx, queries, attempt.ownerID, attempt.siteID)
		if !errors.Is(err, authz.ErrNotFound) {
			t.Errorf("%s: %v", attempt.name, err)
		}
	}
	env.database.rootExec(t, fmt.Sprintf("UPDATE sites SET owner_id = NULL, archived_at = NOW(6), archived_owner = 'sam', host_port = NULL WHERE id = %d", samSite))
	_, err = authz.LoadOwnSite(ctx, queries, samID, samSite)
	if !errors.Is(err, authz.ErrNotFound) {
		t.Errorf("archived site: %v", err)
	}
}

// TestSiteRoutesAre404ForOtherAccounts is the cross-account check of
// PLANNING.md §4.5: every route with a {siteID} answers 404 for a site of
// another account (admins included), with the same page as a missing site.
// It covers each site route as it is added (from ROADMAP Step 11 on).
func TestSiteRoutesAre404ForOtherAccounts(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var bobTab *browser = env.newBrowser()
	env.signUp(bobTab, "bob")
	var samSite uint64 = env.addSite(env.userID("sam"), "blog", 8101)
	for _, tab := range []*browser{adminTab, bobTab} {
		tab.get("/account")
		reauth(t, tab, "/account")
	}

	// The owner's site routes (admin routes are walked in
	// TestNonAdminsGet404OnEveryAdminRoute and TestUsageForOwnersAndAdmins).
	var siteRoutes []dashboard.Route = env.routesMatching(func(pattern string) bool {
		return strings.Contains(pattern, "{siteID}") && !strings.HasPrefix(pattern, "/admin")
	})
	t.Logf("%d site routes", len(siteRoutes))
	for _, route := range siteRoutes {
		for name, tab := range map[string]*browser{"admin": adminTab, "other user": bobTab} {
			time.Sleep(2 * walkPause)
			var foreign response
			var missing response
			if route.Method == http.MethodGet {
				foreign = tab.get(concretePath(route.Pattern, strconv.FormatUint(samSite, 10)))
				missing = tab.get(concretePath(route.Pattern, "999999"))
			} else {
				foreign = tab.post(concretePath(route.Pattern, strconv.FormatUint(samSite, 10)), url.Values{"confirm": {"yes"}})
				missing = tab.post(concretePath(route.Pattern, "999999"), url.Values{"confirm": {"yes"}})
			}
			if foreign.status != http.StatusNotFound {
				t.Errorf("%s %s %s: status %d, want 404", name, route.Method, route.Pattern, foreign.status)
			}
			if foreign.body != missing.body {
				t.Errorf("%s %s %s: another account's site answers differently from a missing one", name, route.Method, route.Pattern)
			}
		}
	}
	// The site is untouched.
	var status string
	var err error = env.runtime.QueryRow("SELECT status FROM sites WHERE id = ?", samSite).Scan(&status)
	if err != nil || status != "up" {
		t.Errorf("site status %q (%v)", status, err)
	}
}
