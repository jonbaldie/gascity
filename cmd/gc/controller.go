package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

var (
	errControllerAlreadyRunning = errors.New("controller already running")
	errControllerUnavailable    = errors.New("controller unavailable")
	errControllerUnresponsive   = errors.New("controller unresponsive")
)

type controllerCommandError struct {
	op           string
	err          error
	unavailable  bool
	unresponsive bool
}

func (e controllerCommandError) Error() string {
	if e.op == "" {
		if e.err == nil {
			return "controller command failed"
		}
		return e.err.Error()
	}
	if e.err == nil {
		return e.op
	}
	return fmt.Sprintf("%s: %v", e.op, e.err)
}

func (e controllerCommandError) Unwrap() error {
	return e.err
}

func (e controllerCommandError) Is(target error) bool {
	_ = e.Unwrap()
	return (target == errControllerUnavailable && e.unavailable) ||
		(target == errControllerUnresponsive && e.unresponsive)
}

const controllerSocketPathLimit = 100

// controllerSocketPath returns the Unix socket path for controller commands.
// It preserves the legacy .gc/controller.sock location for short city paths,
// but falls back to a deterministic short temp-path when the legacy pathname
// is too close to the platform Unix-socket length limit.
func controllerSocketPath(cityPath string) string {
	canonicalCityPath := normalizePathForCompare(cityPath)
	legacy := filepath.Join(cityPath, ".gc", "controller.sock")
	canonicalLegacy := filepath.Join(canonicalCityPath, ".gc", "controller.sock")
	if len(canonicalLegacy) <= controllerSocketPathLimit {
		return legacy
	}
	sum := sha256.Sum256([]byte(canonicalCityPath))
	return filepath.Join("/tmp", "gascity-controller", fmt.Sprintf("%x.sock", sum[:16]))
}

// acquireControllerLock takes an exclusive flock on .gc/controller.lock.
// Returns the locked file (caller must defer Close) or an error if another
// controller is already running.
func acquireControllerLock(cityPath string) (*os.File, error) {
	path := filepath.Join(cityPath, ".gc", "controller.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening controller lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close() //nolint:errcheck // closing after flock failure
		return nil, errControllerAlreadyRunning
	}
	return f, nil
}

// startControllerSocket listens on a Unix socket at .gc/controller.sock.
// When a client sends "stop\n", cancelFn is called to shut down the
// controller loop. convergenceReqCh is used to route convergence commands
// to the event loop for serialized processing. Returns the listener for cleanup.
func startControllerSocket(
	cityPath string,
	cancelFn context.CancelFunc,
	dirty *atomic.Bool,
	reloadReqCh chan reloadRequest,
	convergenceReqCh chan convergenceRequest,
	pokeCh chan struct{},
	controlDispatcherCh chan struct{},
) (net.Listener, error) {
	sockPath := controllerSocketPath(cityPath)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating controller socket dir: %w", err)
	}
	// Remove stale socket from a previous crash.
	os.Remove(sockPath) //nolint:errcheck // stale socket cleanup
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listening on controller socket: %w", err)
	}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return // listener closed
			}
			go handleControllerConn(conn, cityPath, cancelFn, dirty, reloadReqCh, convergenceReqCh, pokeCh, controlDispatcherCh)
		}
	}()
	return lis, nil
}

// handleControllerConn reads from a connection and dispatches commands.
// Supported commands: "stop" (shutdown), "ping" (liveness check, returns PID),
// "converge:{json}" (convergence commands routed to event loop).
func handleControllerConn(
	conn net.Conn,
	cityPath string,
	cancelFn context.CancelFunc,
	dirty *atomic.Bool,
	reloadReqCh chan reloadRequest,
	convergenceReqCh chan convergenceRequest,
	pokeCh chan struct{},
	controlDispatcherCh chan struct{},
) {
	defer conn.Close()                                 //nolint:errcheck // best-effort cleanup
	conn.SetDeadline(time.Now().Add(95 * time.Second)) //nolint:errcheck // symmetric read+write deadline; 5s margin over 30s enqueue + 60s reply
	scanner := bufio.NewScanner(conn)
	// Increase scanner buffer for convergence commands which may carry large payloads.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	if !scanner.Scan() {
		return
	}
	ctx := controllerConnContext{
		conn: conn, cityPath: cityPath, cancelFn: cancelFn, dirty: dirty,
		reloadReqCh: reloadReqCh, convergenceReqCh: convergenceReqCh,
		pokeCh: pokeCh, controlDispatcherCh: controlDispatcherCh,
	}
	dispatchControllerCommand(ctx, scanner.Text())
}

type controllerConnContext struct {
	conn                net.Conn
	cityPath            string
	cancelFn            context.CancelFunc
	dirty               *atomic.Bool
	reloadReqCh         chan reloadRequest
	convergenceReqCh    chan convergenceRequest
	pokeCh              chan struct{}
	controlDispatcherCh chan struct{}
}

type controllerCommandKind uint8

const (
	controllerCommandUnknown controllerCommandKind = iota
	controllerCommandStop
	controllerCommandPing
	controllerCommandPoke
	controllerCommandReload
	controllerCommandReloadRequest
	controllerCommandControlDispatcher
	controllerCommandConverge
	controllerCommandTraceArm
	controllerCommandTraceStop
	controllerCommandTraceStatus
)

type controllerCommandPrefix struct {
	prefix string
	kind   controllerCommandKind
}

