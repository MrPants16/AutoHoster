// Package sitefs is the only way AutoHoster reaches the site folders in
// AUTOHOSTER_SITES_ROOT (PLANNING.md §3, §9.9):
//   - folder names are checked against ^[a-z0-9][a-z0-9-]{0,62}$, so they
//     can't hold "/" or "..";
//   - every operation first checks the mount marker, so nothing is written
//     into the empty mount point when the NAS share isn't mounted;
//   - files inside a site folder are reached through os.Root, which refuses
//     any path that leaves the folder, also through ".." or symlinks;
//   - a site folder that is itself a symlink is refused, so one site can't
//     be pointed at another site's folder.
package sitefs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// Marker is the file that must exist in the sites root. If it is missing,
// the NAS share is probably not mounted and the folder is the empty mount
// point.
const Marker string = ".autohoster-root"

// Folder modes (PLANNING.md §9.9): readable by the site's build, no
// execute bits on files.
const (
	DirMode  fs.FileMode = 0o755
	FileMode fs.FileMode = 0o644
)

var folderNamePattern *regexp.Regexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

var (
	// ErrNotMounted means the marker file is missing: no job may touch the
	// sites root.
	ErrNotMounted error = errors.New("the sites folder is not mounted (" + Marker + " is missing); is the NAS share mounted?")
	// ErrInvalidFolderName means the folder name breaks the naming rule.
	ErrInvalidFolderName error = errors.New("folder names are 1–63 characters: a–z, 0–9 and -, starting with a letter or digit")
	// ErrFolderExists means a folder (or file) with that name is already there.
	ErrFolderExists error = errors.New("a folder with this name already exists in the sites folder")
	// ErrNoFolder means the site's folder doesn't exist.
	ErrNoFolder error = errors.New("the site's folder doesn't exist")
	// ErrNotAFolder means the name is taken by a file, symlink or device.
	ErrNotAFolder error = errors.New("the site's folder is not a plain folder")
)

// Root is AUTOHOSTER_SITES_ROOT.
type Root struct {
	path string
}

// New returns the sites root at an absolute path. It doesn't touch the
// disk; CheckMounted does.
func New(path string) (*Root, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("sites root must be an absolute path, got %q", path)
	}
	return &Root{path: filepath.Clean(path)}, nil
}

// Path is the sites root's path.
func (r *Root) Path() string {
	return r.path
}

// ValidateFolderName checks a site folder name.
func ValidateFolderName(name string) error {
	if !folderNamePattern.MatchString(name) {
		return ErrInvalidFolderName
	}
	return nil
}

// CheckMounted reports whether the marker file is in the sites root (as a
// regular file, not a symlink). Every job runs it first.
func (r *Root) CheckMounted() error {
	var root *os.Root
	var err error
	root, err = os.OpenRoot(r.path)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotMounted, err)
	}
	defer func() { _ = root.Close() }()
	var info fs.FileInfo
	info, err = root.Lstat(Marker)
	if err != nil {
		return ErrNotMounted
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrNotMounted, Marker)
	}
	return nil
}

// SitePath returns the path of a site's folder, e.g. for a docker build
// context. The name is checked and the path proven to stay inside the
// sites root; the folder doesn't have to exist.
func (r *Root) SitePath(folder string) (string, error) {
	var err error = ValidateFolderName(folder)
	if err != nil {
		return "", err
	}
	var path string = filepath.Join(r.path, folder)
	var relative string
	relative, err = filepath.Rel(r.path, path)
	if err != nil || relative != folder {
		return "", ErrInvalidFolderName
	}
	return path, nil
}

// openRoot checks the mount and opens the sites root.
func (r *Root) openRoot() (*os.Root, error) {
	var err error = r.CheckMounted()
	if err != nil {
		return nil, err
	}
	var root *os.Root
	root, err = os.OpenRoot(r.path)
	if err != nil {
		return nil, fmt.Errorf("open sites root: %w", err)
	}
	return root, nil
}

// FolderExists reports whether something with this name is in the sites
// root (a folder, or anything else that blocks the name).
func (r *Root) FolderExists(folder string) (bool, error) {
	var err error = ValidateFolderName(folder)
	if err != nil {
		return false, err
	}
	var root *os.Root
	root, err = r.openRoot()
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check folder: %w", err)
	}
	return true, nil
}

// CreateSite makes a new, empty site folder. It refuses a name that is
// already taken: an old folder is never reused by accident.
func (r *Root) CreateSite(folder string) error {
	var err error = ValidateFolderName(folder)
	if err != nil {
		return err
	}
	var root *os.Root
	root, err = r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	err = root.Mkdir(folder, DirMode)
	if errors.Is(err, fs.ErrExist) {
		return ErrFolderExists
	}
	if err != nil {
		return fmt.Errorf("create site folder: %w", err)
	}
	return nil
}

// RemoveEmptySite takes away a site folder that CreateSite just made, when
// creating the site failed afterwards. It only removes an empty folder:
// anything with files in it stays.
func (r *Root) RemoveEmptySite(folder string) error {
	var err error = ValidateFolderName(folder)
	if err != nil {
		return err
	}
	var root *os.Root
	root, err = r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var entries []fs.DirEntry
	entries, err = fs.ReadDir(root.FS(), folder)
	if err != nil {
		return fmt.Errorf("read site folder: %w", err)
	}
	if len(entries) > 0 {
		return errors.New("the site folder is not empty")
	}
	err = root.Remove(folder)
	if err != nil {
		return fmt.Errorf("remove site folder: %w", err)
	}
	return nil
}

// OpenSite opens a site's folder for file access. The folder must be a
// plain folder, not a symlink.
func (r *Root) OpenSite(folder string) (*SiteDir, error) {
	var err error = ValidateFolderName(folder)
	if err != nil {
		return nil, err
	}
	var root *os.Root
	root, err = r.openRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var info fs.FileInfo
	info, err = root.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoFolder
	}
	if err != nil {
		return nil, fmt.Errorf("check site folder: %w", err)
	}
	if !info.IsDir() {
		return nil, ErrNotAFolder
	}
	var site *os.Root
	site, err = root.OpenRoot(folder)
	if err != nil {
		return nil, fmt.Errorf("open site folder: %w", err)
	}
	// The folder could have been swapped for a symlink between the check
	// and the open; compare what was opened with what was checked.
	var opened fs.FileInfo
	opened, err = site.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = site.Close()
		return nil, ErrNotAFolder
	}
	return &SiteDir{root: site, folder: folder}, nil
}
