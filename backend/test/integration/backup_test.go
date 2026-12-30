//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/mrpants16/autohoster/backend/internal/backup"
	"github.com/mrpants16/autohoster/backend/internal/cli"
	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
)

// ownedFile is one entry of a data folder, with owner and link target.
type ownedFile struct {
	content string
	mode    fs.FileMode
	modTime time.Time
	uid     uint32
	gid     uint32
	link    string
}

// ownedSnapshot reads a folder tree without following links.
func ownedSnapshot(t *testing.T, root string) map[string]ownedFile {
	t.Helper()
	var state map[string]ownedFile = map[string]ownedFile{}
	var err error = filepath.WalkDir(root, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		var info fs.FileInfo
		var err error
		info, err = os.Lstat(path)
		if err != nil {
			return err
		}
		var file ownedFile = ownedFile{mode: info.Mode(), modTime: info.ModTime()}
		var system *syscall.Stat_t = info.Sys().(*syscall.Stat_t)
		file.uid, file.gid = system.Uid, system.Gid
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			file.link, err = os.Readlink(path)
			file.modTime = time.Time{} // link times aren't restored
		case info.Mode().IsRegular():
			var content []byte
			content, err = os.ReadFile(path) // #nosec G304 G122 -- walking a test folder the test made
			file.content = string(content)
		}
		if err != nil {
			return err
		}
		var relative string
		relative, _ = filepath.Rel(root, path)
		if relative != "." {
			state[relative] = file
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// newPrivateFolder makes an empty 0700 folder.
func newPrivateFolder(t *testing.T) string {
	t.Helper()
	var path string = filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// tableState is what must match after a restore: the definition (with its
// AUTO_INCREMENT counter) and a checksum of every row.
type tableState struct {
	create   string
	checksum int64
	rows     int64
}

// databaseState reads every table of a database as root.
func databaseState(t *testing.T, root *sql.DB, name string) map[string]tableState {
	t.Helper()
	var ctx context.Context = context.Background()
	var conn *sql.Conn
	var err error
	conn, err = root.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, "USE `"+name+"`"); err != nil {
		t.Fatal(err)
	}
	var rows *sql.Rows
	rows, err = conn.QueryContext(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() ORDER BY table_name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, table)
	}
	_ = rows.Close()
	var state map[string]tableState = map[string]tableState{}
	for _, table := range tables {
		var current tableState
		var ignored string
		if err = conn.QueryRowContext(ctx, "SHOW CREATE TABLE `"+table+"`").Scan(&ignored, &current.create); err != nil {
			t.Fatal(err)
		}
		if err = conn.QueryRowContext(ctx, "CHECKSUM TABLE `"+table+"`").Scan(&ignored, &current.checksum); err != nil {
			t.Fatal(err)
		}
		if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+table+"`").Scan(&current.rows); err != nil {
			t.Fatal(err)
		}
		state[table] = current
	}
	return state
}

