package backup

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
)

// File names inside one backup folder.
const (
	DatabaseFile string = "database.sql.gz.age"
	DataFile     string = "data.tar.gz.age"
	ManifestFile string = "manifest.json"
	// manifestFormat is the version of the manifest layout.
	manifestFormat int = 1
	// namePrefix starts every backup folder: autohoster-20261230T031700Z.
	namePrefix string = "autohoster-"
	nameTime   string = "20060102T150405Z"
	// stalePartialAge is when a half-written backup of a crashed run is
	// removed.
	stalePartialAge time.Duration = 24 * time.Hour
	// folderMode and fileMode keep the backups private to the backup user.
	folderMode fs.FileMode = 0o700
	fileMode   fs.FileMode = 0o600
)

// backupName matches complete backup folders (retention never touches
// anything else in the backup folder).
var backupName *regexp.Regexp = regexp.MustCompile(`^autohoster-\d{8}T\d{6}Z$`)

// partialName matches backups that are still being written (or whose run
// crashed).
var partialName *regexp.Regexp = regexp.MustCompile(`^\.autohoster-\d{8}T\d{6}Z\.partial$`)

// Errors of a restore.
var (
	ErrDatabaseNotEmpty error = errors.New("the database already has tables; restore only into an empty database")
	ErrChecksum         error = errors.New("a backup file doesn't match its checksum in manifest.json (damaged or changed)")
	// ErrNotAuthentic means manifest.json wasn't written with this master
	// key: another AUTOHOSTER_MASTER_KEY, or someone made or changed the
	// backup (anyone with the public key can encrypt to it).
	ErrNotAuthentic error = errors.New("manifest.json isn't signed with this AUTOHOSTER_MASTER_KEY (a different master key, or the backup was made or changed by someone else)")
)

// MACPurpose derives the manifest's MAC key from the master key
// (secrets.DeriveKey).
const MACPurpose string = "autohoster backup manifest v1"

// Options configures a backup.
type Options struct {
	// DB is the runtime account's connection.
	DB *sql.DB
	// DataRoot is AUTOHOSTER_DATA_ROOT.
	DataRoot string
	// Dir is AUTOHOSTER_BACKUP_DIR, usually a NAS share.
	Dir string
	// Recipient is the age public key (AUTOHOSTER_BACKUP_AGE_RECIPIENT).
	Recipient string
	// MACKey signs manifest.json (derived from the master key with
	// MACPurpose). age only keeps a backup secret; anyone with the public
	// key could write one. The MAC proves this server wrote it, and the
	// master key is kept offline with the backup key, never in a backup.
	MACKey []byte
	// Keep is how many backups are kept; older ones are removed.
	Keep   int
	Now    func() time.Time
	Logger *slog.Logger
}

// FileInfo is one encrypted file of a backup.
type FileInfo struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Manifest describes a backup. It is not encrypted and holds nothing
// private: times, sizes, checksums and counts.
type Manifest struct {
	Format        int                 `json:"format"`
	Created       time.Time           `json:"created"`
	SchemaVersion int64               `json:"schemaVersion"`
	Files         map[string]FileInfo `json:"files"`
	Data          DataStats           `json:"data"`
	// PostQuantum is whether the age key resists quantum computers
	// (age1pq1…), which matters for backups kept for years.
	PostQuantum bool `json:"postQuantum"`
	// MAC is HMAC-SHA256 over the rest of the manifest (with MAC empty).
	MAC string `json:"mac"`
}

