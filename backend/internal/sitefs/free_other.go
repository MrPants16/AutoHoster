//go:build !linux && !darwin

package sitefs

// FreeBytes can't be measured on this system: -1 means unknown, and the
// free space check is skipped.
func (d *SiteDir) FreeBytes() (int64, error) {
	return -1, nil
}
