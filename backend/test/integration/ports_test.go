//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/ports"
)

// createSiteWithPort is how site creation (Step 11) will use the port
// assignment: assign and insert in one transaction.
func (e *authEnv) createSiteWithPort(ctx context.Context, ownerID uint64, folder string, requested uint16) (uint16, error) {
	var tx *sql.Tx
	var err error
	tx, err = e.runtime.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var queries *store.Queries = store.New(tx)
	var port uint16
	port, err = e.ports.Assign(ctx, queries, requested)
	if err != nil {
		return 0, err
	}
	var now = e.clock.Now()
	_, err = queries.CreateSite(ctx, store.CreateSiteParams{
		OwnerID: &ownerID, Name: folder, FolderName: folder, SiteType: store.SitesSiteTypeStatic,
		TypeConfig: json.RawMessage(`{}`), HostPort: &port, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return 0, err
	}
	return port, tx.Commit()
}

func TestParallelSiteCreationsNeverShareAPort(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	env.signUp(env.newBrowser(), "sam")
	var samID uint64 = env.userID("sam")
	var ctx context.Context = context.Background()
	var err error

	// Without a range there is nothing to assign.
	_, err = env.createSiteWithPort(ctx, samID, "early", 0)
	if !errors.Is(err, ports.ErrNoRange) {
		t.Fatalf("no range: %v", err)
	}
	// 8140–8170 has 31 ports; 8150 is deny-listed in the test policy.
	_, err = env.ports.SetRange(ctx, ports.Actor{}, "8140", "8170")
	var problems ports.FieldErrors
	if !errors.As(err, &problems) {
		t.Fatalf("a range with a deny-listed port was accepted: %v", err)
	}
	_, err = env.ports.SetRange(ctx, ports.Actor{}, "8151", "8180")
	if err != nil {
		t.Fatal(err)
	}

	const attempts int = 40 // 30 free ports, so 10 must fail cleanly
	var mutex sync.Mutex
	var got []uint16
	var full int = 0
	var group sync.WaitGroup
	for index := 0; index < attempts; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			var port uint16
			var createErr error
			port, createErr = env.createSiteWithPort(ctx, samID, fmt.Sprintf("site-%d", index), 0)
			mutex.Lock()
			defer mutex.Unlock()
			var fullErr *ports.FullError
			switch {
			case createErr == nil:
				got = append(got, port)
			case errors.As(createErr, &fullErr):
				full++
			default:
				t.Errorf("site %d: %v", index, createErr)
			}
		}(index)
	}
	group.Wait()
	slices.Sort(got)
	if len(got) != 30 || full != attempts-30 {
		t.Fatalf("%d sites got a port, %d were refused; want 30 and %d", len(got), full, attempts-30)
	}
	for index, port := range got {
		if port != uint16(8151+index) {
			t.Fatalf("ports %v: not every port of the range, each once", got)
		}
	}
	var count int
	err = env.runtime.QueryRow("SELECT COUNT(DISTINCT host_port) FROM sites").Scan(&count)
	if err != nil || count != 30 {
		t.Errorf("%d distinct ports stored (%v)", count, err)
	}

	// Two creations asking for the same port: one wins.
	_, err = env.ports.SetRange(ctx, ports.Actor{}, "8151", "8190")
	if err != nil {
		t.Fatal(err)
	}
	var results chan error = make(chan error, 2)
	for index := 0; index < 2; index++ {
		go func(index int) {
			var createErr error
			_, createErr = env.createSiteWithPort(ctx, samID, fmt.Sprintf("wants-%d", index), 8185)
			results <- createErr
		}(index)
	}
	var first error = <-results
	var second error = <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("same requested port: %v / %v", first, second)
	}
	if !errors.Is(first, ports.ErrPortTaken) && !errors.Is(second, ports.ErrPortTaken) {
		t.Errorf("loser's error: %v / %v", first, second)
	}
}

func TestRequestedPortsAndPreview(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	env.signUp(env.newBrowser(), "sam")
	var samID uint64 = env.userID("sam")
	var ctx context.Context = context.Background()
	var err error
	_, err = env.ports.Preview(ctx, 0)
	if !errors.Is(err, ports.ErrNoRange) {
		t.Fatalf("preview without range: %v", err)
	}
	_, err = env.ports.SetRange(ctx, ports.Actor{}, "8100", "8110")
	if err != nil {
		t.Fatal(err)
	}
	env.addSite(samID, "blog", 8100)

	var port uint16
	port, err = env.ports.Preview(ctx, 0)
	if err != nil || port != 8101 {
		t.Errorf("preview: %d, %v", port, err)
	}
	var request *ports.RequestError
	for requested, check := range map[uint16]func(error) bool{
		8100: func(err error) bool { return errors.Is(err, ports.ErrPortTaken) },
		8111: func(err error) bool { return errors.As(err, &request) },
		1023: func(err error) bool { return errors.As(err, &request) },
	} {
		_, err = env.createSiteWithPort(ctx, samID, fmt.Sprintf("asks-%d", requested), requested)
		if !check(err) {
			t.Errorf("requested %d: %v", requested, err)
		}
	}
	port, err = env.createSiteWithPort(ctx, samID, "asks-8105", 8105)
	if err != nil || port != 8105 {
		t.Errorf("requested free port: %d, %v", port, err)
	}
	// The next automatic port skips nothing it shouldn't.
	port, err = env.createSiteWithPort(ctx, samID, "auto", 0)
	if err != nil || port != 8101 {
		t.Errorf("automatic port: %d, %v", port, err)
	}
	var overview ports.Overview
	overview, err = env.ports.Overview(ctx)
	if err != nil || overview.InRange != 3 || overview.Free != 8 {
		t.Errorf("overview: %+v, %v", overview, err)
	}
}

