package components

import (
	"strconv"
	"strings"
)

// FilesView is the Files panel of a site without a repository
// (PLANNING.md §4.2.1). It lists names and times only: files are never
// opened.
type FilesView struct {
	SiteID uint64
	Rows   []FileRow
	// Files and Size cover the whole folder, not just this page.
	Files int
	Size  string
	Page  int
	Pages int
	// Changed is the "files changed since the last build" banner ("" = none).
	Changed string
	// Message reports the last upload or delete; Problem marks it as an error.
	Message string
	Problem bool
	// Rejected lists refused paths with the reason, at most a few dozen.
	Rejected []string
	// Truncated is set when the folder has too many entries to list.
	Truncated bool
	Limits    UploadLimitsView
}

// UploadLimitsView are the upload limits, for the hints and for app.js,
// which checks them before sending (the server checks them again).
type UploadLimitsView struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxFiles      int
	MaxFileText   string
	MaxTotalText  string
}

// FileRow is one file or folder in the file map.
type FileRow struct {
	// Path is relative to the site folder ("css/site.css").
	Path     string
	Name     string
	Depth    int
	IsDir    bool
	Link     bool
	Special  bool
	Modified string
	// Files is the number of files inside a folder (for the confirmation).
	Files int
}

// filesPath is the Files panel's address.
func filesPath(siteID uint64) string {
	return sitePathTo(siteID, "files")
}

// fileDeletePath is the delete route.
func fileDeletePath(siteID uint64) string {
	return sitePathTo(siteID, "files/delete")
}

// indents is one empty item per level, for the indentation spans.
func indents(depth int) []struct{} {
	return make([]struct{}, depth)
}

// fileDisplayName is the name shown in the file map.
func fileDisplayName(row FileRow) string {
	if row.IsDir {
		return row.Name + "/"
	}
	return row.Name
}

// fileConfirm is the delete confirmation.
func fileConfirm(row FileRow) string {
	if !row.IsDir {
		return "Delete " + row.Path + "?"
	}
	switch row.Files {
	case 0:
		return "Delete the empty folder " + row.Path + "/?"
	case 1:
		return "Delete folder " + row.Path + "/ and the 1 file in it?"
	default:
		return "Delete folder " + row.Path + "/ and its " + strconv.Itoa(row.Files) + " files?"
	}
}

// filesSummary is the line next to the panel's title.
func filesSummary(view FilesView) string {
	var parts []string = []string{plural(view.Files, "file", "files")}
	if view.Size != "" {
		parts = append(parts, view.Size)
	}
	return strings.Join(parts, " · ")
}

// plural is "1 file" / "3 files".
func plural(count int, one string, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return strconv.Itoa(count) + " " + many
}

// filesPageURL is the address of one page of the file map.
func filesPageURL(siteID uint64, page int) string {
	return pageURL(filesPath(siteID), page)
}
