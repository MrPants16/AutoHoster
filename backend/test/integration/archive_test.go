//go:build integration

package integration

import (
	"context"
	"database/sql"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// fileState is what a folder snapshot keeps of one entry.
type fileState struct {
	content string
	mode    fs.FileMode
	modTime time.Time
}

// snapshot reads every file and folder under root, to prove nothing in it
// changed.
func snapshot(t *testing.T, root string) map[string]fileState {
	t.Helper()
	var state map[string]fileState = map[string]fileState{}
	var err error = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		var info fs.FileInfo
		var err error
		info, err = entry.Info()
		if err != nil {
			return err
		}
		var content []byte
		if entry.Type().IsRegular() {
			content, err = os.ReadFile(path) // #nosec G304 G122 -- walking a test folder the test made
			if err != nil {
				return err
			}
		}
		var relative string
		relative, _ = filepath.Rel(root, path)
		state[relative] = fileState{content: string(content), mode: info.Mode(), modTime: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// expectSame fails when a snapshot differs.
func expectSame(t *testing.T, what string, before map[string]fileState, after map[string]fileState) {
	t.Helper()
	if len(before) != len(after) {
		t.Errorf("%s: %d entries before, %d after", what, len(before), len(after))
	}
	for name, state := range before {
		var now fileState
		var ok bool
		now, ok = after[name]
		if !ok {
			t.Errorf("%s: %s is gone", what, name)
			continue
		}
		if now != state {
			t.Errorf("%s: %s changed: %+v → %+v", what, name, state, now)
		}
	}
}

func TestDeleteAccountArchivesAndTransfer(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 3 WHERE username = 'sam'")
	samTab.get("/sites/new")
	var repoURL string
	repoURL, _ = env.bareRepo("blog", map[string]string{"index.html": "<h1>blog</h1>"})
	var blogID uint64 = hostSite(t, samTab, siteForm("Blog", "blog", repoURL))
	env.clock.Advance(time.Minute)
	var notesID uint64 = hostSite(t, samTab, siteForm("Notes", "notes", ""))
	writeFiles(t, filepath.Join(env.sitesRoot, "notes"), map[string]string{"index.html": "<p>notes</p>", "css/site.css": "p{}"})
	env.finishJobs()
	var before map[string]fileState = snapshot(t, env.sitesRoot)
	var samID uint64 = env.userID("sam")
	var samProfile string = "/admin/accounts/" + strconv.FormatUint(samID, 10)

	// The profile offers Delete with the site count; it needs re-authentication
	// and the exact username.
	expect(t, "profile", adminTab.get(samProfile), http.StatusOK, "", "All its sites (2) are stopped")
	env.clock.Advance(10 * time.Minute)
	expect(t, "without reauth", adminTab.post(samProfile+"/delete", url.Values{"confirmUsername": {"sam"}}), http.StatusUnauthorized, "", "")
	reauth(t, adminTab, samProfile)
	expect(t, "wrong username", adminTab.post(samProfile+"/delete", url.Values{"confirmUsername": {"Sam"}}), http.StatusUnprocessableEntity, "", "The username doesn&#39;t match")
	expect(t, "empty username", adminTab.post(samProfile+"/delete", url.Values{}), http.StatusUnprocessableEntity, "", "The username doesn&#39;t match")
	var aliceProfile string = "/admin/accounts/" + strconv.FormatUint(env.userID("alice"), 10)
	expect(t, "admin account", adminTab.post(aliceProfile+"/delete", url.Values{"confirmUsername": {"alice"}}), http.StatusNotFound, "", "")
	expect(t, "unknown account", adminTab.post("/admin/accounts/999999/delete", url.Values{"confirmUsername": {"x"}}), http.StatusNotFound, "", "")
	expect(t, "delete", adminTab.post(samProfile+"/delete", url.Values{"confirmUsername": {" sam "}}), http.StatusSeeOther, "/admin/accounts?done=deleted", "")
	expect(t, "notice", adminTab.get("/admin/accounts?done=deleted"), http.StatusOK, "", "no files or data were deleted")
	expect(t, "profile gone", adminTab.get(samProfile), http.StatusNotFound, "", "")

	// The account is gone and logged out; its sites are archived with a
	// removal job each; no file changed.
	if n := env.count("SELECT COUNT(*) FROM users WHERE id = ?", samID); n != 0 {
		t.Errorf("user still there")
	}
	if n := env.count("SELECT COUNT(*) FROM sessions WHERE user_id = ?", samID); n != 0 {
		t.Errorf("%d sessions left", n)
	}
	var loggedOut response = samTab.get("/")
	if loggedOut.status != http.StatusSeeOther || !strings.HasPrefix(loggedOut.location(), "/login") {
		t.Errorf("deleted account's tab: %d %q", loggedOut.status, loggedOut.location())
	}
	for _, siteID := range []uint64{blogID, notesID} {
		var owner sql.NullInt64
		var port sql.NullInt64
		var status string
		var formerOwner sql.NullString
		var err error = env.runtime.QueryRow("SELECT owner_id, host_port, status, archived_owner FROM sites WHERE id = ?", siteID).
			Scan(&owner, &port, &status, &formerOwner)
		if err != nil || owner.Valid || port.Valid || status != "archived" || formerOwner.String != "sam" {
			t.Errorf("site %d: owner %v port %v status %s former %v (%v)", siteID, owner, port, status, formerOwner, err)
		}
		if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'remove' AND status = 'pending'", siteID); n != 1 {
			t.Errorf("site %d: %d removal jobs", siteID, n)
		}
	}
	expectSame(t, "sites folder after delete", before, snapshot(t, env.sitesRoot))
	if n := env.count("SELECT COUNT(*) FROM audit_log WHERE action = 'account_delete' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.account')) = 'sam' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.sites')) = '2'"); n != 1 {
		t.Errorf("%d account_delete entries", n)
	}

	// Archived sites: name, former owner, type, date. Nothing else.
	var archived response = adminTab.get("/admin/archived")
	expect(t, "archived page", archived, http.StatusOK, "", "Static site")
	for _, want := range []string{"Blog", "Notes", ">sam<", "Transfer"} {
		if !strings.Contains(archived.body, want) {
			t.Errorf("archived page lacks %q", want)
		}
	}
	for _, secret := range []string{repoURL, env.sitesRoot, "notes-folder", "/data"} {
		if strings.Contains(archived.body, secret) {
			t.Errorf("archived page shows %q", secret)
		}
	}

	// Transfer: checks of the target account, then a free port, stopped.
	var bobTab *browser = env.newBrowser()
	env.signUp(bobTab, "bob")
	var bobID uint64 = env.userID("bob")
	var carolTab *browser = env.newBrowser()
	env.signUp(carolTab, "carol")
	var daveTab *browser = env.newBrowser()
	env.signUp(daveTab, "dave")
	env.database.rootExec(t, "UPDATE users SET max_sites = 5, site_creation_blocked = TRUE WHERE username = 'carol'")
	env.database.rootExec(t, "UPDATE users SET max_sites = 5, status = 'disabled' WHERE username = 'dave'")
	var blogTransfer string = "/admin/archived/" + strconv.FormatUint(blogID, 10) + "/transfer"
	var notesTransfer string = "/admin/archived/" + strconv.FormatUint(notesID, 10) + "/transfer"
	env.clock.Advance(10 * time.Minute)
	expect(t, "transfer without reauth", adminTab.post(blogTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusUnauthorized, "", "")
	reauth(t, adminTab, "/admin/archived")
	expect(t, "removal still open", adminTab.post(blogTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusConflict, "", "The site&#39;s old container is still being removed")
	env.finishJobs()
	var refused response = adminTab.post(blogTransfer, url.Values{"targetUsername": {"nobody"}})
	expect(t, "unknown account", refused, http.StatusUnprocessableEntity, "", "There is no account with this username")
	if !strings.Contains(refused.body, `value="nobody"`) {
		t.Error("the typed username isn't shown again")
	}
	expect(t, "empty", adminTab.post(blogTransfer, url.Values{"targetUsername": {"  "}}), http.StatusUnprocessableEntity, "", "Enter the username")
	expect(t, "limit 0", adminTab.post(blogTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusConflict, "", "The account bob has reached its site limit of 0")
	expect(t, "blocked", adminTab.post(blogTransfer, url.Values{"targetUsername": {"carol"}}), http.StatusConflict, "", "Creating new sites is blocked for carol")
	expect(t, "disabled", adminTab.post(blogTransfer, url.Values{"targetUsername": {"dave"}}), http.StatusConflict, "", "The account dave is disabled")
	env.database.rootExec(t, "UPDATE users SET max_sites = 3 WHERE username = 'bob'")
	if _, err := env.runtime.Exec(`INSERT INTO sites (owner_id, name, folder_name, site_type, type_config, host_port, created_at, updated_at)
		VALUES (?, 'Notes', 'bob-notes', 'static', '{}', 8140, ?, ?)`, bobID, env.clock.Now(), env.clock.Now()); err != nil {
		t.Fatal(err)
	}
	expect(t, "name taken", adminTab.post(notesTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusConflict, "", "The account bob already has a site named Notes")
	expect(t, "malformed id", adminTab.post("/admin/archived/01/transfer", url.Values{"targetUsername": {"bob"}}), http.StatusNotFound, "", "")
	expect(t, "unknown site", adminTab.post("/admin/archived/999999/transfer", url.Values{"targetUsername": {"bob"}}), http.StatusNotFound, "", "")
	var liveSite uint64 = env.addSite(bobID, "live", 8141)
	expect(t, "site not archived", adminTab.post("/admin/archived/"+strconv.FormatUint(liveSite, 10)+"/transfer", url.Values{"targetUsername": {"bob"}}), http.StatusNotFound, "", "")
	expect(t, "transfer", adminTab.post(blogTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusSeeOther, "/admin/archived?done=transferred", "")
	expect(t, "transferred notice", adminTab.get("/admin/archived?done=transferred"), http.StatusOK, "", "The site was transferred")
	expect(t, "twice", adminTab.post(blogTransfer, url.Values{"targetUsername": {"bob"}}), http.StatusNotFound, "", "")

	var owner uint64
	var port uint16
	var status string
	var archivedAt sql.NullTime
	var formerOwner sql.NullString
	var deployed sql.NullString
	var err error = env.runtime.QueryRow("SELECT owner_id, host_port, status, archived_at, archived_owner, deployed_sha FROM sites WHERE id = ?", blogID).
		Scan(&owner, &port, &status, &archivedAt, &formerOwner, &deployed)
	if err != nil || owner != bobID || port < 8100 || port > 8149 || status != "stopped" || archivedAt.Valid || formerOwner.Valid || deployed.Valid {
		t.Errorf("transferred: owner %d port %d status %s archived %v former %v deployed %v (%v)", owner, port, status, archivedAt, formerOwner, deployed, err)
	}
	if n := env.count("SELECT COUNT(*) FROM deployments WHERE site_id = ?", blogID); n != 0 {
		t.Errorf("the former owner's %d deployments are still there", n)
	}
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ?", blogID); n != 0 {
		t.Errorf("%d old jobs left", n)
	}
	if n := env.count("SELECT COUNT(*) FROM audit_log WHERE action = 'site_transfer' AND site_id = ? AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.from')) = 'sam' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.account')) = 'bob'", blogID); n != 1 {
		t.Errorf("%d site_transfer entries", n)
	}
	if n := env.count("SELECT COUNT(*) FROM audit_log WHERE action = 'site_receive' AND site_id = ? AND user_id = ? AND ip = 'admin'", blogID, bobID); n != 1 {
		t.Errorf("%d site_receive entries", n)
	}
	expectSame(t, "sites folder after transfer", before, snapshot(t, env.sitesRoot))

	// The new owner has the site, sees only their own activity, and Start
	// builds it first (its images were removed).
	var blogPath string = "/sites/" + strconv.FormatUint(blogID, 10)
	expect(t, "new owner's list", bobTab.get("/"), http.StatusOK, "", "Blog")
	carolTab.get("/")
	var activity response = bobTab.get(blogPath + "/activity")
	expect(t, "activity", activity, http.StatusOK, "", "site_receive")
	if strings.Contains(activity.body, "site_create") {
		t.Error("the new owner sees the former owner's activity")
	}
	expect(t, "start builds", bobTab.post(blogPath+"/start", url.Values{}), http.StatusAccepted, "", "Not built yet: build queued")
	if n := env.count("SELECT COUNT(*) FROM jobs j JOIN deployments d ON d.id = j.deployment_id WHERE j.site_id = ? AND j.action = 'deploy' AND d.triggered_by = ?", blogID, bobID); n != 1 {
		t.Errorf("%d deploy jobs after Start", n)
	}
	expect(t, "no longer archived", adminTab.get("/admin/archived"), http.StatusOK, "", "Notes")

	// A site without a repository: Start queues a rebuild.
	env.database.rootExec(t, "UPDATE users SET site_creation_blocked = FALSE WHERE username = 'carol'")
	expect(t, "transfer notes", adminTab.post(notesTransfer, url.Values{"targetUsername": {"carol"}}), http.StatusSeeOther, "/admin/archived?done=transferred", "")
	expect(t, "carol starts", carolTab.post("/sites/"+strconv.FormatUint(notesID, 10)+"/start", url.Values{}), http.StatusAccepted, "", "Not built yet")
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'rebuild' AND status = 'pending'", notesID); n != 1 {
		t.Errorf("%d rebuild jobs after Start", n)
	}
	expect(t, "empty archive", adminTab.get("/admin/archived"), http.StatusOK, "", "No archived sites.")
}

func TestArchiveKeepsFilesAndTransferredSiteStarts(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var ctx context.Context = context.Background()
	var siteID uint64
	var oldPort int
	siteID, oldPort = env.addSite(testSite{
		folder: "kept", siteType: sitetypes.Static, config: sitetypes.Config{WebRoot: "."},
		files: map[string]string{"index.html": "<h1>kept</h1>", "img/a.txt": "a"},
	})
	if err := env.run(siteID, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, oldPort, "/"); code != http.StatusOK || !strings.Contains(body, "kept") {
		t.Fatalf("before: %d %s", code, body)
	}
	var dataPath string
	var err error
	dataPath, err = env.pipeline.Data.Ensure(siteID)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dataPath, map[string]string{"db.json": `{"kept":true}`})
	var sitePath string
	sitePath, _ = env.sites.SitePath("kept")
	var siteBefore map[string]fileState = snapshot(t, sitePath)
	var dataBefore map[string]fileState = snapshot(t, dataPath)

	// Delete the owner, then let the executor remove the container.
	var service *accounts.Service = accounts.New(accounts.Options{DB: env.runtime})
	var admin accounts.Identity = accounts.Identity{UserID: 1, Username: "admin", IsAdmin: true}
	var client accounts.Client = accounts.Client{IP: "127.0.0.1"}
	var archived int
	archived, err = service.DeleteAccount(ctx, admin, uint64(env.ownerID), "deployer", client) // #nosec G115 -- AUTO_INCREMENT id
	if err != nil || archived != 1 {
		t.Fatalf("delete account: %d sites (%v)", archived, err)
	}
	if err = env.run(siteID, store.JobsActionRemove); err != nil {
		t.Fatal(err)
	}
	if _, err = env.runtime.Exec("UPDATE jobs SET status = 'done' WHERE site_id = ?", siteID); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, oldPort, "/"); code != 0 {
		t.Errorf("the archived site still answers: %d", code)
	}
	expectSame(t, "site folder", siteBefore, snapshot(t, sitePath))
	expectSame(t, "data folder", dataBefore, snapshot(t, dataPath))

	// Transfer to a new account on a free port, then build and start it.
	if _, err = env.runtime.Exec(`INSERT INTO users (username, status, max_sites, created_at) VALUES ('heir', 'active', 1, ?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var newPort int = freePort(t)
	var portService *ports.Service = ports.New(ports.Options{DB: env.runtime, Policy: ports.NewPolicy(nil)})
	if _, err = portService.SetRange(ctx, ports.Actor{IP: "cli"}, strconv.Itoa(newPort), strconv.Itoa(newPort)); err != nil {
		t.Fatal(err)
	}
	var transfer accounts.Transfer
	transfer, err = service.TransferSite(ctx, admin, siteID, "heir", func(ctx context.Context, queries *store.Queries) (uint16, error) {
		return portService.Assign(ctx, queries, 0)
	}, client)
	if err != nil || int(transfer.Port) != newPort {
		t.Fatalf("transfer: %+v (%v)", transfer, err)
	}
	if err = env.run(siteID, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, newPort, "/"); code != http.StatusOK || !strings.Contains(body, "kept") {
		t.Errorf("after transfer: %d %s", code, body)
	}
	var kept []byte
	kept, err = os.ReadFile(filepath.Join(dataPath, "db.json")) // #nosec G304 -- test folder
	if err != nil || string(kept) != `{"kept":true}` {
		t.Errorf("data after transfer: %q (%v)", kept, err)
	}
}