func controllerCommandParts(line string) (controllerCommandKind, string) {
	switch line {
	case "stop":
		return controllerCommandStop, ""
	case "ping":
		return controllerCommandPing, ""
	case "poke":
		return controllerCommandPoke, ""
	case "reload":
		return controllerCommandReload, ""
	case "control-dispatcher":
		return controllerCommandControlDispatcher, ""
	case "trace-status":
		return controllerCommandTraceStatus, ""
	}
	for _, command := range []controllerCommandPrefix{
		{prefix: "reload:", kind: controllerCommandReloadRequest},
		{prefix: "converge:", kind: controllerCommandConverge},
		{prefix: "trace-arm:", kind: controllerCommandTraceArm},
		{prefix: "trace-stop:", kind: controllerCommandTraceStop},
	} {
		if strings.HasPrefix(line, command.prefix) {
			return command.kind, line[len(command.prefix):]
		}
	}
	return controllerCommandUnknown, ""
}

func dispatchControllerCommand(ctx controllerConnContext, line string) {
	kind, payload := controllerCommandParts(line)
	if dispatchControllerPayload(ctx, kind, payload) {
		return
	}
	switch kind {
	case controllerCommandStop:
		ctx.cancelFn()
		writeControllerOK(ctx.conn)
	case controllerCommandPing:
		fmt.Fprintf(ctx.conn, "%d\n", os.Getpid()) //nolint:errcheck // best-effort
	case controllerCommandPoke:
		sendControllerPoke(ctx.pokeCh)
		writeControllerOK(ctx.conn)
	case controllerCommandReload:
		if ctx.dirty != nil {
			ctx.dirty.Store(true)
		}
		sendControllerPoke(ctx.pokeCh)
		writeControllerOK(ctx.conn)
	case controllerCommandControlDispatcher:
		sendControllerPoke(ctx.controlDispatcherCh)
		writeControllerOK(ctx.conn)
	case controllerCommandTraceStatus:
		handleTraceStatusSocketCmd(ctx.conn, ctx.cityPath)
	}
}

func dispatchControllerPayload(ctx controllerConnContext, kind controllerCommandKind, payload string) bool {
	switch kind {
	case controllerCommandReloadRequest:
		handleReloadSocketCmd(ctx.conn, payload, ctx.reloadReqCh)
	case controllerCommandConverge:
		handleConvergeSocketCmd(ctx.conn, payload, ctx.convergenceReqCh)
	case controllerCommandTraceArm, controllerCommandTraceStop:
		handleTraceControllerCommand(ctx, kind, payload)
	default:
		return false
	}
	return true
}

func writeControllerOK(conn net.Conn) {
	conn.Write([]byte("ok\n")) //nolint:errcheck // best-effort ack
}

func sendControllerPoke(ch chan struct{}) {
	// Non-blocking send: a pending poke already covers the next tick.
	select {
	case ch <- struct{}{}:
	default:
	}
}

func handleTraceControllerCommand(ctx controllerConnContext, kind controllerCommandKind, payload string) {
	action := "start"
	if kind == controllerCommandTraceStop {
		action = "stop"
	}
	if handleTraceSocketCmd(ctx.conn, ctx.cityPath, action, payload) {
		sendControllerPoke(ctx.pokeCh)
	}
}

func handleReloadSocketCmd(conn net.Conn, payload string, ch chan reloadRequest) {
	if ch == nil {
		writeReloadSocketFailure(conn, "reload control unavailable")
		return
	}

	wire, timeout, err := parseReloadSocketRequest(payload)
	if err != nil {
		writeReloadSocketFailure(conn, err.Error())
		return
	}
	setReloadSocketDeadline(conn, wire.Wait, timeout)

	req := reloadRequest{
		wait:       wire.Wait,
		timeout:    timeout,
		acceptedCh: make(chan reloadControlReply, 1),
		doneCh:     make(chan reloadControlReply, 1),
	}
	if !enqueueReloadSocketRequest(conn, ch, req) {
		return
	}

	reply, ok := waitReloadSocketReply(req.acceptedCh, controllerReloadAcceptTimeout.v)
	if !ok {
		writeReloadSocketMessage(conn, reloadOutcomeFailed, "Reload request was handed to the controller but was not acknowledged in time.")
		return
	}
	if reply.Outcome != reloadOutcomeAccepted {
		writeJSONLine(conn, reply)
		return
	}
	if !req.wait {
		writeJSONLine(conn, reply)
		return
	}

	finalReply, ok := waitReloadSocketReply(req.doneCh, req.timeout)
	if !ok {
		writeReloadSocketMessage(conn, reloadOutcomeTimeout, "Reload did not finish before timeout; it may still complete later.")
		return
	}
	writeJSONLine(conn, finalReply)
}

func parseReloadSocketRequest(payload string) (reloadControlRequest, time.Duration, error) {
	var wire reloadControlRequest
	if err := json.Unmarshal([]byte(payload), &wire); err != nil {
		return reloadControlRequest{}, 0, fmt.Errorf("invalid reload request: %v", err)
	}
	if !wire.Wait {
		return wire, 0, nil
	}
	var timeout time.Duration
	if wire.Timeout != "" {
		parsed, err := time.ParseDuration(wire.Timeout)
		if err != nil {
			return reloadControlRequest{}, 0, fmt.Errorf("invalid reload timeout %q: %v", wire.Timeout, err)
		}
		timeout = parsed
	}
	if timeout <= 0 {
		return reloadControlRequest{}, 0, errors.New("reload timeout must be greater than 0")
	}
	return wire, timeout, nil
}

