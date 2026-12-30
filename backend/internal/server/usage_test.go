package server

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// TestAdminUsageHasOnlyAllowedFields: what an admin's usage table can
// show of another account's site is fixed by its types (PLANNING.md §5):
// id, name, port, status and usage numbers. A new field must be added here
// on purpose.
func TestAdminUsageHasOnlyAllowedFields(t *testing.T) {
	var allowed []string = []string{
		"ID", "Name", "HostPort", "Status", "StoppedByAdmin", "RestartCount", "DataSizeBytes", "StartedAt",
		"CpuPercent", "CpuLimitPercent", "MemBytes", "MemLimit", "NetRxGbps", "NetTxGbps", "MetricsAt",
		"CPUPercent", "CPULimitPercent",
	}
	var rowAllowed []string = []string{
		"ID", "UserID", "Name", "Port", "Status", "StoppedByAdmin", "CPU", "Memory", "Net", "DataSize",
		"Uptime", "Restarts", "Warnings", "Controls", "Message", "Problem",
	}
	var check = func(value any, names []string) {
		var kind reflect.Type = reflect.TypeOf(value)
		for index := range kind.NumField() {
			var name string = kind.Field(index).Name
			if !slices.Contains(names, name) {
				t.Errorf("%s has field %s, which admins must not see (or add it to the list on purpose)", kind.Name(), name)
			}
		}
	}
	check(store.ListSiteUsageForOwnerRow{}, allowed)
	check(store.GetSiteUsageForOwnerRow{}, allowed)
	check(accounts.SiteUsage{}, allowed)
	check(components.SiteUsageRow{}, rowAllowed)
	check(store.LockSiteForAdminControlRow{}, []string{"ID", "Name", "Username"})
	// The Archived sites page: name, former owner, type and date only.
	var archived []string = []string{"ID", "Name", "ArchivedOwner", "FormerOwner", "SiteType", "Type", "ArchivedAt"}
	check(store.ListArchivedSitesRow{}, archived)
	check(store.LockArchivedSiteRow{}, archived)
	check(accounts.ArchivedSite{}, archived)
	check(components.ArchivedSiteRow{}, archived)
}

func pointer[T any](value T) *T {
	return &value
}

func TestUsageNumbersAndWarnings(t *testing.T) {
	var now time.Time = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var columns usageColumns = usageColumns{
		status: "up", cpu: pointer(3.25), cpuLimit: pointer(100.0), memBytes: pointer(uint64(40 << 20)),
		memLimit: pointer(uint64(512 << 20)), rxGbps: pointer(0.0012), txGbps: pointer(12.34), healthMS: pointer(uint32(12)),
		metricsAt: pointer(now.Add(-10 * time.Second)), startedAt: pointer(now.Add(-26 * time.Hour)),
		dataBytes: pointer(uint64(1536)), restarts: 1,
	}
	var numbers components.UsageNumbers = columns.numbers(now)
	var want components.UsageNumbers = components.UsageNumbers{
		CPU: "3.2 %", CPUOf: "of 100 %", Memory: "40 MiB", MemoryOf: "of 512 MiB", NetRx: "0.001", NetTx: "12.3",
		Data: "1.5 KiB", Health: "12 ms", Uptime: "1 d 2 h", Restarts: "1", Fresh: true,
	}
	if numbers != want {
		t.Errorf("numbers = %+v\nwant      %+v", numbers, want)
	}
	if columns.warnings(now).Any() {
		t.Errorf("a healthy site has warnings: %+v", columns.warnings(now))
	}

	// Old numbers (the executor stopped) aren't shown; size and uptime are.
	var stale usageColumns = columns
	stale.metricsAt = pointer(now.Add(-3 * time.Minute))
	numbers = stale.numbers(now)
	if numbers.Fresh || numbers.CPU != "—" || numbers.Memory != "—" || numbers.NetRx != "—" || numbers.Data != "1.5 KiB" {
		t.Errorf("stale numbers shown: %+v", numbers)
	}
	var stopped usageColumns = columns
	stopped.status = "stopped"
	numbers = stopped.numbers(now)
	if numbers.Fresh || numbers.Uptime != "—" || numbers.CPU != "—" {
		t.Errorf("a stopped site shows usage: %+v", numbers)
	}

	var trouble usageColumns = columns
	trouble.status = "down"
	trouble.cpu = pointer(95.0)
	trouble.memBytes = pointer(uint64(480 << 20))
	trouble.restarts = 14
	var warnings components.UsageWarnings = trouble.warnings(now)
	if warnings.Status == "" || warnings.CPU == "" || warnings.Memory == "" || !strings.Contains(warnings.Restarts, "14") {
		t.Errorf("warnings = %+v", warnings)
	}
	if !strings.Contains(warnings.Text(), "CPU near its limit") {
		t.Errorf("warning text = %q", warnings.Text())
	}
	// No limit known: no CPU or memory warning.
	trouble.cpuLimit = nil
	trouble.memLimit = nil
	warnings = trouble.warnings(now)
	if warnings.CPU != "" || warnings.Memory != "" {
		t.Errorf("warned without a limit: %+v", warnings)
	}
}

func TestFormatUsage(t *testing.T) {
	var percents map[float64]string = map[float64]string{0: "0.0 %", 9.94: "9.9 %", 10: "10 %", 197.6: "198 %", -1: "0.0 %"}
	for value, want := range percents {
		if got := formatPercent(value); got != want {
			t.Errorf("formatPercent(%v) = %q, want %q", value, got, want)
		}
	}
	var rates map[float64]string = map[float64]string{0: "0.000", 0.0004: "0.000", 0.21: "0.210", 9.9999: "10.000", 12.34: "12.3"}
	for value, want := range rates {
		if got := formatGbps(value); got != want {
			t.Errorf("formatGbps(%v) = %q, want %q", value, got, want)
		}
	}
}

func TestSparkline(t *testing.T) {
	var since time.Time = time.Unix(6000, 0).UTC()
	var chart sparkChart = sparkChart{since: since, span: time.Hour, bucketSeconds: 60}
	var first int64 = since.Unix() / 60
	var points []sparkPoint = []sparkPoint{
		{bucket: first, value: 0}, {bucket: first + 1, value: 50}, {bucket: first + 2, value: 100},
		// gap: the site was stopped
		{bucket: first + 10, value: 25},
	}
	var line components.SparkLine = chart.line("spark-cpu", points, peak(100, points))
	if line.Class != "spark-cpu" || len(line.Points) != 2 {
		t.Fatalf("line = %+v, want two polylines", line)
	}
	if line.Points[0] != "0.83,31.00 2.50,16.00 4.17,1.00" {
		t.Errorf("first polyline = %q", line.Points[0])
	}
	// One point alone becomes a short flat line.
	if line.Points[1] != "17.00,23.50 18.00,23.50" {
		t.Errorf("single point = %q", line.Points[1])
	}
	// Values above the limit raise the scale; nothing leaves the box.
	if peak(100, []sparkPoint{{value: 250}}) != 250 || peak(0, nil) != 1 {
		t.Error("peak is wrong")
	}
	var over components.SparkLine = chart.line("x", []sparkPoint{{bucket: first - 5, value: 500}, {bucket: first - 4, value: -1}}, 100)
	if over.Points[0] != "0.00,1.00 0.00,31.00" {
		t.Errorf("clamped line = %q", over.Points[0])
	}
}
