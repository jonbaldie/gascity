package api

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// logFileWatcher wraps fsnotify for watching a session log file.
// On creation it tries to set up inotify; if that fails, or if the
// watched file is renamed/removed (log rotation), it falls back to
// polling at outputStreamPollInterval. Active fsnotify watches also keep
// a low-frequency poll as a safety net for missed write events.
type logFileWatcher struct {
	watcher      *fsnotify.Watcher
	fallbackPoll *time.Ticker
	logPath      string
	// onReset is called when the watcher switches to polling due to
	// file rename/remove. Callers should reset their cached file state
	// (size, cursor) so the next read doesn't skip the new file.
	onReset func()
}

// newLogFileWatcher creates a watcher for logPath. If fsnotify is
// unavailable or the file cannot be watched, it falls back to polling.
func newLogFileWatcher(logPath string) *logFileWatcher {
	lw := &logFileWatcher{logPath: logPath}
	lw.watchPath(logPath, false)
	return lw
}

// Close releases watcher or ticker resources.
func (lw *logFileWatcher) Close() {
	if lw.watcher != nil {
		lw.watcher.Close() //nolint:errcheck
	}
	if lw.fallbackPoll != nil {
		lw.fallbackPoll.Stop()
	}
}

// switchToPolling closes the fsnotify watcher and starts polling instead.
// Calls onReset if set so callers can invalidate cached file state.
func (lw *logFileWatcher) switchToPolling(reason string) {
	if lw.watcher != nil {
		lw.watcher.Close() //nolint:errcheck
		lw.watcher = nil
	}
	if lw.fallbackPoll == nil {
		lw.fallbackPoll = time.NewTicker(outputStreamPollInterval)
		log.Printf("session stream: %s for %s, switching to polling", reason, lw.logPath)
	}
	if lw.onReset != nil {
		lw.onReset()
	}
}

func (lw *logFileWatcher) watchPath(path string, reset bool) {
	path = strings.TrimSpace(path)
	lw.logPath = path
	lw.closeWatcher()
	lw.stopFallbackPoll()
	if path == "" {
		lw.resetIfRequested(reset)
		return
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		lw.fallbackForPath(path, "fsnotify unavailable", reset)
		return
	}
	if addErr := watcher.Add(path); addErr != nil {
		_ = watcher.Close()
		lw.fallbackForPath(path, "fsnotify watch failed", reset)
		return
	}
	lw.watcher = watcher
	lw.resetIfRequested(reset)
}

func (lw *logFileWatcher) closeWatcher() {
	if lw.watcher == nil {
		return
	}
	lw.watcher.Close() //nolint:errcheck
	lw.watcher = nil
}

func (lw *logFileWatcher) stopFallbackPoll() {
	if lw.fallbackPoll == nil {
		return
	}
	lw.fallbackPoll.Stop()
	lw.fallbackPoll = nil
}

func (lw *logFileWatcher) resetIfRequested(reset bool) {
	if reset && lw.onReset != nil {
		lw.onReset()
	}
}

func (lw *logFileWatcher) fallbackForPath(path, reason string, reset bool) {
	lw.fallbackPoll = time.NewTicker(outputStreamPollInterval)
	log.Printf("session stream: %s for %s, falling back to polling", reason, path)
	lw.resetIfRequested(reset)
}

// UpdatePath retargets the watcher to a new transcript path when providers
// rotate logs across restarts but keep the old file on disk.
func (lw *logFileWatcher) UpdatePath(path string) {
	path = strings.TrimSpace(path)
	if path == "" || path == lw.logPath {
		return
	}
	lw.watchPath(path, true)
}

// RunOpts configures optional callbacks for the Run loop.
type RunOpts struct {
	// OnStall is called when the log file hasn't grown for StallTimeout.
	// After the first stall fires, it re-fires every StallTimeout until
	// readAndEmit produces new data (which resets the timer).
	// Used to detect stuck sessions (e.g., waiting for tool approval).
	OnStall      func()
	StallTimeout time.Duration // defaults to 5s
	// Wake triggers an immediate readAndEmit outside file-write or poll ticks.
	// Used to fold external signals like worker operation events into the same
	// stream loop without adding another ticker.
	Wake <-chan struct{}
}

// Run executes the main event loop. It calls readAndEmit on file changes
// and writeKeepalive on keepalive ticks. Blocks until ctx is canceled.
func (lw *logFileWatcher) Run(ctx context.Context, readAndEmit func() bool, writeKeepalive func(), opts ...RunOpts) {
	run := newLogWatcherRun(lw, ctx, readAndEmit, writeKeepalive, opts)
	defer run.close()
	run.initialRead()
	for {
		if lw.watcher != nil {
			if runWatcherSelect(run) {
				return
			}
			continue
		}
		if runPollingSelect(run) {
			return
		}
	}
}

