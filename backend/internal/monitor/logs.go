package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
)

// Live container log (ROUTES.md §3): the executor follows a container's
// output only while its owner has the site page open (a row in
// log_watches, refreshed by `serve` while the stream runs) and writes the
// lines to container_logs. Lines are deleted a few minutes after nobody
// watches, and after an hour at the latest.
const (
	logPoll           time.Duration = 2 * time.Second
	logFlushEvery     time.Duration = 500 * time.Millisecond
	logCapEvery       time.Duration = 30 * time.Second
	logRetry          time.Duration = 3 * time.Second
	logCleanupEvery   time.Duration = time.Minute
	logTail           int           = 500  // lines from before the page was opened
	maxLogLineBytes   int           = 2000 // longer lines are cut
	maxLinesPerSite   int32         = 5000 // older lines of a watched site are deleted
	logLinesPerSecond int           = 100  // more are skipped (and counted)
	maxPendingLines   int           = 1000 // more than logTail
	// LogRetention is the longest a line is kept.
	LogRetention time.Duration = time.Hour
	// LogUnwatchedKeep is how long lines stay after the page was closed.
	LogUnwatchedKeep time.Duration = 5 * time.Minute
)

// LogSource is what the log follower needs from Docker (runtime.Docker).
type LogSource interface {
	State(ctx context.Context, siteID uint64) (dockerapi.ContainerState, error)
	Logs(ctx context.Context, siteID uint64, tail int, since time.Time, follow bool, stdout io.Writer, stderr io.Writer) error
}

// LogOptions configure a LogFollower.
type LogOptions struct {
	DB     *sql.DB
	Docker LogSource
	Logger *slog.Logger
	Now    func() time.Time
}

// LogFollower follows the containers whose live log is open.
type LogFollower struct {
	options LogOptions
	queries *store.Queries
	mutex   sync.Mutex
	active  map[uint64]context.CancelFunc
	group   sync.WaitGroup
}