func setReloadSocketDeadline(conn net.Conn, wait bool, timeout time.Duration) {
	total := 2*controllerReloadAcceptTimeout.v + 5*time.Second
	if wait {
		total += timeout
	}
	conn.SetDeadline(time.Now().Add(total)) //nolint:errcheck // command-specific override
}

func enqueueReloadSocketRequest(conn net.Conn, ch chan reloadRequest, req reloadRequest) bool {
	timer := time.NewTimer(controllerReloadAcceptTimeout.v)
	defer timer.Stop()
	select {
	case ch <- req:
		return true
	case <-timer.C:
		writeJSONLine(conn, reloadControlReply{
			Outcome: reloadOutcomeBusy,
			Message: "Reload request could not be accepted because the controller is busy.",
		})
		return false
	}
}

func waitReloadSocketReply(ch <-chan reloadControlReply, timeout time.Duration) (reloadControlReply, bool) {
	if timeout <= 0 {
		return reloadControlReply{}, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply := <-ch:
		return reply, true
	case <-timer.C:
		return reloadControlReply{}, false
	}
}

func writeReloadSocketFailure(conn net.Conn, message string) {
	writeJSONLine(conn, reloadControlReply{Outcome: reloadOutcomeFailed, Error: message})
}

func writeReloadSocketMessage(conn net.Conn, outcome reloadOutcome, message string) {
	writeJSONLine(conn, reloadControlReply{Outcome: outcome, Message: message})
}

// handleConvergeSocketCmd parses a convergence JSON request, enqueues it
// to the event loop, and writes the reply back to the connection.
func handleConvergeSocketCmd(conn net.Conn, payload string, ch chan convergenceRequest) {
	var req convergenceRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		writeJSONLine(conn, convergenceReply{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	req.replyCh = make(chan convergenceReply, 1)
	// Send to event loop with a timeout to prevent hanging if the loop is stuck.
	select {
	case ch <- req:
	case <-time.After(30 * time.Second):
		writeJSONLine(conn, convergenceReply{Error: "controller busy (request timeout)"})
		return
	}
	// Wait for reply.
	select {
	case reply := <-req.replyCh:
		writeJSONLine(conn, reply)
	case <-time.After(60 * time.Second):
		writeJSONLine(conn, convergenceReply{Error: "controller did not respond in time"})
	}
}

// writeJSONLine marshals v as JSON and writes it as a single line to w.
func writeJSONLine(w net.Conn, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	data = append(data, '\n')
	w.Write(data) //nolint:errcheck // best-effort
}

// sendControllerCommand sends a command string to controller.sock and
// returns the raw response bytes. Used by CLI commands that need to
// route through the controller.
func sendControllerCommand(cityPath, command string) ([]byte, error) {
	return sendControllerCommandWithReadTimeout(cityPath, command, 95*time.Second)
}

func sendControllerCommandWithReadTimeout(cityPath, command string, readTimeout time.Duration) ([]byte, error) {
	return sendControllerCommandWithTimeouts(cityPath, command, 2*time.Second, 5*time.Second, readTimeout)
}

func sendControllerCommandWithTimeouts(cityPath, command string, dialTimeout, writeTimeout, readTimeout time.Duration) ([]byte, error) {
	sockPath := controllerSocketPath(cityPath)
	conn, err := net.DialTimeout("unix", sockPath, dialTimeout)
	if err != nil {
		return nil, controllerCommandError{
			op:          "connecting to controller",
			err:         fmt.Errorf("%w (is the controller running?)", err),
			unavailable: true,
		}
	}
	defer conn.Close()                                  //nolint:errcheck
	conn.SetWriteDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(readTimeout))   //nolint:errcheck
	if _, err := conn.Write([]byte(command + "\n")); err != nil {
		return nil, fmt.Errorf("sending command: %w", err)
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, controllerCommandError{
				op:           "reading response",
				err:          err,
				unresponsive: true,
			}
		}
		return nil, controllerCommandError{
			op:           "reading response",
			err:          io.ErrUnexpectedEOF,
			unresponsive: true,
		}
	}
	return []byte(strings.TrimSpace(scanner.Text())), nil
}

// controllerAlive checks whether a controller is running by connecting
// to the controller.sock and sending a "ping". Returns the PID if alive,
// or 0 if not reachable.
func controllerAlive(cityPath string) int {
	resp, err := sendControllerCommandWithTimeouts(cityPath, "ping", 500*time.Millisecond, 500*time.Millisecond, 2*time.Second)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(resp)))
	if err != nil {
		return 0
	}
	return pid
}

// debounceDelay.v is the coalesce window for filesystem events. Multiple
// events within this window (vim atomic saves, git checkouts) produce a
// single dirty signal. Tests may override this for faster response.
var debounceDelay = newHook(200 * time.Millisecond)

// watchConfigTargets starts an fsnotify watcher on the given config paths and
// sets dirty to true after a debounce window. Config source directories are
// watched shallowly to handle vim/emacs rename-swap atomic saves; pack and
// convention roots are watched recursively because fsnotify is non-recursive.
// Returns a cleanup function. If the watcher cannot be created, returns a
// no-op cleanup (degraded to tick-only, no file watching).
type configWatchRegistrar struct {
	watcher        *fsnotify.Watcher
	stderr         io.Writer
	mu             sync.Mutex
	recursiveRoots map[string]struct{}
	discoveryRoots map[string]struct{}
}