// manifestMAC signs everything in the manifest but the MAC itself.
func manifestMAC(manifest Manifest, key []byte) (string, error) {
	if len(key) < 32 {
		return "", errors.New("the manifest key is missing")
	}
	manifest.MAC = ""
	var encoded []byte
	var err error
	encoded, err = json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	var mac = hmac.New(sha256.New, key)
	_, _ = mac.Write(encoded)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// parseRecipient reads an age public key: post-quantum (age1pq1…) or
// classic X25519 (age1…).
func parseRecipient(text string) (age.Recipient, bool, error) {
	var recipients []age.Recipient
	var err error
	recipients, err = age.ParseRecipients(strings.NewReader(text)) //nolint:staticcheck // classic keys stay accepted (Ubuntu 24.04 ships age 1.1.1); backups warn about them
	if err != nil {
		return nil, false, err
	}
	if len(recipients) != 1 {
		return nil, false, errors.New("give exactly one age public key")
	}
	var _, postQuantum = recipients[0].(*age.HybridRecipient)
	return recipients[0], postQuantum, nil
}

// Result is what a backup wrote and removed.
type Result struct {
	Path     string
	Manifest Manifest
	Removed  []string
}

// Run writes one backup folder: the database dump and the data folders,
// each gzip-compressed and encrypted to the recipient, plus manifest.json.
// It is written under a hidden name and renamed when complete, so a
// backup folder with the normal name is always whole. Then backups beyond
// Keep are removed, oldest first.
func Run(ctx context.Context, options Options) (Result, error) {
	var recipient age.Recipient
	var postQuantum bool
	var err error
	recipient, postQuantum, err = parseRecipient(options.Recipient)
	if err != nil {
		return Result{}, fmt.Errorf("age public key: %w", err)
	}
	if len(options.MACKey) < 32 {
		return Result{}, errors.New("the manifest key (from the master key) is missing")
	}
	var logger *slog.Logger = options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var now time.Time = time.Now().UTC()
	if options.Now != nil {
		now = options.Now().UTC()
	}
	var name string = namePrefix + now.Format(nameTime)
	var final string = filepath.Join(options.Dir, name)
	var partial string = filepath.Join(options.Dir, "."+name+".partial")
	_, err = os.Lstat(final)
	if err == nil {
		return Result{}, fmt.Errorf("%s already exists", final)
	}
	err = os.Mkdir(partial, folderMode)
	if err != nil {
		return Result{}, fmt.Errorf("create the backup folder: %w", err)
	}
	var done bool = false
	defer func() {
		if !done {
			_ = os.RemoveAll(partial)
		}
	}()

	var manifest Manifest = Manifest{Format: manifestFormat, Created: now, Files: map[string]FileInfo{}, PostQuantum: postQuantum}
	manifest.SchemaVersion, err = schemaVersion(ctx, options.DB)
	if err != nil {
		return Result{}, err
	}
	var info FileInfo
	info, err = writeEncrypted(filepath.Join(partial, DatabaseFile), recipient, func(w io.Writer) error {
		return DumpDatabase(ctx, options.DB, now, w)
	})
	if err != nil {
		return Result{}, fmt.Errorf("database: %w", err)
	}
	manifest.Files[DatabaseFile] = info
	info, err = writeEncrypted(filepath.Join(partial, DataFile), recipient, func(w io.Writer) error {
		var stats DataStats
		var writeErr error
		stats, writeErr = WriteData(ctx, options.DataRoot, w)
		manifest.Data = stats
		return writeErr
	})
	if err != nil {
		return Result{}, fmt.Errorf("data folders: %w", err)
	}
	manifest.Files[DataFile] = info
	manifest.MAC, err = manifestMAC(manifest, options.MACKey)
	if err != nil {
		return Result{}, err
	}
	var encoded []byte
	encoded, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Result{}, err
	}
	err = writeSynced(filepath.Join(partial, ManifestFile), append(encoded, '\n'))
	if err != nil {
		return Result{}, fmt.Errorf("manifest: %w", err)
	}
	err = syncDir(partial)
	if err != nil {
		return Result{}, err
	}
	err = os.Rename(partial, final)
	if err != nil {
		return Result{}, fmt.Errorf("finish the backup: %w", err)
	}
	done = true
	err = syncDir(options.Dir)
	if err != nil {
		return Result{}, err
	}
	var result Result = Result{Path: final, Manifest: manifest}
	result.Removed, err = prune(options.Dir, options.Keep, name, now)
	if err != nil {
		logger.Warn("remove old backups", slog.Any("error", err))
	}
	return result, nil
}

