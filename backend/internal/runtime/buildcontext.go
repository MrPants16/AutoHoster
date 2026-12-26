// Package runtime runs sites (PLANNING.md §6.2). Phase 1 has the docker
// adapter only: build an image from the site folder, run it with the
// isolation settings of §9.6, health-check it, stop and restart it.
package runtime

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// Build context limits.
const (
	MaxContextBytes int64 = 4 << 30 // 4 GiB of file content
	MaxContextFiles int   = 200_000
)

// ErrContextTooLarge is returned when a site folder exceeds the limits.
var ErrContextTooLarge error = errors.New("the site folder is too large to build (limit 4 GiB, 200 000 files)")

// contextTime is the timestamp of generated entries.
var contextTime time.Time = time.Unix(0, 0).UTC()

// WriteContext writes the build context of a site as a tar stream: the
// site's files (under plan.SitePrefix) plus the generated files of the
// plan. It reads the folder only through sitefs (os.Root), so symlinks
// can't lead outside it, and leaves out:
//   - .git (history isn't needed and may hold credentials in its config),
//   - names with the reserved prefix (sitefs.ReservedPrefix),
//   - symlinks whose target is absolute or leaves the folder,
//   - devices, sockets and pipes.
//
// Owners are reset to root and modes to 0644/0755, so the files are
// readable by the image's non-root user and leak no host user ids.
func WriteContext(ctx context.Context, dir *sitefs.SiteDir, plan sitetypes.BuildPlan, out io.Writer, skipped io.Writer) error {
	var writer *tar.Writer = tar.NewWriter(out)
	var files int = 0
	var total int64 = 0
	var prefix string = strings.Trim(plan.SitePrefix, "/")
	var inContext = func(name string) string {
		if prefix == "" {
			return name
		}
		if name == "." {
			return prefix
		}
		return prefix + "/" + name
	}
	if prefix != "" {
		var err error = writer.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: prefix + "/", Mode: 0o755, ModTime: contextTime, Format: tar.FormatPAX})
		if err != nil {
			return err
		}
	}
	var source fs.FS = dir.FS()
	var err error = fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if name == "." {
			return nil
		}
		var base string = path.Base(name)
		if base == ".git" || strings.HasPrefix(base, sitefs.ReservedPrefix) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		files++
		if files > MaxContextFiles {
			return ErrContextTooLarge
		}
		var info fs.FileInfo
		var infoErr error
		info, infoErr = dir.Lstat(name)
		if infoErr != nil {
			return infoErr
		}
		var header *tar.Header = &tar.Header{Name: inContext(name), ModTime: info.ModTime().UTC(), Format: tar.FormatPAX}
		switch {
		case info.IsDir():
			header.Typeflag = tar.TypeDir
			header.Name += "/"
			header.Mode = 0o755
			return writer.WriteHeader(header)
		case info.Mode()&fs.ModeSymlink != 0:
			var target string
			target, infoErr = dir.Readlink(name)
			if infoErr != nil {
				return infoErr
			}
			if path.IsAbs(target) || strings.HasPrefix(path.Clean(path.Join(path.Dir(name), target)), "..") {
				note(skipped, "left out symlink %s → %s (points outside the folder)", name, target)
				return nil
			}
			header.Typeflag = tar.TypeSymlink
			header.Linkname = target
			header.Mode = 0o777
			return writer.WriteHeader(header)
		case info.Mode().IsRegular():
			total += info.Size()
			if total > MaxContextBytes {
				return ErrContextTooLarge
			}
			header.Typeflag = tar.TypeReg
			header.Size = info.Size()
			header.Mode = 0o644
			if info.Mode().Perm()&0o111 != 0 {
				header.Mode = 0o755
			}
			return copyFile(source, name, writer, header)
		default:
			note(skipped, "left out %s (not a regular file, folder or symlink)", name)
			return nil
		}
	})
	if err != nil {
		return fmt.Errorf("build context: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(plan.Extra)) {
		var content []byte = plan.Extra[name]
		err = writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(content)), Mode: 0o644, ModTime: contextTime, Format: tar.FormatPAX})
		if err != nil {
			return err
		}
		_, err = writer.Write(content)
		if err != nil {
			return err
		}
	}
	return writer.Close()
}

// copyFile writes one file's header and content. A file that changed size
// while being read fails the build instead of producing a broken archive.
func copyFile(source fs.FS, name string, writer *tar.Writer, header *tar.Header) error {
	var file fs.File
	var err error
	file, err = source.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	err = writer.WriteHeader(header)
	if err != nil {
		return err
	}
	var copied int64
	copied, err = io.CopyN(writer, file, header.Size)
	if err != nil || copied != header.Size {
		return fmt.Errorf("%s changed while it was read", name)
	}
	return nil
}

// note writes a line about a left-out file.
func note(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}
