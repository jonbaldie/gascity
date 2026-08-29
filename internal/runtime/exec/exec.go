package exec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

type scriptOps struct {
	owner *Provider
}

type lifecycleOps struct {
	owner *Provider
}

type interactionOps struct {
	owner *Provider
}

type metadataOps struct {
	owner *Provider
}

type inspectionOps struct {
	owner *Provider
}

// Provider implements [runtime.Provider] by delegating each operation to
// a user-supplied script via fork/exec. The script receives the operation
// name as its first argument, following the Git credential helper pattern.
//
// Exit codes: 0 = success, 1 = error (stderr has message), 2 = unknown
// operation (treated as success for forward compatibility).
type Provider struct {
	scriptOps
	lifecycleOps
	interactionOps
	metadataOps
	inspectionOps

	script       string
	timeout      time.Duration
	startTimeout time.Duration // used only for Start(); includes readiness polling
}

type startupWatchEvent struct {
	Content string `json:"content"`
}

type startupWatchFirstResult struct {
	content     string
	unsupported bool
	err         error
}

var startupWatchFirstEventTimeout = newHook(runtime.StartupDialogTimeout)

const startupWatchCloseTimeout = 200 * time.Millisecond

// NewProvider returns an exec [Provider] that delegates to the given script.
// The script path may be absolute, relative, or a bare name resolved via
// exec.LookPath.
func NewProvider(script string) *Provider {
	p := &Provider{
		script:       script,
		timeout:      30 * time.Second,
		startTimeout: 120 * time.Second,
	}
	p.scriptOps.owner = p
	p.lifecycleOps.owner = p
	p.interactionOps.owner = p
	p.metadataOps.owner = p
	p.inspectionOps.owner = p
	return p
}

// run executes the script with the given args using the default timeout.
func (o *scriptOps) run(stdinData []byte, args ...string) (string, error) {
	p := o.owner
	return p.runWithTimeout(p.timeout, stdinData, args...)
}

// runWithTimeout executes the script with the given args and timeout,
// optionally piping stdinData to its stdin. Returns the trimmed stdout
// on success.
//
// Exit code 2 is treated as success (unknown operation — forward compatible).
// Any other non-zero exit code returns an error wrapping stderr.
func (o *scriptOps) runWithTimeout(dur time.Duration, stdinData []byte, args ...string) (string, error) {
	p := o.owner
	return p.runWithContext(context.Background(), dur, stdinData, args...)
}

// runWithContext executes the script using the given parent context with
// the specified timeout, optionally piping stdinData to its stdin.
func (o *scriptOps) runWithContext(parent context.Context, dur time.Duration, stdinData []byte, args ...string) (string, error) {
	p := o.owner
	ctx, cancel := context.WithTimeout(parent, dur)
	defer cancel()

	cmd := exec.CommandContext(ctx, p.script, args...)
	// WaitDelay ensures Go forcibly closes I/O pipes after the context
	// expires, even if grandchild processes (e.g. sleep in a shell script)
	// still hold them open.
	cmd.WaitDelay = 2 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if stdinData != nil {
		cmd.Stdin = bytes.NewReader(stdinData)
	}

	err := cmd.Run()
	if err != nil {
		// Check for exit code 2 → unknown operation → success.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if exitErr.ExitCode() == 2 {
				return "", nil
			}
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		if len(args) > 0 && args[0] == "start" && strings.Contains(strings.ToLower(errMsg), "already exists") {
			return "", fmt.Errorf("%w: exec provider %s %s: %s", runtime.ErrSessionExists, p.script, strings.Join(args, " "), errMsg)
		}
		return "", fmt.Errorf("exec provider %s %s: %s", p.script, strings.Join(args, " "), errMsg)
	}

	return strings.TrimRight(stdout.String(), "\n"), nil
}

