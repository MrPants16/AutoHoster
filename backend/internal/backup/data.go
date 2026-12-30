package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// dataRootMode is the most the data root may allow (sitedata.RootMode).
const dataRootMode fs.FileMode = 0o700

var (
	// ErrDataRootNotPrivate means the data root can be reached by other users.
	ErrDataRootNotPrivate error = errors.New("the data folder must be mode 0700")
	// ErrDataRootNotEmpty means a restore would mix old and new data.
	ErrDataRootNotEmpty error = errors.New("the data folder is not empty; restore only into an empty one")
)

// DataStats counts what was written or restored.
type DataStats struct {
	Sites int   `json:"sites"`
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
	// Skipped are entries that can't be backed up: sockets, pipes, devices,
	// folders that aren't a site's, files that changed size while read.
	Skipped int `json:"skipped"`
}

// openDataRoot opens the data root and checks it is private.
func openDataRoot(dataRoot string) (*os.Root, error) {
	var root *os.Root
	var err error
	root, err = os.OpenRoot(dataRoot)
	if err != nil {
		return nil, fmt.Errorf("open the data folder: %w", err)
	}
	var info fs.FileInfo
	info, err = root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("check the data folder: %w", err)
	}
	if info.Mode().Perm()&^dataRootMode != 0 {
		_ = root.Close()
		return nil, ErrDataRootNotPrivate
	}
	return root, nil
}

// siteFolder reports whether a data root entry is a site's folder (named
// by the site id).
func siteFolder(name string) bool {
	var id uint64
	var err error
	id, err = strconv.ParseUint(name, 10, 64)
	return err == nil && id > 0 && strconv.FormatUint(id, 10) == name
}

// WriteData writes every site's data folder into a tar stream, with file
// modes, owners and times. Each site folder is read through its own
// os.Root: a symlink a site made is stored as a link and never followed,
// and nothing outside the site's own folder can be read through it, even
// if the site swaps folders for links while the backup runs.
func WriteData(ctx context.Context, dataRoot string, w io.Writer) (DataStats, error) {
	var stats DataStats
	var root *os.Root
	var err error
	root, err = openDataRoot(dataRoot)
	if err != nil {
		return stats, err
	}
	defer func() { _ = root.Close() }()
	var entries []fs.DirEntry
	entries, err = fs.ReadDir(root.FS(), ".")
	if err != nil {
		return stats, fmt.Errorf("list the data folder: %w", err)
	}
	var archive *tar.Writer = tar.NewWriter(w)
	for _, entry := range entries {
		if !siteFolder(entry.Name()) || !entry.IsDir() {
			stats.Skipped++
			continue
		}
		err = writeSite(ctx, root, entry.Name(), archive, &stats)
		if err != nil {
			return stats, fmt.Errorf("site %s: %w", entry.Name(), err)
		}
		stats.Sites++
	}
	return stats, archive.Close()
}

// writeSite adds one site folder to the archive.
func writeSite(ctx context.Context, dataRoot *os.Root, name string, archive *tar.Writer, stats *DataStats) error {
	var site *os.Root
	var err error
	site, err = dataRoot.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { _ = site.Close() }()
	return fs.WalkDir(site.FS(), ".", func(entryPath string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var info fs.FileInfo
		var err error
		info, err = site.Lstat(entryPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed by the site meanwhile
		}
		if err != nil {
			return err
		}
		var link string
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			link, err = site.Readlink(entryPath)
			if err != nil {
				return err
			}
		case info.IsDir(), info.Mode().IsRegular():
		default:
			stats.Skipped++
			return nil
		}
		var header *tar.Header
		header, err = tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		// Numeric owners only: the names on this machine mean nothing on
		// another one and would only tell who exists here.
		header.Uname, header.Gname = "", ""
		header.Name = path.Join(name, entryPath)
		if info.IsDir() {
			header.Name += "/"
		}
		header.Format = tar.FormatPAX
		if !info.Mode().IsRegular() {
			return archive.WriteHeader(header)
		}
		return writeFile(site, entryPath, header, archive, stats)
	})
}

// writeFile adds a regular file. It is opened without following a link,
// and exactly the size in the header is written: if the file shrank while
// it was read, the rest is filled with zeros and counted as skipped.
func writeFile(site *os.Root, entryPath string, header *tar.Header, archive *tar.Writer, stats *DataStats) error {
	var file *os.File
	var err error
	file, err = site.OpenFile(entryPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		stats.Skipped++
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var info fs.FileInfo
	info, err = file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		stats.Skipped++
		return nil
	}
	header.Size = info.Size()
	err = archive.WriteHeader(header)
	if err != nil {
		return err
	}
	var copied int64
	copied, err = io.CopyN(archive, file, header.Size)
	if errors.Is(err, io.EOF) {
		_, err = io.CopyN(archive, zeroReader{}, header.Size-copied)
		stats.Skipped++
	}
	if err != nil {
		return err
	}
	stats.Files++
	stats.Bytes += header.Size
	return nil
}

// zeroReader reads zeros.
type zeroReader struct{}