func newConfigWatchRegistrar(watcher *fsnotify.Watcher, stderr io.Writer) *configWatchRegistrar {
	return &configWatchRegistrar{
		watcher:        watcher,
		stderr:         stderr,
		recursiveRoots: make(map[string]struct{}),
		discoveryRoots: make(map[string]struct{}),
	}
}

func (r *configWatchRegistrar) addPath(root string, recursive bool, done <-chan struct{}) bool {
	if watchRegistrationStopped(done) {
		return false
	}
	info, err := os.Stat(root)
	if err != nil {
		fmt.Fprintf(r.stderr, "config watcher: cannot stat %s: %v\n", root, err) //nolint:errcheck // best-effort stderr
		return false
	}
	if !r.addOne(root, done) {
		return false
	}
	if info.IsDir() && recursive {
		return r.addRecursivePath(root, done)
	}
	return true
}

func watchRegistrationStopped(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (r *configWatchRegistrar) addRecursivePath(root string, done <-chan struct{}) bool {
	walkRoot := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		walkRoot = resolved
	}
	walkErr := filepath.WalkDir(walkRoot, func(path string, d os.DirEntry, walkErr error) error {
		return r.handleWatchWalkEntry(root, done, path, d, walkErr)
	})
	if walkErr != nil {
		fmt.Fprintf(r.stderr, "config watcher: walk %s: %v\n", walkRoot, walkErr) //nolint:errcheck // best-effort stderr
	}
	return true
}

func (r *configWatchRegistrar) handleWatchWalkEntry(root string, done <-chan struct{}, path string, d os.DirEntry, walkErr error) error {
	if watchRegistrationStopped(done) {
		return filepath.SkipAll
	}
	if walkErr != nil {
		fmt.Fprintf(r.stderr, "config watcher: walk %s: %v\n", path, walkErr) //nolint:errcheck // best-effort stderr
		return nil
	}
	if !d.IsDir() || samePath(path, root) {
		return nil
	}
	if shouldIgnoreConfigWatchEvent(path) {
		return filepath.SkipDir
	}
	r.addOne(path, done)
	return nil
}

func (r *configWatchRegistrar) addOne(path string, done <-chan struct{}) bool {
	select {
	case <-done:
		return false
	default:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.watcher.Add(path); err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			fmt.Fprintf(r.stderr, "config watcher: cannot watch %s: inotify watch limit reached; increase fs.inotify.max_user_watches or reduce watched pack size: %v\n", path, err) //nolint:errcheck // best-effort stderr
			return false
		}
		fmt.Fprintf(r.stderr, "config watcher: cannot watch %s: %v\n", path, err) //nolint:errcheck // best-effort stderr
		return false
	}
	return true
}

func (r *configWatchRegistrar) markRecursiveRoot(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recursiveRoots[normalizePathForCompare(root)] = struct{}{}
}

func (r *configWatchRegistrar) unmarkRecursiveRoot(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.recursiveRoots, normalizePathForCompare(root))
}

func (r *configWatchRegistrar) markDiscoveryRoot(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.discoveryRoots[normalizePathForCompare(root)] = struct{}{}
}

func (r *configWatchRegistrar) watchesRecursively(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for root := range r.recursiveRoots {
		if pathIsWithin(root, path) {
			return true
		}
	}
	return false
}

func (r *configWatchRegistrar) isConventionRootCreate(path string) bool {
	parent := filepath.Dir(path)
	base := filepath.Base(filepath.Clean(path))
	if !isConventionDiscoveryDirName(base) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for root := range r.discoveryRoots {
		if samePath(root, parent) {
			return true
		}
	}
	return false
}

func pathIsWithin(root, path string) bool {
	root = normalizePathForCompare(root)
	path = normalizePathForCompare(path)
	if samePath(root, path) {
		return true
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isConventionDiscoveryDirName(base string) bool {
	for _, name := range config.ConventionDiscoveryDirNames() {
		if base == name {
			return true
		}
	}
	return false
}

func watchConfigTargets(targets []config.WatchTarget, dirty *atomic.Bool, pokeCh chan struct{}, stderr io.Writer) func() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		fmt.Fprintf(stderr, "gc start: config watcher: %v (reload on tick only)\n", err) //nolint:errcheck // best-effort stderr
		return func() {}
	}
	registrar := newConfigWatchRegistrar(watcher, stderr)
	done := make(chan struct{})
	eventLoopDone := make(chan struct{})
	var registrationWG sync.WaitGroup
	var enqueueMu sync.Mutex
	registration := configWatchRegistration{
		registrar: registrar, done: done, wg: &registrationWG, mu: &enqueueMu,
	}
	registerConfigWatchTargets(targets, registrar, done)
	go runConfigWatchEventLoop(watcher, registrar, eventLoopDone, registration.enqueue, func() {
		markConfigDirty(dirty, pokeCh)
	})
	return configWatchCleanup(watcher, done, eventLoopDone, &registrationWG, &enqueueMu)
}

type configWatchRegistration struct {
	registrar *configWatchRegistrar
	done      <-chan struct{}
	wg        *sync.WaitGroup
	mu        *sync.Mutex
}

func (r configWatchRegistration) enqueue(root string, trackRoot bool) {
	r.mu.Lock()
	select {
	case <-r.done:
		r.mu.Unlock()
		return
	default:
	}
	if trackRoot {
		r.registrar.markRecursiveRoot(root)
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		if ok := r.registrar.addPath(root, true, r.done); !ok && trackRoot {
			r.registrar.unmarkRecursiveRoot(root)
		}
	}()
}