// runWithTTY executes the script with the terminal inherited (for Attach).
func (o *scriptOps) runWithTTY(args ...string) error {
	p := o.owner
	cmd := exec.Command(p.script, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Start creates a new session by invoking: script start <name>
// with the session config as JSON on stdin. Uses startTimeout (default
// 120s) instead of the normal timeout to allow for readiness polling.
//
// After the script returns, Start handles startup dialogs (workspace
// trust, bypass permissions) in Go using Peek + SendKeys, sharing the
// same logic as the tmux provider via [runtime.AcceptStartupDialogs].
func (o *lifecycleOps) Start(ctx context.Context, name string, cfg runtime.Config) error {
	p := o.owner
	data, err := marshalStartConfig(cfg)
	if err != nil {
		return fmt.Errorf("exec provider: marshaling start config: %w", err)
	}
	if _, err = p.runWithContext(ctx, p.startTimeout, data, "start", name); err != nil {
		return err
	}

	if err := p.dismissStartupDialogs(ctx, name, cfg); err != nil {
		if stopErr := p.Stop(name); stopErr != nil {
			return errors.Join(
				fmt.Errorf("exec provider: dismissing startup dialogs: %w", err),
				fmt.Errorf("exec provider: cleanup after startup failure: %w", stopErr),
			)
		}
		return fmt.Errorf("exec provider: dismissing startup dialogs: %w", err)
	}

	return nil
}

func (o *scriptOps) dismissStartupDialogs(ctx context.Context, name string, cfg runtime.Config) error {
	p := o.owner
	if !cfg.EmitsPermissionWarning && len(cfg.ProcessNames) == 0 {
		return nil
	}

	dialogTimeout := runtime.StartupDialogTimeout()
	snapshots, closeWatch, ok, err := p.startStartupWatch(ctx, name, startupWatchFirstEventTimeout.v())
	if err != nil {
		return err
	}
	if ok {
		streamObserved, streamErr := runtime.AcceptStartupDialogsFromStreamWithStatus(ctx, dialogTimeout, snapshots,
			func(keys ...string) error { return p.SendKeys(name, keys...) },
		)
		closeErr := closeWatch()
		switch {
		case streamErr != nil:
			return streamErr
		case closeErr == nil && streamObserved:
			return nil
		default:
			return runtime.AcceptStartupDialogs(ctx,
				func(lines int) (string, error) { return p.Peek(name, lines) },
				func(keys ...string) error { return p.SendKeys(name, keys...) },
			)
		}
	}

	return runtime.AcceptStartupDialogs(ctx,
		func(lines int) (string, error) { return p.Peek(name, lines) },
		func(keys ...string) error { return p.SendKeys(name, keys...) },
	)
}

func (o *scriptOps) startStartupWatch(
	ctx context.Context,
	name string,
	firstEventTimeout time.Duration,
) (<-chan string, func() error, bool, error) {
	p := o.owner
	watchCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(watchCtx, p.script, "watch-startup", name)
	// Startup watchers are short-lived probes; tear them down quickly once the
	// dialog helper is finished so Start cannot stall behind a sleeping wrapper.
	cmd.WaitDelay = 250 * time.Millisecond

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, false, fmt.Errorf("startup watcher stdout pipe: %w", err)
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, nil, false, fmt.Errorf("startup watcher start: %w", err)
	}

	first := make(chan startupWatchFirstResult, 1)
	events := make(chan string, 1)
	done := make(chan error, 1)
	go watchStartupEvents(watchCtx, cancel, cmd, stdout, &stderr, first, events, done)
	return awaitStartupWatch(ctx, cancel, first, events, done, firstEventTimeout)
}

func watchStartupEvents(
	watchCtx context.Context,
	cancel context.CancelFunc,
	cmd *exec.Cmd,
	stdout io.ReadCloser,
	stderr *bytes.Buffer,
	first chan<- startupWatchFirstResult,
	events chan<- string,
	done chan<- error,
) {
	defer close(events)

	scanner := bufio.NewScanner(stdout)
	emitted := false
	for scanner.Scan() {
		event, err := decodeStartupWatchEvent(scanner.Bytes())
		if err != nil {
			decodeErr := fmt.Errorf("startup watcher decode: %w", err)
			if !emitted {
				first <- startupWatchFirstResult{err: decodeErr}
			}
			cancel()
			_ = cmd.Wait()
			done <- decodeErr
			return
		}
		if !emitted {
			emitted = true
			first <- startupWatchFirstResult{content: event.Content}
		}
		if err := watchCtx.Err(); err != nil {
			done <- formatStartupWatchError(stderr.String(), cmd.Wait())
			return
		}
		if !sendStartupWatchEvent(watchCtx, events, event.Content) {
			done <- formatStartupWatchError(stderr.String(), cmd.Wait())
			return
		}
	}

	finishStartupWatch(scanner.Err(), cmd.Wait(), stderr.String(), emitted, first, done)
}

func decodeStartupWatchEvent(data []byte) (startupWatchEvent, error) {
	var event startupWatchEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return startupWatchEvent{}, err
	}
	return event, nil
}

func sendStartupWatchEvent(ctx context.Context, events chan<- string, content string) bool {
	select {
	case events <- content:
		return true
	case <-ctx.Done():
		return false
	}
}

