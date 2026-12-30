package monitor

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

func TestDecideStatus(t *testing.T) {
	type testCase struct {
		name    string
		current store.SitesStatus
		seen    Observation
		want    store.SitesStatus
	}
	var running Observation = Observation{Exists: true, Running: true, Healthy: true}
	var unhealthy Observation = Observation{Exists: true, Running: true}
	var exited Observation = Observation{Exists: true}
	var restarting Observation = Observation{Exists: true, Restarting: true}
	var missing Observation = Observation{}
	var cases []testCase = []testCase{
		{"healthy is up", store.SitesStatusDown, running, store.SitesStatusUp},
		{"healthy after unknown", store.SitesStatusUnknown, running, store.SitesStatusUp},
		{"a stale deploying status is fixed", store.SitesStatusDeploying, running, store.SitesStatusUp},
		{"started outside AutoHoster", store.SitesStatusStopped, running, store.SitesStatusUp},
		{"no answer is down", store.SitesStatusUp, unhealthy, store.SitesStatusDown},
		{"crashed is down", store.SitesStatusUp, exited, store.SitesStatusDown},
		{"crash loop is down", store.SitesStatusUp, restarting, store.SitesStatusDown},
		{"crash loop of a stopped site", store.SitesStatusStopped, restarting, store.SitesStatusDown},
		{"stopped stays stopped", store.SitesStatusStopped, exited, store.SitesStatusStopped},
		{"stopped without container", store.SitesStatusStopped, missing, store.SitesStatusStopped},
		{"never deployed", store.SitesStatusUnknown, missing, store.SitesStatusUnknown},
		{"container gone", store.SitesStatusUp, missing, store.SitesStatusDown},
		{"exited, never seen", store.SitesStatusUnknown, exited, store.SitesStatusDown},
	}
	for _, c := range cases {
		var got store.SitesStatus = DecideStatus(c.current, c.seen)
		if got != c.want {
			t.Errorf("%s: DecideStatus(%s) = %s, want %s", c.name, c.current, got, c.want)
		}
	}
}

func TestRates(t *testing.T) {
	var start time.Time = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	var previous sample = sample{containerID: "a", at: start, cpuTotal: 1_000, systemCPU: 10_000, onlineCPUs: 4, rxBytes: 0, txBytes: 100}
	var current sample = sample{
		containerID: "a", at: start.Add(10 * time.Second), cpuTotal: 1_500, systemCPU: 12_000, onlineCPUs: 4,
		rxBytes: 1_250_000_000, txBytes: 100 + 125_000_000,
	}
	var usage Usage
	var ok bool
	usage, ok = rates(previous, current)
	if !ok {
		t.Fatal("rates refused two good readings")
	}
	// 500 of 2000 ns of all 4 cores = a whole core = 100 %.
	if math.Abs(usage.CPUPercent-100) > 1e-9 {
		t.Errorf("CPU = %v, want 100", usage.CPUPercent)
	}
	// 1.25 GB in 10 s = 1 Gbps; 125 MB in 10 s = 0.1 Gbps.
	if math.Abs(usage.RxGbps-1) > 1e-9 || math.Abs(usage.TxGbps-0.1) > 1e-9 {
		t.Errorf("net = %v / %v Gbps, want 1 / 0.1", usage.RxGbps, usage.TxGbps)
	}

	var restarted sample = current
	restarted.cpuTotal = 10
	var other sample = current
	other.containerID = "b"
	var same sample = previous
	var noCPUs sample = current
	noCPUs.onlineCPUs = 0
	for name, next := range map[string]sample{"first": current, "new container": other, "counters reset": restarted, "no time": same} {
		var from sample = previous
		if name == "first" {
			from = sample{}
		}
		if _, ok = rates(from, next); ok {
			t.Errorf("%s: rates should give nothing", name)
		}
	}
	usage, ok = rates(previous, noCPUs)
	if !ok || math.Abs(usage.CPUPercent-25) > 1e-9 {
		t.Errorf("unknown CPU count counts as one: %v %v", usage.CPUPercent, ok)
	}
}

func TestSplitTimestamp(t *testing.T) {
	var when time.Time
	var text string
	when, text = SplitTimestamp([]byte("2026-12-30T10:00:01.123456789Z GET / HTTP/1.1 200"))
	if when.IsZero() || when.Nanosecond() != 123456789 || text != "GET / HTTP/1.1 200" {
		t.Errorf("got %v %q", when, text)
	}
	when, text = SplitTimestamp([]byte("no timestamp here"))
	if !when.IsZero() || text != "no timestamp here" {
		t.Errorf("got %v %q", when, text)
	}
	when, text = SplitTimestamp([]byte("2026-12-30T10:00:01Z "))
	if when.IsZero() || text != "" {
		t.Errorf("empty line: %v %q", when, text)
	}
}

