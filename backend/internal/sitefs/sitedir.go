package sitefs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Path rules for files inside a site folder (PLANNING.md §9.9).
const (
	MaxPathBytes    int    = 1024
	MaxSegmentBytes int    = 255
	MaxDepth        int    = 16
	ReservedPrefix  string = ".autohoster-"
	tempPrefix      string = ReservedPrefix + "tmp-"
)

var (
	// ErrInvalidPath means a path breaks the rules (see ValidatePath).
	ErrInvalidPath error = errors.New("invalid path")
	// ErrNotFound means nothing exists at the path.
	ErrNotFound error = errors.New("no such file or folder")
	// ErrTooLarge means a file is bigger than allowed.
	ErrTooLarge error = errors.New("file is too large")
	// ErrIsFolder means a file would replace a folder.
	ErrIsFolder error = errors.New("a folder with this name exists")
)

// PathError explains why a path was refused.
type PathError struct {
	Path   string
	Reason string
}

// Error names the reason (the path may be hostile, so it is not repeated).
func (e *PathError) Error() string {
	return "invalid path: " + e.Reason
}

// Unwrap makes errors.Is(err, ErrInvalidPath) work.
func (e *PathError) Unwrap() error {
	return ErrInvalidPath
}

// ValidatePath checks a path inside a site folder, as given by a browser
// or a job: relative, "/"-separated, no "." or ".." segments, no "\", NUL
// or control characters, segments of letters, digits, space and ". _ - ( )
// +" up to 255 bytes, at most 1 024 bytes and 16 levels, and no segment
// starting with ".autohoster-" (reserved). os.Root is the second line of
// defense.
func ValidatePath(name string) error {
	var fail = func(reason string) error { return &PathError{Path: name, Reason: reason} }
	if name == "" {
		return fail("empty")
	}
	if len(name) > MaxPathBytes {
		return fail(fmt.Sprintf("longer than %d bytes", MaxPathBytes))
	}
	if !utf8.ValidString(name) {
		return fail("not valid UTF-8")
	}
	if strings.HasPrefix(name, "/") {
		return fail("must be relative")
	}
	var segments []string = strings.Split(name, "/")
	if len(segments) > MaxDepth {
		return fail(fmt.Sprintf("more than %d levels deep", MaxDepth))
	}
	for _, segment := range segments {
		switch {
		case segment == "":
			return fail("empty segment")
		case segment == "." || segment == "..":
			return fail(`"." and ".." are not allowed`)
		case len(segment) > MaxSegmentBytes:
			return fail(fmt.Sprintf("a name is longer than %d bytes", MaxSegmentBytes))
		case strings.HasPrefix(segment, ReservedPrefix):
			return fail("names starting with " + ReservedPrefix + " are reserved")
		}
		for _, char := range segment {
			if !allowedNameChar(char) {
				return fail(fmt.Sprintf("character %q is not allowed", char))
			}
		}
	}
	return nil
}

// allowedNameChar is a character allowed in a file or folder name.
func allowedNameChar(char rune) bool {
	if unicode.IsLetter(char) || unicode.IsDigit(char) {
		return true
	}
	return strings.ContainsRune(" ._-()+", char)
}

// SiteDir is one open site folder. All access goes through os.Root.
type SiteDir struct {
	root   *os.Root
	folder string
}

// Close releases the folder.
func (d *SiteDir) Close() error {
	return d.root.Close()
}

// Folder is the site folder's name.
func (d *SiteDir) Folder() string {
	return d.folder
}

// FS is a read-only view of the folder (for building the docker build
// context). Symlinks that leave the folder can't be followed.
func (d *SiteDir) FS() fs.FS {
	return d.root.FS()
}

// ReadSmallFile reads a regular file of at most maxBytes (for showing a
// custom Dockerfile). Symlinks and other special files are refused.
func (d *SiteDir) ReadSmallFile(name string, maxBytes int64) ([]byte, error) {
	var err error = ValidatePath(name)
	if err != nil {
		return nil, err
	}
	var info fs.FileInfo
	info, err = d.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("check file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	if info.Size() > maxBytes {
		return nil, ErrTooLarge
	}
	var file *os.File
	file, err = d.root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open file: %w", err)
	}
	defer func() { _ = file.Close() }()
	var content []byte
	content, err = io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if int64(len(content)) > maxBytes {
		return nil, ErrTooLarge
	}
	return content, nil
}

// Lstat describes a path in the folder without following a final symlink.
func (d *SiteDir) Lstat(name string) (fs.FileInfo, error) {
	return d.root.Lstat(name)
}

// Readlink returns a symlink's target as stored (not resolved).
func (d *SiteDir) Readlink(name string) (string, error) {
	return d.root.Readlink(name)
}

// Entry is one file or folder in a site folder.
type Entry struct {
	// Path is "/"-separated and relative to the site folder.
	Path    string
	IsDir   bool
	Size    int64
	ModTime time.Time
	// Special is set for symlinks, devices, sockets and pipes (shown, never
	// followed); Link for symlinks.
	Special bool
	Link    bool
}

