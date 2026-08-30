package tmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// IsAgentRunning checks if an agent appears to be running in the session.
//
// If expectedPaneCommands is non-empty, the pane's current command must match one of them.
// If expectedPaneCommands is empty, any non-shell command counts as "agent running".
func (t *Tmux) IsAgentRunning(session string, expectedPaneCommands ...string) bool {
	cmd, err := t.GetPaneCommand(session)
	if err != nil {
		return false
	}

	if len(expectedPaneCommands) > 0 {
		for _, expected := range expectedPaneCommands {
			if expected != "" && cmd == expected {
				return true
			}
		}
		return false
	}

	// Fallback: any non-shell command counts as running.
	for _, shell := range supportedShells {
		if cmd == shell {
			return false
		}
	}
	return cmd != ""
}

// IsRuntimeRunning checks if a runtime appears to be running in the session.
// Checks both pane command and child processes (for agents started via shell).
// This is the unified agent detection method for all agent types.
func (t *Tmux) IsRuntimeRunning(session string, processNames []string) bool {
	if len(processNames) == 0 {
		return false
	}
	cmd, err := t.GetPaneCommand(session)
	if err != nil {
		return false
	}
	if paneCommandMatches(cmd, processNames) {
		return true
	}
	// Check for child processes if pane command is a shell or unrecognized.
	// This handles:
	// - Agents started with "bash -c 'export ... && agent ...'"
	// - Claude Code showing version as argv[0] (e.g., "2.1.29")
	pid, err := t.GetPanePID(session)
	if err != nil || pid == "" {
		return false
	}
	// If pane command is a shell, check descendants.
	if isSupportedShell(cmd) {
		return hasDescendantWithNames(pid, processNames, 0)
	}
	// If pane command is unrecognized (not in processNames, not a shell),
	// check if the process ITSELF matches (handles version-as-argv[0] like "2.1.30")
	// before checking descendants.
	if processMatchesNames(pid, processNames) {
		return true
	}
	// Finally check descendants as fallback
	return hasDescendantWithNames(pid, processNames, 0)
}

func paneCommandMatches(command string, names []string) bool {
	for _, name := range names {
		if command == name {
			return true
		}
	}
	return false
}

func isSupportedShell(command string) bool {
	for _, shell := range supportedShells {
		if command == shell {
			return true
		}
	}
	return false
}

// IsAgentAlive checks if an agent is running in the session using agent-agnostic detection.
// It reads GT_PROCESS_NAMES from the session environment for accurate process detection,
// falling back to GT_AGENT-based lookup for legacy sessions.
// This is the preferred method for zombie detection across all agent types.
func (t *Tmux) IsAgentAlive(session string) bool {
	return t.IsRuntimeRunning(session, t.resolveSessionProcessNames(session))
}

// resolveSessionProcessNames returns the process names to check for a session.
// Prefers GT_PROCESS_NAMES (set at startup, handles custom agents that shadow
// built-in presets). Falls back to GT_AGENT-based lookup for legacy sessions.
func (t *Tmux) resolveSessionProcessNames(session string) []string {
	// Prefer explicit process names set at startup (handles custom agents correctly)
	if names, err := t.GetEnvironment(session, "GT_PROCESS_NAMES"); err == nil && names != "" {
		return strings.Split(names, ",")
	}
	// Fallback: default to Claude's process names for backwards compatibility.
	// In gastown this called config.GetProcessNames which resolved from preset
	// registry. Inlined here to avoid the config dependency.
	return []string{"node", "claude"}
}

