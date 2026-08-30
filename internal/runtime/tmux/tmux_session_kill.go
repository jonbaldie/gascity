package tmux

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// KillSession terminates a tmux session.
func (t *Tmux) KillSession(name string) error {
	_, err := t.run("kill-session", "-t", name)
	return err
}

// processKillGracePeriod is how long to wait after SIGTERM before sending SIGKILL.
// 2 seconds gives processes time to clean up gracefully. The previous 100ms was too short
// and caused Claude processes to become orphans when they couldn't shut down in time.
const processKillGracePeriod = 2 * time.Second

func processExclusionSet(pids []string) map[string]bool {
	excluded := make(map[string]bool, len(pids))
	for _, pid := range pids {
		excluded[pid] = true
	}
	return excluded
}

func processTreeToKill(pid string, excluded map[string]bool) []string {
	descendants := getAllDescendants(pid)
	knownPIDs := make(map[string]bool, len(descendants)+1)
	knownPIDs[pid] = true
	for _, descendant := range descendants {
		knownPIDs[descendant] = true
	}
	pgid := getProcessGroupID(pid)
	if pgid != "" && pgid != "0" && pgid != "1" {
		descendants = append(descendants, collectReparentedGroupMembers(pgid, knownPIDs)...)
	}
	if len(excluded) == 0 {
		return descendants
	}
	toKill := make(map[string]bool, len(descendants))
	for _, descendant := range descendants {
		if !excluded[descendant] {
			toKill[descendant] = true
		}
	}
	filtered := make([]string, 0, len(toKill))
	for descendant := range toKill {
		filtered = append(filtered, descendant)
	}
	return filtered
}

func terminateProcessTree(pid string, excluded map[string]bool) {
	toKill := processTreeToKill(pid, excluded)
	for _, descendant := range toKill {
		_ = exec.Command("kill", "-TERM", descendant).Run()
	}
	time.Sleep(processKillGracePeriod)
	for _, descendant := range toKill {
		_ = exec.Command("kill", "-KILL", descendant).Run()
	}
	if excluded[pid] {
		return
	}
	_ = exec.Command("kill", "-TERM", pid).Run()
	time.Sleep(processKillGracePeriod)
	_ = exec.Command("kill", "-KILL", pid).Run()
}

func killSessionAfterPaneLookupError(t *Tmux, name string, _ error) error {
	killErr := t.KillSession(name)
	if killErr == nil || errors.Is(killErr, ErrSessionNotFound) || errors.Is(killErr, ErrNoServer) {
		return nil
	}
	return killErr
}

func killSessionIgnoringMissing(t *Tmux, name string) error {
	err := t.KillSession(name)
	if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrNoServer) {
		return nil
	}
	return err
}

// KillSessionWithProcesses explicitly kills all processes in a session before terminating it.
// This prevents orphan processes that survive tmux kill-session due to SIGHUP being ignored.
//
// Process:
// 1. Get the pane's main process PID and its process group ID (PGID)
// 2. Kill the entire process group (catches reparented processes that stayed in the group)
// 3. Find all descendant processes recursively (catches any stragglers)
// 4. Send SIGTERM/SIGKILL to descendants
// 5. Kill the pane process itself
// 6. Kill the tmux session
//
// The process group kill is critical because:
// - pgrep -P only finds direct children (PPID matching)
// - Processes that reparent to init (PID 1) are missed by pgrep
// - But they typically stay in the same process group unless they call setsid()
//
// This ensures Claude processes and all their children are properly terminated.
func (t *Tmux) KillSessionWithProcesses(name string) error {
	pid, err := t.GetPanePID(name)
	if err != nil {
		return killSessionAfterPaneLookupError(t, name, err)
	}
	if pid != "" {
		terminateProcessTree(pid, nil)
	}
	return killSessionIgnoringMissing(t, name)
}

