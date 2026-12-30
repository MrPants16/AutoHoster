package sitefs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Upload modes (PLANNING.md §4.2.1).
const (
	// UploadMerge adds the uploaded files and overwrites files with the same
	// path; nothing else in the folder is touched.
	UploadMerge UploadMode = "merge"
	// UploadReplace makes the folder contain exactly the uploaded files.
	UploadReplace UploadMode = "replace"
)

// Names of AutoHoster's own folders inside a site folder. They start with
// ReservedPrefix, so they are hidden from the file map, refused as upload
// paths and left out of the docker build context.
const (
	stagingPrefix string = ReservedPrefix + "staging-"
	oldPrefix     string = ReservedPrefix + "old-"
)

var (
	// ErrConflict means a file would replace a folder or a folder a file.
	ErrConflict error = errors.New("a file and a folder have the same name")
	// ErrUploadFinished means Add, Commit or Abort was called after the
	// upload was committed or aborted.
	ErrUploadFinished error = errors.New("the upload is already finished")
	// ErrTooManyEntries means a folder holds more entries than allowed.
	ErrTooManyEntries error = errors.New("too many files and folders")
)

// renameEntry moves a file or folder inside a site folder. Tests replace it
// to make a move fail.
var renameEntry = func(root *os.Root, from string, to string) error {
	return root.Rename(from, to)
}

// UploadMode is how an upload is put into the site folder.
type UploadMode string

// ConflictError names the path that clashes (shown escaped in the UI).
type ConflictError struct {
	Path string
}

// Error describes the clash.
func (e *ConflictError) Error() string {
	return e.Path + ": " + ErrConflict.Error()
}

// Unwrap makes errors.Is(err, ErrConflict) work.
func (e *ConflictError) Unwrap() error {
	return ErrConflict
}

// Upload collects the files of one upload in a staging folder inside the
// site folder. Nothing in the site changes until Commit, so a failed,
// refused or canceled upload leaves the site exactly as it was, in both
// modes. Staging is on the same file system, so Commit only renames.
type Upload struct {
	dir      *SiteDir
	name     string
	staging  *os.Root
	files    map[string]int64
	finished bool
}

// UploadResult describes a committed upload.
type UploadResult struct {
	Files int
	Bytes int64
	// Stripped is the top folder that was left out ("" if none).
	Stripped string
}

// StartUpload creates the staging folder.
func (d *SiteDir) StartUpload() (*Upload, error) {
	var name string
	var err error
	name, err = tempName(".")
	if err != nil {
		return nil, err
	}
	name = stagingPrefix + strings.TrimPrefix(name, tempPrefix)
	err = d.root.Mkdir(name, DirMode)
	if err != nil {
		return nil, fmt.Errorf("create staging folder: %w", err)
	}
	var staging *os.Root
	staging, err = d.root.OpenRoot(name)
	if err != nil {
		_ = d.root.Remove(name)
		return nil, fmt.Errorf("open staging folder: %w", err)
	}
	return &Upload{dir: d, name: name, staging: staging, files: map[string]int64{}}, nil
}

// Add stores one file of the upload. The path must pass ValidatePath; a
// file bigger than maxBytes (> 0) is ErrTooLarge. Adding the same path
// twice keeps the second file.
func (u *Upload) Add(name string, content io.Reader, maxBytes int64) (int64, error) {
	if u.finished {
		return 0, ErrUploadFinished
	}
	var err error = ValidatePath(name)
	if err != nil {
		return 0, err
	}
	var written int64
	written, err = writeAtomic(u.staging, name, content, maxBytes)
	if errors.Is(err, ErrIsFolder) || isNotFolderError(err) {
		return 0, &ConflictError{Path: name}
	}
	if err != nil {
		return 0, err
	}
	u.files[name] = written
	return written, nil
}

// Files is the number of distinct files added so far.
func (u *Upload) Files() int {
	return len(u.files)
}

// Bytes is the size of the files added so far.
func (u *Upload) Bytes() int64 {
	var total int64
	for _, size := range u.files {
		total += size
	}
	return total
}

// Abort removes the staging folder. It is safe to call after Commit.
func (u *Upload) Abort() error {
	if u.finished {
		return nil
	}
	u.finished = true
	return u.cleanup()
}

// cleanup closes and removes the staging folder.
func (u *Upload) cleanup() error {
	_ = u.staging.Close()
	var err error = u.dir.root.RemoveAll(u.name)
	if err != nil {
		return fmt.Errorf("remove staging folder: %w", err)
	}
	return nil
}

// Commit puts the staged files into the site folder.
//
// With stripTopFolder, an upload that is a single folder ("mysite/…") has
// that folder left out, so its contents land in the site folder itself.
//
// Merge first checks every path for a file/folder clash (ConflictError),
// then moves the files in; files already there with the same path are
// replaced, each one atomically.
//
// Replace moves the folder's current contents aside, moves the staged
// contents in and only then removes the old contents. If a move fails, the
// moves done so far are undone, so the folder holds its old contents
// again.
func (u *Upload) Commit(mode UploadMode, stripTopFolder bool) (UploadResult, error) {
	if u.finished {
		return UploadResult{}, ErrUploadFinished
	}
	u.finished = true
	defer func() { _ = u.cleanup() }()
	var result UploadResult = UploadResult{Files: u.Files(), Bytes: u.Bytes()}
	var source string = "."
	if stripTopFolder {
		var top []fs.DirEntry
		var err error
		top, err = fs.ReadDir(u.staging.FS(), ".")
		if err != nil {
			return UploadResult{}, fmt.Errorf("read staging folder: %w", err)
		}
		if len(top) == 1 && top[0].IsDir() {
			source = top[0].Name()
			result.Stripped = source
		}
	}
	var err error
	switch mode {
	case UploadMerge:
		err = u.merge(source)
	case UploadReplace:
		err = u.replace(source)
	default:
		err = fmt.Errorf("unknown upload mode %q", mode)
	}
	if err != nil {
		return UploadResult{}, err
	}
	return result, nil
}