// NewLogFollower returns a log follower.
func NewLogFollower(options LogOptions) (*LogFollower, error) {
	if options.DB == nil || options.Docker == nil || options.Logger == nil {
		return nil, errors.New("monitor: DB, Docker and Logger are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &LogFollower{options: options, queries: store.New(options.DB), active: map[uint64]context.CancelFunc{}}, nil
}

// Run starts and stops followers as pages open and close, until ctx ends.
func (f *LogFollower) Run(ctx context.Context) error {
	var ticker *time.Ticker = time.NewTicker(logPoll)
	defer ticker.Stop()
	var cleanedAt time.Time
	defer f.stopAll()
	for {
		var err error = f.Sync(ctx)
		if err != nil && ctx.Err() == nil {
			f.options.Logger.Warn("can't read the open live logs", "err", err)
		}
		if f.options.Now().Sub(cleanedAt) >= logCleanupEvery {
			err = f.Cleanup(ctx)
			if err != nil && ctx.Err() == nil {
				f.options.Logger.Warn("can't delete old container log lines", "err", err)
			}
			cleanedAt = f.options.Now()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Sync starts a follower for every site whose log is open and stops the
// others.
func (f *LogFollower) Sync(ctx context.Context) error {
	var watched []uint64
	var err error
	watched, err = f.queries.ListWatchedSites(ctx, f.options.Now().UTC())
	if err != nil {
		return err
	}
	var want map[uint64]bool = map[uint64]bool{}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for _, siteID := range watched {
		want[siteID] = true
		if f.active[siteID] != nil {
			continue
		}
		var followCtx context.Context
		var cancel context.CancelFunc
		followCtx, cancel = context.WithCancel(ctx)
		f.active[siteID] = cancel
		f.group.Go(func() { f.follow(followCtx, siteID) })
	}
	for siteID, cancel := range f.active {
		if !want[siteID] {
			cancel()
			delete(f.active, siteID)
		}
	}
	return nil
}

// Following reports the sites being followed (for tests).
func (f *LogFollower) Following() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return len(f.active)
}

// stopAll stops every follower and waits for them.
func (f *LogFollower) stopAll() {
	f.mutex.Lock()
	for siteID, cancel := range f.active {
		cancel()
		delete(f.active, siteID)
	}
	f.mutex.Unlock()
	f.group.Wait()
}

// Cleanup deletes old lines, the lines of sites nobody watches, and old
// watches.
func (f *LogFollower) Cleanup(ctx context.Context) error {
	var now time.Time = f.options.Now().UTC()
	for {
		var deleted int64
		var err error
		deleted, err = f.queries.DeleteOldContainerLogs(ctx, store.DeleteOldContainerLogsParams{
			Before: now.Add(-LogRetention), UnwatchedBefore: now.Add(-LogUnwatchedKeep),
		})
		if err != nil {
			return err
		}
		if deleted < deleteBatch {
			break
		}
	}
	return f.queries.DeleteOldLogWatches(ctx, now.Add(-LogRetention))
}

// follow writes one site's container output until ctx ends: first the last
// lines, then new ones. When the container stops it waits for it to run
// again and goes on after the last line it saw.
func (f *LogFollower) follow(ctx context.Context, siteID uint64) {
	var sink *lineSink = &lineSink{
		db: f.options.DB, queries: f.queries, siteID: siteID, now: f.options.Now, logger: f.options.Logger, startedAt: f.options.Now().UTC(),
	}
	var err error = f.queries.DeleteContainerLogsForSite(ctx, siteID)
	if err != nil && ctx.Err() == nil {
		f.options.Logger.Warn("can't clear a site's old log lines", "site", siteID, "err", err)
	}
	var flusher sync.WaitGroup
	var flushCtx context.Context
	var stopFlush context.CancelFunc
	flushCtx, stopFlush = context.WithCancel(context.WithoutCancel(ctx))
	flusher.Go(func() { sink.flushLoop(ctx, flushCtx) })
	defer func() {
		stopFlush()
		flusher.Wait()
	}()

	var tail int = logTail
	var since time.Time
	var notedStopped bool = false
	for ctx.Err() == nil {
		var state dockerapi.ContainerState
		state, err = f.options.Docker.State(ctx, siteID)
		var running bool = err == nil && state.Running && !state.Restarting
		switch {
		case running:
			notedStopped = false
			err = f.options.Docker.Logs(ctx, siteID, tail, since, true, sink.writer(store.ContainerLogsStreamStdout), sink.writer(store.ContainerLogsStreamStderr))
			sink.endLines()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				f.options.Logger.Debug("container log ended", "site", siteID, "err", err)
			}
		case !notedStopped:
			if err == nil {
				// A stopped container still has its last output: often why it stopped.
				_ = f.options.Docker.Logs(ctx, siteID, tail, since, false, sink.writer(store.ContainerLogsStreamStdout), sink.writer(store.ContainerLogsStreamStderr))
				sink.endLines()
			}
			sink.system("The container is not running.")
			notedStopped = true
		}
		tail = 0
		var last time.Time = sink.lastTime()
		if !last.IsZero() {
			since = last.Add(time.Microsecond)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(logRetry):
		}
	}
}

// lineSink turns Docker's output into stored lines: split, timestamped,
// cleaned, cut, rate-limited and written in batches.
type lineSink struct {
	db      *sql.DB
	queries *store.Queries
	siteID  uint64
	now     func() time.Time
	logger  *slog.Logger

	// startedAt: lines Docker logged before it are the tail (history),
	// which arrives at once and isn't rate-limited.
	startedAt time.Time

	mutex       sync.Mutex
	partial     map[store.ContainerLogsStream][]byte
	pending     []store.AddContainerLogParams
	last        time.Time
	windowStart time.Time
	windowLines int
	skipped     int
}

// streamWriter is an io.Writer for one stream of a lineSink.
type streamWriter struct {
	sink   *lineSink
	stream store.ContainerLogsStream
}

func (w streamWriter) Write(data []byte) (int, error) {
	w.sink.add(w.stream, data)
	return len(data), nil
}

func (s *lineSink) writer(stream store.ContainerLogsStream) io.Writer {
	return streamWriter{sink: s, stream: stream}
}

// add takes a piece of output and keeps a partial last line for later.
func (s *lineSink) add(stream store.ContainerLogsStream, data []byte) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.partial == nil {
		s.partial = map[store.ContainerLogsStream][]byte{}
	}
	var buffer []byte = append(s.partial[stream], data...)
	for {
		var end int = bytes.IndexByte(buffer, '\n')
		if end < 0 {
			break
		}
		s.addLine(stream, buffer[:end])
		buffer = buffer[end+1:]
	}
	if len(buffer) > maxLogLineBytes*4 {
		// A very long line without an end: store what's there.
		s.addLine(stream, buffer)
		buffer = nil
	}
	s.partial[stream] = append([]byte(nil), buffer...)
}

// endLines stores partial lines when the log ends.
func (s *lineSink) endLines() {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for stream, buffer := range s.partial {
		if len(buffer) > 0 {
			s.addLine(stream, buffer)
		}
		delete(s.partial, stream)
	}
}

// system adds a line of AutoHoster's own.
func (s *lineSink) system(text string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	var now time.Time = s.now().UTC()
	s.pending = append(s.pending, store.AddContainerLogParams{
		SiteID: s.siteID, Stream: store.ContainerLogsStreamSystem, Line: text, LoggedAt: now, CreatedAt: now,
	})
}

// addLine stores one line (mutex held).
func (s *lineSink) addLine(stream store.ContainerLogsStream, raw []byte) {
	var now time.Time = s.now().UTC()
	var logged time.Time
	var text string
	logged, text = SplitTimestamp(raw)
	var history bool = !logged.IsZero() && logged.Before(s.startedAt)
	if logged.IsZero() {
		logged = now
	} else {
		s.last = logged
	}
	if now.Sub(s.windowStart) >= time.Second {
		if s.skipped > 0 {
			s.pending = append(s.pending, store.AddContainerLogParams{
				SiteID: s.siteID, Stream: store.ContainerLogsStreamSystem, LoggedAt: now, CreatedAt: now,
				Line: fmt.Sprintf("%d lines skipped (more than %d a second).", s.skipped, logLinesPerSecond),
			})
			s.skipped = 0
		}
		s.windowStart = now
		s.windowLines = 0
	}
	if (!history && s.windowLines >= logLinesPerSecond) || len(s.pending) >= maxPendingLines {
		s.skipped++
		return
	}
	if !history {
		s.windowLines++
	}
	s.pending = append(s.pending, store.AddContainerLogParams{
		SiteID: s.siteID, Stream: stream, Line: CleanLine(text), LoggedAt: logged, CreatedAt: now,
	})
}

// lastTime is the timestamp of the newest line Docker sent.
func (s *lineSink) lastTime() time.Time {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.last
}

// flushLoop writes the pending lines every half second and keeps the site
// to its line cap, until stop ends (after a last flush).
func (s *lineSink) flushLoop(followCtx context.Context, stop context.Context) {
	var ticker *time.Ticker = time.NewTicker(logFlushEvery)
	defer ticker.Stop()
	var cappedAt time.Time = s.now()
	for {
		select {
		case <-stop.Done():
			var final context.Context
			var cancel context.CancelFunc
			final, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			if followCtx.Err() == nil {
				s.flush(final)
			}
			cancel()
			return
		case <-ticker.C:
		}
		s.flush(stop)
		if s.now().Sub(cappedAt) >= logCapEvery {
			s.capLines(stop)
			cappedAt = s.now()
		}
	}
}

// flush writes the pending lines in one transaction.
func (s *lineSink) flush(ctx context.Context) {
	s.mutex.Lock()
	var lines []store.AddContainerLogParams = s.pending
	s.pending = nil
	s.mutex.Unlock()
	if len(lines) == 0 {
		return
	}
	var err error = s.insert(ctx, lines)
	if err != nil && ctx.Err() == nil {
		s.logger.Warn("can't save container log lines", "site", s.siteID, "err", err)
	}
}

// insert writes lines in one transaction.
func (s *lineSink) insert(ctx context.Context, lines []store.AddContainerLogParams) error {
	var tx *sql.Tx
	var err error
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var queries *store.Queries = s.queries.WithTx(tx)
	for _, line := range lines {
		err = queries.AddContainerLog(ctx, line)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// capLines deletes the site's lines beyond the newest maxLinesPerSite.
func (s *lineSink) capLines(ctx context.Context) {
	var id uint64
	var err error
	id, err = s.queries.NthNewestContainerLog(ctx, store.NthNewestContainerLogParams{SiteID: s.siteID, Offset: maxLinesPerSite})
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		err = s.queries.DeleteContainerLogsUpTo(ctx, store.DeleteContainerLogsUpToParams{SiteID: s.siteID, ID: id})
	}
	if err != nil && ctx.Err() == nil {
		s.logger.Warn("can't trim container log lines", "site", s.siteID, "err", err)
	}
}

// SplitTimestamp splits Docker's "2006-01-02T15:04:05.999999999Z text"
// into the time and the text; a line without one has a zero time.
func SplitTimestamp(raw []byte) (time.Time, string) {
	var space int = bytes.IndexByte(raw, ' ')
	if space > 0 && space <= len(time.RFC3339Nano)+6 {
		var parsed time.Time
		var err error
		parsed, err = time.Parse(time.RFC3339Nano, string(raw[:space]))
		if err == nil {
			return parsed.UTC(), string(raw[space+1:])
		}
	}
	return time.Time{}, string(raw)
}

// ansiPattern matches terminal color and cursor codes.
var ansiPattern *regexp.Regexp = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// CleanLine makes a line safe to store and show: valid UTF-8, no terminal
// codes or other control characters (tabs become spaces), at most
// maxLogLineBytes long. It is still escaped when shown.
func CleanLine(text string) string {
	text = strings.TrimRight(text, "\r")
	text = ansiPattern.ReplaceAllString(text, "")
	text = strings.ToValidUTF8(text, "\uFFFD")
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			return -1
		}
		return r
	}, text)
	if len(text) <= maxLogLineBytes {
		return text
	}
	var cut int = maxLogLineBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