// WaitForCommand polls until the pane is NOT running one of the excluded commands.
// Useful for waiting until a shell has started a new process (e.g., claude).
// Returns nil when a non-excluded command is detected, or error on timeout.
//
// Includes an IsAgentAlive fallback: when the pane command stays as a shell
// (e.g., "bash"), the agent may be running as a descendant process via a
// wrapper script (e.g., "bash -c 'exec claude'"). In this case, pane_current_command
// never changes from "bash", but IsAgentAlive detects the descendant.
func (t *Tmux) WaitForCommand(ctx context.Context, session string, excludeCommands []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		cmd, err := t.GetPaneCommand(session)
		if err != nil {
			if err := waitForTmuxPoll(ctx); err != nil {
				return err
			}
			continue
		}
		if !commandExcluded(cmd, excludeCommands) || t.IsAgentAlive(session) {
			return nil
		}
		if err := waitForTmuxPoll(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("timeout waiting for command (still running excluded command)")
}

func commandExcluded(command string, excludedCommands []string) bool {
	for _, excluded := range excludedCommands {
		if command == excluded {
			return true
		}
	}
	return false
}

func waitForTmuxPoll(ctx context.Context) error {
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WaitForShellReady polls until the pane is running a shell command.
// Useful for waiting until a process has exited and returned to shell.
func (t *Tmux) WaitForShellReady(session string, timeout time.Duration) error {
	shells := supportedShells
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cmd, err := t.GetPaneCommand(session)
		if err != nil {
			time.Sleep(pollInterval)
			continue
		}
		for _, shell := range shells {
			if cmd == shell {
				return nil
			}
		}
		time.Sleep(pollInterval)
	}
	return fmt.Errorf("timeout waiting for shell")
}

// matchesPromptPrefix reports whether a captured pane line matches the
// configured ready-prompt prefix. It normalizes non-breaking spaces
// (U+00A0) to regular spaces before matching, because Claude Code uses
// NBSP after its ❯ prompt character while the default ReadyPromptPrefix
// uses a regular space. See https://github.com/steveyegge/gastown/issues/1387.
func matchesPromptPrefix(line, readyPromptPrefix string) bool {
	if readyPromptPrefix == "" {
		return false
	}
	trimmed := strings.TrimSpace(line)
	// Normalize NBSP (U+00A0) → regular space so that prompt matching
	// works regardless of which whitespace character the agent uses.
	trimmed = strings.ReplaceAll(trimmed, "\u00a0", " ")
	normalizedPrefix := strings.ReplaceAll(readyPromptPrefix, "\u00a0", " ")
	prefix := strings.TrimSpace(normalizedPrefix)
	return strings.HasPrefix(trimmed, normalizedPrefix) || (prefix != "" && trimmed == prefix)
}

func waitForRuntimeReadyDelay(ctx context.Context, delay, timeout time.Duration) error {
	if delay <= 0 {
		return nil
	}
	if delay > timeout {
		delay = timeout
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func (t *Tmux) runtimePromptVisible(session, prefix string) (bool, error) {
	lines, err := t.CapturePaneLines(session, promptObservationLines)
	if err != nil {
		return false, err
	}
	for _, line := range lines {
		if matchesPromptPrefix(line, prefix) {
			return true, nil
		}
	}
	return false, nil
}

func waitForRuntimeReadyPoll(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(200 * time.Millisecond):
		return nil
	}
}

func (t *Tmux) waitForRuntimePrompt(ctx context.Context, session, prefix string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		visible, err := t.runtimePromptVisible(session, prefix)
		if err != nil {
			if err := waitForRuntimeReadyPoll(ctx); err != nil {
				return err
			}
			continue
		}
		if visible {
			return nil
		}
		if err := waitForRuntimeReadyPoll(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("timeout waiting for runtime prompt")
}

// WaitForRuntimeReady polls until the agent runtime's ready prompt appears in
// the pane. Falls back to a fixed delay when prompt detection is unavailable.
func (t *Tmux) WaitForRuntimeReady(ctx context.Context, session string, rc *RuntimeConfig, timeout time.Duration) error {
	if rc == nil || rc.Tmux == nil {
		return nil
	}
	if rc.Tmux.ReadyPromptPrefix == "" {
		return waitForRuntimeReadyDelay(ctx, time.Duration(rc.Tmux.ReadyDelayMs)*time.Millisecond, timeout)
	}
	return t.waitForRuntimePrompt(ctx, session, rc.Tmux.ReadyPromptPrefix, timeout)
}

func idlePromptPrefix(configured string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	return DefaultReadyPromptPrefix
}

type idleObservation uint8

func idlePromptVisible(lines []string, promptPrefix, prefix string) bool {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if matchesPromptPrefix(trimmed, promptPrefix) || (prefix != "" && trimmed == prefix) {
			return true
		}
	}
	return false
}

func (t *Tmux) observeIdle(session, promptPrefix, prefix string) (idleObservation, error) {
	lines, err := t.CapturePaneLines(session, promptObservationLines)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrNoServer) {
			return idleObservationTransient, err
		}
		return idleObservationTransient, nil
	}
	if paneContainsBusyIndicator(lines) {
		return idleObservationBusy, nil
	}
	if idlePromptVisible(lines, promptPrefix, prefix) {
		return idleObservationPrompt, nil
	}
	return idleObservationBusy, nil
}