// List walks the folder, without following symlinks, in path order. After
// maxEntries entries (0 = no limit) it stops and returns those entries with
// ErrTooManyEntries. AutoHoster's own temporary files are left out.
func (d *SiteDir) List(ctx context.Context, maxEntries int) ([]Entry, error) {
	var entries []Entry
	var walkErr error = fs.WalkDir(d.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.HasPrefix(path.Base(name), ReservedPrefix) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if maxEntries > 0 && len(entries) >= maxEntries {
			return fmt.Errorf("more than %d: %w", maxEntries, ErrTooManyEntries)
		}
		var info fs.FileInfo
		info, err = entry.Info()
		if err != nil {
			return err
		}
		var mode fs.FileMode = info.Mode()
		entries = append(entries, Entry{
			Path:    name,
			IsDir:   entry.IsDir(),
			Size:    sizeOf(info),
			ModTime: info.ModTime(),
			Special: !mode.IsRegular() && !mode.IsDir(),
			Link:    mode&fs.ModeSymlink != 0,
		})
		return nil
	})
	if errors.Is(walkErr, ErrTooManyEntries) {
		return entries, fmt.Errorf("list site folder: %w", walkErr)
	}
	if walkErr != nil {
		return nil, fmt.Errorf("list site folder: %w", walkErr)
	}
	return entries, nil
}

// sizeOf is the size of a regular file, 0 for anything else.
func sizeOf(info fs.FileInfo) int64 {
	if !info.Mode().IsRegular() {
		return 0
	}
	return info.Size()
}

// MkdirAll creates a folder and its parents.
func (d *SiteDir) MkdirAll(name string) error {
	var err error = ValidatePath(name)
	if err != nil {
		return err
	}
	err = d.root.MkdirAll(name, DirMode)
	if err != nil {
		return fmt.Errorf("create folder: %w", err)
	}
	return nil
}

// WriteFile stores a file atomically: the content goes to a temporary file
// in the same folder, is synced, then renamed over the target, so a failed
// or too large upload never leaves half a file. It returns the bytes
// written; more than maxBytes (> 0) is ErrTooLarge.
func (d *SiteDir) WriteFile(name string, content io.Reader, maxBytes int64) (int64, error) {
	var err error = ValidatePath(name)
	if err != nil {
		return 0, err
	}
	return writeAtomic(d.root, name, content, maxBytes)
}

// writeAtomic is WriteFile in any folder (the site folder or an upload's
// staging folder). name must already be validated.
func writeAtomic(root *os.Root, name string, content io.Reader, maxBytes int64) (int64, error) {
	var info fs.FileInfo
	var err error
	info, err = root.Lstat(name)
	if err == nil && info.IsDir() {
		return 0, ErrIsFolder
	}
	var parent string = path.Dir(name)
	if parent != "." {
		err = root.MkdirAll(parent, DirMode)
		if err != nil {
			return 0, fmt.Errorf("create folder: %w", err)
		}
	}
	var temp string
	temp, err = tempName(parent)
	if err != nil {
		return 0, err
	}
	var file *os.File
	file, err = root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, FileMode)
	if err != nil {
		return 0, fmt.Errorf("create file: %w", err)
	}
	var cleanup = func() {
		_ = file.Close()
		_ = root.Remove(temp)
	}
	var reader io.Reader = content
	if maxBytes > 0 {
		reader = io.LimitReader(content, maxBytes+1)
	}
	var written int64
	written, err = io.Copy(file, reader)
	if err != nil {
		cleanup()
		return 0, fmt.Errorf("write file: %w", err)
	}
	if maxBytes > 0 && written > maxBytes {
		cleanup()
		return 0, ErrTooLarge
	}
	err = file.Sync()
	if err != nil {
		cleanup()
		return 0, fmt.Errorf("sync file: %w", err)
	}
	err = file.Close()
	if err != nil {
		_ = root.Remove(temp)
		return 0, fmt.Errorf("close file: %w", err)
	}
	err = root.Rename(temp, name)
	if err != nil {
		_ = root.Remove(temp)
		return 0, fmt.Errorf("store file: %w", err)
	}
	return written, nil
}

// tempName is a fresh temporary file name in a folder.
func tempName(parent string) (string, error) {
	var random []byte = make([]byte, 12)
	var _, err = rand.Read(random)
	if err != nil {
		return "", fmt.Errorf("temporary name: %w", err)
	}
	return path.Join(parent, tempPrefix+hex.EncodeToString(random)), nil
}

// Remove deletes a file or a folder with everything in it and returns how
// many files (not folders) were removed. Symlinks are removed themselves,
// never followed. The site folder itself can't be removed this way.
func (d *SiteDir) Remove(name string) (int, error) {
	var err error = ValidatePath(name)
	if err != nil {
		return 0, err
	}
	var info fs.FileInfo
	info, err = d.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("check path: %w", err)
	}
	var files int = 1
	if info.IsDir() {
		files = 0
		err = fs.WalkDir(d.root.FS(), name, func(_ string, entry fs.DirEntry, walkErr error) error {
			if walkErr == nil && !entry.IsDir() {
				files++
			}
			return nil
		})
		if err != nil {
			return 0, fmt.Errorf("count files: %w", err)
		}
	}
	err = d.root.RemoveAll(name)
	if err != nil {
		return 0, fmt.Errorf("remove: %w", err)
	}
	return files, nil
}