// schemaVersion reads the newest applied migration.
func schemaVersion(ctx context.Context, database *sql.DB) (int64, error) {
	var version sql.NullInt64
	var err error = database.QueryRowContext(ctx, "SELECT MAX(version_id) FROM goose_db_version WHERE is_applied").Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}
	return version.Int64, nil
}

// writeEncrypted creates a new private file and writes fill's output into
// it, gzip-compressed and age-encrypted. It returns the file's size and
// checksum.
func writeEncrypted(target string, recipient age.Recipient, fill func(io.Writer) error) (FileInfo, error) {
	var file *os.File
	var err error
	file, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode) // #nosec G304 -- a path inside the new backup folder
	if err != nil {
		return FileInfo{}, err
	}
	defer func() { _ = file.Close() }()
	var hash = sha256.New()
	var counter *countingWriter = &countingWriter{w: io.MultiWriter(file, hash)}
	var encrypted io.WriteCloser
	encrypted, err = age.Encrypt(counter, recipient)
	if err != nil {
		return FileInfo{}, err
	}
	var compressed *gzip.Writer = gzip.NewWriter(encrypted)
	err = fill(compressed)
	if err != nil {
		return FileInfo{}, err
	}
	err = compressed.Close()
	if err != nil {
		return FileInfo{}, err
	}
	err = encrypted.Close()
	if err != nil {
		return FileInfo{}, err
	}
	err = file.Sync()
	if err != nil {
		return FileInfo{}, err
	}
	err = file.Close()
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{Bytes: counter.count, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

// countingWriter counts bytes written.
type countingWriter struct {
	w     io.Writer
	count int64
}

func (c *countingWriter) Write(data []byte) (int, error) {
	var written int
	var err error
	written, err = c.w.Write(data)
	c.count += int64(written)
	return written, err
}

// writeSynced writes a new private file and flushes it to disk.
func writeSynced(target string, content []byte) error {
	var file *os.File
	var err error
	file, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode) // #nosec G304 -- a path inside the new backup folder
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	if err == nil {
		err = file.Sync()
	}
	var closeErr error = file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// syncDir flushes a folder's entries (a rename) to disk.
func syncDir(path string) error {
	var dir *os.File
	var err error
	dir, err = os.Open(path) // #nosec G304 -- the backup folder
	if err != nil {
		return err
	}
	err = dir.Sync()
	var closeErr error = dir.Close()
	if err != nil {
		return fmt.Errorf("flush %s: %w", path, err)
	}
	return closeErr
}

// prune removes complete backups beyond keep (never current) and
// half-written ones older than a day. It only touches folders whose names
// match AutoHoster's backups.
func prune(dir string, keep int, current string, now time.Time) ([]string, error) {
	var entries []fs.DirEntry
	var err error
	entries, err = os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var complete []string
	var removed []string
	var problems []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if backupName.MatchString(entry.Name()) {
			complete = append(complete, entry.Name())
			continue
		}
		if partialName.MatchString(entry.Name()) {
			var created time.Time
			created, err = time.Parse(nameTime, strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "."+namePrefix), ".partial"))
			if err == nil && now.Sub(created) > stalePartialAge {
				err = os.RemoveAll(filepath.Join(dir, entry.Name()))
				if err != nil {
					problems = append(problems, err)
				}
			}
		}
	}
	// The names sort by time; newest first.
	slices.Sort(complete)
	slices.Reverse(complete)
	if keep < 1 {
		keep = 1
	}
	for index, name := range complete {
		if index < keep || name == current {
			continue
		}
		err = os.RemoveAll(filepath.Join(dir, name))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		removed = append(removed, name)
	}
	return removed, errors.Join(problems...)
}

// RestoreOptions configures a restore.
type RestoreOptions struct {
	// Path is one backup folder.
	Path string
	// Identities are the age private keys (from the key file kept offline).
	Identities []age.Identity
	// DB is a connection to an empty database with the migrate account.
	DB *sql.DB
	// DataRoot is an empty, private data folder.
	DataRoot string
	// KeepOwners restores file owners (needs root).
	KeepOwners bool
	// MACKey checks manifest.json (see Options.MACKey).
	MACKey []byte
}