func TestCleanLine(t *testing.T) {
	var cases map[string]string = map[string]string{
		"plain":                         "plain",
		"\x1b[31mred\x1b[0m text\r":     "red text",
		"tab\there":                     "tab here",
		"bell\x07 and nul\x00":          "bell and nul",
		"bad \xff utf8":                 "bad \uFFFD utf8",
		"<script>alert(1)</script>":     "<script>alert(1)</script>", // escaped when shown
		"\x1b[?25lcursor\x1b[2K gone":   "cursor gone",
		"c1 control \u0085 removed too": "c1 control  removed too",
	}
	for in, want := range cases {
		if got := CleanLine(in); got != want {
			t.Errorf("CleanLine(%q) = %q, want %q", in, got, want)
		}
	}
	var long string = strings.Repeat("é", maxLogLineBytes) // 2 bytes each
	var cut string = CleanLine(long)
	if len(cut) > maxLogLineBytes+len("…") || !strings.HasSuffix(cut, "…") || !strings.HasPrefix(cut, "éé") {
		t.Errorf("long line cut to %d bytes", len(cut))
	}
	if !strings.HasSuffix(strings.TrimSuffix(cut, "…"), "é") {
		t.Error("a long line was cut inside a character")
	}
}

func TestLineSinkSplitsAndLimits(t *testing.T) {
	var now time.Time = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	var sink *lineSink = &lineSink{siteID: 7, now: func() time.Time { return now }}
	var out = sink.writer(store.ContainerLogsStreamStdout)
	var errOut = sink.writer(store.ContainerLogsStreamStderr)
	_, _ = out.Write([]byte("2026-12-30T09:59:58Z first\n2026-12-30T09:59:59Z sec"))
	_, _ = errOut.Write([]byte("2026-12-30T09:59:59.5Z oops\n"))
	_, _ = out.Write([]byte("ond\n2026-12-30T10:00:00Z partial"))
	sink.endLines()
	var lines []string
	for _, line := range sink.pending {
		lines = append(lines, string(line.Stream)+":"+line.Line)
	}
	var want string = "stdout:first|stderr:oops|stdout:second|stdout:partial"
	if strings.Join(lines, "|") != want {
		t.Errorf("lines = %q, want %q", strings.Join(lines, "|"), want)
	}
	if !sink.lastTime().Equal(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("last time = %v", sink.lastTime())
	}
	if sink.pending[0].SiteID != 7 || !sink.pending[0].LoggedAt.Equal(time.Date(2026, 12, 30, 9, 59, 58, 0, time.UTC)) {
		t.Errorf("first line = %+v", sink.pending[0])
	}

	// More than logLinesPerSecond in one second: the rest are counted and
	// reported once the next second starts.
	sink.pending = nil
	now = now.Add(time.Second)
	for range logLinesPerSecond + 50 {
		_, _ = out.Write([]byte("flood\n"))
	}
	if len(sink.pending) != logLinesPerSecond {
		t.Errorf("kept %d lines in one second, want %d", len(sink.pending), logLinesPerSecond)
	}
	now = now.Add(time.Second)
	sink.pending = nil
	_, _ = out.Write([]byte("after\n"))
	if len(sink.pending) != 2 || sink.pending[0].Stream != store.ContainerLogsStreamSystem ||
		!strings.HasPrefix(sink.pending[0].Line, "50 lines skipped") || sink.pending[1].Line != "after" {
		t.Errorf("after a flood: %+v", sink.pending)
	}

	// The tail (lines logged before the follower started) arrives at once
	// and isn't limited.
	sink.pending = nil
	sink.startedAt = now
	for range logTail {
		_, _ = out.Write([]byte("2026-12-30T09:00:00Z old\n"))
	}
	if len(sink.pending) != logTail {
		t.Errorf("kept %d tail lines, want %d", len(sink.pending), logTail)
	}

	// A line without an end is stored once it gets very long.
	sink.pending = nil
	now = now.Add(time.Second)
	_, _ = out.Write([]byte(strings.Repeat("x", maxLogLineBytes*4+1)))
	if len(sink.pending) != 1 || !strings.HasSuffix(sink.pending[0].Line, "…") {
		t.Errorf("endless line: %d lines", len(sink.pending))
	}
}
