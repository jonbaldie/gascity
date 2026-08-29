package acp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
)

// nudgePostWriteDrainTimeout caps the wait for sc.done after a Nudge stdin
// write fails. Sized to match terminateProcess's SIGTERM grace period so a
// Nudge racing with Stop still converges to the best-effort nil contract
// rather than surfacing a spurious error before SIGKILL lands.
const nudgePostWriteDrainTimeout = 5 * time.Second

func (c *Config) handshakeTimeout() time.Duration {
	if c.HandshakeTimeout <= 0 {
		return 30 * time.Second
	}
	return c.HandshakeTimeout
}

func (c *Config) nudgeBusyTimeout() time.Duration {
	if c.NudgeBusyTimeout <= 0 {
		return 60 * time.Second
	}
	return c.NudgeBusyTimeout
}

func (c *Config) outputBufferLines() int {
	if c.OutputBufferLines <= 0 {
		return defaultOutputBufferLines
	}
	return c.OutputBufferLines
}

// Compile-time check.
var (
	_ runtime.Provider                    = (*Provider)(nil)
	_ runtime.InteractionProvider         = (*Provider)(nil)
	_ runtime.TransportCapabilityProvider = (*Provider)(nil)
)

// NewProvider returns an ACP [Provider] that stores socket files in
// a default temporary directory.
func NewProvider(cfg Config) *Provider {
	dir := filepath.Join(os.TempDir(), "gc-acp")
	_ = os.MkdirAll(dir, 0o755)
	return &Provider{
		dir:      dir,
		conns:    make(map[string]*sessionConn),
		workDirs: make(map[string]string),
		cfg:      cfg,
	}
}

// NewProviderWithDir returns an ACP [Provider] that stores socket files
// in the given directory. Useful for tests that need isolated state.
func NewProviderWithDir(dir string, cfg Config) *Provider {
	_ = os.MkdirAll(dir, 0o755)
	return &Provider{
		dir:      dir,
		conns:    make(map[string]*sessionConn),
		workDirs: make(map[string]string),
		cfg:      cfg,
	}
}

// SupportsTransport reports whether this provider can host the requested
// session transport.
func (p *Provider) SupportsTransport(transport string) bool {
	return transport == "acp"
}

// handshake performs the ACP initialize → initialized → session/new sequence.
func (p *Provider) handshake(ctx context.Context, sc *sessionConn, workDir string, mcpServers []runtime.MCPServerConfig) error {
	// Step 1: Send "initialize" request.
	initReq, _ := newInitializeRequest()
	ch, err := sc.sendRequest(initReq)
	if err != nil {
		return fmt.Errorf("sending initialize: %w", err)
	}
	resp, err := waitForHandshakeResponse(ctx, sc, ch, "initialize")
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("initialize error: %s", resp.Error.Message)
	}

	// Step 2: Send "initialized" notification.
	if err := sc.sendNotification(newInitializedNotification()); err != nil {
		return fmt.Errorf("sending initialized: %w", err)
	}
	return p.startACPSession(ctx, sc, workDir, mcpServers)
}

func (p *Provider) startACPSession(ctx context.Context, sc *sessionConn, workDir string, mcpServers []runtime.MCPServerConfig) error {
	newReq, _ := newSessionNewRequest(workDir, mcpServers)
	ch, err := sc.sendRequest(newReq)
	if err != nil {
		return fmt.Errorf("sending session/new: %w", err)
	}
	resp, err := waitForHandshakeResponse(ctx, sc, ch, "session/new")
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("session/new error: %s", resp.Error.Message)
	}
	var result SessionNewResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return fmt.Errorf("decoding session/new result: %w", err)
	}
	sc.mu.Lock()
	sc.sessionID = result.SessionID
	sc.mu.Unlock()

	return nil
}

func waitForHandshakeResponse(ctx context.Context, sc *sessionConn, ch <-chan JSONRPCMessage, phase string) (JSONRPCMessage, error) {
	select {
	case resp, ok := <-ch:
		if !ok {
			return JSONRPCMessage{}, fmt.Errorf("connection closed during %s", phase)
		}
		return resp, nil
	case <-ctx.Done():
		return JSONRPCMessage{}, fmt.Errorf("%s timeout: %w", phase, ctx.Err())
	case <-sc.done:
		return JSONRPCMessage{}, fmt.Errorf("process exited during %s", phase)
	}
}

