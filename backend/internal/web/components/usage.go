package components

import (
	"strconv"
	"strings"
)

// UsageNumbers is the newest usage of one site, formatted ("—" when there
// is none: the site isn't running or hasn't been checked lately).
type UsageNumbers struct {
	CPU      string // "3.2 %"
	CPUOf    string // "of 100 %": the container's limit
	Memory   string // "40 MiB"
	MemoryOf string // "of 512 MiB"
	NetRx    string // Gbps, "0.001"
	NetTx    string
	Data     string
	Health   string // "12 ms"
	Uptime   string
	Restarts string
	Fresh    bool
}

// SparkLine is one line of a sparkline: CSS class and polyline point
// lists (a gap where the site wasn't running starts a new polyline).
type SparkLine struct {
	Class  string
	Points []string
}

// Sparkline is a tiny server-rendered chart (PLANNING.md §1: no JS chart
// library). Its box is 0–100 wide and 0–SparkHeight high.
type Sparkline struct {
	Label string
	Lines []SparkLine
}

// SparkHeight is the height of a sparkline's coordinate box.
const SparkHeight int = 32

// UsageRange is one choice of the usage tiles' time range.
type UsageRange struct {
	Key   string
	Label string
}

// UsageRanges are the time ranges of the usage tiles (ROUTES.md §3).
var UsageRanges []UsageRange = []UsageRange{{Key: "1h", Label: "1 h"}, {Key: "24h", Label: "24 h"}, {Key: "7d", Label: "7 d"}}

// UsageView is the usage tiles of a site's page.
type UsageView struct {
	SiteID     uint64
	Range      string
	RangeLabel string
	Numbers    UsageNumbers
	CPU        Sparkline
	Memory     Sparkline
	Network    Sparkline
}

// usagePath is the usage fragment for a range.
func usagePath(siteID uint64, rangeKey string) string {
	return sitePathTo(siteID, "metrics") + "?range=" + rangeKey
}

// logStreamPath is the live container log stream.
func logStreamPath(siteID uint64) string {
	return sitePathTo(siteID, "logs/stream") + "?tail=100"
}

// pressed is aria-pressed's value.
func pressed(on bool) string {
	if on {
		return "true"
	}
	return "false"
}

// sparkViewBox is a sparkline's coordinate box.
func sparkViewBox() string {
	return "0 0 100 " + strconv.Itoa(SparkHeight)
}

// UsageWarnings are the reasons a usage row is marked ⚠, by column.
type UsageWarnings struct {
	Status   string
	CPU      string
	Memory   string
	Restarts string
	Data     string
}

// Any reports whether a row has a warning.
func (w UsageWarnings) Any() bool {
	return w.Status != "" || w.CPU != "" || w.Memory != "" || w.Restarts != "" || w.Data != ""
}

// Text lists the warnings in one sentence.
func (w UsageWarnings) Text() string {
	var parts []string
	for _, part := range []string{w.Status, w.CPU, w.Memory, w.Restarts} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "; ")
}

// AdminSitePath is an admin's Start / Stop / Restart route for a site.
func AdminSitePath(userID uint64, siteID uint64, action string) string {
	return "/admin/accounts/" + strconv.FormatUint(userID, 10) + "/sites/" + strconv.FormatUint(siteID, 10) + "/" + action
}

// adminRowsPath is the polled usage rows of a profile.
func adminRowsPath(userID uint64) string {
	return "/admin/accounts/" + strconv.FormatUint(userID, 10) + "/sites/rows"
}

// usageRowID is the HTML id of a usage row.
func usageRowID(siteID uint64) string {
	return "usageRow" + strconv.FormatUint(siteID, 10)
}