func markConfigDirty(dirty *atomic.Bool, pokeCh chan struct{}) {
	dirty.Store(true)
	if pokeCh != nil {
		select {
		case pokeCh <- struct{}{}:
		default:
		}
	}
}

func registerConfigWatchTargets(targets []config.WatchTarget, registrar *configWatchRegistrar, done <-chan struct{}) {
	// fsnotify is non-recursive. Watch config source directories shallowly,
	// but recurse through pack and convention roots where config-bearing
	// files live below pre-existing subdirectories. Regression guard:
	// gastownhall/gascity#780.
	for _, target := range targets {
		if target.DiscoverConventions {
			registrar.markDiscoveryRoot(target.Path)
		}
		if target.Recursive {
			registrar.markRecursiveRoot(target.Path)
		}
		if ok := registrar.addPath(target.Path, target.Recursive, done); !ok && target.Recursive {
			registrar.unmarkRecursiveRoot(target.Path)
		}
	}
}

func runConfigWatchEventLoop(watcher *fsnotify.Watcher, registrar *configWatchRegistrar, eventLoopDone chan<- struct{}, enqueue func(string, bool), markDirty func()) {
	defer close(eventLoopDone)
	var debounce *time.Timer
	defer func() {
		if debounce != nil {
			debounce.Stop()
		}
	}()
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if !handleConfigWatchEvent(event, registrar, enqueue) {
				continue
			}
			debounce = resetConfigWatchDebounce(debounce, markDirty)
		case _, ok := <-watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

func handleConfigWatchEvent(event fsnotify.Event, registrar *configWatchRegistrar, enqueue func(string, bool)) bool {
	if shouldIgnoreConfigWatchEvent(event.Name) {
		return false
	}
	if event.Op&(fsnotify.Create|fsnotify.Rename) == 0 {
		return true
	}
	info, err := os.Stat(event.Name)
	if err != nil || !info.IsDir() {
		return true
	}
	// Convention roots may appear after startup, and nested dirs inside
	// recursive roots may be pre-populated. Queue the walk so fsnotify
	// consumption stays fast.
	if registrar.isConventionRootCreate(event.Name) {
		enqueue(event.Name, true)
	} else if registrar.watchesRecursively(event.Name) {
		enqueue(event.Name, false)
	}
	return true
}

func resetConfigWatchDebounce(previous *time.Timer, markDirty func()) *time.Timer {
	if previous != nil {
		previous.Stop()
	}
	return time.AfterFunc(debounceDelay.v, markDirty)
}

func configWatchCleanup(watcher *fsnotify.Watcher, done chan struct{}, eventLoopDone <-chan struct{}, registrationWG *sync.WaitGroup, enqueueMu *sync.Mutex) func() {
	var cleanupOnce sync.Once
	return func() {
		cleanupOnce.Do(func() {
			enqueueMu.Lock()
			close(done)
			enqueueMu.Unlock()
			registrationWG.Wait()
			watcher.Close() //nolint:errcheck // best-effort cleanup
			<-eventLoopDone
		})
	}
}

func shouldIgnoreConfigWatchEvent(path string) bool {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return false
	}
	sepGC := string(filepath.Separator) + ".gc"
	sepBeads := string(filepath.Separator) + ".beads"
	return clean == ".gc" ||
		clean == ".beads" ||
		strings.HasSuffix(clean, sepGC) ||
		strings.HasSuffix(clean, sepBeads) ||
		strings.Contains(clean, sepGC+string(filepath.Separator)) ||
		strings.Contains(clean, sepBeads+string(filepath.Separator))
}

// reloadResult holds the result of a config reload attempt.
type reloadResult struct {
	Cfg      *config.City
	Prov     *config.Provenance
	Revision string
	Warnings []string
}

type reloadWarningError struct {
	err      error
	warnings []string
}

func (e reloadWarningError) Error() string {
	return e.err.Error()
}

func (e reloadWarningError) Unwrap() error {
	return e.err
}

func (e reloadWarningError) ReloadWarnings() []string {
	if e.err == nil {
		return nil
	}
	return append([]string(nil), e.warnings...)
}

type reloadWarningCarrier interface {
	ReloadWarnings() []string
}

const reloadStrictWarningHint = "use --no-strict to disable strict checking"

func reloadWarningsFromError(err error) []string {
	var carrier reloadWarningCarrier
	if errors.As(err, &carrier) {
		return carrier.ReloadWarnings()
	}
	return nil
}

// tryReloadConfig attempts to reload city.toml with includes and patches.
// Returns the new config, provenance, revision, and load warnings on success,
// or an error on failure. Some failures after composition also return warning
// metadata via the result and error. Alias-only, unsupported-key, and
// deprecation warnings stay soft; composition collisions and mixed
// canonical/compat default tables stay strict-fatal unless --no-strict
// disables the gate.
func tryReloadConfig(tomlPath, lockedWorkspaceName, cityRoot string) (*reloadResult, error) {
	if err := ensureLegacyNamedPacksCached(cityRoot); err != nil {
		return nil, fmt.Errorf("fetching packs: %w", err)
	}
	state, err := loadReloadConfig(tomlPath)
	if err != nil {
		return nil, err
	}
	if result, err, handled := state.strictFailure(); handled {
		return result, err
	}
	if err := validateReloadConfig(state.cfg, lockedWorkspaceName, filepath.Dir(tomlPath)); err != nil {
		return state.fail(err)
	}
	rev := config.Revision(fsys.OSFS{}, state.prov, state.cfg, cityRoot)
	result := state.result(state.warnings)
	result.Revision = rev
	return result, nil
}

