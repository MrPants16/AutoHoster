//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// schemaTables are all tables the migrations create.
var schemaTables []string = []string{
	"admins", "audit_log", "auth_flows", "container_logs", "deploy_key_drafts", "deploy_logs", "deployments", "invites", "jobs",
	"limit_settings", "log_watches", "proxy_routes", "proxy_state", "sessions", "settings", "site_metrics", "sites", "users",
}

// listTables returns the tables in the test database.
func listTables(t *testing.T, database *sql.DB) []string {
	t.Helper()
	var rows *sql.Rows
	var err error
	rows, err = database.Query("SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		err = rows.Scan(&name)
		if err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	slices.Sort(tables)
	return tables
}

func TestMigrateFromScratch(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	var migrateDB *sql.DB = testDB.open(t, db.AccountMigrate)
	var ctx context.Context = context.Background()

	var results []db.MigrationResult
	var err error
	results, err = db.Migrate(ctx, migrateDB, testDB.settings.Name, testDB.settings.User, nil)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	var latest int64
	latest, err = db.LatestVersion()
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(results)) != latest {
		t.Errorf("applied %d migrations, want %d", len(results), latest)
	}

	var want []string = append(slices.Clone(schemaTables), "goose_db_version")
	slices.Sort(want)
	var got []string = listTables(t, migrateDB)
	if !slices.Equal(got, want) {
		t.Errorf("tables = %v, want %v", got, want)
	}

	// Running it again applies nothing and still succeeds (grants are idempotent).
	results, err = db.Migrate(ctx, migrateDB, testDB.settings.Name, testDB.settings.User, nil)
	if err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("second run applied %d migrations", len(results))
	}

	var states []db.MigrationState
	states, err = db.Status(ctx, migrateDB)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		if !state.Applied {
			t.Errorf("migration %d not applied", state.Version)
		}
	}
}

func TestMigrateDownAndUpAgain(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var migrateDB *sql.DB = testDB.open(t, db.AccountMigrate)

	var err error = db.MigrateDownAll(context.Background(), migrateDB)
	if err != nil {
		t.Fatalf("MigrateDownAll: %v", err)
	}
	var got []string = listTables(t, migrateDB)
	if !slices.Equal(got, []string{"goose_db_version"}) {
		t.Errorf("after down, tables = %v", got)
	}
	testDB.migrate(t)
	if len(listTables(t, migrateDB)) != len(schemaTables)+1 {
		t.Error("up after down did not recreate every table")
	}
}

func TestEveryTableHasARuntimeGrant(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var granted []string = db.RuntimeGrantTables()
	for _, table := range listTables(t, testDB.open(t, db.AccountMigrate)) {
		if !slices.Contains(granted, table) {
			t.Errorf("table %s has no entry in runtimeGrants", table)
		}
	}
}

func TestSchemaVersionCheck(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	var migrateDB *sql.DB = testDB.open(t, db.AccountMigrate)
	var err error = db.CheckSchemaVersion(context.Background(), migrateDB)
	if !errors.Is(err, db.ErrSchemaOutdated) {
		t.Errorf("before migrate: got %v, want ErrSchemaOutdated", err)
	}
	testDB.migrate(t)
	err = db.CheckSchemaVersion(context.Background(), testDB.open(t, db.AccountRuntime))
	if err != nil {
		t.Errorf("after migrate, runtime check: %v", err)
	}
}

func TestRuntimeAccountCannotChangeAdmins(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var runtime *sql.DB = testDB.open(t, db.AccountRuntime)
	var queries *store.Queries = store.New(runtime)
	var ctx context.Context = context.Background()

	var userID int64
	var err error
	userID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "sam", Status: store.UsersStatusActive, CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	_, err = runtime.Exec("INSERT INTO admins (user_id) VALUES (?)", userID)
	requireMySQLError(t, err, errTableAccessDenied)
	_, err = runtime.Exec("UPDATE admins SET user_id = ? WHERE user_id = ?", userID, userID)
	requireMySQLError(t, err, errTableAccessDenied)
	_, err = runtime.Exec("DELETE FROM admins")
	requireMySQLError(t, err, errTableAccessDenied)

	var isAdmin int64
	isAdmin, err = queries.IsAdmin(ctx, toID(t, userID))
	if err != nil || isAdmin != 0 {
		t.Errorf("new user must not be admin: %d, %v", isAdmin, err)
	}

	// The manual promotion, done by a MySQL administrator.
	testDB.rootExec(t, "INSERT INTO admins (user_id) SELECT id FROM users WHERE username = 'sam'")
	isAdmin, err = queries.IsAdmin(ctx, toID(t, userID))
	if err != nil || isAdmin != 1 {
		t.Errorf("promoted user should be admin: %d, %v", isAdmin, err)
	}
	var user store.GetUserByUsernameRow
	user, err = queries.GetUserByUsername(ctx, "SAM")
	if err != nil {
		t.Fatalf("usernames should match case-insensitively: %v", err)
	}
	if user.IsAdmin != 1 || user.MaxSites != 0 {
		t.Errorf("user = %+v", user)
	}
}