// KillSessionWithProcessesExcluding is like KillSessionWithProcesses but excludes
// specified PIDs from being killed. This is essential for self-kill scenarios where
// the calling process (e.g., gt done) is running inside the session it's terminating.
// Without exclusion, the caller would be killed before completing the cleanup.
func (t *Tmux) KillSessionWithProcessesExcluding(name string, excludePIDs []string) error {
	pid, err := t.GetPanePID(name)
	if err != nil {
		return killSessionAfterPaneLookupError(t, name, err)
	}
	if pid != "" {
		terminateProcessTree(pid, processExclusionSet(excludePIDs))
	}
	return killSessionIgnoringMissing(t, name)
}

// collectReparentedGroupMembers returns process group members that have been
// reparented to init (PPID == 1) but are not in the known descendant set.
// These are processes that were likely children in our tree but outlived their
// parent and got reparented to init while keeping the original PGID.
//
// This is safer than killing the entire process group blindly with
// syscall.Kill(-pgid, ...), which could hit unrelated processes if the PGID
// is shared or has been reused after the group leader exited.
func collectReparentedGroupMembers(pgid string, knownPIDs map[string]bool) []string {
	members := getProcessGroupMembers(pgid)
	var reparented []string
	for _, member := range members {
		if knownPIDs[member] {
			continue // Already in descendant list, will be handled there
		}
		// Check if reparented to init — probably was our child
		ppid := getParentPID(member)
		if ppid == "1" {
			reparented = append(reparented, member)
		}
		// Otherwise skip — this process is not in our tree and not reparented,
		// so it's likely unrelated and should not be killed
	}
	return reparented
}

// getAllDescendants recursively finds all descendant PIDs of a process.
// Returns PIDs in deepest-first order so killing them doesn't orphan grandchildren.
func getAllDescendants(pid string) []string {
	var result []string

	// Get direct children using pgrep
	out, err := exec.Command("pgrep", "-P", pid).Output()
	if err != nil {
		return result
	}

	children := strings.Fields(strings.TrimSpace(string(out)))
	for _, child := range children {
		// First add grandchildren (recursively) - deepest first
		result = append(result, getAllDescendants(child)...)
		// Then add this child
		result = append(result, child)
	}

	return result
}

// KillPaneProcesses explicitly kills all processes associated with a tmux pane.
// This prevents orphan processes that survive pane respawn due to SIGHUP being ignored.
//
// Process:
// 1. Get the pane's main process PID and its process group ID (PGID)
// 2. Kill the entire process group (catches reparented processes)
// 3. Find all descendant processes recursively (catches any stragglers)
// 4. Send SIGTERM/SIGKILL to descendants
// 5. Kill the pane process itself
//
// This ensures Claude processes and all their children are properly terminated
// before respawning the pane.
func (t *Tmux) KillPaneProcesses(pane string) error {
	pid, err := t.GetPanePID(pane)
	if err != nil {
		return fmt.Errorf("getting pane PID: %w", err)
	}
	if pid == "" {
		return fmt.Errorf("pane PID is empty")
	}
	terminateProcessTree(pid, nil)
	return nil
}

// KillPaneProcessesExcluding is like KillPaneProcesses but excludes specified PIDs
// from being killed. This is essential for self-handoff scenarios where the calling
// process (e.g., gt handoff running inside Claude Code) needs to survive long enough
// to call RespawnPane. Without exclusion, the caller would be killed before completing.
//
// The excluded PIDs should include the calling process and any ancestors that must
// survive. After this function returns, RespawnPane's -k flag will send SIGHUP to
// clean up the remaining processes.
func (t *Tmux) KillPaneProcessesExcluding(pane string, excludePIDs []string) error {
	pid, err := t.GetPanePID(pane)
	if err != nil {
		return fmt.Errorf("getting pane PID: %w", err)
	}
	if pid == "" {
		return fmt.Errorf("pane PID is empty")
	}
	terminateProcessTree(pid, processExclusionSet(excludePIDs))
	return nil
}

// KillServer terminates the entire tmux server and all sessions.
func (t *Tmux) KillServer() error {
	_, err := t.run("kill-server")
	if errors.Is(err, ErrNoServer) {
		return nil // Already dead
	}
	return err
}