type reloadConfigState struct {
	cfg      *config.City
	prov     *config.Provenance
	warnings []string
}

func loadReloadConfig(tomlPath string) (reloadConfigState, error) {
	cfg, prov, err := config.LoadWithIncludes(fsys.OSFS{}, tomlPath, extraConfigFiles.Slice()...)
	if err != nil {
		return reloadConfigState{}, fmt.Errorf("parsing city.toml: %w", err)
	}
	applyFeatureFlags(cfg)
	return reloadConfigState{cfg: cfg, prov: prov, warnings: append([]string(nil), prov.Warnings...)}, nil
}

func (s reloadConfigState) result(warnings []string) *reloadResult {
	return &reloadResult{
		Cfg: s.cfg, Prov: s.prov, Warnings: append([]string(nil), warnings...),
	}
}

func (s reloadConfigState) fail(err error) (*reloadResult, error) {
	if len(s.warnings) == 0 {
		return nil, err
	}
	return s.result(s.warnings), reloadWarningError{err: err, warnings: s.warnings}
}

func (s reloadConfigState) strictFailure() (*reloadResult, error, bool) {
	fatalWarnings, _ := splitStrictConfigWarnings(s.warnings)
	if !strictMode.Get() || len(fatalWarnings) == 0 {
		return nil, nil, false
	}
	warnings := append(append([]string(nil), s.warnings...), reloadStrictWarningHint)
	return s.result(warnings), reloadWarningError{
		err: fmt.Errorf("strict mode: %d collision warning(s)", len(fatalWarnings)), warnings: warnings,
	}, true
}

func validateReloadConfig(cfg *config.City, lockedWorkspaceName, cityRoot string) error {
	if err := config.ValidateAgents(cfg.Agents); err != nil {
		return fmt.Errorf("validating agents: %w", err)
	}
	if err := config.ValidateServices(cfg.Services); err != nil {
		return fmt.Errorf("validating services: %w", err)
	}
	if err := workspacesvc.ValidateRuntimeSupport(cfg.Services); err != nil {
		return fmt.Errorf("validating services: %w", err)
	}
	if newName := loadedCityName(cfg, cityRoot); newName != lockedWorkspaceName {
		return fmt.Errorf("workspace.name changed from %q to %q (restart controller to apply)", lockedWorkspaceName, newName)
	}
	return nil
}

// gracefulStopAll performs two-pass graceful shutdown:
//  1. Send Interrupt (Ctrl-C) to all sessions
//  2. Wait shutdown_timeout
//  3. Stop (force-kill) any survivors
func gracefulStopAll(
	names []string,
	sp runtime.Provider,
	timeout time.Duration,
	rec events.Recorder,
	cfg *config.City,
	store beads.Store,
	stdout, stderr io.Writer,
) {
	if timeout <= 0 || len(names) == 0 {
		stopTargetsBounded(stopTargetsForNames(names, cfg, store, stderr), cfg, store, sp, rec, "gc", stdout, stderr)
		return
	}
	state := newGracefulStopState(names, sp, timeout, rec, cfg, store, stdout, stderr)
	sent := interruptTargetsBounded(state.targets, cfg, store, sp, stderr)
	fmt.Fprintf(stdout, "Sent interrupt to %d/%d agent(s), waiting %s...\n", //nolint:errcheck // best-effort stdout
		sent, len(names), timeout)
	waitForGracefulStop(state)
	survivors := collectGracefulStopSurvivors(state)
	stopTargetsBounded(filterStopTargets(state.targets, survivors), cfg, store, sp, rec, "gc", stdout, stderr)
}

type gracefulStopState struct {
	names        []string
	targets      []stopTarget
	targetByName map[string]stopTarget
	sp           runtime.Provider
	timeout      time.Duration
	rec          events.Recorder
	cfg          *config.City
	store        beads.Store
	stdout       io.Writer
	stderr       io.Writer
}

func newGracefulStopState(names []string, sp runtime.Provider, timeout time.Duration, rec events.Recorder, cfg *config.City, store beads.Store, stdout, stderr io.Writer) gracefulStopState {
	targets := stopTargetsForNames(names, cfg, store, stderr)
	targetByName := make(map[string]stopTarget, len(targets))
	for _, target := range targets {
		targetByName[target.name] = target
	}
	return gracefulStopState{
		names: names, targets: targets, targetByName: targetByName, sp: sp,
		timeout: timeout, rec: rec, cfg: cfg, store: store, stdout: stdout, stderr: stderr,
	}
}

func waitForGracefulStop(state gracefulStopState) {
	deadline := time.Now().Add(state.timeout)
	const pollInterval = 500 * time.Millisecond
	for time.Now().Before(deadline) {
		if gracefulStopComplete(state.sp, state.names) {
			return
		}
		remaining := time.Until(deadline)
		if remaining < pollInterval {
			time.Sleep(remaining)
			continue
		}
		time.Sleep(pollInterval)
	}
}

func gracefulStopComplete(sp runtime.Provider, names []string) bool {
	if runningSet, ok := runningSessionSet(sp, names); ok {
		return len(runningSet) == 0
	}
	for _, name := range names {
		running, err := workerSessionTargetRunningWithConfig("", nil, sp, nil, name)
		if err == nil && running {
			return false
		}
	}
	return true
}