func TestAdminCannotBeDeleted(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var queries *store.Queries = store.New(testDB.open(t, db.AccountRuntime))
	var ctx context.Context = context.Background()

	var adminID int64
	var userID int64
	var err error
	adminID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "admin", Status: store.UsersStatusActive, CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	userID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "normal", Status: store.UsersStatusActive, CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	testDB.rootExec(t, "INSERT INTO admins (user_id) VALUES (?)", adminID)

	_, err = queries.DeleteUser(ctx, toID(t, adminID))
	requireMySQLError(t, err, errRowIsReferenced)

	var deleted int64
	deleted, err = queries.DeleteUser(ctx, toID(t, userID))
	if err != nil || deleted != 1 {
		t.Errorf("deleting a normal user: %d, %v", deleted, err)
	}
}

func TestRuntimeAccountCannotChangeSchema(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var runtime *sql.DB = testDB.open(t, db.AccountRuntime)
	var statements []string = []string{
		"CREATE TABLE evil (id INT)",
		"DROP TABLE sites",
		"ALTER TABLE users ADD COLUMN evil INT",
		"ALTER TABLE admins DROP FOREIGN KEY fk_admins_user",
		"CREATE INDEX evil ON users (username)",
		"TRUNCATE TABLE audit_log",
		"DELETE FROM goose_db_version",
		"GRANT INSERT ON admins TO CURRENT_USER()",
	}
	for _, statement := range statements {
		var err error
		_, err = runtime.Exec(statement)
		if err == nil {
			t.Errorf("%q should be denied", statement)
		}
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var runtime *sql.DB = testDB.open(t, db.AccountRuntime)
	var queries *store.Queries = store.New(runtime)

	var err error = queries.InsertAuditLog(context.Background(), store.InsertAuditLogParams{
		Action:    "login_ok",
		Ip:        "192.168.1.20",
		Detail:    json.RawMessage(`{"via":"test"}`),
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("InsertAuditLog: %v", err)
	}
	_, err = runtime.Exec("UPDATE audit_log SET action = 'changed'")
	requireMySQLError(t, err, errTableAccessDenied)
	_, err = runtime.Exec("DELETE FROM audit_log")
	requireMySQLError(t, err, errTableAccessDenied)
}

func TestCheckConstraints(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var runtime *sql.DB = testDB.open(t, db.AccountRuntime)
	var queries *store.Queries = store.New(runtime)
	var ctx context.Context = context.Background()
	var now time.Time = time.Now().UTC()

	var ownerID int64
	var err error
	ownerID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "owner", Status: store.UsersStatusActive, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	var owner uint64 = toID(t, ownerID)
	var port uint16 = 8100
	var lowPort uint16 = 80
	var repo sql.NullString = sql.NullString{String: "https://example.invalid/repo.git", Valid: true}
	var branch sql.NullString = sql.NullString{String: "main", Valid: true}
	var validSite store.CreateSiteParams = store.CreateSiteParams{
		OwnerID: &owner, Name: "Recipes", FolderName: "recipes", SiteType: store.SitesSiteTypeStatic,
		TypeConfig: json.RawMessage(`{}`), HostPort: &port, CreatedAt: now, UpdatedAt: now,
	}

	var cases map[string]func(site *store.CreateSiteParams) = map[string]func(site *store.CreateSiteParams){
		"no owner and not archived": func(site *store.CreateSiteParams) { site.OwnerID = nil },
		"folder with ..":            func(site *store.CreateSiteParams) { site.FolderName = "../etc" },
		"folder with slash":         func(site *store.CreateSiteParams) { site.FolderName = "a/b" },
		"folder uppercase":          func(site *store.CreateSiteParams) { site.FolderName = "Recipes" },
		"auto deploy without repo":  func(site *store.CreateSiteParams) { site.AutoDeploy = true },
		"repo without branch":       func(site *store.CreateSiteParams) { site.RepoUrl = repo },
		"port below 1024":           func(site *store.CreateSiteParams) { site.HostPort = &lowPort },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var site store.CreateSiteParams = validSite
			change(&site)
			var createErr error
			_, createErr = queries.CreateSite(ctx, site)
			requireMySQLError(t, createErr, errCheckViolated)
		})
	}

	var withRepo store.CreateSiteParams = validSite
	withRepo.RepoUrl = repo
	withRepo.Branch = branch
	withRepo.AutoDeploy = true
	_, err = queries.CreateSite(ctx, withRepo)
	if err != nil {
		t.Fatalf("valid site rejected: %v", err)
	}

	_, err = runtime.Exec("INSERT INTO settings (id, port_range_start, port_range_end, updated_at) VALUES (2, 8100, 8199, ?)", now)
	requireMySQLError(t, err, errCheckViolated)
	_, err = runtime.Exec("INSERT INTO settings (id, port_range_start, port_range_end, updated_at) VALUES (1, 80, 8199, ?)", now)
	requireMySQLError(t, err, errCheckViolated)
	_, err = runtime.Exec("INSERT INTO settings (id, port_range_start, port_range_end, updated_at) VALUES (1, 8200, 8100, ?)", now)
	requireMySQLError(t, err, errCheckViolated)
	_, err = runtime.Exec("INSERT INTO settings (id, port_range_start, port_range_end, updated_at) VALUES (1, 8100, 8199, ?)", now)
	if err != nil {
		t.Errorf("valid port range rejected: %v", err)
	}
}