// Stop terminates the named session. Returns nil if it doesn't exist
// (idempotent). Sends SIGTERM first, then SIGKILL after a grace period.
func (p *Provider) Stop(name string) error {
	p.mu.Lock()
	sc, ok := p.conns[name]
	if ok {
		delete(p.conns, name)
	}
	p.mu.Unlock()

	if ok {
		return p.stopTrackedConnection(name, sc)
	}

	// Fall back to socket (cross-process case).
	return p.finishStop(name, p.stopBySocket(name))
}

func (p *Provider) stopTrackedConnection(name string, sc *sessionConn) error {
	if !sc.alive() {
		p.cleanupMeta(name)
		return nil
	}
	// Guard against sentinel sessionConn (nil cmd/stdin during handshake).
	// Signal the in-progress handshake to abort via the cancel func.
	if sc.cmd == nil {
		if sc.cancel != nil {
			sc.cancel()
		}
		return nil
	}
	_ = sc.stdin.Close()
	return p.finishStop(name, terminateProcess(sc))
}

func (p *Provider) finishStop(name string, err error) error {
	if err == nil || runtime.IsSessionGone(err) {
		p.cleanupMeta(name)
		return nil
	}
	return err
}

// Interrupt sends SIGINT to the named session's process.
// Best-effort: returns nil if the session doesn't exist.
func (p *Provider) Interrupt(name string) error {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()
	if ok {
		// Guard against sentinel sessionConn (nil cmd during handshake).
		if sc.cmd == nil {
			return nil
		}
		return syscall.Kill(-sc.cmd.Process.Pid, syscall.SIGINT)
	}

	// Fall back to socket (cross-process case).
	_ = p.sendSocketCommand(name, "interrupt", 2*time.Second)
	return nil
}

// IsRunning reports whether the named session has a live process.
func (p *Provider) IsRunning(name string) bool {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()

	if ok {
		return sc.alive()
	}
	return p.socketAlive(name)
}

// IsAttached always returns false — ACP sessions have no terminal.
func (p *Provider) IsAttached(_ string) bool { return false }

// Attach is not supported by the ACP provider.
func (p *Provider) Attach(_ string) error {
	return fmt.Errorf("acp provider does not support attach")
}

// ProcessAlive delegates to IsRunning. Returns true when processNames is
// empty (per the Provider contract).
func (p *Provider) ProcessAlive(name string, processNames []string) bool {
	if len(processNames) == 0 {
		return true
	}
	return p.IsRunning(name)
}

// Nudge sends a session/prompt to the named session. Waits for the agent to
// become idle before sending. Returns nil if the session doesn't exist or
// the agent process exits during the send (best-effort).
func (p *Provider) Nudge(name string, content []runtime.ContentBlock) error {
	sc := p.liveNudgeConnection(name)
	if sc == nil {
		return nil
	}
	return p.nudgeConnection(name, sc, content)
}

func (p *Provider) liveNudgeConnection(name string) *sessionConn {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()
	if !ok || !sc.alive() {
		return nil
	}
	return sc
}

func (p *Provider) nudgeConnection(name string, sc *sessionConn, content []runtime.ContentBlock) error {
	// Serialize nudges per-session so that waitIdle → setActivePrompt →
	// sendRequest is atomic with respect to other concurrent Nudge calls.
	sc.nudgeMu.Lock()
	defer sc.nudgeMu.Unlock()

	// Re-check liveness under the lock. If an earlier Nudge observed the
	// process exit and returned nil while we were queued on nudgeMu, skip
	// the marshal+write work instead of tripping through the recovery path.
	if !sc.alive() {
		return nil
	}

	// Wait for agent to become idle.
	if !sc.waitIdle(p.cfg.nudgeBusyTimeout()) {
		return fmt.Errorf("agent %q busy, timed out waiting for idle", name)
	}

	sc.mu.Lock()
	sessID := sc.sessionID
	sc.mu.Unlock()
	if sessID == "" {
		return fmt.Errorf("session %q has no ACP session ID", name)
	}

	msg, id := newSessionPromptRequest(sessID, content)

	// Set busy state BEFORE sendRequest so that dispatch can match the
	// response ID and clear it. If we set it after, a fast agent could
	// respond before setActivePrompt runs, leaving busy set permanently.
	sc.setActivePrompt(id)

	ch, err := sc.sendRequest(msg)
	if err != nil {
		sc.clearActivePrompt(id)
		return nudgeSendError(name, sc, err)
	}

	drainNudgeResponse(name, ch)
	return nil
}

