package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/workspacesvc"
	"github.com/spf13/cobra"
)

func newSupervisorCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "supervisor",
		Short: "Manage the machine-wide supervisor",
		Long: `Manage the machine-wide supervisor.

The supervisor manages all registered cities from a single process,
hosting a unified API server. Use "gc init", "gc start", or "gc register"
to add cities.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newSupervisorRunCmd(stdout, stderr),
		newSupervisorStartCmd(stdout, stderr),
		newSupervisorStopCmd(stdout, stderr),
		newSupervisorStatusCmd(stdout, stderr),
		newSupervisorReloadCmd(stdout, stderr),
		newSupervisorLogsCmd(stdout, stderr),
		newSupervisorInstallCmd(stdout, stderr),
		newSupervisorUninstallCmd(stdout, stderr),
	)
	return cmd
}

func newSupervisorStartCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the machine-wide supervisor in the background",
		Long: `Start the machine-wide supervisor in the background.

This forks "gc supervisor run", verifies it became ready, and returns.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if doSupervisorStart(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	return cmd
}

func newSupervisorStopCmd(stdout, stderr io.Writer) *cobra.Command {
	var wait bool
	var waitTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the machine-wide supervisor",
		Long: `Stop the running machine-wide supervisor and all its cities.

By default, returns as soon as the supervisor acknowledges the stop
request — shutdown continues asynchronously. Pass --wait to block
until the supervisor socket is no longer answering, which is what
most callers that need deterministic cleanup want (e.g., integration
tests that then expect to remove temp directories without racing
against lingering supervisor / controller subprocesses).`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if stopSupervisorWithWait(stdout, stderr, wait, waitTimeout) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for the supervisor to finish stopping all managed cities and release its socket before returning")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 30*time.Second, "Maximum time to wait when --wait is set")
	return cmd
}

func newSupervisorStatusCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Check if the supervisor is running",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if supervisorStatus(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	return cmd
}

// acquireSupervisorLock takes an exclusive flock on the supervisor lock file.
func acquireSupervisorLock() (*os.File, error) {
	dir := supervisor.RuntimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating runtime dir: %w", err)
	}
	path := filepath.Join(dir, "supervisor.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening supervisor lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close() //nolint:errcheck
		return nil, fmt.Errorf("supervisor already running")
	}
	return f, nil
}

func guardSupervisorSocketDir(dir string) {
	if !isTestBinary() {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	hostGC := filepath.Join(home, ".gc")
	if strings.HasPrefix(dir, hostGC+string(filepath.Separator)) || dir == hostGC {
		panic("supervisorSocketPath: refusing to connect to host supervisor socket during tests")
	}
}

func supervisorSocketPathForDir(dir string) string {
	guardSupervisorSocketDir(dir)
	return filepath.Join(dir, "supervisor.sock")
}

func supervisorSocketPathCandidates() []string {
	paths := []string{supervisorSocketPathForDir(supervisor.RuntimeDir())}
	defaultPath := supervisorSocketPathForDir(supervisor.DefaultHome())
	if defaultPath != paths[0] {
		paths = append(paths, defaultPath)
	}
	return paths
}

// supervisorSocketPath returns the path to the supervisor control socket.
//
// Guard: in test binaries, the resolved path must not point to the host's
// real runtime directory. The DefaultHome/RuntimeDir guards catch most
// cases, but this adds defense-in-depth for the socket specifically.
func supervisorSocketPath() string {
	return supervisorSocketPathCandidates()[0]
}

// startSupervisorSocket creates a Unix domain socket at the given path
// and handles ping/stop commands. Unlike startControllerSocket (which
// constructs its own path), this binds to the exact path provided.
type reconcileRequest struct {
	done chan struct{}
}

var (
	supervisorReloadQueueTimeout = 5 * time.Second
	supervisorReloadWaitTimeout  = 5 * time.Minute
)

// shutdownState tracks the supervisor's shutdown progress so socket
// handlers can report the final result to --wait clients. done is closed
// when shutdown has finished (successful or not). err is populated (may
// be nil on clean shutdown) before done is closed.
type shutdownState struct {
	done chan struct{}
	err  atomic.Pointer[shutdownResult]
}

type shutdownResult struct {
	err error
}

func newShutdownState() *shutdownState {
	return &shutdownState{done: make(chan struct{})}
}

// finish records the shutdown result and closes done. Safe to call once.
func (s *shutdownState) finish(err error) {
	s.err.Store(&shutdownResult{err: err})
	close(s.done)
}

func startSupervisorSocket(sockPath string, cancelFn context.CancelFunc, reconcileCh chan reconcileRequest, shut *shutdownState) (net.Listener, error) {
	os.Remove(sockPath) //nolint:errcheck // remove stale socket from previous crash
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listening on supervisor socket: %w", err)
	}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				// Permanent close — exit loop.
				if errors.Is(err, net.ErrClosed) {
					return
				}
				// Transient error — log and continue.
				fmt.Fprintf(os.Stderr, "gc supervisor: socket accept: %v\n", err) //nolint:errcheck
				continue
			}
			go handleSupervisorConn(conn, cancelFn, reconcileCh, shut)
		}
	}()
	return lis, nil
}

// handleSupervisorConn reads from a connection and dispatches commands.
// Supported: "stop" (shutdown), "ping" (liveness check, returns PID),
// "reload" (trigger immediate reconciliation of all cities).
//
// For "stop", the handler first sends "ok\n" (backward compatible ACK),
// then — if the client keeps the connection open — blocks until shutdown
// completes and sends a second line "done:ok\n" or "done:err:<detail>\n"
// so --wait clients can distinguish clean shutdown from partial failure.
func handleSupervisorConn(conn net.Conn, cancelFn context.CancelFunc, reconcileCh chan reconcileRequest, shut *shutdownState) {
	defer conn.Close()                                     //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(60 * time.Second)) //nolint:errcheck
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}
	switch scanner.Text() {
	case "stop":
		handleSupervisorStop(conn, cancelFn, shut)
	case "ping":
		fmt.Fprintf(conn, "%d\n", os.Getpid()) //nolint:errcheck
	case "reload":
		handleSupervisorReload(conn, reconcileCh)
	}
}

func handleSupervisorStop(conn net.Conn, cancelFn context.CancelFunc, shut *shutdownState) {
	cancelFn()
	if _, err := conn.Write([]byte("ok\n")); err != nil || shut == nil {
		return
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Minute)) //nolint:errcheck
	select {
	case <-shut.done:
	case <-time.After(5 * time.Minute):
		return
	}
	writeSupervisorStopResult(conn, shut.err.Load())
}

func writeSupervisorStopResult(conn net.Conn, res *shutdownResult) {
	if res == nil || res.err == nil {
		conn.Write([]byte("done:ok\n")) //nolint:errcheck
		return
	}
	msg := strings.ReplaceAll(res.err.Error(), "\n", "; ")
	fmt.Fprintf(conn, "done:err:%s\n", msg) //nolint:errcheck
}

func handleSupervisorReload(conn net.Conn, reconcileCh chan reconcileRequest) {
	req := reconcileRequest{done: make(chan struct{})}
	select {
	case reconcileCh <- req:
	case <-time.After(supervisorReloadQueueTimeout):
		conn.Write([]byte("busy\n")) //nolint:errcheck
		return
	}
	select {
	case <-req.done:
		conn.Write([]byte("ok\n")) //nolint:errcheck
	case <-time.After(supervisorReloadWaitTimeout):
		conn.Write([]byte("timeout\n")) //nolint:errcheck
	}
}

// supervisorAlive checks whether the supervisor is running by pinging
// the control socket. Returns the PID if alive, 0 otherwise.
func supervisorAlive() int {
	_, pid := runningSupervisorSocket()
	return pid
}

func runningSupervisorSocket() (string, int) {
	for _, sockPath := range supervisorSocketPathCandidates() {
		if pid := supervisorAliveAtPath(sockPath); pid != 0 {
			return sockPath, pid
		}
	}
	return "", 0
}

func supervisorAliveAtPath(sockPath string) int {
	return supervisorAliveAtPathUntil(sockPath, time.Now().Add(3*time.Second))
}

// supervisorAliveAtPathUntil is supervisorAliveAtPath with a total budget.
// Dial and read timeouts are each capped to the remaining time before
// deadline so a wedged socket cannot stretch the probe beyond the caller's
// wait budget.
func supervisorAliveAtPathUntil(sockPath string, deadline time.Time) int {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	dialTimeout := 500 * time.Millisecond
	if dialTimeout > remaining {
		dialTimeout = remaining
	}
	conn, err := net.DialTimeout("unix", sockPath, dialTimeout)
	if err != nil {
		return 0
	}
	defer conn.Close()           //nolint:errcheck
	conn.Write([]byte("ping\n")) //nolint:errcheck
	readDeadline := time.Now().Add(2 * time.Second)
	if readDeadline.After(deadline) {
		readDeadline = deadline
	}
	conn.SetReadDeadline(readDeadline) //nolint:errcheck
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || n == 0 {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		return 0
	}
	return pid
}

