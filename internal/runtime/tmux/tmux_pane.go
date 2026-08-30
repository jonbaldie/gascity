package tmux

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// GetPaneCommand returns the current command running in a pane.
// Returns "bash", "zsh", "claude", "node", etc.
func (t *Tmux) GetPaneCommand(session string) (string, error) {
	// Use :^.0 (first window, first pane) to target the agent pane
	// regardless of tmux's base-index setting. The literal :0.0 fails
	// when base-index is 1 (a common tmux.conf setting), causing tmux
	// to resolve against the active window instead.
	out, err := t.run("display-message", "-t", session+":^.0", "-p", "#{pane_current_command}")
	if err != nil {
		return "", err
	}
	result := strings.TrimSpace(out)
	if result == "" {
		return "", fmt.Errorf("empty command for session %s (session may not exist)", session)
	}
	return result, nil
}

// FindAgentPane finds the pane running an agent process within a session.
// In multi-pane sessions, send-keys -t <session> targets the active/focused pane,
// which may not be the agent pane. This method enumerates all panes and returns
// the pane ID (e.g., "%5") of the one running the agent.
//
// Detection checks pane_current_command, then falls back to process tree inspection
// (same logic as IsRuntimeRunning) to handle agents started via shell wrappers.
//
// Returns ("", nil) if the session has only one pane (no disambiguation needed),
// or if no agent pane can be identified (caller should fall back to session targeting).
func (t *Tmux) FindAgentPane(session string) (string, error) {
	// List all panes across all windows (-s) with ID, command, and PID.
	// Without -s, list-panes only shows the active window's panes, missing
	// agent panes in other windows.
	out, err := t.run("list-panes", "-s", "-t", session, "-F", "#{pane_id}\t#{pane_current_command}\t#{pane_pid}")
	if err != nil {
		return "", err
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) <= 1 {
		// Single pane - no disambiguation needed
		return "", nil
	}

	// Get agent process names from session environment
	processNames := t.resolveSessionProcessNames(session)

	// Check each pane for agent process
	for _, line := range lines {
		paneID, found := agentPaneInLine(line, processNames)
		if found {
			return paneID, nil
		}
	}

	// No agent pane found
	return "", nil
}

func agentPaneInLine(line string, processNames []string) (string, bool) {
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) < 3 {
		return "", false
	}
	paneID, paneCmd, panePID := parts[0], parts[1], parts[2]
	if paneCommandMatches(paneCmd, processNames) {
		return paneID, true
	}
	if isSupportedShell(paneCmd) && hasDescendantWithNames(panePID, processNames, 0) {
		return paneID, true
	}
	if processMatchesNames(panePID, processNames) {
		return paneID, true
	}
	return "", false
}

// GetPaneID returns the pane identifier for a session's first pane.
// Returns a pane ID like "%0" that can be used with RespawnPane.
// Targets first window (:^.0) to be consistent with GetPaneCommand,
// GetPanePID, and GetPaneWorkDir.
func (t *Tmux) GetPaneID(session string) (string, error) {
	out, err := t.run("display-message", "-t", session+":^.0", "-p", "#{pane_id}")
	if err != nil {
		return "", err
	}
	result := strings.TrimSpace(out)
	if result == "" {
		return "", fmt.Errorf("no panes found in session %s", session)
	}
	return result, nil
}

// GetPaneWorkDir returns the current working directory of a pane.
// Targets first window (:^.0) to avoid returning the active pane's
// working directory in multi-pane sessions.
func (t *Tmux) GetPaneWorkDir(session string) (string, error) {
	out, err := t.run("display-message", "-t", session+":^.0", "-p", "#{pane_current_path}")
	if err != nil {
		return "", err
	}
	result := strings.TrimSpace(out)
	if result == "" {
		return "", fmt.Errorf("empty working directory for session %s (session may not exist)", session)
	}
	return result, nil
}

// GetPanePID returns the PID of the pane's main process.
// When target is a session name, explicitly targets pane 0 (:0.0) to avoid
// returning the active pane's PID in multi-pane sessions. When target is
// a pane ID (e.g., "%5"), uses it directly.
func (t *Tmux) GetPanePID(target string) (string, error) {
	tmuxTarget := target
	if !strings.HasPrefix(target, "%") {
		tmuxTarget = target + ":^.0"
	}
	out, err := t.run("display-message", "-t", tmuxTarget, "-p", "#{pane_pid}")
	if err != nil {
		return "", err
	}
	result := strings.TrimSpace(out)
	if result == "" {
		return "", fmt.Errorf("empty PID for target %s (session may not exist)", target)
	}
	return result, nil
}

// IsPaneDead reports whether the target pane's process has exited while the
// pane remains visible (for example because remain-on-exit is enabled).
// When target is a session name, pane 0 is queried explicitly.
func (t *Tmux) IsPaneDead(target string) (bool, error) {
	tmuxTarget := target
	if !strings.HasPrefix(target, "%") {
		tmuxTarget = target + ":^.0"
	}
	out, err := t.run("display-message", "-t", tmuxTarget, "-p", "#{pane_dead}")
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(out) {
	case "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("unexpected pane_dead value %q for target %s", out, target)
	}
}

// IsSessionRunning reports whether the tmux session exists and its primary pane
// still has a live process. Dead panes kept by remain-on-exit are treated as
// not running.
func (t *Tmux) IsSessionRunning(session string) bool {
	has, err := t.HasSession(session)
	if err != nil || !has {
		return false
	}
	dead, err := t.IsPaneDead(session)
	if err != nil {
		// Fall back to session existence on query failures to avoid false
		// negatives when tmux cannot report pane state.
		return true
	}
	return !dead
}

// GetSessionActivity returns the last meaningful activity time for a session.
//
// For detached agent sessions, tmux's #{session_activity} does not advance on
// pane I/O — it effectively sticks to creation/attach time. Query per-window
// activity instead and take the most recent timestamp so detached output and
// send-keys both count as activity.
func (t *Tmux) GetSessionActivity(session string) (time.Time, error) {
	out, err := t.run("list-windows", "-t", session, "-F", "#{window_activity}")
	if err != nil {
		return time.Time{}, err
	}

	timestamp, err := latestActivityTimestamp(out)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(timestamp, 0), nil
}

func latestActivityTimestamp(out string) (int64, error) {
	var latest int64
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		timestamp, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parsing window activity %q: %w", line, err)
		}
		if timestamp > latest {
			latest = timestamp
		}
	}
	if latest == 0 {
		return 0, fmt.Errorf("parsing window activity: no timestamps found")
	}
	return latest, nil
}