func nudgeSendError(name string, sc *sessionConn, err error) error {
	// Non-pipe failures (for example marshal errors) have nothing to do with
	// the agent lifecycle, so return them immediately.
	if !isPipeWriteError(err) {
		return fmt.Errorf("sending prompt to %q: %w", name, err)
	}
	// Pipe writes can race shutdown. Wait for the existing lifecycle event;
	// then the best-effort nudge contract permits a nil result.
	select {
	case <-sc.done:
		fmt.Fprintf(os.Stderr, "acp: nudge to %q skipped (agent exiting): %v\n", name, err)
		return nil
	case <-time.After(nudgePostWriteDrainTimeout):
		return fmt.Errorf("sending prompt to %q: %w", name, err)
	}
}

func drainNudgeResponse(name string, ch <-chan JSONRPCMessage) {
	// Drain the response channel in the background. If the agent returns a
	// JSON-RPC error, log it rather than silently dropping it.
	go func() {
		resp, ok := <-ch
		if !ok {
			return // connection closed, drainPending already cleaned up
		}
		if resp.Error != nil {
			// Best we can do: log via stderr. The prompt was sent, so
			// the error is informational, not actionable by the caller.
			fmt.Fprintf(os.Stderr, "acp: prompt error for %q: %s\n", name, resp.Error.Message)
		}
	}()
}

// Pending reports structured pending interactions. ACP only tracks whether an
// outbound prompt is in flight; that busy state is not a user-facing blocking
// interaction, so the provider intentionally reports this capability as
// unsupported.
func (p *Provider) Pending(_ string) (*runtime.PendingInteraction, error) {
	return nil, runtime.ErrInteractionUnsupported
}

// Respond resolves a pending structured interaction. ACP does not currently
// expose those interactions over the protocol, so responses are unsupported.
func (p *Provider) Respond(_ string, _ runtime.InteractionResponse) error {
	return runtime.ErrInteractionUnsupported
}

// SendKeys is a no-op for ACP sessions (no terminal).
func (p *Provider) SendKeys(_ string, _ ...string) error {
	return nil
}

// RunLive is a no-op for ACP sessions.
func (p *Provider) RunLive(_ string, _ runtime.Config) error {
	return nil
}

// Peek returns the last N lines of captured output from session/update
// notifications.
func (p *Provider) Peek(name string, lines int) (string, error) {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()
	if !ok {
		return "", nil
	}
	return sc.peekLines(lines), nil
}

// SetMeta stores a key-value pair for the named session in a sidecar file.
func (p *Provider) SetMeta(name, key, value string) error {
	return os.WriteFile(p.metaPath(name, key), []byte(value), 0o644)
}