// stopSupervisor sends a stop command to the running supervisor and returns
// as soon as the supervisor acknowledges. Shutdown continues asynchronously.
// Callers that need to block until the supervisor process has actually
// exited should use stopSupervisorWithWait(stdout, stderr, true, timeout).
func stopSupervisor(stdout, stderr io.Writer) int {
	return stopSupervisorWithWait(stdout, stderr, false, 0)
}

// stopSupervisorWithWait is stopSupervisor with an optional wait-for-exit
// phase. When wait is true, after the supervisor ACKs the stop command the
// function keeps the control connection open and reads the post-shutdown
// status line (done:ok or done:err:<detail>) that runSupervisor emits once
// every managed city has quiesced. If the supervisor predates that protocol
// or drops the connection early, we fall back to polling the socket until
// it stops answering. This is the shape tests and shell scripts want: on
// return, the supervisor has fully shut down and any failure is visible.
//
// It also unloads the platform service (without removing the unit file) so
// launchd/systemd doesn't immediately restart the supervisor.
func stopSupervisorWithWait(stdout, stderr io.Writer, wait bool, waitTimeout time.Duration) int {
	// Unload the platform service first so the service manager doesn't
	// restart the supervisor after we send the stop command.
	unloadSupervisorService()

	sockPath, conn, reader, ok := openSupervisorStopConnection(stderr)
	if !ok {
		return 1
	}
	defer conn.Close() //nolint:errcheck
	if !sendSupervisorStopRequest(conn, reader, stderr) {
		return 1
	}
	fmt.Fprintln(stdout, "Supervisor stopping...") //nolint:errcheck
	if !wait {
		return 0
	}
	if waitTimeout <= 0 {
		waitTimeout = 30 * time.Second
	}
	return waitForSupervisorShutdown(conn, reader, sockPath, waitTimeout, stdout, stderr)
}

func openSupervisorStopConnection(stderr io.Writer) (string, net.Conn, *bufio.Reader, bool) {
	sockPath, _ := runningSupervisorSocket()
	if sockPath == "" {
		fmt.Fprintln(stderr, "gc supervisor stop: supervisor is not running") //nolint:errcheck
		return "", nil, nil, false
	}
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "gc supervisor stop: supervisor is not running") //nolint:errcheck
		return "", nil, nil, false
	}
	return sockPath, conn, bufio.NewReader(conn), true
}

func sendSupervisorStopRequest(conn net.Conn, reader *bufio.Reader, stderr io.Writer) bool {
	conn.Write([]byte("stop\n"))                           //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	ackLine, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(ackLine) != "ok" {
		fmt.Fprintln(stderr, "gc supervisor stop: no acknowledgment from supervisor") //nolint:errcheck
		return false
	}
	return true
}

func waitForSupervisorShutdown(conn net.Conn, reader *bufio.Reader, sockPath string, waitTimeout time.Duration, stdout, stderr io.Writer) int {
	deadline := time.Now().Add(waitTimeout)
	conn.SetReadDeadline(deadline) //nolint:errcheck
	statusLine, statusErr := reader.ReadString('\n')
	if statusErr == nil {
		return handleSupervisorStatusLine(statusLine, sockPath, deadline, stdout, stderr)
	}
	// Older supervisor binaries close without a done:* line. Other read
	// errors also fall through to the socket poll, which reports timeout.
	return finishSupervisorStopWait(sockPath, deadline, stdout, stderr)
}

func handleSupervisorStatusLine(statusLine, sockPath string, deadline time.Time, stdout, stderr io.Writer) int {
	line := strings.TrimSpace(statusLine)
	switch {
	case line == "done:ok":
		if err := waitForSupervisorExitUntil(sockPath, time.Now().Add(5*time.Second)); err != nil {
			fmt.Fprintf(stderr, "gc supervisor stop: %v\n", err) //nolint:errcheck
			return 1
		}
		fmt.Fprintln(stdout, "Supervisor stopped.") //nolint:errcheck
		return 0
	case strings.HasPrefix(line, "done:err:"):
		fmt.Fprintf(stderr, "gc supervisor stop: %s\n", strings.TrimPrefix(line, "done:err:")) //nolint:errcheck
		return 1
	default:
		fmt.Fprintf(stderr, "gc supervisor stop: unexpected status %q\n", line) //nolint:errcheck
		if err := waitForSupervisorExitUntil(sockPath, deadline); err != nil {
			fmt.Fprintf(stderr, "gc supervisor stop: %v\n", err) //nolint:errcheck
			return 1
		}
		return 1
	}
}

func finishSupervisorStopWait(sockPath string, deadline time.Time, stdout, stderr io.Writer) int {
	if err := waitForSupervisorExitUntil(sockPath, deadline); err != nil {
		fmt.Fprintf(stderr, "gc supervisor stop: %v\n", err) //nolint:errcheck
		return 1
	}
	fmt.Fprintln(stdout, "Supervisor stopped.") //nolint:errcheck
	return 0
}

// waitForSupervisorExitUntil polls the supervisor socket until it stops
// answering (i.e., supervisorAliveAtPathUntil returns 0), or until the
// absolute deadline elapses. Each probe is capped to the remaining budget
// so a half-open socket cannot stretch the total wait past the deadline.
// The original total budget is reconstructed for the timeout error so
// operators can see which budget was exhausted in CI logs.
func waitForSupervisorExitUntil(sockPath string, deadline time.Time) error {
	startBudget := time.Until(deadline)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for supervisor at %s to exit", startBudget, sockPath)
		}
		if supervisorAliveAtPathUntil(sockPath, deadline) == 0 {
			return nil
		}
		remaining := time.Until(deadline)
		sleep := 100 * time.Millisecond
		if sleep > remaining {
			sleep = remaining
		}
		if sleep <= 0 {
			continue
		}
		time.Sleep(sleep)
	}
}

// supervisorStatus checks and reports whether the supervisor is running.
func supervisorStatus(stdout, _ io.Writer) int {
	pid := supervisorAlive()
	if pid > 0 {
		fmt.Fprintf(stdout, "Supervisor is running (PID %d)\n", pid) //nolint:errcheck
		return 0
	}
	fmt.Fprintln(stdout, "Supervisor is not running") //nolint:errcheck
	return 1
}

func newSupervisorReloadCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reload",
		Short: "Trigger immediate reconciliation of all cities",
		Long: `Send a reload signal to the running supervisor, causing it to
immediately re-read the registry and reconcile all cities. Use this
after killing a child process to force the supervisor to detect the
change and restart it without waiting for the next patrol tick.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if reloadSupervisor(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	return cmd
}

// reloadSupervisor sends a reload command to the running supervisor.
func reloadSupervisor(stdout, stderr io.Writer) int {
	sockPath, _ := runningSupervisorSocket()
	if sockPath == "" {
		fmt.Fprintln(stderr, "gc supervisor reload: supervisor is not running; start it with 'gc supervisor start'") //nolint:errcheck
		return 1
	}
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "gc supervisor reload: supervisor is not running; start it with 'gc supervisor start'") //nolint:errcheck
		return 1
	}
	defer conn.Close()                                                                //nolint:errcheck
	conn.Write([]byte("reload\n"))                                                    //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(supervisorReloadWaitTimeout + 5*time.Second)) //nolint:errcheck
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	resp := strings.TrimSpace(string(buf[:n]))
	switch resp {
	case "ok":
		fmt.Fprintln(stdout, "Reconciliation triggered.") //nolint:errcheck
		return 0
	case "busy":
		fmt.Fprintln(stderr, "gc supervisor reload: reconcile queue is busy; try again shortly") //nolint:errcheck
		return 1
	case "timeout":
		fmt.Fprintln(stderr, "gc supervisor reload: reconcile did not finish before timeout") //nolint:errcheck
		return 1
	}
	fmt.Fprintln(stderr, "gc supervisor reload: supervisor not responding (may be shutting down); try 'gc supervisor start'") //nolint:errcheck
	return 1
}

// managedCity tracks a running CityRuntime inside the supervisor.
type managedCity struct {
	cr         *CityRuntime
	name       string // city name at launch — used for name-drift detection
	started    bool
	status     string
	cancel     context.CancelFunc
	done       chan struct{} // closed when the city goroutine exits
	closer     io.Closer     // FileRecorder (or nil); closed on city stop
	tombstoned atomic.Bool   // set before Remove() in shutdown paths for teardown safety
}

// deleteManagedCityIfCurrent prevents a stale city goroutine from removing
// a replacement city that has already been published at the same path.
func deleteManagedCityIfCurrent(cities map[string]*managedCity, path string, current *managedCity) bool {
	if published, ok := cities[path]; ok && published == current {
		delete(cities, path)
		return true
	}
	return false
}

// managedCityStopTimeout returns the grace period for a city stop.
// Only ShutdownTimeoutDuration is used — startup and drift-drain timeouts
// are intentionally excluded because they govern unrelated lifecycle phases.
// The 5s nil-config fallback matches ShutdownTimeoutDuration's own default.
func managedCityStopTimeout(mc *managedCity) time.Duration {
	if mc == nil || mc.cr == nil || mc.cr.cfg == nil {
		return 5 * time.Second
	}
	return mc.cr.cfg.Daemon.ShutdownTimeoutDuration()
}

// stopManagedCity cancels a city's context, waits up to its configured
// grace period for it to exit, forces shutdown if it doesn't, and then
// closes the bead provider and file recorder. It returns a non-nil error
// when the city did not exit cleanly within the budget. Stderr still
// receives a trace line for operability; the returned error is for
// callers (runSupervisor) that need to aggregate shutdown status.
//
// The forced shutdown runs asynchronously so an in-flight CityRuntime.shutdown
// that is wedged on an unresponsive backend (bd list / ListRunning) cannot
// block the forced-stop timeout select inside shutdownOnce (#5256).
func stopManagedCity(mc *managedCity, cityPath string, stderr io.Writer) error {
	if mc == nil {
		return nil
	}
	mc.cancel()
	timeout := managedCityStopTimeout(mc)
	stopErr, stopped := waitManagedCityExit(mc, timeout, stderr)
	if !stopped {
		forced := forceManagedCityStop(mc)
		stopErr = waitForcedManagedCityExit(mc, forced, timeout, stderr, stopErr)
	}
	cleanupManagedCity(mc, cityPath, stderr)
	return stopErr
}

func waitManagedCityExit(mc *managedCity, timeout time.Duration, stderr io.Writer) (error, bool) {
	if timeout <= 0 {
		return nil, false
	}
	select {
	case <-mc.done:
		return nil, true
	case <-time.After(timeout):
		fmt.Fprintf(stderr, "gc supervisor: city '%s' did not exit within %s after cancel; forcing shutdown\n", mc.name, timeout) //nolint:errcheck
		return fmt.Errorf("city %q did not exit within %s after cancel", mc.name, timeout), false
	}
}

func forceManagedCityStop(mc *managedCity) <-chan struct{} {
	if mc.cr == nil {
		return nil
	}
	return mc.cr.forceShutdownAsync()
}

func waitForcedManagedCityExit(mc *managedCity, forced <-chan struct{}, timeout time.Duration, stderr io.Writer, stopErr error) error {
	if timeout <= 0 {
		if forced != nil {
			<-forced
		}
		return stopErr
	}
	select {
	case <-mc.done:
		// Forced shutdown completed before the second timeout.
		return nil
	case <-time.After(timeout):
		fmt.Fprintf(stderr, "gc supervisor: city '%s' did not exit within %s after forced shutdown\n", mc.name, timeout) //nolint:errcheck
		return fmt.Errorf("city %q did not exit within %s after forced shutdown", mc.name, timeout)
	}
}

func cleanupManagedCity(mc *managedCity, cityPath string, stderr io.Writer) {
	if err := shutdownBeadsProvider(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': bead store: %v\n", mc.name, err) //nolint:errcheck
	}
	if mc.closer != nil {
		mc.closer.Close() //nolint:errcheck
	}
}

// runSupervisor is the main supervisor loop. It acquires the lock,
// starts a control socket, reads the registry, starts CityRuntimes,
// and runs until canceled.
func runSupervisor(stdout, stderr io.Writer) int {
	if pid := supervisorAlive(); pid != 0 {
		fmt.Fprintf(stderr, "gc supervisor: supervisor already running (PID %d)\n", pid) //nolint:errcheck
		return 1
	}

	lock, err := acquireSupervisorLock()
	if err != nil {
		fmt.Fprintf(stderr, "gc supervisor: %v\n", err) //nolint:errcheck
		return 1
	}
	defer lock.Close() //nolint:errcheck

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reconcileCh := make(chan reconcileRequest, 1)
	sigCh := startSupervisorSignalHandler(ctx, cancel, reconcileCh, stderr)
	defer signal.Stop(sigCh)

	supCfg, err := supervisor.LoadConfig(supervisor.ConfigPath())
	if err != nil {
		fmt.Fprintf(stderr, "gc supervisor: config: %v\n", err) //nolint:errcheck
		return 1
	}

	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	registry := newCityRegistry()
	apiState, ok := startSupervisorAPI(supCfg, registry, stdout, stderr)
	if !ok {
		return 1
	}
	defer shutdownSupervisorAPI(apiState)

	controlState, ok := startSupervisorControl(cancel, reconcileCh, stderr)
	if !ok {
		return 1
	}
	defer shutdownSupervisorControl(controlState)

	fmt.Fprintln(stdout, "Supervisor started.") //nolint:errcheck
	state := &supervisorLoopState{ctx: ctx, supCfg: supCfg, reg: reg, registry: registry, reconcileCh: reconcileCh, shut: controlState.shut}
	return runSupervisorLoop(state, stdout, stderr)
}

func startSupervisorSignalHandler(ctx context.Context, cancel context.CancelFunc, reconcileCh chan reconcileRequest, stderr io.Writer) chan os.Signal {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go supervisorSignalLoop(ctx, cancel, reconcileCh, sigCh, stderr)
	return sigCh
}

func supervisorSignalLoop(ctx context.Context, cancel context.CancelFunc, reconcileCh chan reconcileRequest, sigCh chan os.Signal, stderr io.Writer) {
	for {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				fmt.Fprintln(stderr, "SIGHUP received, triggering reconciliation...") //nolint:errcheck
				select {
				case reconcileCh <- reconcileRequest{}:
				default:
				}
				continue
			}
			cancel()
			return
		case <-ctx.Done():
			return
		}
	}
}

type supervisorAPIRuntime struct {
	mux   *api.SupervisorMux
	pprof *http.Server
}

func startSupervisorAPI(supCfg supervisor.Config, registry *cityRegistry, stdout, stderr io.Writer) (*supervisorAPIRuntime, bool) {
	bind := supCfg.Supervisor.BindOrDefault()
	port := supCfg.Supervisor.PortOrDefault()
	nonLocal := bind != "127.0.0.1" && bind != "localhost" && bind != "::1"
	readOnly := nonLocal && !supCfg.Supervisor.AllowMutations
	if readOnly {
		fmt.Fprintf(stderr, "gc supervisor: binding to %s — mutation endpoints disabled (non-localhost)\n", bind) //nolint:errcheck
	}
	buildVersion, _, _ := buildMetadata()
	state := &supervisorAPIRuntime{mux: api.NewSupervisorMux(registry, NewInitializer(), readOnly, buildVersion, time.Now())}
	pprofSrv, pprofErr := api.StartPprof("")
	if pprofErr != nil {
		fmt.Fprintf(stderr, "gc supervisor: pprof: %v\n", pprofErr) //nolint:errcheck
	}
	state.pprof = pprofSrv
	addr := net.JoinHostPort(bind, strconv.Itoa(port))
	apiLis, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "gc supervisor: api: listen %s failed: %v\n", addr, err) //nolint:errcheck
		shutdownSupervisorAPI(state)
		return nil, false
	}
	go serveSupervisorAPI(state.mux, apiLis, stderr)
	fmt.Fprintf(stdout, "Supervisor API listening on http://%s\n", addr) //nolint:errcheck
	return state, true
}

func serveSupervisorAPI(mux *api.SupervisorMux, lis net.Listener, stderr io.Writer) {
	if err := mux.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "gc supervisor: api: %v\n", err) //nolint:errcheck
	}
}

func shutdownSupervisorAPI(state *supervisorAPIRuntime) {
	if state == nil {
		return
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if state.mux != nil {
		state.mux.Shutdown(shutCtx) //nolint:errcheck
	}
	cancel()
	if state.pprof != nil {
		pprofCtx, pprofCancel := context.WithTimeout(context.Background(), 2*time.Second)
		state.pprof.Shutdown(pprofCtx) //nolint:errcheck
		pprofCancel()
	}
}

type supervisorControlRuntime struct {
	lis      net.Listener
	sockPath string
	shut     *shutdownState
}

func startSupervisorControl(cancel context.CancelFunc, reconcileCh chan reconcileRequest, stderr io.Writer) (*supervisorControlRuntime, bool) {
	sockPath := supervisorSocketPath()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		fmt.Fprintf(stderr, "gc supervisor: creating socket dir: %v\n", err) //nolint:errcheck
		return nil, false
	}
	shut := newShutdownState()
	lis, err := startSupervisorSocket(sockPath, cancel, reconcileCh, shut)
	if err != nil {
		fmt.Fprintf(stderr, "gc supervisor: %v\n", err) //nolint:errcheck
		return nil, false
	}
	return &supervisorControlRuntime{lis: lis, sockPath: sockPath, shut: shut}, true
}

func shutdownSupervisorControl(state *supervisorControlRuntime) {
	if state == nil {
		return
	}
	select {
	case <-state.shut.done:
	default:
		state.shut.finish(fmt.Errorf("supervisor exited before shutdown aggregation"))
	}
	time.Sleep(500 * time.Millisecond)
	state.lis.Close()         //nolint:errcheck
	os.Remove(state.sockPath) //nolint:errcheck
}

type supervisorLoopState struct {
	ctx         context.Context
	supCfg      supervisor.Config
	reg         *supervisor.Registry
	registry    *cityRegistry
	reconcileCh chan reconcileRequest
	shut        *shutdownState
}

func runSupervisorLoop(state *supervisorLoopState, stdout, stderr io.Writer) int {
	ticker := time.NewTicker(state.supCfg.Supervisor.PatrolIntervalDuration())
	defer ticker.Stop()
	safeSupervisorReconcile(state, stdout, stderr)
	for {
		select {
		case <-ticker.C:
			safeSupervisorReconcile(state, stdout, stderr)
		case req := <-state.reconcileCh:
			safeSupervisorReconcile(state, stdout, stderr)
			pokeRunningCities(state.registry)
			if req.done != nil {
				close(req.done)
			}
		case <-state.ctx.Done():
			return shutdownSupervisorCities(state, stdout, stderr)
		}
	}
}

func safeSupervisorReconcile(state *supervisorLoopState, stdout, stderr io.Writer) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(stderr, "gc supervisor: reconcile panicked: %v\n", r) //nolint:errcheck
		}
	}()
	reconcileCities(state.reg, state.registry, state.supCfg.Publication, stdout, stderr)
}

func pokeRunningCities(registry *cityRegistry) {
	for _, v := range registry.Snapshot().all {
		if v.Started && v.cs != nil {
			v.cs.Poke()
		}
	}
}

func shutdownSupervisorCities(state *supervisorLoopState, stdout, stderr io.Writer) int {
	toStop := collectSupervisorCities(state.registry)
	stopFailures := stopSupervisorCities(toStop, stdout, stderr)
	shutErr := supervisorShutdownError(stopFailures, stderr)
	state.shut.finish(shutErr)
	fmt.Fprintln(stdout, "Supervisor stopped.") //nolint:errcheck
	return 0
}

func collectSupervisorCities(registry *cityRegistry) map[string]*managedCity {
	var toStop map[string]*managedCity
	registry.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		toStop = make(map[string]*managedCity, len(cities))
		for k, v := range cities {
			v.tombstoned.Store(true)
			toStop[k] = v
			delete(cities, k)
		}
	})
	return toStop
}

func stopSupervisorCities(toStop map[string]*managedCity, stdout, stderr io.Writer) []string {
	var failures []string
	for name, mc := range toStop {
		fmt.Fprintf(stdout, "Stopping city '%s'...\n", name) //nolint:errcheck
		if err := stopManagedCity(mc, name, stderr); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %s", name, err.Error()))
			fmt.Fprintf(stdout, "City '%s' stop reported error (see stderr).\n", name) //nolint:errcheck
			continue
		}
		fmt.Fprintf(stdout, "City '%s' stopped.\n", name) //nolint:errcheck
	}
	return failures
}

func supervisorShutdownError(stopFailures []string, stderr io.Writer) error {
	if len(stopFailures) == 0 {
		return nil
	}
	shutErr := fmt.Errorf("%d cities did not shut down cleanly: %s", len(stopFailures), strings.Join(stopFailures, "; "))
	fmt.Fprintf(stderr, "gc supervisor: %v\n", shutErr) //nolint:errcheck
	return shutErr
}

// panicRecord tracks consecutive panic count and next-eligible-restart time
// for crash-loop backoff on consistently-failing cities.
type panicRecord struct {
	count   int
	backoff time.Time // don't restart until after this time
}

// initFailRecord tracks consecutive initialization failure count and
// backoff for cities that fail prepareCityForSupervisor or config load.
// The configMod field lets us reset backoff when the user fixes their config.
type initFailRecord struct {
	count     int
	backoff   time.Time
	configMod time.Time // mtime of city.toml at last failure
	lastError string    // last error message for user-facing feedback
}

// reconcileCities compares the registry against running cities and
// starts/stops as needed. All state access goes through the cityRegistry.
func reconcileCities(
	reg *supervisor.Registry,
	cr *cityRegistry,
	publication supervisor.PublicationConfig,
	stdout, stderr io.Writer,
) {
	_, toStart, ok := prepareSupervisorCities(reg, cr, stdout, stderr)
	if !ok {
		return
	}
	for _, entry := range toStart {
		startSupervisorCity(entry, cr, publication, stdout, stderr)
	}
}

func prepareSupervisorCities(
	reg *supervisor.Registry,
	cr *cityRegistry,
	stdout, stderr io.Writer,
) (map[string]supervisor.CityEntry, []supervisor.CityEntry, bool) {
	entries, err := reg.List()
	if err != nil {
		fmt.Fprintf(stderr, "gc supervisor: registry: %v\n", err) //nolint:errcheck
		return nil, nil, false
	}
	desired := desiredSupervisorCities(entries)
	stopUnregisteredSupervisorCities(desired, cr, stdout, stderr)
	clearStaleSupervisorBackoff(desired, cr)
	restartDriftedSupervisorCities(desired, cr, stdout, stderr)
	toStart := collectSupervisorStartEntries(desired, cr)
	return desired, toStart, true
}

func desiredSupervisorCities(entries []supervisor.CityEntry) map[string]supervisor.CityEntry {
	desired := make(map[string]supervisor.CityEntry, len(entries))
	for _, entry := range entries {
		desired[entry.Path] = entry
	}
	return desired
}

type supervisorCityStop struct {
	path string
	city *managedCity
}

func collectUnregisteredSupervisorCities(desired map[string]supervisor.CityEntry, cr *cityRegistry) []supervisorCityStop {
	var stopped []supervisorCityStop
	cr.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		for path, city := range cities {
			if _, ok := desired[path]; ok {
				continue
			}
			city.tombstoned.Store(true)
			stopped = append(stopped, supervisorCityStop{path: path, city: city})
			delete(cities, path)
		}
	})
	return stopped
}

func stopUnregisteredSupervisorCities(desired map[string]supervisor.CityEntry, cr *cityRegistry, stdout, stderr io.Writer) {
	for _, item := range collectUnregisteredSupervisorCities(desired, cr) {
		cityName := item.city.name
		if cityName == "" {
			cityName = filepath.Base(item.path)
		}
		fmt.Fprintf(stdout, "Unregistered city '%s', stopping...\n", cityName) //nolint:errcheck
		stopErr := stopManagedCity(item.city, item.path, stderr)
		clearSupervisorBackoff(cr, item.path)
		emitSupervisorUnregisterEvent(item.path, cityName, stopErr, stdout, stderr)
	}
}

func clearSupervisorBackoff(cr *cityRegistry, path string) {
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		panicHistory map[string]*panicRecord,
	) {
		delete(panicHistory, path)
		delete(initFailures, path)
	})
}

func emitSupervisorUnregisterEvent(path, cityName string, stopErr error, stdout, stderr io.Writer) {
	evType := events.CityUnregistered
	var payload []byte
	if stopErr == nil {
		fmt.Fprintf(stdout, "City '%s' stopped.\n", cityName) //nolint:errcheck
		payload, _ = json.Marshal(api.CityUnregisteredPayload{Name: cityName, Path: path})
	} else {
		evType = events.CityUnregisterFailed
		payload, _ = json.Marshal(api.CityUnregisterFailedPayload{Name: cityName, Path: path, Error: stopErr.Error()})
	}
	fr, err := events.NewFileRecorder(filepath.Join(path, ".gc", "events.jsonl"), stderr)
	if err != nil {
		return
	}
	fr.Record(events.Event{Type: evType, Actor: "gc", Subject: cityName, Payload: payload})
	fr.Close() //nolint:errcheck // best-effort
}

func clearStaleSupervisorBackoff(desired map[string]supervisor.CityEntry, cr *cityRegistry) {
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		panicHistory map[string]*panicRecord,
	) {
		for path := range panicHistory {
			if _, ok := desired[path]; !ok {
				delete(panicHistory, path)
			}
		}
		for path := range initFailures {
			if _, ok := desired[path]; !ok {
				delete(initFailures, path)
			}
		}
	})
}

type supervisorNameDrift struct {
	path string
	city *managedCity
}

func collectSupervisorNameDrift(desired map[string]supervisor.CityEntry, cr *cityRegistry) []supervisorNameDrift {
	var drift []supervisorNameDrift
	cr.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		for path, city := range cities {
			entry, ok := desired[path]
			if !ok || entry.EffectiveName() == city.name {
				continue
			}
			drift = append(drift, supervisorNameDrift{path: path, city: city})
			delete(cities, path)
		}
	})
	return drift
}

func restartDriftedSupervisorCities(desired map[string]supervisor.CityEntry, cr *cityRegistry, stdout, stderr io.Writer) {
	for _, item := range collectSupervisorNameDrift(desired, cr) {
		fmt.Fprintf(stdout, "City name changed at '%s', restarting...\n", item.path) //nolint:errcheck
		_ = stopManagedCity(item.city, item.path, stderr)
	}
}

func collectSupervisorStartEntries(desired map[string]supervisor.CityEntry, cr *cityRegistry) []supervisor.CityEntry {
	var toStart []supervisor.CityEntry
	cr.ReadCallback(func(
		cities map[string]*managedCity,
		initStatus map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		for path, entry := range desired {
			if _, running := cities[path]; running {
				continue
			}
			if _, initializing := initStatus[path]; initializing {
				continue
			}
			toStart = append(toStart, entry)
		}
	})
	return toStart
}

type supervisorCityPreparation struct {
	path     string
	name     string
	tomlPath string
	cfg      *config.City
	prov     *config.Provenance
}

func prepareSupervisorCityStart(entry supervisor.CityEntry, cr *cityRegistry, stderr io.Writer) (*supervisorCityPreparation, bool) {
	path := entry.Path
	name := entry.EffectiveName()
	if supervisorCrashBackoffActive(path, cr) {
		return nil, false
	}
	tomlPath := filepath.Join(path, "city.toml")
	if previous := supervisorInitBackoff(path, cr); previous != nil {
		if !supervisorConfigChanged(tomlPath, previous) {
			return nil, false
		}
		clearSupervisorInitFailure(cr, path)
	}
	recordFailure := func(msg string) {
		recordSupervisorInitFailure(cr, path, tomlPath, name, msg, stderr)
	}
	if err := ensureLegacyNamedPacksCached(path); err != nil {
		recordFailure(fmt.Sprintf("fetching packs: %v", err))
		return nil, false
	}
	cfg, prov, err := loadSupervisorCityConfig(path)
	if err != nil {
		recordFailure(err.Error())
		return nil, false
	}
	emitSupervisorLoadCityConfigWarnings(stderr, path, prov)
	if liveName := cfg.Workspace.Name; liveName != "" && liveName != name {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': using registered name; city.toml workspace.name is %q\n", name, liveName) //nolint:errcheck
	}
	applyRuntimeCityIdentity(cfg, name)
	setSupervisorInitStatus(cr, path, name, "loading_config")
	progress := func(status string) {
		setSupervisorInitStatus(cr, path, name, status)
	}
	if err := prepareCityForSupervisor(path, name, cfg, stderr, progress); err != nil {
		clearSupervisorInitStatus(cr, path)
		emitSupervisorInitFailure(path, name, err, stderr)
		recordFailure(fmt.Sprintf("init: %v", err))
		return nil, false
	}
	return &supervisorCityPreparation{path: path, name: name, tomlPath: tomlPath, cfg: cfg, prov: prov}, true
}

func supervisorCrashBackoffActive(path string, cr *cityRegistry) bool {
	var active bool
	cr.ReadCallback(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		panicHistory map[string]*panicRecord,
	) {
		record := panicHistory[path]
		active = record != nil && time.Now().Before(record.backoff)
	})
	return active
}

func supervisorInitBackoff(path string, cr *cityRegistry) *initFailRecord {
	var previous *initFailRecord
	cr.ReadCallback(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		record := initFailures[path]
		if record == nil || !time.Now().Before(record.backoff) {
			return
		}
		copy := *record
		previous = &copy
	})
	return previous
}

func supervisorConfigChanged(tomlPath string, previous *initFailRecord) bool {
	if previous == nil {
		return false
	}
	info, err := os.Stat(tomlPath)
	return err == nil && info.ModTime().After(previous.configMod)
}

func clearSupervisorInitFailure(cr *cityRegistry, path string) {
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		delete(initFailures, path)
	})
}

func setSupervisorInitStatus(cr *cityRegistry, path, name, status string) {
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		initStatus map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		initStatus[path] = cityInitProgress{name: name, status: status}
	})
}

func clearSupervisorInitStatus(cr *cityRegistry, path string) {
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		initStatus map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		delete(initStatus, path)
	})
}

func emitSupervisorInitFailure(path, cityName string, initErr error, stderr io.Writer) {
	fr, err := events.NewFileRecorder(filepath.Join(path, ".gc", "events.jsonl"), stderr)
	if err != nil {
		return
	}
	payload, marshalErr := json.Marshal(api.CityInitFailedPayload{Name: cityName, Path: path, Error: initErr.Error()})
	if marshalErr == nil {
		fr.Record(events.Event{Type: events.CityInitFailed, Actor: "gc", Subject: cityName, Payload: payload})
	}
	fr.Close() //nolint:errcheck // best-effort
}

func recordSupervisorInitFailure(cr *cityRegistry, path, tomlPath, cityName, msg string, stderr io.Writer) {
	fmt.Fprintf(stderr, "gc supervisor: city '%s': %s (skipping)\n", cityName, msg) //nolint:errcheck
	var configMod time.Time
	if info, err := os.Stat(tomlPath); err == nil {
		configMod = info.ModTime()
	}
	cr.BatchUpdate(func(
		_ map[string]*managedCity,
		_ map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		record := initFailures[path]
		if record == nil {
			record = &initFailRecord{}
			initFailures[path] = record
		}
		record.count++
		exponent := record.count - 1
		if exponent > 5 {
			exponent = 5
		}
		delay := time.Duration(10<<exponent) * time.Second
		if delay > 5*time.Minute {
			delay = 5 * time.Minute
		}
		record.backoff = time.Now().Add(delay)
		record.configMod = configMod
		record.lastError = msg
		fmt.Fprintf(stderr, "gc supervisor: city '%s': init failure #%d, next retry in %s\n", cityName, record.count, delay) //nolint:errcheck
	})
}

func supervisorPostPrepareStep(cr *cityRegistry, path, cityName string, stderr io.Writer) func(string, func() error) error {
	return func(status string, fn func() error) error {
		setSupervisorInitStatus(cr, path, cityName, status)
		started := time.Now()
		err := fn()
		if dur := time.Since(started); dur > time.Second {
			fmt.Fprintf(stderr, "gc supervisor: city '%s': %s took %s\n", cityName, status, dur.Round(10*time.Millisecond)) //nolint:errcheck
		}
		return err
	}
}

type supervisorCityEventResources struct {
	rec       events.Recorder
	eventProv events.Provider
	file      *events.FileRecorder
}

func openSupervisorCityEventResources(path string, stderr io.Writer) supervisorCityEventResources {
	resources := supervisorCityEventResources{rec: events.Discard}
	fr, err := events.NewFileRecorder(filepath.Join(path, ".gc", "events.jsonl"), stderr)
	if err != nil {
		return resources
	}
	resources.rec = fr
	resources.eventProv = fr
	resources.file = fr
	return resources
}

type supervisorCityPoolInputs struct {
	dops              drainOps
	poolSessions      map[string]time.Duration
	poolDeathHandlers map[string]poolDeathInfo
}

type supervisorCityChannels struct {
	pokeCh              chan struct{}
	configDirty         *atomic.Bool
	reloadReqCh         chan reloadRequest
	cityCtx             context.Context
	cityCancel          context.CancelFunc
	done                chan struct{}
	convergenceReqCh    chan convergenceRequest
	controlDispatcherCh chan struct{}
}

type supervisorCityRuntimeInputs struct {
	pool         supervisorCityPoolInputs
	watchTargets []config.WatchTarget
	configRev    string
	channels     supervisorCityChannels
}

func buildSupervisorCityRuntimeInputs(cfg *config.City, prov *config.Provenance, cityName, path string, sp runtime.Provider, stderr io.Writer) supervisorCityRuntimeInputs {
	cityCtx, cityCancel := context.WithCancel(context.Background())
	return supervisorCityRuntimeInputs{
		pool: supervisorCityPoolInputs{
			dops:              newDrainOps(sp),
			poolSessions:      computePoolSessions(cfg, cityName, path, sp),
			poolDeathHandlers: computePoolDeathHandlers(cfg, cityName, path, sp, stderr),
		},
		watchTargets: config.WatchTargets(prov, cfg, path),
		configRev:    config.Revision(fsys.OSFS{}, prov, cfg, path),
		channels: supervisorCityChannels{
			pokeCh:              make(chan struct{}, 1),
			configDirty:         &atomic.Bool{},
			reloadReqCh:         make(chan reloadRequest),
			cityCtx:             cityCtx,
			cityCancel:          cityCancel,
			done:                make(chan struct{}),
			convergenceReqCh:    make(chan convergenceRequest, 16),
			controlDispatcherCh: make(chan struct{}, 1),
		},
	}
}

func buildSupervisorCityRuntime(
	prep supervisorCityPreparation,
	publication supervisor.PublicationConfig,
	sp runtime.Provider,
	events supervisorCityEventResources,
	inputs supervisorCityRuntimeInputs,
	cr *cityRegistry,
	stdout, stderr io.Writer,
) *CityRuntime {
	return newCityRuntime(func() CityRuntimeParams {
		p := CityRuntimeParams{}
		p.CityPath = prep.path
		p.CityName = prep.name
		p.TomlPath = prep.tomlPath
		p.WatchTargets = inputs.watchTargets
		p.ConfigRev = inputs.configRev
		p.ConfigDirty = inputs.channels.configDirty
		p.Cfg = prep.cfg
		p.SP = sp
		p.Publication = publication
		p.BuildFn = supervisorBuildAgentsFn(prep.path, prep.name, stderr)
		p.BuildFnWithSessionBeads = supervisorBuildAgentsFnWithSessionBeads(prep.path, prep.name, stderr)
		p.Dops = inputs.pool.dops
		p.Rec = events.rec
		p.PoolSessions = inputs.pool.poolSessions
		p.PoolDeathHandlers = inputs.pool.poolDeathHandlers
		p.ReloadReqCh = inputs.channels.reloadReqCh
		p.ConvergenceReqCh = inputs.channels.convergenceReqCh
		p.PokeCh = inputs.channels.pokeCh
		p.ControlDispatcherCh = inputs.channels.controlDispatcherCh
		p.OnStarted = func() {
			cr.UpdateCallback(prep.path, func(m *managedCity) {
				m.started = true
			})
		}
		p.OnStatus = func(status string) {
			cr.UpdateCallback(prep.path, func(m *managedCity) {
				m.status = status
			})
		}
		p.LogPrefix = "gc supervisor"
		p.Stdout = stdout
		p.Stderr = stderr
		return p
	}())
}

func openSupervisorControllerState(
	prep supervisorCityPreparation,
	sp runtime.Provider,
	events supervisorCityEventResources,
	inputs supervisorCityRuntimeInputs,
	cityRuntime *CityRuntime,
) *controllerState {
	cs := newControllerState(inputs.channels.cityCtx, prep.cfg, sp, events.eventProv, prep.name, prep.path)
	cs.ct = cityRuntime.crashTrack()
	cs.pokeCh = inputs.channels.pokeCh
	cs.configDirty = inputs.channels.configDirty
	cs.services = cityRuntime.svc
	cs.startBeadEventWatcher(inputs.channels.cityCtx)
	cityRuntime.setControllerState(cs)
	return cs
}

func createSupervisorSessionProvider(cfg *config.City, path string) (runtime.Provider, error) {
	providerName := effectiveProviderName(cfg.Session.Provider)
	ctx := sessionProviderContextForCity(cfg, path, providerName)
	snapshot := loadProviderSessionSnapshot(ctx)
	return newSessionProviderFromContextWithError(ctx, snapshot)
}

func prepareSupervisorCityProvider(runStep func(string, func() error) error, cfg *config.City, path string) (runtime.Provider, error) {
	var provider runtime.Provider
	err := runStep("creating_session_provider", func() error {
		resolved, err := createSupervisorSessionProvider(cfg, path)
		if err == nil {
			provider = resolved
		}
		return err
	})
	return provider, err
}

func checkSupervisorCityAgentImages(runStep func(string, func() error) error, provider runtime.Provider, cfg *config.City, stderr io.Writer) error {
	return runStep("checking_agent_images", func() error {
		return checkAgentImages(provider, cfg.Agents, stderr)
	})
}

type supervisorCityLaunchState struct {
	prep           supervisorCityPreparation
	registry       *cityRegistry
	inputs         supervisorCityRuntimeInputs
	eventResources supervisorCityEventResources
	cityRuntime    *CityRuntime
	managed        *managedCity
	stdout         io.Writer
	stderr         io.Writer
}

type supervisorCityLoopIdentity struct {
	name     string
	path     string
	sockPath string
}

type supervisorCityLoopResources struct {
	fileRecorder *events.FileRecorder
	listener     net.Listener
	sockInfo     os.FileInfo
	lock         *os.File
	cityRuntime  *CityRuntime
	cityContext  context.Context
	done         chan struct{}
}

type supervisorCityLoopState struct {
	identity  supervisorCityLoopIdentity
	resources supervisorCityLoopResources
	registry  *cityRegistry
	managed   *managedCity
	stderr    io.Writer
}

func cleanupSupervisorCityStart(state supervisorCityLaunchState, lock *os.File, listener net.Listener, sockPath string) {
	if listener != nil {
		listener.Close() //nolint:errcheck
	}
	if sockPath != "" {
		os.Remove(sockPath) //nolint:errcheck
	}
	if lock != nil {
		lock.Close() //nolint:errcheck
	}
	state.inputs.channels.cityCancel()
	state.cityRuntime.shutdown()
	if state.eventResources.file != nil {
		state.eventResources.file.Close() //nolint:errcheck
	}
	state.registry.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		delete(cities, state.prep.path)
	})
}

func abortSupervisorCityAlreadyRunning(state supervisorCityLaunchState) {
	clearSupervisorInitStatus(state.registry, state.prep.path)
	state.inputs.channels.cityCancel()
	state.cityRuntime.shutdown()
	if state.eventResources.file != nil {
		state.eventResources.file.Close() //nolint:errcheck
	}
}

func startSupervisorCitySocket(state supervisorCityLaunchState) (*os.File, net.Listener, string, error) {
	lock, err := acquireControllerLock(state.prep.path)
	if err != nil {
		return nil, nil, "", fmt.Errorf("controller lock: %w", err)
	}
	sockPath := filepath.Join(state.prep.path, ".gc", "controller.sock")
	listener, err := startControllerSocket(
		state.prep.path,
		state.inputs.channels.cityCancel,
		state.inputs.channels.configDirty,
		state.inputs.channels.reloadReqCh,
		state.inputs.channels.convergenceReqCh,
		state.inputs.channels.pokeCh,
		state.inputs.channels.controlDispatcherCh,
	)
	if err != nil {
		lock.Close() //nolint:errcheck // no socket to race with
		return nil, nil, "", fmt.Errorf("controller socket: %w", err)
	}
	return lock, listener, sockPath, nil
}

func writeSupervisorCityToken(state supervisorCityLaunchState) error {
	controllerToken, err := convergence.GenerateToken()
	if err != nil {
		return fmt.Errorf("controller token: %w", err)
	}
	_ = controllerToken // available for future waves via function parameters
	if err := convergence.WriteToken(state.prep.path, controllerToken); err != nil {
		return fmt.Errorf("controller token write: %w", err)
	}
	return nil
}

func removeSupervisorCitySocket(info os.FileInfo, sockPath string) {
	if info == nil {
		return
	}
	if current, err := os.Stat(sockPath); err == nil && os.SameFile(info, current) {
		os.Remove(sockPath) //nolint:errcheck
	}
}

func recordSupervisorCityExit(state supervisorCityLoopState) {
	state.registry.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		panicHistory map[string]*panicRecord,
	) {
		delete(panicHistory, state.identity.path)
		deleteManagedCityIfCurrent(cities, state.identity.path, state.managed)
	})
}

func recordSupervisorCityPanic(state supervisorCityLoopState, recovered any) {
	fmt.Fprintf(state.stderr, "gc supervisor: city '%s' panicked: %v\n", state.identity.name, recovered) //nolint:errcheck
	func() {
		defer func() { recover() }() //nolint:errcheck
		state.resources.cityRuntime.shutdown()
	}()
	if err := shutdownBeadsProvider(state.identity.path); err != nil {
		fmt.Fprintf(state.stderr, "gc supervisor: city '%s': bead store: %v\n", state.identity.name, err) //nolint:errcheck
	}
	if state.resources.fileRecorder != nil {
		state.resources.fileRecorder.Close() //nolint:errcheck
	}
	state.registry.BatchUpdate(func(
		cities map[string]*managedCity,
		_ map[string]cityInitProgress,
		_ map[string]*initFailRecord,
		panicHistory map[string]*panicRecord,
	) {
		pr := panicHistory[state.identity.path]
		if pr == nil {
			pr = &panicRecord{}
			panicHistory[state.identity.path] = pr
		}
		pr.count++
		exponent := pr.count - 1
		if exponent > 5 {
			exponent = 5 // prevent int overflow at high panic counts
		}
		delay := time.Duration(10<<exponent) * time.Second
		if delay > 5*time.Minute {
			delay = 5 * time.Minute
		}
		pr.backoff = time.Now().Add(delay)
		fmt.Fprintf(state.stderr, "gc supervisor: city '%s' panic #%d, next retry in %s\n", state.identity.name, pr.count, delay) //nolint:errcheck
		deleteManagedCityIfCurrent(cities, state.identity.path, state.managed)
	})
}

func finishSupervisorCityLoop(state supervisorCityLoopState, recovered any) {
	if recovered != nil {
		recordSupervisorCityPanic(state, recovered)
	} else {
		recordSupervisorCityExit(state)
	}
	close(state.resources.done)
}

func runSupervisorCityLoop(state supervisorCityLoopState) {
	defer func() {
		finishSupervisorCityLoop(state, recover())
	}()
	defer state.resources.lock.Close()                 //nolint:errcheck // release controller lock (last released)
	defer convergence.RemoveToken(state.identity.path) //nolint:errcheck // best-effort cleanup
	defer removeSupervisorCitySocket(state.resources.sockInfo, state.identity.sockPath)
	defer state.resources.listener.Close() //nolint:errcheck // close listener (after socket removal)
	defer telemetry.RecordControllerLifecycle(context.Background(), "stopped")
	state.resources.cityRuntime.run(state.resources.cityContext)
}

func launchSupervisorCity(state supervisorCityLaunchState) {
	path := state.prep.path
	cityName := state.prep.name
	if publishManagedCity(state.registry, path, state.managed) {
		abortSupervisorCityAlreadyRunning(state)
		return
	}

	lock, listener, sockPath, err := startSupervisorCitySocket(state)
	if err != nil {
		fmt.Fprintf(state.stderr, "gc supervisor: city '%s': %v\n", cityName, err) //nolint:errcheck
		cleanupSupervisorCityStart(state, lock, listener, sockPath)
		recordSupervisorInitFailure(state.registry, path, state.prep.tomlPath, cityName, err.Error(), state.stderr)
		return
	}
	if err := writeSupervisorCityToken(state); err != nil {
		fmt.Fprintf(state.stderr, "gc supervisor: city '%s': %v\n", cityName, err) //nolint:errcheck
		cleanupSupervisorCityStart(state, lock, listener, sockPath)
		recordSupervisorInitFailure(state.registry, path, state.prep.tomlPath, cityName, err.Error(), state.stderr)
		return
	}

	sockInfo, _ := os.Stat(sockPath)
	if ul, ok := listener.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	go runSupervisorCityLoop(supervisorCityLoopState{
		identity: supervisorCityLoopIdentity{name: cityName, path: path, sockPath: sockPath},
		resources: supervisorCityLoopResources{
			fileRecorder: state.eventResources.file,
			listener:     listener,
			sockInfo:     sockInfo,
			lock:         lock,
			cityRuntime:  state.cityRuntime,
			cityContext:  state.inputs.channels.cityCtx,
			done:         state.inputs.channels.done,
		},
		registry: state.registry,
		managed:  state.managed,
		stderr:   state.stderr,
	})

	state.eventResources.rec.Record(events.Event{Type: events.ControllerStarted, Actor: "gc"})
	readyPayload, readyErr := json.Marshal(api.CityReadyPayload{Name: cityName, Path: path})
	if readyErr == nil {
		state.eventResources.rec.Record(events.Event{
			Type:    events.CityReady,
			Actor:   "gc",
			Subject: cityName,
			Payload: readyPayload,
		})
	}
	telemetry.RecordControllerLifecycle(context.Background(), "started")
	fmt.Fprintf(state.stdout, "Launching city '%s' (%s)\n", cityName, path) //nolint:errcheck
}

func startSupervisorCity(entry supervisor.CityEntry, cr *cityRegistry, publication supervisor.PublicationConfig, stdout, stderr io.Writer) {
	prep, ok := prepareSupervisorCityStart(entry, cr, stderr)
	if !ok {
		return
	}
	path, name, tomlPath := prep.path, prep.name, prep.tomlPath
	cfg, prov := prep.cfg, prep.prov
	cityName := name
	runPostPrepareStep := supervisorPostPrepareStep(cr, path, cityName, stderr)
	recordInitFailure := func(failedCityName, msg string) {
		recordSupervisorInitFailure(cr, path, tomlPath, failedCityName, msg, stderr)
	}

	// Warn if city has its own API port.
	if cfg.API.Port > 0 {
		fmt.Fprintf(stderr, "gc supervisor: city '%s' has [api] port=%d which is ignored under supervisor mode\n", //nolint:errcheck
			cityName, cfg.API.Port)
	}

	sp, spErr := prepareSupervisorCityProvider(runPostPrepareStep, cfg, path)
	if spErr != nil {
		cr.BatchUpdate(func(
			_ map[string]*managedCity,
			initStatus map[string]cityInitProgress,
			_ map[string]*initFailRecord,
			_ map[string]*panicRecord,
		) {
			delete(initStatus, path)
		})
		recordInitFailure(cityName, fmt.Sprintf("session provider: %v", spErr))
		return
	}

	// Fail-fast image pre-check for container providers (same as doStart).
	if err := checkSupervisorCityAgentImages(runPostPrepareStep, sp, cfg, stderr); err != nil {
		cr.BatchUpdate(func(
			_ map[string]*managedCity,
			initStatus map[string]cityInitProgress,
			_ map[string]*initFailRecord,
			_ map[string]*panicRecord,
		) {
			delete(initStatus, path)
		})
		recordInitFailure(cityName, err.Error())
		return
	}

	eventResources := openSupervisorCityEventResources(path, stderr)
	runtimeInputs := buildSupervisorCityRuntimeInputs(cfg, prov, cityName, path, sp, stderr)
	channels := runtimeInputs.channels
	fr := eventResources.file
	mc := &managedCity{name: cityName, cancel: channels.cityCancel, done: channels.done, closer: fr}

	var cityRuntime *CityRuntime
	if err := runPostPrepareStep("building_city_runtime", func() error {
		cityRuntime = buildSupervisorCityRuntime(*prep, publication, sp, eventResources, runtimeInputs, cr, stdout, stderr)
		return nil
	}); err != nil {
		recordInitFailure(cityName, fmt.Sprintf("city runtime: %v", err))
		return
	}
	mc.cr = cityRuntime

	// Wire API state.
	if err := runPostPrepareStep("opening_controller_state", func() error {
		_ = openSupervisorControllerState(*prep, sp, eventResources, runtimeInputs, cityRuntime)
		return nil
	}); err != nil {
		recordInitFailure(cityName, fmt.Sprintf("controller state: %v", err))
		return
	}

	// Run pool on_boot hooks (same as runController does).
	if err := runPostPrepareStep("running_pool_on_boot", func() error {
		runPoolOnBoot(prep.cfg, prep.path, shellRunHook, stderr)
		return nil
	}); err != nil {
		recordInitFailure(cityName, fmt.Sprintf("pool on_boot: %v", err))
		return
	}

	launchSupervisorCity(supervisorCityLaunchState{
		prep:           *prep,
		registry:       cr,
		inputs:         runtimeInputs,
		eventResources: eventResources,
		cityRuntime:    cityRuntime,
		managed:        mc,
		stdout:         stdout,
		stderr:         stderr,
	})
}

var supervisorLoadWarningSeen sync.Map

func emitSupervisorLoadCityConfigWarnings(w io.Writer, cityPath string, prov *config.Provenance) {
	if w == nil || prov == nil || len(prov.Warnings) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(prov.Warnings))
	for _, warning := range prov.Warnings {
		if !shouldEmitLoadCityConfigWarning(warning) {
			continue
		}
		if _, dup := seen[warning]; dup {
			continue
		}
		seen[warning] = struct{}{}
		key := filepath.Clean(cityPath) + "\x00" + warning
		if _, loaded := supervisorLoadWarningSeen.LoadOrStore(key, struct{}{}); loaded {
			continue
		}
		fmt.Fprintln(w, warning) //nolint:errcheck // best-effort warning emission
	}
}

func publishManagedCity(cr *cityRegistry, path string, mc *managedCity) bool {
	var alreadyRunning bool
	cr.BatchUpdate(func(
		cities map[string]*managedCity,
		initStatus map[string]cityInitProgress,
		initFailures map[string]*initFailRecord,
		_ map[string]*panicRecord,
	) {
		// Re-check: another goroutine might have added this city while we
		// were initializing outside the lock.
		if _, running := cities[path]; running {
			alreadyRunning = true
			return
		}
		// The controller state and per-city API are fully wired at this point.
		// Mark the city started before the first reconcile so slow bead scans
		// don't keep supervisor startup and API availability blocked.
		mc.started = true
		mc.status = "starting_agents"
		cities[path] = mc
		delete(initStatus, path)
		delete(initFailures, path) // clear backoff on successful init
	})
	return alreadyRunning
}

func loadSupervisorCityConfig(cityPath string) (*config.City, *config.Provenance, error) {
	return loadCityConfigWithBuiltinPacks(cityPath)
}

// prepareCityForSupervisor runs the critical city initialization steps
// that cmd_start.go performs before runController. Without these, cities
// would have no formulas, no bead stores, and no resolved rig paths.
func prepareCityForSupervisor(cityPath, cityName string, cfg *config.City, stderr io.Writer, progress func(string)) error {
	if err := validateSupervisorCityConfig(cfg); err != nil {
		return err
	}
	refreshSupervisorCityArtifacts(cityPath, cityName, stderr)
	ensureInitArtifacts(cityPath, stderr, "gc supervisor")
	if err := prepareSupervisorBeads(cityPath, cityName, cfg, stderr, progress); err != nil {
		return err
	}
	resolveSupervisorFormulas(cityPath, cityName, cfg, stderr, progress)
	pruneSupervisorLegacyScripts(cityPath, cityName, cfg, stderr, progress)
	if err := validateSupervisorAgents(cfg, cityName, stderr, progress); err != nil {
		return err
	}
	if err := prepareSupervisorSkills(cityPath, cityName, cfg, stderr, progress); err != nil {
		return err
	}
	return validateSupervisorHooks(cfg, cityName, stderr, progress)
}

func runSupervisorInitStep(cityName string, stderr io.Writer, progress func(string), status string, fn func() error) error {
	if progress != nil && status != "" {
		progress(status)
	}
	started := time.Now()
	err := fn()
	if dur := time.Since(started); dur > time.Second {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': %s took %s\n", cityName, status, dur.Round(10*time.Millisecond)) //nolint:errcheck
	}
	return err
}

func validateSupervisorCityConfig(cfg *config.City) error {
	if err := config.ValidateRigs(cfg.Rigs, config.EffectiveHQPrefix(cfg)); err != nil {
		return fmt.Errorf("validate rigs: %w", err)
	}
	if err := config.ValidateServices(cfg.Services); err != nil {
		return fmt.Errorf("validate services: %w", err)
	}
	if err := workspacesvc.ValidateRuntimeSupport(cfg.Services); err != nil {
		return fmt.Errorf("validate services: %w", err)
	}
	return nil
}

func refreshSupervisorCityArtifacts(cityPath, cityName string, stderr io.Writer) {
	if err := MaterializeBuiltinPacks(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': builtin packs: %v\n", cityName, err) //nolint:errcheck
	}
}

func prepareSupervisorBeads(cityPath, cityName string, cfg *config.City, stderr io.Writer, progress func(string)) error {
	resolveRigPaths(cityPath, cfg.Rigs)
	if err := runSupervisorInitStep(cityName, stderr, progress, "starting_bead_store", func() error {
		return startBeadsLifecycle(cityPath, cityName, cfg, stderr)
	}); err != nil {
		return fmt.Errorf("beads lifecycle: %w", err)
	}
	if err := runSupervisorInitStep(cityName, stderr, progress, "checking_bead_store_health", func() error {
		return healthBeadsProvider(cityPath)
	}); err != nil {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': beads health: %v\n", cityName, err) //nolint:errcheck
	}
	return nil
}

func resolveSupervisorFormulas(cityPath, cityName string, cfg *config.City, stderr io.Writer, progress func(string)) {
	if progress != nil {
		progress("resolving_formulas")
	}
	if len(cfg.FormulaLayers.City) > 0 {
		if err := runSupervisorInitStep(cityName, stderr, progress, "resolving_city_formulas", func() error {
			return ResolveFormulas(cityPath, cfg.FormulaLayers.City)
		}); err != nil {
			fmt.Fprintf(stderr, "gc supervisor: city '%s': city formulas: %v\n", cityName, err) //nolint:errcheck
		}
	}
	for _, r := range cfg.Rigs {
		layers, ok := cfg.FormulaLayers.Rigs[r.Name]
		if !ok || len(layers) == 0 {
			layers = cfg.FormulaLayers.City
		}
		if len(layers) == 0 {
			continue
		}
		status := fmt.Sprintf("resolving_rig_formulas:%s", r.Name)
		if err := runSupervisorInitStep(cityName, stderr, progress, status, func() error {
			return ResolveFormulas(r.Path, layers)
		}); err != nil {
			fmt.Fprintf(stderr, "gc supervisor: city '%s': rig %q formulas: %v\n", cityName, r.Name, err) //nolint:errcheck
		}
	}
}

func pruneSupervisorLegacyScripts(cityPath, cityName string, cfg *config.City, stderr io.Writer, progress func(string)) {
	if progress != nil {
		progress("pruning_legacy_scripts")
	}
	pruneLegacyConfiguredScripts(cityPath, cfg, func(scope string, err error) {
		fmt.Fprintf(stderr, "gc supervisor: city '%s': pruning legacy %s scripts: %v\n", cityName, scope, err) //nolint:errcheck
	})
}

func validateSupervisorAgents(cfg *config.City, cityName string, stderr io.Writer, progress func(string)) error {
	if err := runSupervisorInitStep(cityName, stderr, progress, "validating_agents", func() error {
		return config.ValidateAgents(cfg.Agents)
	}); err != nil {
		return fmt.Errorf("validate agents: %w", err)
	}
	return nil
}

func prepareSupervisorSkills(cityPath, cityName string, cfg *config.City, stderr io.Writer, progress func(string)) error {
	if err := runSupervisorInitStep(cityName, stderr, progress, "validating_skill_collisions", func() error {
		return checkSkillCollisions(cfg, cityPath)
	}); err != nil {
		return fmt.Errorf("validate skill collisions: %w", err)
	}
	_ = runSupervisorInitStep(cityName, stderr, progress, "materializing_skills", func() error {
		return runStage1SkillMaterialization(cityPath, cfg, stderr)
	})
	if err := runSupervisorInitStep(cityName, stderr, progress, "projecting_mcp", func() error {
		return runStage1MCPProjection(cityPath, cfg, exec.LookPath, stderr)
	}); err != nil {
		return fmt.Errorf("project MCP: %w", err)
	}
	return nil
}

func validateSupervisorHooks(cfg *config.City, cityName string, stderr io.Writer, progress func(string)) error {
	return runSupervisorInitStep(cityName, stderr, progress, "validating_hooks", func() error {
		if len(cfg.Workspace.InstallAgentHooks) > 0 {
			if err := hooks.Validate(cfg.Workspace.InstallAgentHooks); err != nil {
				return fmt.Errorf("workspace hooks: %w", err)
			}
		}
		for _, a := range cfg.Agents {
			if len(a.InstallAgentHooks) == 0 {
				continue
			}
			if err := hooks.Validate(a.InstallAgentHooks); err != nil {
				return fmt.Errorf("agent %q hooks: %w", a.QualifiedName(), err)
			}
		}
		return nil
	})
}

// effectiveProviderName returns the provider name respecting GC_SESSION env override.
func effectiveProviderName(configured string) string {
	if v := os.Getenv("GC_SESSION"); v != "" {
		return v
	}
	return configured
}

// supervisorBuildAgentsFn returns a buildFn suitable for CityRuntimeParams.
// It delegates to buildDesiredState with a stable beacon timestamp.
func supervisorBuildAgentsFn(cityPath, cityName string, stderr io.Writer) func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
	beaconTime := time.Now()
	return func(c *config.City, sp runtime.Provider, store beads.Store) DesiredStateResult {
		return buildDesiredState(cityName, cityPath, beaconTime, c, sp, store, stderr)
	}
}

func supervisorBuildAgentsFnWithSessionBeads(cityPath, cityName string, stderr io.Writer) func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult {
	beaconTime := time.Now()
	return func(c *config.City, sp runtime.Provider, store beads.Store, rigStores map[string]beads.Store, sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) DesiredStateResult {
		return buildDesiredStateWithSessionBeads(desiredStateBuildRequest{
			cityName: cityName, cityPath: cityPath, beaconTime: beaconTime,
			cfg: c, sp: sp, store: store, rigStores: rigStores,
			sessionBeads: sessionBeads, trace: trace, stderr: stderr,
		})
	}
}

// cityInitProgress tracks the initialization status of a city that is
// being prepared but has not yet been inserted into the cities map.
type cityInitProgress struct {
	name   string
	status string
}

// Compile-time check that *cityRegistry satisfies api.CityResolver.
var _ api.CityResolver = (*cityRegistry)(nil)
