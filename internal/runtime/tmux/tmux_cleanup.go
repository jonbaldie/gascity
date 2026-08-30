package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// GetSessionCreatedUnix returns the Unix timestamp when a session was created.
// Returns 0 if the session doesn't exist or can't be queried.
func (t *Tmux) GetSessionCreatedUnix(session string) (int64, error) {
	out, err := t.run("display-message", "-t", session, "-p", "#{session_created}")
	if err != nil {
		return 0, err
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing session_created %q: %w", out, err)
	}
	return ts, nil
}

// CurrentSessionName returns the tmux session name for the current process.
// Uses TMUX_PANE for precise targeting — without it, display-message can
// return an arbitrary session when multiple sessions share a socket.
// Returns empty string if not in tmux.
func CurrentSessionName() string {
	tmuxEnv := os.Getenv("TMUX")
	if tmuxEnv == "" {
		return ""
	}
	// Prefer TMUX_PANE (e.g., "%5") for precise targeting. Without -t,
	// display-message returns the most recently active session, which
	// may not be ours when multiple sessions share the default socket.
	pane := os.Getenv("TMUX_PANE")
	var out []byte
	var err error
	if pane != "" {
		out, err = exec.Command("tmux", "display-message", "-t", pane, "-p", "#{session_name}").Output()
	} else {
		out, err = exec.Command("tmux", "display-message", "-p", "#{session_name}").Output()
	}
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CleanupOrphanedSessions scans for zombie Gas Town sessions and kills them.
// A zombie session is one where tmux is alive but the Claude process has died.
// This runs at `gt start` time to prevent session name conflicts and resource accumulation.
//
// The isGTSession predicate identifies Gas Town sessions (e.g. runtime.IsKnownSession).
// It is passed as a parameter to avoid a circular import from tmux → session.
//
// Returns:
//   - cleaned: number of zombie sessions that were killed
//   - err: error if session listing failed (individual kill errors are logged but not returned)
func (t *Tmux) CleanupOrphanedSessions(isGTSession func(string) bool) (cleaned int, err error) {
	sessions, err := t.ListSessions()
	if err != nil {
		return 0, fmt.Errorf("listing sessions: %w", err)
	}

	for _, sess := range sessions {
		// Only process Gas Town sessions
		if !isGTSession(sess) {
			continue
		}

		// Check if the session is a zombie (tmux alive, agent dead)
		if !t.IsAgentAlive(sess) {
			// Kill the zombie session
			if killErr := t.KillSessionWithProcesses(sess); killErr != nil {
				// Log but continue - other sessions may still need cleanup
				fmt.Printf("  warning: failed to kill orphaned session %s: %v\n", sess, killErr)
				continue
			}
			cleaned++
		}
	}

	return cleaned, nil
}

// SetPaneDiedHook sets a pane-died hook on a session to detect crashes.
// When the pane exits, tmux runs the hook command with exit status info.
// The agentID is used to identify the agent in crash logs (e.g., "gastown/Toast").
func (t *Tmux) SetPaneDiedHook(session, agentID string) error {
	if err := validateSessionName(session); err != nil {
		return err
	}
	// Sanitize agentID to prevent shell injection (session already validated by regex)
	agentID = strings.ReplaceAll(agentID, "'", "'\\''")
	session = strings.ReplaceAll(session, "'", "'\\''") // safe after validation, but keep for consistency

	// Hook command logs the crash with exit status
	// #{pane_dead_status} is the exit code of the process that died
	// We run gt log crash which records to the town log
	hookCmd := fmt.Sprintf(`run-shell "gt log crash --agent '%s' --session '%s' --exit-code #{pane_dead_status}"`,
		agentID, session)

	// Set the hook on this specific session
	_, err := t.run("set-hook", "-t", session, "pane-died", hookCmd)
	return err
}

// SetAutoRespawnHook configures a session to automatically respawn when the pane dies.
// This is used for persistent agents like Deacon that should never exit.
// PATCH-010: Fixes Deacon crash loop by respawning at tmux level.
//
// The hook:
// 1. Waits 3 seconds (debounce rapid crashes)
// 2. Respawns the pane with its original command
// 3. Re-enables remain-on-exit (respawn-pane resets it to off!)
//
// Requires remain-on-exit to be set first (called automatically by this function).
func (t *Tmux) SetAutoRespawnHook(session string) error {
	if err := validateSessionName(session); err != nil {
		return err
	}
	// First, enable remain-on-exit so the pane stays after process exit
	if err := t.SetRemainOnExit(session, true); err != nil {
		return fmt.Errorf("setting remain-on-exit: %w", err)
	}

	// Sanitize session name for shell safety
	safeSession := strings.ReplaceAll(session, "'", "'\\''")

	// Hook command: wait, respawn, then re-enable remain-on-exit
	// IMPORTANT: respawn-pane automatically resets remain-on-exit to off!
	// We must re-enable it after each respawn for continuous recovery.
	// The sleep prevents rapid respawn loops if Claude crashes immediately.
	hookCmd := fmt.Sprintf(`run-shell "sleep 3 && tmux respawn-pane -k -t '%s' && tmux set-option -t '%s' remain-on-exit on"`, safeSession, safeSession)

	// Set the hook on this specific session
	_, err := t.run("set-hook", "-t", session, "pane-died", hookCmd)
	if err != nil {
		return fmt.Errorf("setting pane-died hook: %w", err)
	}

	return nil
}