func TestSettingsPageAndReassign(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var samID uint64 = env.userID("sam")
	var blog uint64 = env.addSite(samID, "blog", 8101)
	var shop uint64 = env.addSite(samID, "shop", 8102)
	env.database.rootExec(t, fmt.Sprintf("UPDATE sites SET status = 'stopped' WHERE id = %d", shop))

	expect(t, "settings page", adminTab.get("/admin/settings"), http.StatusOK, "", "not set")
	expect(t, "needs reauth", adminTab.post("/admin/settings/port-range", url.Values{"start": {"8100"}, "end": {"8199"}}), http.StatusUnauthorized, "", "Confirm it")
	reauth(t, adminTab, "/admin/settings")
	expect(t, "deny-listed", adminTab.post("/admin/settings/port-range", url.Values{"start": {"8140"}, "end": {"8160"}}), http.StatusUnprocessableEntity, "", "8150 (test reserved)")
	expect(t, "backwards", adminTab.post("/admin/settings/port-range", url.Values{"start": {"8199"}, "end": {"8100"}}), http.StatusUnprocessableEntity, "", "must not be lower")
	expect(t, "save", adminTab.post("/admin/settings/port-range", url.Values{"start": {"8100"}, "end": {"8149"}}), http.StatusSeeOther, "/admin/settings?done=range", "")
	var page response = adminTab.get("/admin/settings?done=range")
	expect(t, "saved", page, http.StatusOK, "", "8100–8149")
	if !strings.Contains(page.body, "<dt>Used</dt><dd>2</dd>") || !strings.Contains(page.body, "<dt>Free</dt><dd>48</dd>") {
		t.Errorf("used / free counts wrong:\n%s", page.body)
	}

	// A range that leaves sites out is refused, with the sites listed.
	page = adminTab.post("/admin/settings/port-range", url.Values{"start": {"8200"}, "end": {"8299"}})
	expect(t, "sites outside", page, http.StatusConflict, "", "Reassign to new range")
	for _, want := range []string{"blog", "shop", ">sam<", ">8101<", ">8102<"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("409 page lacks %q", want)
		}
	}
	if strings.Contains(page.body, "blog-folder") || strings.Contains(page.body, "example.invalid") {
		t.Error("the settings page shows a site's folder or repo")
	}
	env.expectRange(t, 8100, 8149)

	// Too small for both sites: nothing changes.
	expect(t, "reassign too small", adminTab.post("/admin/settings/port-range/reassign", url.Values{"start": {"8200"}, "end": {"8200"}}), http.StatusConflict, "", "free ports in range 8200–8200")
	env.expectRange(t, 8100, 8149)
	env.expectPort(t, blog, 8101)

	// Reassign: both move, only the running one gets a restart.
	page = adminTab.post("/admin/settings/port-range/reassign", url.Values{"start": {"8200"}, "end": {"8299"}})
	expect(t, "reassign", page, http.StatusOK, "", "Sites moved to the new range")
	env.expectRange(t, 8200, 8299)
	env.expectPort(t, blog, 8200)
	env.expectPort(t, shop, 8201)
	var queries *store.Queries = store.New(env.runtime)
	var jobs []store.ListJobsForSiteRow
	var err error
	jobs, err = queries.ListJobsForSite(context.Background(), blog)
	if err != nil || len(jobs) != 1 || jobs[0].Action != store.JobsActionRestart || jobs[0].Status != store.JobsStatusPending {
		t.Errorf("blog's jobs: %+v, %v", jobs, err)
	}
	jobs, err = queries.ListJobsForSite(context.Background(), shop)
	if err != nil || len(jobs) != 0 {
		t.Errorf("the stopped site got a job: %+v, %v", jobs, err)
	}

	// The admin's log has the range changes; sam's log has the moves, from "admin".
	var adminAudit response = adminTab.get("/audit")
	for _, action := range []string{"port_range_change", "ports_reassign"} {
		if !strings.Contains(adminAudit.body, `<td class="mono">`+action+`</td>`) {
			t.Errorf("admin audit lacks %s", action)
		}
	}
	var samAudit response = samTab.get("/audit")
	if !strings.Contains(samAudit.body, `<td class="mono">site_port_change</td>`) || !strings.Contains(samAudit.body, `>admin<`) {
		t.Errorf("sam's audit lacks the move:\n%s", samAudit.body)
	}
	if strings.Contains(samAudit.body, `<td class="mono">port_range_change</td>`) {
		t.Error("sam sees the admin's settings change")
	}
}

// expectRange checks the stored port range.
func (e *authEnv) expectRange(t *testing.T, start uint16, end uint16) {
	t.Helper()
	var gotStart uint16
	var gotEnd uint16
	var err error = e.runtime.QueryRow("SELECT port_range_start, port_range_end FROM settings WHERE id = 1").Scan(&gotStart, &gotEnd)
	if err != nil || gotStart != start || gotEnd != end {
		t.Errorf("range %d–%d (%v), want %d–%d", gotStart, gotEnd, err, start, end)
	}
}

// expectPort checks a site's stored port.
func (e *authEnv) expectPort(t *testing.T, siteID uint64, want uint16) {
	t.Helper()
	var got uint16
	var err error = e.runtime.QueryRow("SELECT host_port FROM sites WHERE id = ?", siteID).Scan(&got)
	if err != nil || got != want {
		t.Errorf("site %d port %d (%v), want %d", siteID, got, err, want)
	}
}