// stagedPath is a path inside the staging folder, relative to the site
// folder.
func (u *Upload) stagedPath(source string, name string) string {
	return path.Join(u.name, source, name)
}

// merge moves the staged files over the site's files.
func (u *Upload) merge(source string) error {
	var folders []string
	var files []string
	var err error = fs.WalkDir(u.staging.FS(), source, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == source {
			return nil
		}
		var relative string = strings.TrimPrefix(name, source+"/")
		if source == "." {
			relative = name
		}
		if entry.IsDir() {
			folders = append(folders, relative)
		} else {
			files = append(files, relative)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("read staging folder: %w", err)
	}
	// Check everything before moving anything.
	for _, folder := range folders {
		var info fs.FileInfo
		info, err = u.dir.root.Lstat(folder)
		if err == nil && !info.IsDir() {
			return &ConflictError{Path: folder}
		}
	}
	for _, file := range files {
		var info fs.FileInfo
		info, err = u.dir.root.Lstat(file)
		if err == nil && info.IsDir() {
			return &ConflictError{Path: file}
		}
	}
	// WalkDir lists a folder before its contents.
	for _, folder := range folders {
		err = u.dir.root.MkdirAll(folder, DirMode)
		if err != nil {
			return fmt.Errorf("create folder: %w", err)
		}
	}
	for _, file := range files {
		err = renameEntry(u.dir.root, u.stagedPath(source, file), file)
		if err != nil {
			return fmt.Errorf("store file: %w", err)
		}
	}
	return nil
}

// replace swaps the site's contents for the staged ones.
func (u *Upload) replace(source string) error {
	var current []string
	var err error
	current, err = visibleEntries(u.dir.root.FS(), ".")
	if err != nil {
		return err
	}
	var staged []string
	staged, err = visibleEntries(u.staging.FS(), source)
	if err != nil {
		return err
	}
	var old string = oldPrefix + strings.TrimPrefix(u.name, stagingPrefix)
	err = u.dir.root.Mkdir(old, DirMode)
	if err != nil {
		return fmt.Errorf("create folder for the old files: %w", err)
	}
	var movedOut []string
	var putBack = func() {
		for _, name := range movedOut {
			_ = renameEntry(u.dir.root, path.Join(old, name), name)
		}
		_ = u.dir.root.Remove(old)
	}
	for _, name := range current {
		err = renameEntry(u.dir.root, name, path.Join(old, name))
		if err != nil {
			putBack()
			return fmt.Errorf("move the old files aside: %w", err)
		}
		movedOut = append(movedOut, name)
	}
	var movedIn []string
	for _, name := range staged {
		err = renameEntry(u.dir.root, u.stagedPath(source, name), name)
		if err != nil {
			for _, back := range movedIn {
				_ = renameEntry(u.dir.root, back, u.stagedPath(source, back))
			}
			putBack()
			return fmt.Errorf("move the new files in: %w", err)
		}
		movedIn = append(movedIn, name)
	}
	// The new files are in place; the old ones can go.
	err = u.dir.root.RemoveAll(old)
	if err != nil {
		return fmt.Errorf("remove the old files: %w", err)
	}
	return nil
}

// visibleEntries lists a folder's entries without AutoHoster's own.
func visibleEntries(fileSystem fs.FS, folder string) ([]string, error) {
	var entries []fs.DirEntry
	var err error
	entries, err = fs.ReadDir(fileSystem, folder)
	if err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ReservedPrefix) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// isNotFolderError is the error of creating something below a file.
func isNotFolderError(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EEXIST)
}

// CleanLeftovers removes staging folders older than maxAge: what is left
// when the server stopped in the middle of an upload. Folders of the old
// contents (left only if the server stopped in the middle of a Replace) are
// kept, because they may hold the site's files.
func (d *SiteDir) CleanLeftovers(now time.Time, maxAge time.Duration) error {
	var entries []fs.DirEntry
	var err error
	entries, err = fs.ReadDir(d.root.FS(), ".")
	if err != nil {
		return fmt.Errorf("read site folder: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), stagingPrefix) {
			continue
		}
		var info fs.FileInfo
		info, err = entry.Info()
		if err != nil || now.Sub(info.ModTime()) < maxAge {
			continue
		}
		err = d.root.RemoveAll(entry.Name())
		if err != nil {
			return fmt.Errorf("remove old staging folder: %w", err)
		}
	}
	return nil
}

// FolderModTime is when the site folder's own entries last changed (a file
// or folder added, renamed or removed at the top level).
func (d *SiteDir) FolderModTime() (time.Time, error) {
	var info fs.FileInfo
	var err error
	info, err = d.root.Lstat(".")
	if err != nil {
		return time.Time{}, fmt.Errorf("check site folder: %w", err)
	}
	return info.ModTime(), nil
}