type logWatcherRun struct {
	lw             *logFileWatcher
	ctx            context.Context
	readAndEmit    func() bool
	writeKeepalive func()
	keepalive      *time.Ticker
	watcherPoll    *time.Ticker
	stallTicker    *time.Ticker
	stallTimeout   time.Duration
	onStall        func()
	stallC         <-chan time.Time
	wake           <-chan struct{}
}

func newLogWatcherRun(lw *logFileWatcher, ctx context.Context, readAndEmit func() bool, writeKeepalive func(), opts []RunOpts) *logWatcherRun {
	stallTimeout, onStall, wake := logWatcherRunOptions(opts)
	keepalive := time.NewTicker(sseKeepalive)
	watcherPoll := time.NewTicker(outputStreamPollInterval)
	stallTicker := time.NewTicker(stallTimeout)
	stallTicker.Stop() // start stopped — armed after first data
	var stallC <-chan time.Time
	if onStall != nil {
		stallC = stallTicker.C
	}
	return &logWatcherRun{
		lw:             lw,
		ctx:            ctx,
		readAndEmit:    readAndEmit,
		writeKeepalive: writeKeepalive,
		keepalive:      keepalive,
		watcherPoll:    watcherPoll,
		stallTicker:    stallTicker,
		stallTimeout:   stallTimeout,
		onStall:        onStall,
		stallC:         stallC,
		wake:           wake,
	}
}

func logWatcherRunOptions(opts []RunOpts) (time.Duration, func(), <-chan struct{}) {
	stallTimeout := 5 * time.Second
	var onStall func()
	var wake <-chan struct{}
	if len(opts) > 0 {
		onStall = opts[0].OnStall
		wake = opts[0].Wake
		if opts[0].StallTimeout > 0 {
			stallTimeout = opts[0].StallTimeout
		}
	}
	return stallTimeout, onStall, wake
}

func (run *logWatcherRun) close() {
	run.keepalive.Stop()
	run.watcherPoll.Stop()
	run.stallTicker.Stop()
}

func (run *logWatcherRun) initialRead() {
	// Emit initial state immediately.
	_ = run.readAndEmit()
	if run.onStall != nil {
		run.stallTicker.Reset(run.stallTimeout)
	}
}

func (run *logWatcherRun) readAndTrack() {
	if run.readAndEmit() {
		// Reset the stall ticker so next fire is stallTimeout from now.
		run.stallTicker.Reset(run.stallTimeout)
	}
}

func runWatcherSelect(run *logWatcherRun) bool {
	select {
	case <-run.ctx.Done():
		return true
	case ev, ok := <-run.lw.watcher.Events:
		return readWatcherEvent(run, ev, ok)
	case err, ok := <-run.lw.watcher.Errors:
		return readWatcherError(run, err, ok)
	case _, ok := <-run.wake:
		consumeWatcherWake(run, ok)
	case <-run.watcherPoll.C:
		run.readAndTrack()
	case <-run.keepalive.C:
		run.writeKeepalive()
	case <-run.stallC:
		run.onStall()
	}
	return false
}

func readWatcherEvent(run *logWatcherRun, ev fsnotify.Event, ok bool) bool {
	if !ok {
		return true
	}
	handleWatcherEvent(run, ev)
	return false
}

func readWatcherError(run *logWatcherRun, err error, ok bool) bool {
	if !ok {
		return true
	}
	run.lw.switchToPolling("watcher error: " + err.Error())
	return false
}

func handleWatcherEvent(run *logWatcherRun, ev fsnotify.Event) {
	if ev.Has(fsnotify.Write) {
		run.readAndTrack()
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		run.lw.switchToPolling("file removed/renamed")
		run.readAndTrack()
	}
}

func consumeWatcherWake(run *logWatcherRun, ok bool) {
	if !ok {
		run.wake = nil
		return
	}
	run.readAndTrack()
}

func runPollingSelect(run *logWatcherRun) bool {
	select {
	case <-run.ctx.Done():
		return true
	case <-run.lw.fallbackPoll.C:
		run.readAndTrack()
	case _, ok := <-run.wake:
		consumeWatcherWake(run, ok)
	case <-run.keepalive.C:
		run.writeKeepalive()
	case <-run.stallC:
		run.onStall()
	}
	return false
}
