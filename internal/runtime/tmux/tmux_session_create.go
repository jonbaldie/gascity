package tmux

import (
	"errors"
	"fmt"
	"sort"
)

// NewSession creates a new detached tmux session.
func (t *Tmux) NewSession(name, workDir string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	_, err := t.run(args...)
	if err != nil {
		return err
	}
	// tmux 3.3+ sets window-size=manual on detached sessions, locking them
	// at 80x24 even after a client attaches. Reset to "latest" so the window
	// adapts to the largest attached client.
	t.run("set-option", "-wt", name, "window-size", "latest") //nolint:errcheck // best-effort
	return nil
}

// NewSessionWithCommand creates a new detached tmux session that immediately runs a command.
// Unlike NewSession + SendKeys, this avoids race conditions where the shell isn't ready
// or the command arrives before the shell prompt. The command runs directly as the
// initial process of the pane.
// See: https://github.com/anthropics/gastown/issues/280
func (t *Tmux) NewSessionWithCommand(name, workDir, command string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	// Add the command as the last argument - tmux runs it as the pane's initial process
	args = append(args, command)
	_, err := t.run(args...)
	if err != nil {
		return err
	}
	// tmux 3.3+: reset window-size from manual to latest (see NewSession).
	t.run("set-option", "-wt", name, "window-size", "latest") //nolint:errcheck // best-effort
	return nil
}

// NewSessionWithCommandAndEnv creates a new detached tmux session with environment
// variables set via -e flags. This ensures the initial shell process inherits the
// correct environment from the session, rather than inheriting from the tmux server
// or parent process. The -e flags set session-level environment before the shell
// starts, preventing stale env vars (e.g., GT_ROLE from a parent mayor session)
// from leaking into crew/polecat shells.
//
// The command should still use 'exec env' for WaitForCommand detection compatibility,
// but -e provides defense-in-depth for the initial shell environment.
// Requires tmux >= 3.2.
func (t *Tmux) NewSessionWithCommandAndEnv(name, workDir, command string, env map[string]string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}
	// Disable mouse mode and monitor-activity before creating the session.
	// With mouse on, tmux sends SGR mouse tracking sequences (\x1b[<...M)
	// into panes. When the gc controller polls tmux state (list-panes,
	// capture-pane, display-message), these sequences can arrive as stray
	// ESC bytes on the agent's stdin. Claude Code's TUI misinterprets lone
	// ESC as an Escape keypress, triggering "Interrupted" mid-tool-call.
	// Automated agents don't need mouse input, so disabling is safe.
	defer func() {
		t.run("set-option", "-t", name, "mouse", "off")             //nolint:errcheck
		t.run("set-option", "-wt", name, "monitor-activity", "off") //nolint:errcheck
	}()
	args := newSessionWithEnvArgs(name, workDir, command, env)
	_, err := t.run(args...)
	if err != nil {
		return err
	}
	// tmux 3.3+: reset window-size from manual to latest (see NewSession).
	t.run("set-option", "-wt", name, "window-size", "latest") //nolint:errcheck // best-effort
	return nil
}

func newSessionWithEnvArgs(name, workDir, command string, env map[string]string) []string {
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	// Add -e flags to set environment variables in the session before the shell starts.
	// Keys are sorted for deterministic behavior.
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var unsetKeys []string
	for _, k := range keys {
		if env[k] == "" {
			// Empty values mean "unset this var". Collect for env -u prefix.
			unsetKeys = append(unsetKeys, k)
		} else {
			args = append(args, "-e", fmt.Sprintf("%s=%s", k, env[k]))
		}
	}
	return append(args, unsetEnvironmentCommand(command, unsetKeys))
}

func unsetEnvironmentCommand(command string, unsetKeys []string) string {
	// For vars that need unsetting, prefix the command with env -u flags.
	// tmux -e sets session-level env but the shell process still inherits
	// from the tmux server's global environment. env -u ensures the var
	// is actually absent from the child process.
	if len(unsetKeys) == 0 || command == "" {
		return command
	}
	var prefix string
	for _, key := range unsetKeys {
		prefix += " -u " + key
	}
	return "env" + prefix + " " + command
}

// EnsureSessionFresh ensures a session is available and healthy.
// If the session exists but is a zombie (Claude not running), it kills the session first.
// This prevents "session already exists" errors when trying to restart dead agents.
//
// A session is considered a zombie if:
// - The tmux session exists
// - But Claude (node process) is not running in it
//
// Uses create-first approach to avoid TOCTOU race conditions in multi-agent
// environments where another agent could create the same session between a
// check and create call.
//
// Returns nil if session was created successfully or already exists with a running agent.
func (t *Tmux) EnsureSessionFresh(name, workDir string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}

	// Try to create the session first (atomic — avoids check-then-create race)
	err := t.NewSession(name, workDir)
	if err == nil {
		return nil // Created successfully
	}
	if !errors.Is(err, ErrSessionExists) {
		return fmt.Errorf("creating session: %w", err)
	}

	// Session already exists — check if it's a zombie
	if t.IsAgentRunning(name) {
		// Session is healthy (agent running) — nothing to do
		return nil
	}

	// Zombie session: tmux alive but agent dead
	// Kill it so we can create a fresh one
	// Use KillSessionWithProcesses to ensure all descendant processes are killed
	if err := t.KillSessionWithProcesses(name); err != nil {
		return fmt.Errorf("killing zombie session: %w", err)
	}

	// Create fresh session (handle race: another agent may have created it
	// between our kill and this create — that's fine, treat as success)
	err = t.NewSession(name, workDir)
	if errors.Is(err, ErrSessionExists) {
		return nil
	}
	return err
}