func collectGracefulStopSurvivors(state gracefulStopState) []string {
	runningSet, listed := runningSessionSet(state.sp, state.names)
	var survivors []string
	for _, name := range state.names {
		if gracefulTargetRunning(state.sp, name, runningSet, listed) {
			survivors = append(survivors, name)
			continue
		}
		recordGracefulStop(state, name)
	}
	return survivors
}

func gracefulTargetRunning(sp runtime.Provider, name string, runningSet map[string]bool, listed bool) bool {
	if listed {
		return runningSet[name]
	}
	running, _ := workerSessionTargetRunningWithConfig("", nil, sp, nil, name)
	return running
}

func recordGracefulStop(state gracefulStopState, name string) {
	fmt.Fprintf(state.stdout, "Agent '%s' exited gracefully\n", name) //nolint:errcheck // best-effort stdout
	subject := name
	target, ok := state.targetByName[name]
	if ok && target.subject != "" {
		subject = target.subject
	}
	if ok && cityStopSessionMarked(state.store, target.sessionID) {
		markCityStopSessionAsAsleep(state.store, target.sessionID, state.stderr)
	}
	state.rec.Record(events.Event{Type: events.SessionStopped, Actor: "gc", Subject: subject})
}

func runningSessionSet(sp runtime.Provider, names []string) (map[string]bool, bool) {
	running, err := sp.ListRunning("")
	if runtime.IsPartialListError(err) {
		return nil, false
	}
	if err != nil {
		return nil, false
	}
	if len(names) == 0 {
		return map[string]bool{}, true
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	result := make(map[string]bool, len(names))
	for _, name := range running {
		if wanted[name] {
			result[name] = true
		}
	}
	return result, true
}

// shortRev returns the first 12 characters of a revision hash.
func shortRev(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

// configReloadSummary returns a human-readable summary of what changed
// between config reloads.
func configReloadSummary(oldAgents, oldRigs, newAgents, newRigs int) string {
	var parts []string
	switch {
	case newAgents > oldAgents:
		parts = append(parts, fmt.Sprintf("%d agents (+%d)", newAgents, newAgents-oldAgents))
	case newAgents < oldAgents:
		parts = append(parts, fmt.Sprintf("%d agents (-%d)", newAgents, oldAgents-newAgents))
	default:
		parts = append(parts, fmt.Sprintf("%d agents", newAgents))
	}
	switch {
	case newRigs > oldRigs:
		parts = append(parts, fmt.Sprintf("%d rigs (+%d)", newRigs, newRigs-oldRigs))
	case newRigs < oldRigs:
		parts = append(parts, fmt.Sprintf("%d rigs (-%d)", newRigs, oldRigs-newRigs))
	default:
		parts = append(parts, fmt.Sprintf("%d rigs", newRigs))
	}
	return strings.Join(parts, ", ")
}

// controllerRunBuild groups the two desired-state builders used by the
// standalone controller.
type controllerRunBuild struct {
	buildFn                 func(*config.City, runtime.Provider, beads.Store) DesiredStateResult
	buildFnWithSessionBeads func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult
}

// controllerRunRuntime groups runtime and event dependencies for a controller.
type controllerRunRuntime struct {
	sp                runtime.Provider
	dops              drainOps
	poolSessions      map[string]time.Duration
	poolDeathHandlers map[string]poolDeathInfo
	watchTargets      []config.WatchTarget
	rec               events.Recorder
	eventProv         events.Provider
}

// controllerRunOutput groups the controller's output streams.
type controllerRunOutput struct {
	stdout io.Writer
	stderr io.Writer
}

// controllerRunParams contains the standalone controller dependencies.
type controllerRunParams struct {
	cityPath  string
	tomlPath  string
	cfg       *config.City
	configRev string
	build     controllerRunBuild
	runtime   controllerRunRuntime
	output    controllerRunOutput
}

type controllerRunChannels struct {
	convergenceReqCh    chan convergenceRequest
	reloadReqCh         chan reloadRequest
	pokeCh              chan struct{}
	controlDispatcherCh chan struct{}
	configDirty         *atomic.Bool
}

func newControllerRunChannels() controllerRunChannels {
	return controllerRunChannels{
		convergenceReqCh:    make(chan convergenceRequest, 16),
		reloadReqCh:         make(chan reloadRequest),
		pokeCh:              make(chan struct{}, 1),
		controlDispatcherCh: make(chan struct{}, 1),
		configDirty:         &atomic.Bool{},
	}
}

func startControllerSignalHandler(cancel context.CancelFunc) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()
}

func writeControllerToken(cityPath string) error {
	controllerToken, err := convergence.GenerateToken()
	if err != nil {
		return err
	}
	if err := convergence.WriteToken(cityPath, controllerToken); err != nil {
		return err
	}
	return nil
}

func newControllerCityRuntime(params controllerRunParams, channels controllerRunChannels, cityName string) *CityRuntime {
	return newCityRuntime(func() CityRuntimeParams {
		p := CityRuntimeParams{}
		p.CityPath = params.cityPath
		p.CityName = cityName
		p.TomlPath = params.tomlPath
		p.WatchTargets = params.runtime.watchTargets
		p.ConfigRev = params.configRev
		p.ConfigDirty = channels.configDirty
		p.Cfg = params.cfg
		p.SP = params.runtime.sp
		p.Publication = supervisor.PublicationConfig{}
		p.BuildFn = params.build.buildFn
		p.BuildFnWithSessionBeads = params.build.buildFnWithSessionBeads
		p.Dops = params.runtime.dops
		p.Rec = params.runtime.rec
		p.PoolSessions = params.runtime.poolSessions
		p.PoolDeathHandlers = params.runtime.poolDeathHandlers
		p.ReloadReqCh = channels.reloadReqCh
		p.ConvergenceReqCh = channels.convergenceReqCh
		p.PokeCh = channels.pokeCh
		p.ControlDispatcherCh = channels.controlDispatcherCh
		p.Stdout = params.output.stdout
		p.Stderr = params.output.stderr
		return p
	}())
}

func attachControllerState(ctx context.Context, params controllerRunParams, channels controllerRunChannels, cityName string, cr *CityRuntime) *controllerState {
	cs := newControllerState(ctx, params.cfg, params.runtime.sp, params.runtime.eventProv, cityName, params.cityPath)
	cs.ct = cr.crashTrack()
	cs.pokeCh = channels.pokeCh
	cs.configDirty = channels.configDirty
	cs.services = cr.svc
	cs.startBeadEventWatcher(ctx)
	cr.setControllerState(cs)
	return cs
}

func startControllerAPI(cfg *config.City, cs *controllerState, stdout, stderr io.Writer) func() {
	if cfg.API.Port <= 0 {
		return func() {}
	}
	bind := cfg.API.BindOrDefault()
	nonLocal := bind != "127.0.0.1" && bind != "localhost" && bind != "::1"
	readOnly := nonLocal && !cfg.API.AllowMutations
	if readOnly {
		fmt.Fprintf(stderr, "api: binding to %s — mutation endpoints disabled (non-localhost)\n", bind) //nolint:errcheck
	}
	apiMux := api.NewSupervisorMux(&singleCityStateResolver{state: cs}, nil, readOnly, "controller", time.Now())
	addr := net.JoinHostPort(bind, strconv.Itoa(cfg.API.Port))
	apiLis, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "api: WARNING: listen %s failed: %v — continuing without API server\n", addr, err) //nolint:errcheck // best-effort stderr
		return func() {}
	}
	go serveControllerAPI(apiMux, apiLis, stderr)
	fmt.Fprintf(stdout, "API server listening on http://%s\n", addr) //nolint:errcheck // best-effort stdout
	return func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		apiMux.Shutdown(shutCtx) //nolint:errcheck // best-effort cleanup
	}
}