// GetMeta retrieves a metadata value from a sidecar file.
// Returns ("", nil) if the key is not set.
func (p *Provider) GetMeta(name, key string) (string, error) {
	data, err := os.ReadFile(p.metaPath(name, key))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// RemoveMeta removes a metadata sidecar file.
func (p *Provider) RemoveMeta(name, key string) error {
	err := os.Remove(p.metaPath(name, key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// lastActivityMetaKey names the sidecar holding the durable last-activity
// stamp. Keeping it in the meta namespace means Stop's cleanupMeta already
// removes it along with the rest of the session's sidecar state.
const lastActivityMetaKey = "gc_last_activity"

// publishActivity atomically replaces the durable last-activity stamp. Atomic
// replacement prevents cross-process readers from observing a truncated or
// partially-written timestamp.
func (p *Provider) publishActivity(name string, t time.Time) error {
	path := p.metaPath(name, lastActivityMetaKey)
	data := []byte(t.UTC().Format(time.RFC3339Nano))
	var err error
	if p.activityWrite != nil {
		err = p.activityWrite(path, data)
	} else {
		err = fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644)
	}
	if err != nil {
		return fmt.Errorf("writing activity sidecar: %w", err)
	}
	return nil
}

// GetLastActivity returns the time of the last observed session/update, or the
// Start-time seed if none has been observed.
//
// It reads the in-process connection when this process owns it, and otherwise
// falls back to the durable stamp on disk — the same
// in-memory-then-cross-process shape that Stop, Interrupt and IsRunning
// already use for the control socket.
//
// The connection and in-memory stamp live only in the process that ran Start.
// The sidecar gives other processes the same last-observed protocol timestamp.
func (p *Provider) GetLastActivity(name string) (time.Time, error) {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()
	if ok {
		if t := sc.getLastActivity(); !t.IsZero() {
			return t, nil
		}
	}
	return p.persistedActivity(name)
}

// persistedActivity reads the durable last-activity stamp.
//
// A missing stamp is "unknown" (zero, nil) — the pre-existing contract for a
// session this provider knows nothing about. An unreadable or malformed stamp
// is an error rather than a silent zero.
func (p *Provider) persistedActivity(name string) (time.Time, error) {
	raw, err := p.GetMeta(name, lastActivityMetaKey)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading last activity for %q: %w", name, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing last activity for %q: %w", name, err)
	}
	return t, nil
}

// ClearScrollback clears the output buffer.
func (p *Provider) ClearScrollback(name string) error {
	p.mu.Lock()
	sc, ok := p.conns[name]
	p.mu.Unlock()
	if ok {
		sc.clearOutput()
	}
	return nil
}

// CopyTo copies src into the named session's working directory at relDst.
// Best-effort: returns nil if session unknown or src missing.
func (p *Provider) CopyTo(name, src, relDst string) error {
	p.mu.Lock()
	wd := p.workDirs[name]
	p.mu.Unlock()
	if wd == "" {
		return nil
	}
	if _, err := os.Stat(src); err != nil {
		return nil
	}
	dst := wd
	if relDst != "" {
		dst = filepath.Join(wd, relDst)
	}
	return runtime.StagePath(src, dst)
}

// ListRunning returns the names of all running sessions whose names
// match the given prefix, discovered via socket files.
func (p *Provider) ListRunning(prefix string) ([]string, error) {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".sock") {
			continue
		}
		sn := p.socketNameForEntry(strings.TrimSuffix(n, ".sock"))
		if !strings.HasPrefix(sn, prefix) {
			continue
		}
		if p.socketAlive(sn) {
			names = append(names, sn)
		}
	}
	return names, nil
}

func (p *Provider) metaPath(name, key string) string {
	return filepath.Join(p.dir, metaFilePrefix(name)+".meta."+metaFileKey(key))
}

// cleanupMeta removes all sidecar meta files for the named session.
func (p *Provider) cleanupMeta(name string) {
	matches, _ := filepath.Glob(filepath.Join(p.dir, metaFilePrefix(name)+".meta.*"))
	for _, m := range matches {
		os.Remove(m) //nolint:errcheck
	}
}

func metaFilePrefix(name string) string {
	return "m" + metaFileKey(name)
}

func metaFileKey(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// --- Unix socket helpers (same as subprocess) ---

func (p *Provider) legacySockPath(name string) string {
	return filepath.Join(p.dir, name+".sock")
}

func (p *Provider) sockKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "s" + hex.EncodeToString(sum[:4])
}

func (p *Provider) sockPath(name string) string {
	return filepath.Join(p.dir, p.sockKey(name)+".sock")
}

func (p *Provider) sockNamePath(name string) string {
	return filepath.Join(p.dir, p.sockKey(name)+".name")
}

func (p *Provider) socketNameForEntry(key string) string {
	data, err := os.ReadFile(filepath.Join(p.dir, key+".name"))
	if err != nil {
		return key
	}
	name := strings.TrimSpace(string(data))
	if name == "" {
		return key
	}
	return name
}

// startControlSocket creates a unix socket for cross-process commands.
func (p *Provider) startControlSocket(name string, cmd *exec.Cmd, done <-chan struct{}) (net.Listener, error) {
	sp := p.sockPath(name)
	namePath := p.sockNamePath(name)
	os.Remove(sp) //nolint:errcheck
	_ = os.Remove(namePath)
	if err := os.WriteFile(namePath, []byte(name), 0o644); err != nil {
		return nil, err
	}
	lis, err := net.Listen("unix", sp)
	if err != nil {
		os.Remove(namePath) //nolint:errcheck
		return nil, err
	}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go handleControlConn(conn, cmd, done)
		}
	}()
	return lis, nil
}