func finishStartupWatch(
	scanErr, waitErr error,
	stderr string,
	emitted bool,
	first chan<- startupWatchFirstResult,
	done chan<- error,
) {
	if !emitted {
		if isUnknownOperation(waitErr) {
			first <- startupWatchFirstResult{unsupported: true}
			done <- nil
			return
		}
		if scanErr != nil {
			err := fmt.Errorf("startup watcher scan: %w", scanErr)
			first <- startupWatchFirstResult{err: err}
			done <- scanErr
			return
		}
		if waitErr != nil {
			err := formatStartupWatchError(stderr, waitErr)
			first <- startupWatchFirstResult{err: err}
			done <- err
			return
		}
		first <- startupWatchFirstResult{unsupported: true}
		done <- nil
		return
	}
	if scanErr != nil {
		done <- fmt.Errorf("startup watcher scan: %w", scanErr)
		return
	}
	done <- formatStartupWatchError(stderr, waitErr)
}

func awaitStartupWatch(
	ctx context.Context,
	cancel context.CancelFunc,
	first <-chan startupWatchFirstResult,
	events <-chan string,
	done <-chan error,
	firstEventTimeout time.Duration,
) (<-chan string, func() error, bool, error) {
	var (
		timeout <-chan time.Time
		timer   *time.Timer
	)
	if firstEventTimeout > 0 {
		timer = time.NewTimer(firstEventTimeout)
		timeout = timer.C
		defer timer.Stop()
	}

	var result startupWatchFirstResult
	select {
	case result = <-first:
	case <-timeout:
		cancel()
		_ = waitStartupWatch(done)
		return nil, nil, false, nil
	case <-ctx.Done():
		cancel()
		_ = waitStartupWatch(done)
		return nil, nil, false, ctx.Err()
	}
	if result.unsupported {
		cancel()
		_ = waitStartupWatch(done)
		return nil, nil, false, nil
	}
	if result.err != nil {
		cancel()
		_ = waitStartupWatch(done)
		return nil, nil, false, result.err
	}

	closeWatch := func() error {
		cancel()
		return waitStartupWatch(done)
	}

	return events, closeWatch, true, nil
}

func waitStartupWatch(done <-chan error) error {
	select {
	case err := <-done:
		if err == nil || errors.Is(err, context.Canceled) || isCanceledStartupWatchError(err) {
			return nil
		}
		return err
	case <-time.After(startupWatchCloseTimeout):
		return nil
	}
}

func isCanceledStartupWatchError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "signal: killed") ||
		strings.Contains(msg, "signal: terminated") ||
		strings.Contains(msg, "exit status 137") ||
		strings.Contains(msg, "exit status 143")
}

func isUnknownOperation(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 2
}

func formatStartupWatchError(stderr string, err error) error {
	if err == nil {
		return nil
	}
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return err
	}
	return fmt.Errorf("startup watcher: %s", stderr)
}

// DismissKnownDialogs best-effort clears known trust/permissions dialogs on a
// running session using a bounded timeout.
func (o *interactionOps) DismissKnownDialogs(ctx context.Context, name string, timeout time.Duration) error {
	p := o.owner
	return runtime.AcceptStartupDialogsWithTimeout(ctx, timeout,
		func(lines int) (string, error) { return p.Peek(name, lines) },
		func(keys ...string) error { return p.SendKeys(name, keys...) },
	)
}

// Stop destroys the named session: script stop <name>
func (o *lifecycleOps) Stop(name string) error {
	p := o.owner
	_, err := p.run(nil, "stop", name)
	return err
}

// Interrupt sends an interrupt to the session: script interrupt <name>
func (o *lifecycleOps) Interrupt(name string) error {
	p := o.owner
	_, err := p.run(nil, "interrupt", name)
	return err
}

// IsRunning checks if the session is alive: script is-running <name>
// Returns true only if stdout is "true". Errors → false.
func (o *lifecycleOps) IsRunning(name string) bool {
	p := o.owner
	out, err := p.run(nil, "is-running", name)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "true"
}

// IsAttached always returns false — the exec provider does not support
// attach detection.
func (o *lifecycleOps) IsAttached(_ string) bool { return false }

// Attach connects the terminal to the session: script attach <name>
func (o *lifecycleOps) Attach(name string) error {
	p := o.owner
	return p.runWithTTY("attach", name)
}

// ProcessAlive checks for a live agent process: script process-alive <name>
// Process names are sent on stdin, one per line.
// Returns true if processNames is empty (per interface contract).
func (o *lifecycleOps) ProcessAlive(name string, processNames []string) bool {
	p := o.owner
	if len(processNames) == 0 {
		return true
	}
	stdin := []byte(strings.Join(processNames, "\n"))
	out, err := p.run(stdin, "process-alive", name)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "true"
}