func serveControllerAPI(apiMux *api.SupervisorMux, apiLis net.Listener, stderr io.Writer) {
	if err := apiMux.Serve(apiLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "api: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

// runControllerWithParams runs the persistent standalone controller loop.
func runControllerWithParams(params controllerRunParams) int {
	lock, err := acquireControllerLock(params.cityPath)
	if err != nil {
		fmt.Fprintf(params.output.stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	defer lock.Close() //nolint:errcheck // best-effort cleanup

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startControllerSignalHandler(cancel)
	channels := newControllerRunChannels()
	sockPath := controllerSocketPath(params.cityPath)
	lis, err := startControllerSocket(params.cityPath, cancel, channels.configDirty, channels.reloadReqCh, channels.convergenceReqCh, channels.pokeCh, channels.controlDispatcherCh)
	if err != nil {
		fmt.Fprintf(params.output.stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	defer lis.Close()         //nolint:errcheck // best-effort cleanup
	defer os.Remove(sockPath) //nolint:errcheck // best-effort cleanup
	if err := writeControllerToken(params.cityPath); err != nil {
		fmt.Fprintf(params.output.stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	defer convergence.RemoveToken(params.cityPath) //nolint:errcheck // best-effort cleanup

	cityName := loadedCityName(params.cfg, params.cityPath)
	params.runtime.rec.Record(events.Event{Type: events.ControllerStarted, Actor: "gc"})
	telemetry.RecordControllerLifecycle(context.Background(), "started")
	fmt.Fprintln(params.output.stdout, "Controller started.") //nolint:errcheck // best-effort stdout
	cr := newControllerCityRuntime(params, channels, cityName)
	cs := attachControllerState(ctx, params, channels, cityName, cr)
	defer startControllerAPI(params.cfg, cs, params.output.stdout, params.output.stderr)()
	runPoolOnBoot(params.cfg, params.cityPath, shellRunHook, params.output.stderr)
	cr.run(ctx)
	cr.shutdown()
	params.runtime.rec.Record(events.Event{Type: events.ControllerStopped, Actor: "gc"})
	telemetry.RecordControllerLifecycle(context.Background(), "stopped")
	fmt.Fprintln(params.output.stdout, "Controller stopped.") //nolint:errcheck // best-effort stdout
	return 0
}

// singleCityStateResolver adapts a single api.State into an api.CityResolver
// so the standalone `gc controller` mode can run its single city behind a
// SupervisorMux. The resulting HTTP surface matches supervisor-mode exactly:
// every per-city operation is served at /v0/city/{cityName}/... . No bare
// /v0/foo alias exists.
type singleCityStateResolver struct {
	state api.State
}

func (r *singleCityStateResolver) ListCities() []api.CityInfo {
	return []api.CityInfo{{
		Name:    r.state.CityName(),
		Path:    r.state.CityPath(),
		Running: true,
	}}
}

func (r *singleCityStateResolver) CityState(name string) api.State {
	if name == r.state.CityName() {
		return r.state
	}
	return nil
}