func TestOwnSitesAreIsolated(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var queries *store.Queries = store.New(testDB.open(t, db.AccountRuntime))
	var ctx context.Context = context.Background()
	var now time.Time = time.Now().UTC()

	var aliceID int64
	var bobID int64
	var err error
	aliceID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "alice", Status: store.UsersStatusActive, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	bobID, err = queries.CreateUser(ctx, store.CreateUserParams{Username: "bob", Status: store.UsersStatusActive, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	var alice uint64 = toID(t, aliceID)
	var bob uint64 = toID(t, bobID)
	var siteID int64
	siteID, err = queries.CreateSite(ctx, store.CreateSiteParams{
		OwnerID: &alice, Name: "Photos", FolderName: "family-photos", SiteType: store.SitesSiteTypeStatic,
		TypeConfig: json.RawMessage(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = queries.GetOwnSite(ctx, store.GetOwnSiteParams{ID: toID(t, siteID), OwnerID: &alice})
	if err != nil {
		t.Errorf("owner can't load own site: %v", err)
	}
	_, err = queries.GetOwnSite(ctx, store.GetOwnSiteParams{ID: toID(t, siteID), OwnerID: &bob})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another account must get no row, got %v", err)
	}
	var bobSites []store.ListOwnSitesRow
	bobSites, err = queries.ListOwnSites(ctx, &bob)
	if err != nil || len(bobSites) != 0 {
		t.Errorf("bob sees %d sites, %v", len(bobSites), err)
	}

	// Same name for another owner is fine; same folder name is not.
	_, err = queries.CreateSite(ctx, store.CreateSiteParams{
		OwnerID: &bob, Name: "Photos", FolderName: "bobs-photos", SiteType: store.SitesSiteTypeStatic,
		TypeConfig: json.RawMessage(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Errorf("same site name for another owner should work: %v", err)
	}

	// A user who still owns sites can't be deleted (they are archived first, Step 14).
	_, err = queries.DeleteUser(ctx, alice)
	requireMySQLError(t, err, errRowIsReferenced)
}

func TestInvites(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	testDB.migrate(t)
	var queries *store.Queries = store.New(testDB.open(t, db.AccountRuntime))
	var ctx context.Context = context.Background()
	var now time.Time = time.Now().UTC().Truncate(time.Microsecond)

	var tokenHash []byte = make([]byte, 32)
	tokenHash[0] = 7
	var err error
	_, err = queries.CreateInvite(ctx, store.CreateInviteParams{
		TokenHash: tokenHash,
		Label:     sql.NullString{String: "for Sam", Valid: true},
		CreatedAt: now,
		ExpiresAt: now.Add(7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	var invite store.Invite
	invite, err = queries.GetInviteByTokenHash(ctx, tokenHash)
	if err != nil {
		t.Fatalf("GetInviteByTokenHash: %v", err)
	}
	if !invite.ExpiresAt.Equal(now.Add(7*24*time.Hour)) || invite.ExpiresAt.Location() != time.UTC {
		t.Errorf("expires_at = %v, want %v in UTC", invite.ExpiresAt, now.Add(7*24*time.Hour))
	}
	_, err = queries.CreateInvite(ctx, store.CreateInviteParams{TokenHash: tokenHash, CreatedAt: now, ExpiresAt: now})
	if err == nil {
		t.Error("duplicate token hash must be rejected")
	}
}

func TestAccountsRequireTLS(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	var plain config.Database = testDB.settings
	plain.TLS = config.TLSOff
	var err error
	_, err = db.Open(context.Background(), plain, db.AccountRuntime)
	if err == nil {
		t.Fatal("an unencrypted login must be refused for REQUIRE SSL accounts")
	}
	requireMySQLError(t, errors.Unwrap(err), errAccessDenied)
}

func TestWrongPasswordIsRefused(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	var wrong config.Database = testDB.settings
	wrong.Password = config.NewSecret([]byte("wrong-password-0123"))
	var err error
	_, err = db.Open(context.Background(), wrong, db.AccountRuntime)
	if err == nil {
		t.Fatal("wrong password accepted")
	}
	requireMySQLError(t, errors.Unwrap(err), errAccessDenied)
}

func TestRuntimeAccountHasNoAccessBeforeMigrate(t *testing.T) {
	var testDB testDatabase = newTestDatabase(t)
	var err error
	_, err = db.Open(context.Background(), testDB.settings, db.AccountRuntime)
	requireMySQLError(t, errors.Unwrap(err), errDBAccessDenied)
}

// toID converts a LAST_INSERT_ID() value to the uint64 id type.
func toID(t *testing.T, lastInsertID int64) uint64 {
	t.Helper()
	if lastInsertID <= 0 {
		t.Fatalf("invalid insert id %d", lastInsertID)
	}
	return uint64(lastInsertID) // #nosec G115 -- checked positive above
}