// RestoreResult is what a restore brought back.
type RestoreResult struct {
	Manifest   Manifest
	Statements int
	Data       DataStats
}

// ReadManifest reads a backup folder's manifest and checks that it was
// written with this MAC key (this master key).
func ReadManifest(backupPath string, macKey []byte) (Manifest, error) {
	var manifest Manifest
	var content []byte
	var err error
	content, err = os.ReadFile(filepath.Join(backupPath, ManifestFile)) // #nosec G304 -- the backup folder named by the admin
	if err != nil {
		return manifest, fmt.Errorf("read manifest.json: %w", err)
	}
	err = json.Unmarshal(content, &manifest)
	if err != nil {
		return manifest, fmt.Errorf("read manifest.json: %w", err)
	}
	if manifest.Format != manifestFormat {
		return manifest, fmt.Errorf("manifest.json has format %d; this version reads format %d", manifest.Format, manifestFormat)
	}
	var expected string
	expected, err = manifestMAC(manifest, macKey)
	if err != nil {
		return manifest, err
	}
	if !hmac.Equal([]byte(expected), []byte(manifest.MAC)) {
		return manifest, ErrNotAuthentic
	}
	for _, name := range []string{DatabaseFile, DataFile} {
		var _, ok = manifest.Files[name]
		if !ok {
			return manifest, fmt.Errorf("manifest.json doesn't list %s", name)
		}
	}
	return manifest, nil
}

// Verify checks both files against the manifest's sizes and checksums.
func Verify(backupPath string, manifest Manifest) error {
	for _, name := range []string{DatabaseFile, DataFile} {
		var expected FileInfo = manifest.Files[name]
		var file *os.File
		var err error
		file, err = os.Open(filepath.Join(backupPath, name)) // #nosec G304 -- a file of the backup folder
		if err != nil {
			return err
		}
		var hash = sha256.New()
		var size int64
		size, err = io.Copy(hash, file)
		_ = file.Close()
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		if size != expected.Bytes || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
			return fmt.Errorf("%s: %w", name, ErrChecksum)
		}
	}
	return nil
}

// Restore brings a backup back into an empty database and an empty data
// folder: it checks the files against the manifest, decrypts them with the
// private key and loads the dump, then the data folders. Grants for the
// runtime account are the caller's job (they need the account's name).
func Restore(ctx context.Context, options RestoreOptions) (RestoreResult, error) {
	var result RestoreResult
	var err error
	result.Manifest, err = ReadManifest(options.Path, options.MACKey)
	if err != nil {
		return result, err
	}
	err = Verify(options.Path, result.Manifest)
	if err != nil {
		return result, err
	}
	var tables int
	err = options.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()").Scan(&tables)
	if err != nil {
		return result, fmt.Errorf("check the database: %w", err)
	}
	if tables > 0 {
		return result, ErrDatabaseNotEmpty
	}
	var root *os.Root
	root, err = openDataRoot(options.DataRoot)
	if err != nil {
		return result, err
	}
	var entries []fs.DirEntry
	entries, err = fs.ReadDir(root.FS(), ".")
	_ = root.Close()
	if err != nil {
		return result, err
	}
	if len(entries) > 0 {
		return result, ErrDataRootNotEmpty
	}

	err = readEncrypted(filepath.Join(options.Path, DatabaseFile), options.Identities, func(r io.Reader) error {
		var loadErr error
		result.Statements, loadErr = LoadDump(ctx, options.DB, r)
		return loadErr
	})
	if err != nil {
		return result, fmt.Errorf("database: %w", err)
	}
	err = readEncrypted(filepath.Join(options.Path, DataFile), options.Identities, func(r io.Reader) error {
		var extractErr error
		result.Data, extractErr = ExtractData(r, options.DataRoot, options.KeepOwners)
		if extractErr != nil {
			return extractErr
		}
		// Anything after the archive's end means it was changed.
		var rest int64
		rest, extractErr = io.Copy(io.Discard, r)
		if extractErr == nil && rest > 2*tarBlock {
			return errors.New("unexpected bytes after the end of the archive")
		}
		return extractErr
	})
	if err != nil {
		return result, fmt.Errorf("data folders (the database is already restored; empty both before trying again): %w", err)
	}
	return result, nil
}