// WaitForIdle polls until the agent appears to be at an idle prompt.
// Unlike WaitForRuntimeReady (which is for bootstrap), this is for steady-state
// idle detection — used to avoid interrupting agents mid-work.
//
// To avoid false positives during inter-tool-call gaps (where the prompt is
// visible in scrollback but the agent is actively processing), this function:
//  1. Checks for "esc to interrupt" in the pane — if present, the agent is busy.
//  2. Requires 2 consecutive idle polls before confirming idle state.
//
// Returns nil if the agent becomes idle within the timeout.
// Returns an error if the timeout expires while the agent is still busy.
func (t *Tmux) WaitForIdle(ctx context.Context, session string, timeout time.Duration) error {
	promptPrefix := DefaultReadyPromptPrefix
	if configured, err := t.GetEnvironment(session, sessionReadyPromptEnvKey); err == nil {
		promptPrefix = idlePromptPrefix(configured)
	}
	prefix := strings.TrimSpace(promptPrefix)

	consecutiveIdle := 0
	const requiredConsecutive = 2

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		observation, err := t.observeIdle(session, promptPrefix, prefix)
		if err != nil {
			return err
		}

		if observation == idleObservationPrompt {
			consecutiveIdle++
			if consecutiveIdle >= requiredConsecutive {
				return nil
			}
		} else {
			consecutiveIdle = 0
		}
		if err := waitForIdlePoll(ctx); err != nil {
			return err
		}
	}
	return ErrIdleTimeout
}

func waitForIdlePoll(ctx context.Context) error {
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WaitForInterruptBoundary waits for a provider-native interrupt
// acknowledgement before the next user turn is injected.
func (t *Tmux) WaitForInterruptBoundary(ctx context.Context, session string, since time.Time, timeout time.Duration) error {
	provider, _ := t.GetEnvironment(session, "GC_PROVIDER")
	switch strings.TrimSpace(provider) {
	case "", "codex":
		// Continue below. Empty provider env can happen in tests or with
		// older sessions; fall back to process-tree detection.
	default:
		return runtime.ErrInteractionUnsupported
	}
	if strings.TrimSpace(provider) == "" && !t.targetLooksLikeProvider(session, "codex") {
		return runtime.ErrInteractionUnsupported
	}
	codexHome, err := t.GetEnvironment(session, "CODEX_HOME")
	if err != nil {
		return runtime.ErrInteractionUnsupported
	}
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return runtime.ErrInteractionUnsupported
	}
	return waitForCodexInterruptBoundary(ctx, codexHome, since, timeout)
}

func waitForCodexInterruptBoundary(ctx context.Context, codexHome string, since time.Time, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		transcriptPath, modTime, err := latestCodexTranscriptPath(codexHome)
		if err == nil && !modTime.Before(since) {
			tail, err := readFileTail(transcriptPath, codexInterruptBoundaryTailBytes)
			if err == nil && codexTranscriptTailContainsTurnAborted(tail) {
				return nil
			}
		}
		if err := waitForIdlePoll(ctx); err != nil {
			return err
		}
	}
	return ErrIdleTimeout
}

func latestCodexTranscriptPath(codexHome string) (string, time.Time, error) {
	root := filepath.Join(codexHome, "sessions")
	var latestPath string
	var latestMod time.Time
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if latestPath == "" || info.ModTime().After(latestMod) {
			latestPath = path
			latestMod = info.ModTime()
		}
		return nil
	})
	if latestPath == "" {
		if err != nil {
			return "", time.Time{}, err
		}
		return "", time.Time{}, os.ErrNotExist
	}
	return latestPath, latestMod, nil
}

func readFileTail(path string, maxBytes int64) (_ string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	offset := info.Size() - maxBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	buf, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

func codexTranscriptTailContainsTurnAborted(tail string) bool {
	lines := strings.Split(strings.TrimSpace(tail), "\n")
	seen := 0
	for i := len(lines) - 1; i >= 0 && seen < codexInterruptBoundaryRecentLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		seen++
		if !strings.Contains(line, "<turn_aborted>") {
			continue
		}
		if strings.Contains(line, `"role":"user"`) || strings.Contains(line, `"role": "user"`) ||
			strings.Contains(line, `"type":"user_message"`) || strings.Contains(line, `"type": "user_message"`) {
			return true
		}
	}
	return false
}

// paneContainsBusyIndicator checks captured pane lines for signs that the
// agent is actively processing. Claude Code displays "esc to interrupt" in
// the status bar while running tools or generating responses.
func paneContainsBusyIndicator(lines []string) bool {
	for _, line := range lines {
		if strings.Contains(line, "esc to interrupt") ||
			strings.Contains(line, "Press Esc or Ctrl+C to cancel") ||
			strings.Contains(line, "[current working directory ") {
			return true
		}
	}
	return false
}
