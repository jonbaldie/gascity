package tmux

import (
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ZombieStatus describes the liveness state of a tmux agent session.
type ZombieStatus int

// String returns a human-readable label for the zombie status.
func (z ZombieStatus) String() string {
	switch z {
	case SessionHealthy:
		return "healthy"
	case SessionDead:
		return "session-dead"
	case AgentDead:
		return "agent-dead"
	case AgentHung:
		return "agent-hung"
	default:
		return "unknown"
	}
}

// IsZombie returns true if the status represents a zombie (any non-healthy state
// where the session exists but the agent is dead or hung).
func (z ZombieStatus) IsZombie() bool {
	return z == AgentDead || z == AgentHung
}

// CheckSessionHealth determines the health status of an agent session.
// It performs three levels of checking:
//  1. Session existence (tmux has-session)
//  2. Agent process liveness (IsAgentAlive — checks process tree)
//  3. Activity staleness (GetSessionActivity — checks tmux output timestamp)
//
// The maxInactivity parameter controls how long a session can be idle before
// being considered hung. Pass 0 to skip activity checking (only check process
// liveness). A reasonable default for production is 10-15 minutes.
//
// This is the preferred unified method for zombie detection across all agent types.
func (t *Tmux) CheckSessionHealth(session string, maxInactivity time.Duration) ZombieStatus {
	// Level 1: Does the tmux session exist?
	alive, err := t.HasSession(session)
	if err != nil || !alive {
		return SessionDead
	}

	// Level 2: Is the agent process running inside the session?
	if !t.IsAgentAlive(session) {
		return AgentDead
	}

	// Level 3: Has there been recent activity? (optional)
	if maxInactivity > 0 {
		lastActivity, err := t.GetSessionActivity(session)
		if err == nil && !lastActivity.IsZero() {
			if time.Since(lastActivity) > maxInactivity {
				return AgentHung
			}
		}
		// On error or zero time, skip activity check — don't false-positive
	}

	return SessionHealthy
}

// processMatchesNames checks if a process's binary name matches any of the given names.
// Uses ps to get the actual command name from the process's executable path.
// This handles cases where argv[0] is modified (e.g., Claude showing version "2.1.30").
func processNameSet(names []string) map[string]struct{} {
	nameSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		nameSet[name] = struct{}{}
	}
	return nameSet
}

func processCommandOutput(pid, column string) ([]string, bool) {
	out, err := exec.Command("ps", "-p", pid, "-o", column).Output()
	if err != nil {
		return nil, false
	}
	return strings.Fields(strings.TrimSpace(string(out))), true
}

func processNameMatchesCommand(pid string, nameSet map[string]struct{}) bool {
	fields, ok := processCommandOutput(pid, "comm=")
	if !ok || len(fields) == 0 {
		return false
	}
	_, matched := nameSet[filepath.Base(fields[0])]
	return matched
}

func processNameMatchesArgs(args []string, nameSet map[string]struct{}) bool {
	if len(args) == 0 {
		return false
	}
	if _, ok := nameSet[filepath.Base(args[0])]; ok {
		return true
	}
	return processNameMatchesInterpreterArgs(args, nameSet)
}

func processNameMatchesInterpreterArgs(args []string, nameSet map[string]struct{}) bool {
	knownInterpreters := map[string]struct{}{"node": {}, "bun": {}, "npx": {}, "deno": {}}
	runnerSubcommands := map[string]struct{}{"run": {}, "exec": {}, "x": {}}
	if _, ok := knownInterpreters[filepath.Base(args[0])]; !ok {
		return false
	}
	for _, token := range args[1:] {
		token = strings.TrimSpace(token)
		if token == "" || strings.HasPrefix(token, "-") {
			continue
		}
		if _, ok := runnerSubcommands[token]; ok {
			continue
		}
		return processNameMatchesToken(token, nameSet)
	}
	return false
}

func processNameMatchesToken(token string, nameSet map[string]struct{}) bool {
	base := filepath.Base(token)
	if _, ok := nameSet[base]; ok {
		return true
	}
	_, ok := nameSet[strings.TrimSuffix(base, filepath.Ext(base))]
	return ok
}

func processMatchesNames(pid string, names []string) bool {
	if len(names) == 0 {
		return false
	}
	nameSet := processNameSet(names)
	if processNameMatchesCommand(pid, nameSet) {
		return true
	}
	args, ok := processCommandOutput(pid, "args=")
	return ok && processNameMatchesArgs(args, nameSet)
}

// hasDescendantWithNames checks if a process has any descendant (child, grandchild, etc.)
// matching any of the given names. Recursively traverses the process tree up to maxDepth.
// Used when the pane command is a shell (bash, zsh) that launched an agent.
func hasDescendantWithNames(pid string, names []string, depth int) bool {
	const maxDepth = 10 // Prevent infinite loops in case of circular references
	if len(names) == 0 || depth > maxDepth {
		return false
	}
	// Use pgrep to find child processes.
	cmd := exec.Command("pgrep", "-P", pid)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		childPid := strings.TrimSpace(line)
		if childPid == "" {
			continue
		}
		if processMatchesNames(childPid, names) {
			return true
		}
		if hasDescendantWithNames(childPid, names, depth+1) {
			return true
		}
	}
	return false
}

// FindSessionByWorkDir finds tmux sessions where the pane's current working directory
// matches or is under the target directory. Returns session names that match.
// If processNames is provided, only returns sessions that match those processes.
// If processNames is nil or empty, returns all sessions matching the directory.
func (t *Tmux) FindSessionByWorkDir(targetDir string, processNames []string) ([]string, error) {
	sessions, err := t.ListSessions()
	if err != nil {
		return nil, err
	}

	var matches []string
	for _, session := range sessions {
		if session == "" {
			continue
		}

		workDir, err := t.GetPaneWorkDir(session)
		if err != nil {
			continue // Skip sessions we can't query
		}

		// Check if workdir matches target (exact match or subdir)
		if workDir == targetDir || strings.HasPrefix(workDir, targetDir+"/") {
			if len(processNames) > 0 {
				if t.IsRuntimeRunning(session, processNames) {
					matches = append(matches, session)
				}
				continue
			}
			matches = append(matches, session)
		}
	}

	return matches, nil
}
