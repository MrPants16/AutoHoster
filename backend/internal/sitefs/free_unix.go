//go:build linux || darwin

package sitefs

import (
	"fmt"
	"os"
	"syscall"
)

// FreeBytes is the space left for AutoHoster on the site folder's file
// system (the NAS share), or -1 if the system can't tell.
func (d *SiteDir) FreeBytes() (int64, error) {
	var folder *os.File
	var err error
	folder, err = d.root.Open(".")
	if err != nil {
		return 0, fmt.Errorf("open site folder: %w", err)
	}
	defer func() { _ = folder.Close() }()
	var stats syscall.Statfs_t
	err = syscall.Fstatfs(int(folder.Fd()), &stats) // #nosec G115 -- a file descriptor fits in int
	if err != nil {
		return 0, fmt.Errorf("check free space: %w", err)
	}
	var free uint64 = stats.Bavail * uint64(stats.Bsize) // #nosec G115 -- block counts and sizes are positive
	if free > uint64(1<<62) {
		return 1 << 62, nil
	}
	return int64(free), nil // #nosec G115 -- capped above
}