// handleControlConn reads a command from the connection and acts on the process.
func handleControlConn(conn net.Conn, cmd *exec.Cmd, done <-chan struct{}) {
	defer conn.Close()                                     //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}
	switch scanner.Text() {
	case "stop":
		_ = runtime.TerminateManagedProcess(cmd, done, runtime.ManagedProcessStopGrace)
		conn.Write([]byte("ok\n")) //nolint:errcheck
	case "interrupt":
		_ = runtime.SignalProcessGroup(cmd, syscall.SIGINT)
		conn.Write([]byte("ok\n")) //nolint:errcheck
	case "ping":
		conn.Write([]byte("ok\n")) //nolint:errcheck
	case "pid":
		fmt.Fprintf(conn, "%d\n", cmd.Process.Pid) //nolint:errcheck
	}
}

// socketAlive checks if a session is alive by pinging its control socket.
func (p *Provider) socketAlive(name string) bool {
	for _, sp := range []string{p.sockPath(name), p.legacySockPath(name)} {
		conn, err := net.DialTimeout("unix", sp, 500*time.Millisecond)
		if err != nil {
			continue
		}
		_ = conn.Close()
		if p.sendSocketCommand(name, "ping", 500*time.Millisecond) == nil {
			return true
		}
	}
	return false
}

// sendSocketCommand connects to the session's control socket and sends a command.
func (p *Provider) sendSocketCommand(name, command string, timeout time.Duration) error {
	var (
		lastErr            error
		firstActionableErr error
	)
	for _, sp := range []string{p.sockPath(name), p.legacySockPath(name)} {
		err := sendSocketRequest(sp, command, timeout)
		if err == nil {
			return nil
		}
		if !isUnavailableSocketError(err) && firstActionableErr == nil {
			firstActionableErr = err
		}
		lastErr = err
	}
	if firstActionableErr != nil {
		return firstActionableErr
	}
	return lastErr
}

func sendSocketRequest(path, command string, timeout time.Duration) error {
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()                        //nolint:errcheck
	conn.SetDeadline(time.Now().Add(timeout)) //nolint:errcheck
	if _, err := fmt.Fprintf(conn, "%s\n", command); err != nil {
		return err
	}
	scanner := bufio.NewScanner(conn)
	if scanner.Scan() && scanner.Text() == "ok" {
		return nil
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return fmt.Errorf("unexpected response from socket")
}

// stopBySocket connects to a session's control socket and asks it to stop.
func (p *Provider) stopBySocket(name string) error {
	err := p.sendSocketCommand(name, "stop", 7*time.Second)
	if err != nil {
		if isUnavailableSocketError(err) {
			os.Remove(p.sockPath(name)) //nolint:errcheck
			_ = os.Remove(p.sockNamePath(name))
			return nil
		}
		return err
	}
	return nil
}

func isUnavailableSocketError(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

// Capabilities reports ACP provider capabilities. ACP sessions are headless,
// so attachment is never reportable — but session/update notifications are a
// real activity signal, durably stamped by GetLastActivity's sidecar so it
// survives the process boundary.
//
// Declaring the capability allows activity-aware policies to use the signal.
// Those policies remain independently configured; activity age alone does not
// diagnose the reason updates stopped.
func (p *Provider) Capabilities() runtime.ProviderCapabilities {
	return runtime.ProviderCapabilities{CanReportActivity: true}
}

// SleepCapability reports that ACP sessions support timed-only idle sleep.
func (p *Provider) SleepCapability(string) runtime.SessionSleepCapability {
	return runtime.SessionSleepCapabilityTimedOnly
}

// isPipeWriteError reports whether err originated from writing to a closed
// stdin pipe — the signal that the agent process exited between our alive()
// check and the write. Other sendRequest failures (marshal errors, etc.) are
// unrelated to lifecycle and should surface immediately.
func isPipeWriteError(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE)
}

// terminateProcess sends SIGTERM then SIGKILL to a tracked process group.
func terminateProcess(sc *sessionConn) error {
	return runtime.TerminateManagedProcess(sc.cmd, sc.done, runtime.ManagedProcessStopGrace)
}
