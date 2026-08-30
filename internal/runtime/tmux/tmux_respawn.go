package tmux

import (
	"fmt"
	"os"
)

// IsInsideTmux checks if the current process is running inside a tmux session.
// This is detected by the presence of the TMUX environment variable.
func IsInsideTmux() bool {
	return os.Getenv("TMUX") != ""
}

// SetMailClickBinding configures left-click on status-right to show mail preview.
// This creates a popup showing the first unread message when clicking the mail icon area.
//
// The binding is conditional: it only activates in Gas Town sessions (those matching
// a registered rig prefix or "hq-"). In non-GT sessions, the user's original
// MouseDown1StatusRight binding (if any) is preserved.
// See: https://github.com/steveyegge/gastown/issues/1548
func (t *Tmux) SetMailClickBinding(_ string) error {
	// Skip if already configured — preserves user's original fallback from first call
	if t.isGTBinding("root", "MouseDown1StatusRight") {
		return nil
	}
	ifShell := fmt.Sprintf("echo '#{session_name}' | grep -Eq '%s'", sessionPrefixPattern())
	fallback := t.getKeyBinding("root", "MouseDown1StatusRight")
	if fallback == "" {
		// No prior binding — do nothing in non-GT sessions
		fallback = ":"
	}
	_, err := t.run("bind-key", "-T", "root", "MouseDown1StatusRight",
		"if-shell", ifShell,
		"display-popup -E -w 60 -h 15 'gt mail peek || echo No unread mail'",
		fallback)
	return err
}

// RespawnPane kills all processes in a pane and starts a new command.
// This is used for "hot reload" of agent sessions - instantly restart in place.
// The pane parameter should be a pane ID (e.g., "%0") or session:window.pane format.
func (t *Tmux) RespawnPane(pane, command string) error {
	_, err := t.run("respawn-pane", "-k", "-t", pane, command)
	return err
}

// RespawnPaneWithWorkDir kills all processes in a pane and starts a new command
// in the specified working directory. Use this when the pane's current working
// directory may have been deleted.
func (t *Tmux) RespawnPaneWithWorkDir(pane, workDir, command string) error {
	args := []string{"respawn-pane", "-k", "-t", pane}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	args = append(args, command)
	_, err := t.run(args...)
	return err
}

// ClearHistory clears the scrollback history buffer for a pane.
// This resets copy-mode display from [0/N] to [0/0].
// The pane parameter should be a pane ID (e.g., "%0") or session:window.pane format.
func (t *Tmux) ClearHistory(pane string) error {
	_, err := t.run("clear-history", "-t", pane)
	return err
}

// SetRemainOnExit controls whether a pane stays around after its process exits.
// When on, the pane remains with "[Exited]" status, allowing respawn-pane to restart it.
// When off (default), the pane is destroyed when its process exits.
// This is essential for handoff: set on before killing processes, so respawn-pane works.
func (t *Tmux) SetRemainOnExit(pane string, on bool) error {
	value := "on"
	if !on {
		value = "off"
	}
	_, err := t.run("set-option", "-t", pane, "remain-on-exit", value)
	return err
}

// SwitchClient switches the current tmux client to a different session.
// Used after remote recycle to move the user's view to the recycled session.
func (t *Tmux) SwitchClient(targetSession string) error {
	_, err := t.run("switch-client", "-t", targetSession)
	return err
}