// Nudge sends a message to the session: script nudge <name>
// The message is sent on stdin. Content blocks are flattened to text.
func (o *interactionOps) Nudge(name string, content []runtime.ContentBlock) error {
	p := o.owner
	message := runtime.FlattenText(content)
	if message == "" {
		return nil
	}
	_, err := p.run([]byte(message), "nudge", name)
	return err
}

// SetMeta stores a key-value pair: script set-meta <name> <key>
// The value is sent on stdin.
func (o *metadataOps) SetMeta(name, key, value string) error {
	p := o.owner
	_, err := p.run([]byte(value), "set-meta", name, key)
	return err
}

// GetMeta retrieves a metadata value: script get-meta <name> <key>
// Returns ("", nil) if stdout is empty.
func (o *metadataOps) GetMeta(name, key string) (string, error) {
	p := o.owner
	return p.run(nil, "get-meta", name, key)
}

// RemoveMeta removes a metadata key: script remove-meta <name> <key>
func (o *metadataOps) RemoveMeta(name, key string) error {
	p := o.owner
	_, err := p.run(nil, "remove-meta", name, key)
	return err
}

// Peek captures output from the session: script peek <name> <lines>
func (o *interactionOps) Peek(name string, lines int) (string, error) {
	p := o.owner
	return p.run(nil, "peek", name, strconv.Itoa(lines))
}

// ListRunning returns sessions matching a prefix: script list-running <prefix>
// Returns one name per stdout line. Empty stdout → empty slice (not nil).
func (o *inspectionOps) ListRunning(prefix string) ([]string, error) {
	p := o.owner
	out, err := p.run(nil, "list-running", prefix)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return []string{}, nil
	}
	return strings.Split(out, "\n"), nil
}

// ClearScrollback clears the scrollback: script clear-scrollback <name>
func (o *interactionOps) ClearScrollback(name string) error {
	p := o.owner
	_, err := p.run(nil, "clear-scrollback", name)
	return err
}

// CheckImage verifies that a container image exists locally by invoking:
// script check-image <image>. Non-container providers return exit 2 (unknown
// operation), which runWithTimeout treats as success — making this a safe
// no-op for tmux-only setups.
func (o *inspectionOps) CheckImage(image string) error {
	p := o.owner
	_, err := p.run(nil, "check-image", image)
	return err
}

// CopyTo copies src into the named session at relDst: script copy-to <name> <src> <relDst>
// Best-effort: returns nil on error.
func (o *interactionOps) CopyTo(name, src, relDst string) error {
	p := o.owner
	_, err := p.run(nil, "copy-to", name, src, relDst)
	return err
}

// SendKeys sends bare tmux-style keystrokes (e.g., "Enter", "Down") to the
// named session: script send-keys <name> <key1> [key2 ...]
// Used for dialog dismissal and other non-text input.
func (o *interactionOps) SendKeys(name string, keys ...string) error {
	p := o.owner
	args := append([]string{"send-keys", name}, keys...)
	_, err := p.run(nil, args...)
	return err
}

// RunLive re-applies session_live commands. For exec providers, runs
// commands via the adapter script. Best-effort: returns nil on failure.
func (o *lifecycleOps) RunLive(_ string, _ runtime.Config) error {
	return nil // exec providers don't support live re-apply yet
}

// Capabilities reports exec provider capabilities. The exec provider
// delegates everything to a user-supplied script and does not natively
// support attachment or activity detection.
func (o *inspectionOps) Capabilities() runtime.ProviderCapabilities {
	return runtime.ProviderCapabilities{}
}

// SleepCapability reports that exec-backed sessions support timed-only idle
// sleep via controller-driven lifecycle decisions.
func (o *inspectionOps) SleepCapability(string) runtime.SessionSleepCapability {
	return runtime.SessionSleepCapabilityTimedOnly
}

// GetLastActivity returns the last activity time: script get-last-activity <name>
// Expects RFC3339 on stdout, or empty for unsupported. Malformed → zero time.
func (o *inspectionOps) GetLastActivity(name string) (time.Time, error) {
	p := o.owner
	out, err := p.run(nil, "get-last-activity", name)
	if err != nil {
		return time.Time{}, err
	}
	if out == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, out)
	if err != nil {
		// Malformed timestamp → zero time, no error.
		return time.Time{}, nil
	}
	return t, nil
}
