//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// routesFile is the route documentation, relative to this package.
const routesFile string = "../../ROUTES.md"

var namedParameter *regexp.Regexp = regexp.MustCompile(`\{([^}]*)\}`)

// fillPath puts values into a route's parameters by name (case ignored);
// parameters without a value get "1".
func fillPath(pattern string, values map[string]string) string {
	return namedParameter.ReplaceAllStringFunc(pattern, func(parameter string) string {
		var value string
		var ok bool
		value, ok = values[strings.ToLower(strings.Trim(parameter, "{}"))]
		if !ok {
			return "1"
		}
		return value
	})
}

// isStream reports whether a route is an SSE stream (never ends by itself).
func isStream(path string) bool {
	return strings.HasSuffix(path, "/stream")
}

// call sends a route's request the way the page would (POSTs with the
// CSRF token and an empty form). Streams are cut off after the headers.
func (b *browser) call(method string, path string) response {
	b.t.Helper()
	if method == http.MethodPost {
		return b.post(path, url.Values{})
	}
	if !isStream(path) {
		return b.get(path)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var request *http.Request
	var err error
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, b.env.server.URL+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	var result *http.Response
	result, err = b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	_ = result.Body.Close()
	return response{status: result.StatusCode, header: result.Header}
}

// redirectsTo reports whether a response sends the browser to a path
// (a 303, or HX-Redirect for htmx requests).
func redirectsTo(got response, path string) bool {
	var target string = got.location()
	if target == "" {
		target = got.header.Get("HX-Redirect")
	}
	return (got.status == http.StatusSeeOther || got.header.Get("HX-Redirect") != "") &&
		(target == path || strings.HasPrefix(target, path+"?"))
}

// asksToReauthenticate reports whether a response is the "Confirm it's
// you" form that reauth routes answer with (401, ROUTES.md POST /reauth).
func asksToReauthenticate(got response) bool {
	return got.status == http.StatusUnauthorized && strings.Contains(got.body, `action="/reauth"`)
}

// TestRoutesDocMatchesRouter: ROUTES.md and the router list the same
// routes. A route of a later phase must not exist yet, and every route has
// an access level, so TestEveryRouteHasItsAccessLevel covers each new route
// as soon as it is documented (and the test fails until it is).
func TestRoutesDocMatchesRouter(t *testing.T) {
	var docs []docRoute = parseRoutesDoc(t, routesFile)
	var env *authEnv = newAuthEnv(t)
	var router map[string]bool = map[string]bool{}
	for _, route := range env.routesMatching(func(pattern string) bool { return !strings.HasPrefix(pattern, "/test/") }) {
		if route.Method == http.MethodHead {
			continue // added with GET for static files
		}
		router[routeKey(route.Method, route.Pattern)] = true
	}
	if len(docs) < 60 {
		t.Fatalf("read only %d routes from %s", len(docs), routesFile)
	}
	var documented map[string]bool = map[string]bool{}
	for _, doc := range docs {
		if doc.level == "" {
			t.Errorf("ROUTES.md:%d %s %s has no access level", doc.line, doc.method, doc.path)
		}
		if documented[doc.key] {
			t.Errorf("ROUTES.md:%d %s %s is defined twice", doc.line, doc.method, doc.path)
		}
		documented[doc.key] = true
		switch {
		case doc.later && router[doc.key]:
			t.Errorf("ROUTES.md:%d %s %s is marked for a later phase but exists: update ROUTES.md", doc.line, doc.method, doc.path)
		case !doc.later && !router[doc.key]:
			t.Errorf("ROUTES.md:%d %s %s is documented but doesn't exist", doc.line, doc.method, doc.path)
		}
	}
	for key := range router {
		if !documented[key] {
			t.Errorf("%s exists but isn't in ROUTES.md", key)
		}
	}
}

// TestEveryRouteHasItsAccessLevel walks every implemented route of
// ROUTES.md with its documented level:
//   - anonymous: user routes send to /login, admin routes are 404, pending
//     routes never show a page, public routes never send to /login;
//   - a signed-in user whose re-authentication is older than 5 minutes:
//     admin routes are 404, reauth routes answer 401 with the "Confirm
//     it's you" form, the others work with the user's own ids;
//   - an admin in the same state: admin routes work, reauth ones ask to
//     confirm.
//
// Cross-account 404s are in TestSiteRoutesAre404ForOtherAccounts,
// TestNonAdminsGet404OnEveryAdminRoute and TestOtherAccountsIDsAre404.
func TestEveryRouteHasItsAccessLevel(t *testing.T) {
	var docs []docRoute = parseRoutesDoc(t, routesFile)
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	var samSecret []byte = env.signUp(samTab, "sam")
	var samPhone *browser = env.newBrowser()
	env.logIn(samPhone, "sam", testPassword, samSecret)
	var samID uint64 = env.userID("sam")
	var siteID uint64 = env.addSite(samID, "blog", 8101)
	var deploymentID int64
	var result, err = env.runtime.Exec(`INSERT INTO deployments (site_id, trigger_type, status, finished_at, created_at)
		VALUES (?, 'manual', 'healthy', NOW(6), NOW(6))`, siteID)
	if err == nil {
		deploymentID, err = result.LastInsertId()
	}
	if err != nil {
		t.Fatal(err)
	}
	var revokeLink string = regexp.MustCompile(`/account/sessions/([A-Za-z0-9_-]+)/revoke`).FindStringSubmatch(samTab.get("/account").body)[1]
	var values map[string]string = map[string]string{
		"siteid": strconv.FormatUint(siteID, 10), "deploymentid": strconv.FormatInt(deploymentID, 10),
		"sessionpublicid": revokeLink, "field": "name", "userid": strconv.FormatUint(samID, 10),
		"inviteid": "1", "file": "app.css",
	}
	var anonymous *browser = env.newBrowser()
	anonymous.get("/login")
	// Older than the 5-minute re-authentication window, still signed in.
	env.clock.Advance(6 * time.Minute)
	samTab.get("/")
	adminTab.get("/")

	var destructive map[string]bool = map[string]bool{
		routeKey(http.MethodPost, "/logout"):                      true,
		routeKey(http.MethodPost, "/account/sessions/revoke-all"): true,
		routeKey(http.MethodPost, "/account/sessions/{}/revoke"):  true,
	}
	var walked int = 0
	for _, doc := range docs {
		if doc.later {
			continue
		}
		walked++
		var path string = fillPath(doc.path, values)
		var what string = doc.method + " " + doc.path + " (" + doc.level + ")"
		time.Sleep(walkPause)
		var got response = anonymous.call(doc.method, path)
		switch doc.level {
		case levelPublic:
			if redirectsTo(got, "/login") || got.status >= 500 {
				t.Errorf("anonymous %s: status %d → %q", what, got.status, got.location())
			}
		case levelPending:
			if !redirectsTo(got, "/login") && got.status != http.StatusNotFound && got.status != http.StatusUnprocessableEntity {
				t.Errorf("anonymous %s: status %d, want /login, 404 or 422", what, got.status)
			}
		case levelUser:
			if !redirectsTo(got, "/login") {
				t.Errorf("anonymous %s: status %d → %q, want /login", what, got.status, got.location())
			}
		case levelAdmin:
			if got.status != http.StatusNotFound {
				t.Errorf("anonymous %s: status %d, want 404", what, got.status)
			}
		}
		if doc.level == levelUser || doc.level == levelAdmin {
			if got.status == http.StatusOK || strings.Contains(got.body, "blog") {
				t.Errorf("anonymous %s: shows a page", what)
			}
		}

		if destructive[doc.key] {
			continue // after the walk, below
		}
		time.Sleep(walkPause)
		got = samTab.call(doc.method, path)
		switch {
		case doc.level == levelAdmin:
			if got.status != http.StatusNotFound {
				t.Errorf("user %s: status %d, want 404", what, got.status)
			}
		case doc.level == levelUser && doc.reauth:
			if !asksToReauthenticate(got) {
				t.Errorf("user %s: status %d, want 401 with the reauth form", what, got.status)
			}
		case doc.level == levelUser:
			if got.status == http.StatusNotFound || got.status >= 500 || redirectsTo(got, "/login") || asksToReauthenticate(got) {
				t.Errorf("user %s with own ids: status %d → %q", what, got.status, got.location())
			}
		default:
			if got.status >= 500 {
				t.Errorf("user %s: status %d", what, got.status)
			}
		}

		if doc.level == levelAdmin {
			time.Sleep(walkPause)
			got = adminTab.call(doc.method, path)
			switch {
			case doc.reauth:
				if !asksToReauthenticate(got) {
					t.Errorf("admin %s: status %d, want 401 with the reauth form", what, got.status)
				}
			case got.status == http.StatusNotFound && doc.method == http.MethodGet, got.status >= 500,
				redirectsTo(got, "/login"), asksToReauthenticate(got):
				t.Errorf("admin %s: status %d → %q", what, got.status, got.location())
			}
		}
	}
	if walked < 55 {
		t.Errorf("walked only %d routes", walked)
	}
	t.Logf("walked %d routes", walked)

	// Revoking one of the own sessions, then all others, then logging out.
	expect(t, "revoke own other session", samTab.post("/account/sessions/"+revokeLink+"/revoke", nil), http.StatusSeeOther, "", "")
	if !redirectsTo(samPhone.get("/"), "/login") {
		t.Error("the revoked session still works")
	}
	expect(t, "revoke all", samTab.post("/account/sessions/revoke-all", nil), http.StatusSeeOther, "", "")
	expect(t, "log out", samTab.post("/logout", nil), http.StatusSeeOther, "/login", "")
	if !redirectsTo(samTab.get("/"), "/login") {
		t.Error("still signed in after logging out")
	}
}

// TestOtherAccountsIDsAre404: ids other than a site's (sessions,
// deployments, a site under the wrong account in admin routes) answer 404
// for another account, the same as a missing one, and change nothing.
func TestOtherAccountsIDsAre404(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	var samSecret []byte = env.signUp(samTab, "sam")
	var samPhone *browser = env.newBrowser()
	env.logIn(samPhone, "sam", testPassword, samSecret)
	var bobTab *browser = env.newBrowser()
	env.signUp(bobTab, "bob")
	var samSite uint64 = env.addSite(env.userID("sam"), "blog", 8101)
	var bobSite uint64 = env.addSite(env.userID("bob"), "shop", 8102)
	var samDeployment int64
	var result, err = env.runtime.Exec(`INSERT INTO deployments (site_id, trigger_type, status, finished_at, created_at)
		VALUES (?, 'manual', 'healthy', NOW(6), NOW(6))`, samSite)
	if err == nil {
		samDeployment, err = result.LastInsertId()
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err = env.runtime.Exec("INSERT INTO deploy_logs (deployment_id, stream, line, created_at) VALUES (?, 'stdout', 'secret build output', NOW(6))", samDeployment); err != nil {
		t.Fatal(err)
	}

	// Sam's deployment, asked for through bob's own site.
	for _, suffix := range []string{"/logs", "/logs/stream"} {
		var foreign response = bobTab.call(http.MethodGet, "/sites/"+strconv.FormatUint(bobSite, 10)+"/deployments/"+strconv.FormatInt(samDeployment, 10)+suffix)
		var missing response = bobTab.call(http.MethodGet, "/sites/"+strconv.FormatUint(bobSite, 10)+"/deployments/999999"+suffix)
		if foreign.status != http.StatusNotFound || foreign.body != missing.body || strings.Contains(foreign.body, "secret build output") {
			t.Errorf("another account's deployment %s: status %d", suffix, foreign.status)
		}
	}
	// Sam's deployment under sam's own other site id is still 404 for sam
	// when the site doesn't match (a deployment belongs to one site).
	var samOther uint64 = env.addSite(env.userID("sam"), "notes", 8103)
	if got := samTab.get("/sites/" + strconv.FormatUint(samOther, 10) + "/deployments/" + strconv.FormatInt(samDeployment, 10) + "/logs"); got.status != http.StatusNotFound {
		t.Errorf("deployment under the wrong site: status %d", got.status)
	}

	// Sam's other session, revoked by bob: 404, and it keeps working.
	var phoneSession string = regexp.MustCompile(`/account/sessions/([A-Za-z0-9_-]+)/revoke`).FindStringSubmatch(samTab.get("/account").body)[1]
	var foreign response = bobTab.post("/account/sessions/"+phoneSession+"/revoke", nil)
	var missing response = bobTab.post("/account/sessions/AAAAAAAAAAAAAAAAAAAAAA/revoke", nil)
	if foreign.status != http.StatusNotFound || foreign.body != missing.body {
		t.Errorf("revoke another account's session: status %d", foreign.status)
	}
	if got := samPhone.get("/"); got.status != http.StatusOK {
		t.Errorf("sam's session stopped working: status %d", got.status)
	}

	// An admin acting on bob's site through sam's profile.
	adminTab.get("/admin/accounts")
	for _, action := range []string{"start", "stop", "restart"} {
		time.Sleep(walkPause)
		var wrong response = adminTab.post("/admin/accounts/"+strconv.FormatUint(env.userID("sam"), 10)+"/sites/"+strconv.FormatUint(bobSite, 10)+"/"+action, nil)
		if wrong.status != http.StatusNotFound {
			t.Errorf("admin %s of a site through the wrong account: status %d", action, wrong.status)
		}
	}
	var jobs int
	if err = env.runtime.QueryRow("SELECT COUNT(*) FROM jobs WHERE site_id = ?", bobSite).Scan(&jobs); err != nil || jobs != 0 {
		t.Errorf("%d jobs queued for bob's site (%v)", jobs, err)
	}
}