func TestBackupAndRestore(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("restoring file owners needs root")
	}
	var ctx context.Context = context.Background()

	// A database with accounts, sessions, an invite, sites, audit entries
	// and logs with values that are easy to get wrong in SQL.
	var env *sitesEnv = newSitesEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var samID uint64 = env.userID("sam")
	var blogID uint64 = env.addSite(samID, "blog", 8101)
	var shopID uint64 = env.addSite(samID, "shop", 8102)
	env.database.rootExec(t, "INSERT INTO deployments (site_id, trigger_type, status, error, created_at) VALUES (?, 'manual', 'failed', 'exit 1', ?)", blogID, env.clock.Now())
	var awkward []string = []string{
		"it's a ;\n-- comment;\nDROP TABLE users;",
		"emoji 🦫 und Umlaute äöü, NUL\x00byte, backslash \\ and \"quotes\"",
		"",
		strings.Repeat("long line ", 6500), // 65,000 bytes, near TEXT's limit
	}
	for _, line := range awkward {
		env.database.rootExec(t, "INSERT INTO container_logs (site_id, stream, line, logged_at, created_at) VALUES (?, 'stdout', ?, ?, ?)",
			shopID, line, env.clock.Now(), env.clock.Now())
	}
	env.database.rootExec(t, "INSERT INTO site_metrics (site_id, sampled_at, cpu_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, health_ms) VALUES (?, ?, 12.5, 18446744073709551615, NULL, 0.000123456789, 1e-300, NULL)",
		blogID, time.Date(2026, 12, 30, 1, 2, 3, 456789000, time.UTC))
	// A gap in the ids: the restored counter must not reuse it.
	env.database.rootExec(t, "DELETE FROM container_logs WHERE line = ''")

	// Data folders: modes, a private file of the container's (remapped)
	// user, a link, nested folders.
	var dataRoot string = filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	var blogData string = filepath.Join(dataRoot, strconv.FormatUint(blogID, 10))
	for _, folder := range []string{blogData, filepath.Join(blogData, "uploads", "2026")} {
		if err := os.MkdirAll(folder, 0o777); err != nil { // #nosec G301 -- site data folders are 0777 (sitedata.FolderMode)
			t.Fatal(err)
		}
	}
	if err := os.Chmod(blogData, 0o777); err != nil { // #nosec G302 -- site data folders are 0777 (sitedata.FolderMode)
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blogData, "app.db"), []byte("SQLite format 3\x00secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(blogData, "app.db"), 110001, 110001); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blogData, "uploads", "2026", "a.txt"), []byte("hello"), 0o644); err != nil { // #nosec G306 -- a typical file mode, restored exactly
		t.Fatal(err)
	}
	if err := os.Symlink("../app.db", filepath.Join(blogData, "uploads", "db-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(blogData, "uploads"), 110001, 110001); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dataRoot, strconv.FormatUint(shopID, 10)), 0o777); err != nil { // #nosec G301 -- site data folders are 0777 (sitedata.FolderMode)
		t.Fatal(err)
	}
	var dataBefore map[string]ownedFile = ownedSnapshot(t, dataRoot)
	var databaseBefore map[string]tableState = databaseState(t, env.database.root, env.database.settings.Name)

	// Back up twice with Keep 1: the older one is removed.
	var identity *age.HybridIdentity
	var err error
	identity, err = age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var masterKey []byte = []byte("0123456789abcdef0123456789abcdef")
	var masterKeySetting string = "AUTOHOSTER_MASTER_KEY=" + base64.StdEncoding.EncodeToString(masterKey)
	var macKey []byte
	macKey, err = secrets.DeriveKey(masterKey, backup.MACPurpose)
	if err != nil {
		t.Fatal(err)
	}
	var backupDir string = t.TempDir()
	var first time.Time = time.Date(2026, 12, 29, 2, 47, 0, 0, time.UTC)
	var options backup.Options = backup.Options{
		DB: env.runtime, DataRoot: dataRoot, Dir: backupDir, Recipient: identity.Recipient().String(), MACKey: macKey, Keep: 1,
		Now: func() time.Time { return first },
	}
	if _, err = backup.Run(ctx, options); err != nil {
		t.Fatal(err)
	}
	options.Now = func() time.Time { return first.Add(24 * time.Hour) }
	var result backup.Result
	result, err = backup.Run(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Removed) != 1 || result.Removed[0] != "autohoster-20261229T024700Z" {
		t.Errorf("removed %v", result.Removed)
	}
	if result.Manifest.Data.Sites != 2 || result.Manifest.Data.Files != 2 || result.Manifest.SchemaVersion == 0 || !result.Manifest.PostQuantum {
		t.Errorf("manifest %+v", result.Manifest)
	}
	// Nothing readable without the key.
	for _, name := range []string{backup.DatabaseFile, backup.DataFile} {
		var content []byte
		content, err = os.ReadFile(filepath.Join(result.Path, name)) // #nosec G304 -- the test's backup
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(content, []byte("alice")) || bytes.Contains(content, []byte("secret")) || !bytes.HasPrefix(content, []byte("age-encryption.org/v1")) {
			t.Errorf("%s is not encrypted", name)
		}
	}
	var keyFile string = filepath.Join(t.TempDir(), "backup-key.txt")
	if err = os.WriteFile(keyFile, []byte(identity.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The backup command itself, the way the systemd unit runs it.
	var cliBackupDir string = t.TempDir()
	var backupEnviron []string = []string{
		"AUTOHOSTER_DB_HOST=" + env.database.settings.Host,
		"AUTOHOSTER_DB_PORT=" + strconv.FormatUint(uint64(env.database.settings.Port), 10),
		"AUTOHOSTER_DB_NAME=" + env.database.settings.Name,
		"AUTOHOSTER_DB_USER=" + env.database.settings.User,
		"AUTOHOSTER_DB_PASSWORD=" + string(env.database.settings.Password.Reveal()),
		"AUTOHOSTER_DB_TLS=skip-verify",
		"AUTOHOSTER_DATA_ROOT=" + dataRoot,
		"AUTOHOSTER_BACKUP_DIR=" + cliBackupDir,
		"AUTOHOSTER_BACKUP_AGE_RECIPIENT=" + identity.Recipient().String(),
		masterKeySetting,
	}
	var cliOut bytes.Buffer
	var cliErr bytes.Buffer
	if code := cli.Run(ctx, []string{"--env-file", "", "backup"}, &cliOut, &cliErr, backupEnviron); code != 0 || !strings.Contains(cliErr.String(), "backup written") {
		t.Fatalf("backup command: code %d, stderr %q", code, cliErr.String())
	}
	if strings.Contains(cliErr.String(), "classic X25519") {
		t.Error("a post-quantum key got the classic-key warning")
	}
	var written []os.DirEntry
	written, _ = os.ReadDir(cliBackupDir)
	if len(written) != 1 {
		t.Fatalf("backup command wrote %d entries", len(written))
	}
	if _, err = backup.Check(filepath.Join(cliBackupDir, written[0].Name()), []age.Identity{identity}, macKey); err != nil {
		t.Errorf("backup written by the command: %v", err)
	}

	// "backup check" with the key, and with a wrong key.
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var code int = cli.Run(ctx, []string{"--env-file", "", "backup", "check", "--identity", keyFile, result.Path}, &stdout, &stderr, []string{masterKeySetting})
	if code != 0 || !strings.Contains(stdout.String(), "backup OK") || !strings.Contains(stdout.String(), "2 sites") {
		t.Fatalf("backup check: code %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	var wrong *age.HybridIdentity
	wrong, _ = age.GenerateHybridIdentity()
	if _, err = backup.Check(result.Path, []age.Identity{wrong}, macKey); err == nil {
		t.Error("check passed with the wrong key")
	}
	var otherMAC []byte
	otherMAC, _ = secrets.DeriveKey([]byte("another master key, 32 bytes!!!!"), backup.MACPurpose)
	if _, err = backup.Check(result.Path, []age.Identity{identity}, otherMAC); !errors.Is(err, backup.ErrNotAuthentic) {
		t.Errorf("check with another master key: %v", err)
	}

	// Restore with the CLI into a new, empty database and data folder, the
	// way the restore procedure in deploy/README.md does it.
	var target testDatabase = newTestDatabase(t)
	var targetData string = filepath.Join(t.TempDir(), "data")
	if err = os.Mkdir(targetData, 0o700); err != nil {
		t.Fatal(err)
	}
	var environ []string = []string{
		"AUTOHOSTER_DB_HOST=" + target.settings.Host,
		"AUTOHOSTER_DB_PORT=" + strconv.FormatUint(uint64(target.settings.Port), 10),
		"AUTOHOSTER_DB_NAME=" + target.settings.Name,
		"AUTOHOSTER_DB_USER=" + target.settings.User,
		"AUTOHOSTER_DB_MIGRATE_USER=" + target.settings.MigrateUser,
		"AUTOHOSTER_DB_MIGRATE_PASSWORD=" + string(target.settings.MigratePassword.Reveal()),
		"AUTOHOSTER_DB_TLS=skip-verify",
		"AUTOHOSTER_DATA_ROOT=" + targetData,
		masterKeySetting,
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, []string{"--env-file", "", "restore", "--identity", keyFile, result.Path}, &stdout, &stderr, environ)
	if code != 0 || !strings.Contains(stderr.String(), "restore complete") {
		t.Fatalf("restore: code %d, stderr %q", code, stderr.String())
	}

	// Same tables, rows, counters and files.
	var databaseAfter map[string]tableState = databaseState(t, target.root, target.settings.Name)
	if len(databaseAfter) != len(databaseBefore) {
		t.Errorf("%d tables before, %d after", len(databaseBefore), len(databaseAfter))
	}
	for table, before := range databaseBefore {
		var after tableState = databaseAfter[table]
		if after.create != before.create {
			t.Errorf("table %s: definition differs:\n%s\n---\n%s", table, before.create, after.create)
		}
		if after.checksum != before.checksum || after.rows != before.rows {
			t.Errorf("table %s: %d rows (checksum %d) before, %d rows (checksum %d) after", table, before.rows, before.checksum, after.rows, after.checksum)
		}
	}
	var dataAfter map[string]ownedFile = ownedSnapshot(t, targetData)
	if len(dataAfter) != len(dataBefore) {
		t.Errorf("%d data entries before, %d after", len(dataBefore), len(dataAfter))
	}
	for name, before := range dataBefore {
		var after ownedFile = dataAfter[name]
		if after != before {
			t.Errorf("data %s: %+v → %+v", name, before, after)
		}
	}

	// The runtime account works on the restored database: grants and
	// schema version are in place, and the data is there.
	var runtime *sql.DB = target.open(t, db.AccountRuntime)
	if err = db.CheckSchemaVersion(ctx, runtime); err != nil {
		t.Errorf("schema version: %v", err)
	}
	var username string
	if err = runtime.QueryRowContext(ctx, "SELECT u.username FROM admins a JOIN users u ON u.id = a.user_id").Scan(&username); err != nil || username != "alice" {
		t.Errorf("admin after restore: %q (%v)", username, err)
	}
	var line string
	if err = runtime.QueryRowContext(ctx, "SELECT line FROM container_logs ORDER BY id LIMIT 1").Scan(&line); err != nil || line != awkward[0] {
		t.Errorf("log line after restore: %q (%v)", line, err)
	}

	// A restore never goes over existing data.
	_, err = backup.Restore(ctx, backup.RestoreOptions{
		Path: result.Path, Identities: []age.Identity{identity}, DB: target.open(t, db.AccountMigrate), DataRoot: t.TempDir(), KeepOwners: true, MACKey: macKey,
	})
	if !errors.Is(err, backup.ErrDatabaseNotEmpty) {
		t.Errorf("restore into a database with tables: %v", err)
	}

	// A changed file is refused before anything is restored.
	var damaged string = filepath.Join(result.Path, backup.DataFile)
	var content []byte
	content, _ = os.ReadFile(damaged) // #nosec G304 -- the test's backup
	content[len(content)-1] ^= 0xff
	if err = os.WriteFile(damaged, content, 0o600); err != nil { // #nosec G703 -- the test's own backup
		t.Fatal(err)
	}
	if _, err = backup.Check(result.Path, []age.Identity{identity}, macKey); !errors.Is(err, backup.ErrChecksum) {
		t.Errorf("damaged backup: %v", err)
	}

	// A forged backup: someone with the public key (it isn't secret) writes
	// their own data and a manifest that matches it, but can't sign it.
	var forgedDir string = t.TempDir()
	var forged backup.Result
	forged, err = backup.Run(ctx, backup.Options{
		DB: env.runtime, DataRoot: dataRoot, Dir: forgedDir, Recipient: identity.Recipient().String(), MACKey: otherMAC, Keep: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var emptyDatabase testDatabase = newTestDatabase(t)
	_, err = backup.Restore(ctx, backup.RestoreOptions{
		Path: forged.Path, Identities: []age.Identity{identity}, DB: emptyDatabase.open(t, db.AccountMigrate),
		DataRoot: newPrivateFolder(t), KeepOwners: true, MACKey: macKey,
	})
	if !errors.Is(err, backup.ErrNotAuthentic) {
		t.Errorf("restore of a forged backup: %v", err)
	}
}