func (zeroReader) Read(buffer []byte) (int, error) {
	clear(buffer)
	return len(buffer), nil
}

// entryName checks a name from a backup archive: relative, clean, inside a
// site's folder. Anything else means the archive wasn't written by
// WriteData, and the restore stops.
func entryName(name string) (string, error) {
	var trimmed string = strings.TrimSuffix(name, "/")
	if trimmed == "" || path.IsAbs(trimmed) || path.Clean(trimmed) != trimmed || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("unsafe name %q in the backup", name)
	}
	var parts []string = strings.Split(trimmed, "/")
	if slices.Contains(parts, "..") || slices.Contains(parts, ".") || !siteFolder(parts[0]) {
		return "", fmt.Errorf("unsafe name %q in the backup", name)
	}
	return trimmed, nil
}

// pendingAttributes are applied to folders and links after everything is
// written, so a read-only folder can still be filled.
type pendingAttributes struct {
	name    string
	header  *tar.Header
	symlink bool
}

// ExtractData restores a tar stream written by WriteData into an empty,
// private data root. Every name is checked, existing files are never
// overwritten, and links are created last, so no file is ever written
// through a link from the backup. With keepOwners (the restore runs as
// root) files get their owners back; otherwise they belong to whoever
// runs the restore.
func ExtractData(r io.Reader, dataRoot string, keepOwners bool) (DataStats, error) {
	var stats DataStats
	var root *os.Root
	var err error
	root, err = openDataRoot(dataRoot)
	if err != nil {
		return stats, err
	}
	defer func() { _ = root.Close() }()
	var existing []fs.DirEntry
	existing, err = fs.ReadDir(root.FS(), ".")
	if err != nil {
		return stats, err
	}
	if len(existing) > 0 {
		return stats, ErrDataRootNotEmpty
	}
	var archive *tar.Reader = tar.NewReader(r)
	var pending []pendingAttributes
	var sites map[string]bool = map[string]bool{}
	for {
		var header *tar.Header
		header, err = archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("read the backup: %w", err)
		}
		var name string
		name, err = entryName(header.Name)
		if err != nil {
			return stats, err
		}
		sites[strings.SplitN(name, "/", 2)[0]] = true
		switch header.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o700)
			pending = append(pending, pendingAttributes{name: name, header: header})
		case tar.TypeReg:
			err = restoreFile(root, name, header, archive, keepOwners)
			stats.Files++
			stats.Bytes += header.Size
		case tar.TypeSymlink:
			pending = append(pending, pendingAttributes{name: name, header: header, symlink: true})
		default:
			stats.Skipped++
		}
		if err != nil {
			return stats, fmt.Errorf("restore %s: %w", name, err)
		}
	}
	stats.Sites = len(sites)
	// Links first (their folders are still writable), then folders from
	// the deepest up.
	for _, item := range pending {
		if !item.symlink {
			continue
		}
		err = root.MkdirAll(path.Dir(item.name), 0o700)
		if err == nil {
			err = root.Symlink(item.header.Linkname, item.name)
		}
		if err == nil && keepOwners {
			err = root.Lchown(item.name, item.header.Uid, item.header.Gid)
		}
		if err != nil {
			return stats, fmt.Errorf("restore link %s: %w", item.name, err)
		}
	}
	slices.SortFunc(pending, func(a pendingAttributes, b pendingAttributes) int {
		return strings.Count(b.name, "/") - strings.Count(a.name, "/")
	})
	for _, item := range pending {
		if item.symlink {
			continue
		}
		err = applyAttributes(root, item.name, item.header, keepOwners)
		if err != nil {
			return stats, fmt.Errorf("restore folder %s: %w", item.name, err)
		}
	}
	return stats, nil
}

// restoreFile writes one regular file and its attributes.
func restoreFile(root *os.Root, name string, header *tar.Header, content io.Reader, keepOwners bool) error {
	var err error = root.MkdirAll(path.Dir(name), 0o700)
	if err != nil {
		return err
	}
	var file *os.File
	file, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = io.CopyN(file, content, header.Size)
	var closeErr error = file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return applyAttributes(root, name, header, keepOwners)
}

// applyAttributes sets owner, mode and times of a file or folder.
func applyAttributes(root *os.Root, name string, header *tar.Header, keepOwners bool) error {
	var err error
	if keepOwners {
		err = root.Lchown(name, header.Uid, header.Gid)
		if err != nil {
			return err
		}
	}
	err = root.Chmod(name, fs.FileMode(header.Mode).Perm()|specialBits(header.Mode)) // #nosec G115 -- tar modes are small
	if err != nil {
		return err
	}
	var modified time.Time = header.ModTime
	return root.Chtimes(name, modified, modified)
}

// specialBits keeps setgid and sticky folder bits; setuid is dropped, a
// backup never needs to bring one back.
func specialBits(mode int64) fs.FileMode {
	var bits fs.FileMode = 0
	if mode&0o2000 != 0 {
		bits |= fs.ModeSetgid
	}
	if mode&0o1000 != 0 {
		bits |= fs.ModeSticky
	}
	return bits
}