// tarBlock is the size of a tar block; an archive ends with two zero
// blocks plus padding.
const tarBlock int64 = 512

// readEncrypted decrypts and decompresses a backup file into read.
func readEncrypted(source string, identities []age.Identity, read func(io.Reader) error) error {
	var file *os.File
	var err error
	file, err = os.Open(source) // #nosec G304 -- a file of the backup folder
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var decrypted io.Reader
	decrypted, err = age.Decrypt(file, identities...)
	if err != nil {
		return fmt.Errorf("decrypt (is it the right key?): %w", err)
	}
	var decompressed *gzip.Reader
	decompressed, err = gzip.NewReader(decrypted)
	if err != nil {
		return err
	}
	err = read(decompressed)
	if err != nil {
		return err
	}
	// Read to the end, so age checks the last chunk's authentication. Only
	// after the manifest's MAC and checksums matched, and into Discard.
	_, err = io.Copy(io.Discard, decompressed) // #nosec G110 -- authenticated input, nothing is kept
	if err != nil {
		return err
	}
	return decompressed.Close()
}

// CheckResult is what Check found in a backup.
type CheckResult struct {
	Manifest   Manifest
	Statements int
	Data       DataStats
}

// Check reads a backup the way a restore would, without writing anything:
// the manifest's MAC, sizes and checksums against the manifest, then both files decrypted with
// the private key to the end (which also checks age's authentication of
// every chunk), the dump's statements counted up to its end marker and
// every name in the data archive checked.
func Check(backupPath string, identities []age.Identity, macKey []byte) (CheckResult, error) {
	var result CheckResult
	var err error
	result.Manifest, err = ReadManifest(backupPath, macKey)
	if err != nil {
		return result, err
	}
	err = Verify(backupPath, result.Manifest)
	if err != nil {
		return result, err
	}
	err = readEncrypted(filepath.Join(backupPath, DatabaseFile), identities, func(r io.Reader) error {
		var countErr error
		result.Statements, countErr = countStatements(r)
		return countErr
	})
	if err != nil {
		return result, fmt.Errorf("database: %w", err)
	}
	err = readEncrypted(filepath.Join(backupPath, DataFile), identities, func(r io.Reader) error {
		var archive *tar.Reader = tar.NewReader(r)
		var sites map[string]bool = map[string]bool{}
		for {
			var header *tar.Header
			var nextErr error
			header, nextErr = archive.Next()
			if errors.Is(nextErr, io.EOF) {
				break
			}
			if nextErr != nil {
				return nextErr
			}
			var name string
			name, nextErr = entryName(header.Name)
			if nextErr != nil {
				return nextErr
			}
			sites[strings.SplitN(name, "/", 2)[0]] = true
			if header.Typeflag == tar.TypeReg {
				result.Data.Files++
				result.Data.Bytes += header.Size
			}
		}
		result.Data.Sites = len(sites)
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("data folders: %w", err)
	}
	return result, nil
}

// countStatements reads a dump to its end marker without running it.
func countStatements(r io.Reader) (int, error) {
	var reader *bufio.Reader = bufio.NewReaderSize(r, 1<<16)
	var first string
	var err error
	first, err = reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, dumpHeader) {
		return 0, ErrNotADump
	}
	var count int = 0
	for {
		var line string
		line, err = reader.ReadString('\n')
		if strings.HasPrefix(line, "-- end of dump") {
			return count, nil
		}
		if strings.HasSuffix(strings.TrimRight(line, "\n"), ";") {
			count++
		}
		if errors.Is(err, io.EOF) {
			return count, errors.New("the dump is cut off (no end marker)")
		}
		if err != nil {
			return count, err
		}
	}
}
