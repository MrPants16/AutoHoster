// Package sitedata manages the persistent data folders of sites
// (PLANNING.md §3.1): AUTOHOSTER_DATA_ROOT/<siteId>/, on this server's own
// disk, mounted into the site's container at /data. Git pulls, rebuilds and
// uploads never touch it, nobody browses it in the UI, and AutoHoster only
// creates it and measures its size. Folders are named by site id, so they
// can't collide or be guessed from names.
package sitedata

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// FolderMode lets the site's container write its data folder: the
// container runs as its own user (uid 10001 for generated images, any uid
// for Custom Dockerfile, shifted again by user-namespace remapping), never
// as the AutoHoster user. That is safe only because the data root itself
// must be private (RootMode): nobody but AutoHoster and root can reach a
// site folder on the host, and each container sees only its own folder.
const FolderMode fs.FileMode = 0o777

// RootMode is the most the data root may allow: owner only.
const RootMode fs.FileMode = 0o700

var (
	// ErrNoDataRoot means AUTOHOSTER_DATA_ROOT doesn't exist.
	ErrNoDataRoot error = errors.New("the data folder (AUTOHOSTER_DATA_ROOT) doesn't exist")
	// ErrNotAFolder means a site's data path is a file or symlink.
	ErrNotAFolder error = errors.New("the site's data path is not a plain folder")
	// ErrRootNotPrivate means the data root can be reached by other users.
	ErrRootNotPrivate error = errors.New("the data folder (AUTOHOSTER_DATA_ROOT) must be mode 0700: other users could reach the sites' data")
	// ErrInvalidSite means the site id is 0.
	ErrInvalidSite error = errors.New("invalid site id")
)

// Store is AUTOHOSTER_DATA_ROOT.
type Store struct {
	path string
}

// New returns the store at an absolute path. It doesn't touch the disk.
func New(path string) (*Store, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("data root must be an absolute path, got %q", path)
	}
	return &Store{path: filepath.Clean(path)}, nil
}

// name is a site's data folder name.
func name(siteID uint64) (string, error) {
	if siteID == 0 {
		return "", ErrInvalidSite
	}
	return strconv.FormatUint(siteID, 10), nil
}

// Path is a site's data folder, for the container's bind mount.
func (s *Store) Path(siteID uint64) (string, error) {
	var folder string
	var err error
	folder, err = name(siteID)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.path, folder), nil
}

// open opens the data root and checks that it is private.
func (s *Store) open() (*os.Root, error) {
	var root *os.Root
	var err error
	root, err = os.OpenRoot(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoDataRoot
	}
	if err != nil {
		return nil, fmt.Errorf("open data root: %w", err)
	}
	var info fs.FileInfo
	info, err = root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("check data root: %w", err)
	}
	if info.Mode().Perm()&^RootMode != 0 {
		_ = root.Close()
		return nil, ErrRootNotPrivate
	}
	return root, nil
}

// CheckRoot reports whether the data root exists and is private.
func (s *Store) CheckRoot() error {
	var root *os.Root
	var err error
	root, err = s.open()
	if err != nil {
		return err
	}
	return root.Close()
}

// Ensure creates a site's data folder (FolderMode) if it doesn't exist and
// returns its path. An existing folder is kept as it is, apart from its
// mode; a file or symlink in its place is refused.
func (s *Store) Ensure(siteID uint64) (string, error) {
	var folder string
	var err error
	folder, err = name(siteID)
	if err != nil {
		return "", err
	}
	var root *os.Root
	root, err = s.open()
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	var info fs.FileInfo
	info, err = root.Lstat(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = root.Mkdir(folder, FolderMode)
		if err != nil {
			return "", fmt.Errorf("create data folder: %w", err)
		}
	case err != nil:
		return "", fmt.Errorf("check data folder: %w", err)
	case !info.IsDir():
		return "", ErrNotAFolder
	}
	// Mkdir applies the umask; set the mode exactly.
	err = root.Chmod(folder, FolderMode) // #nosec G302 -- the container's user must write; the root is 0700 (see FolderMode)
	if err != nil {
		return "", fmt.Errorf("set data folder mode: %w", err)
	}
	return filepath.Join(s.path, folder), nil
}

// Size adds up the sizes of the regular files in a site's data folder,
// without following symlinks. A missing folder has size 0.
func (s *Store) Size(ctx context.Context, siteID uint64) (uint64, error) {
	var folder string
	var err error
	folder, err = name(siteID)
	if err != nil {
		return 0, err
	}
	var root *os.Root
	root, err = s.open()
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	var info fs.FileInfo
	info, err = root.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("check data folder: %w", err)
	}
	if !info.IsDir() {
		return 0, ErrNotAFolder
	}
	var site *os.Root
	site, err = root.OpenRoot(folder)
	if err != nil {
		return 0, fmt.Errorf("open data folder: %w", err)
	}
	defer func() { _ = site.Close() }()
	var total uint64 = 0
	err = fs.WalkDir(site.FS(), ".", func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A folder the site made unreadable: count what can be read.
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		var fileInfo fs.FileInfo
		var infoErr error
		fileInfo, infoErr = entry.Info()
		if errors.Is(infoErr, fs.ErrNotExist) {
			// Deleted by the site while walking.
			return nil
		}
		if infoErr != nil {
			return infoErr
		}
		total += uint64(fileInfo.Size()) // #nosec G115 -- a regular file's size is never negative
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measure data folder: %w", err)
	}
	return total, nil
}
