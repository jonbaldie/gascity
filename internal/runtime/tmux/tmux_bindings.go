package tmux

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// SetCrewCycleBindings sets up C-b n/p to cycle through sessions.
// This is now an alias for SetCycleBindings - the unified command detects
// session type automatically.
//
// IMPORTANT: We pass #{session_name} to the command because run-shell doesn't
// reliably preserve the session context. tmux expands #{session_name} at binding
// resolution time (when the key is pressed), giving us the correct session.
func (t *Tmux) SetCrewCycleBindings(session string) error {
	return t.SetCycleBindings(session)
}

// SetTownCycleBindings sets up C-b n/p to cycle through sessions.
// This is now an alias for SetCycleBindings - the unified command detects
// session type automatically.
func (t *Tmux) SetTownCycleBindings(session string) error {
	return t.SetCycleBindings(session)
}

// isGTBinding checks if the given key already has a Gas Town if-shell binding.
// Used to skip redundant re-binding on repeated ConfigureGasTownSession calls,
// preserving the user's original fallback captured on the first call.
func (t *Tmux) isGTBinding(table, key string) bool {
	output, err := t.run("list-keys", "-T", table, key)
	if err != nil || output == "" {
		return false
	}
	// GT bindings use if-shell with a run-shell/display-popup invoking "gt ".
	// Require both "if-shell" and "gt " to avoid false positives on user
	// bindings that happen to contain "gt " without the if-shell guard.
	return strings.Contains(output, "if-shell") && strings.Contains(output, "gt ")
}

func bindingKeyToken(fields []string) (string, bool) {
	for i, field := range fields {
		if field == "-T" && i+2 < len(fields) {
			return fields[i+2], true
		}
	}
	return "", false
}

func bindingCommand(output, key string) string {
	idx := strings.Index(output, " "+key+" ")
	if idx < 0 {
		return ""
	}
	command := strings.TrimSpace(output[idx+len(" "+key+" "):])
	if command == "" {
		return ""
	}
	return command
}

// getKeyBinding returns the current tmux command bound to the given key in the
// specified key table. Returns empty string if no binding exists or if querying
// fails. This is used to capture user bindings before overwriting them, so the
// original binding can be preserved in the else branch of an if-shell guard.
//
// The returned string is a tmux command (e.g., "next-window", "run-shell 'lazygit'")
// suitable for use as a command argument to bind-key or if-shell.
//
// If the existing binding is already a Gas Town if-shell binding (detected by
// the presence of both "if-shell" and "gt " in the output), it is treated as
// no prior binding to avoid recursive wrapping on repeated calls.
func (t *Tmux) getKeyBinding(table, key string) string {
	// tmux list-keys -T <table> <key> outputs a line like:
	//   bind-key -T prefix g if-shell "..." "run-shell 'gt agents menu'" ":"
	// We need to extract just the command portion.
	//
	// Assumed format (tested with tmux 3.3+):
	//   bind-key [-r] -T <table> <key> <command...>
	// If tmux changes this format, parsing fails safely (returns ""),
	// which causes the caller to use its default fallback.
	output, err := t.run("list-keys", "-T", table, key)
	if err != nil || output == "" {
		return ""
	}

	// If this is already a Gas Town binding (from a previous ConfigureGasTownSession call),
	// don't capture it — we'd end up wrapping our own if-shell in another if-shell.
	// We check for both "if-shell" and "gt " to avoid false-positiving on user
	// bindings that happen to contain the substring "gt ".
	if strings.Contains(output, "if-shell") && strings.Contains(output, "gt ") {
		return ""
	}

	// Parse the binding command from list-keys output.
	// Format: "bind-key [-r] -T <table> <key> <command...>"
	// We need everything after the key name.
	// Find the key in the output and take everything after it.
	fields := strings.Fields(output)
	keyToken, ok := bindingKeyToken(fields)
	if !ok {
		return ""
	}
	return bindingCommand(output, keyToken)
}

// safePrefixRe matches the character set guaranteed by beadsPrefixRegexp in
// internal/rig/manager.go.  Used as defense-in-depth: if rigs.json is
// hand-edited with regex metacharacters or shell-special chars, we skip the
// entry rather than injecting it into a grep -Eq / tmux if-shell fragment.
var safePrefixRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]{0,19}$`)

// PrefixResolver.v is a function that returns all registered session prefixes.
// In gastown this was config.AllRigPrefixes(townRoot). Callers inject their
// own resolver to avoid coupling tmux to the config package.
var PrefixResolver = newHook[func() []string](nil)

// sessionPrefixPattern returns a grep -Eq pattern that matches any registered
// session name. The pattern is built dynamically from PrefixResolver.v (if set)
// so that rigs beyond the defaults are recognized.
//
// Example output: "^(bd|db|fa|gl|gt|hq|la|lc)-"
func sessionPrefixPattern() string {
	seen := map[string]bool{"hq": true, "gc": true} // always include defaults
	if PrefixResolver.v != nil {
		for _, p := range PrefixResolver.v() {
			if safePrefixRe.MatchString(p) {
				seen[p] = true
			}
		}
	}
	sorted := make([]string, 0, len(seen))
	for p := range seen {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	return "^(" + strings.Join(sorted, "|") + ")-"
}

// SetCycleBindings sets up C-b n/p to cycle through related sessions.
// The gt cycle command automatically detects the session type and cycles
// within the appropriate group:
// - Town sessions: Mayor ↔ Deacon
// - Crew sessions: All crew members in the same rig
//
// IMPORTANT: These bindings are conditional - they only run gt cycle for
// Gas Town sessions (those matching a registered rig prefix or "hq-").
// For non-GT sessions, the user's original binding is preserved. If no
// prior binding existed, the tmux defaults (next-window/previous-window)
// are used.
// See: https://github.com/steveyegge/gastown/issues/13
// See: https://github.com/steveyegge/gastown/issues/1548
//
// IMPORTANT: We pass #{session_name} to the command because run-shell doesn't
// reliably preserve the session context. tmux expands #{session_name} at binding
// resolution time (when the key is pressed), giving us the correct session.
func (t *Tmux) SetCycleBindings(_ string) error {
	// Skip if already configured — preserves user's original fallback from first call
	if t.isGTBinding("prefix", "n") {
		return nil
	}
	pattern := sessionPrefixPattern()
	ifShell := fmt.Sprintf("echo '#{session_name}' | grep -Eq '%s'", pattern)

	// Capture existing bindings before overwriting, falling back to tmux defaults
	nextFallback := t.getKeyBinding("prefix", "n")
	if nextFallback == "" {
		nextFallback = "next-window"
	}
	prevFallback := t.getKeyBinding("prefix", "p")
	if prevFallback == "" {
		prevFallback = "previous-window"
	}

	// C-b n → gt cycle next for Gas Town sessions, original binding otherwise
	if _, err := t.run("bind-key", "-T", "prefix", "n",
		"if-shell", ifShell,
		"run-shell 'gt cycle next --session #{session_name}'",
		nextFallback); err != nil {
		return err
	}
	// C-b p → gt cycle prev for Gas Town sessions, original binding otherwise
	if _, err := t.run("bind-key", "-T", "prefix", "p",
		"if-shell", ifShell,
		"run-shell 'gt cycle prev --session #{session_name}'",
		prevFallback); err != nil {
		return err
	}
	return nil
}

// SetFeedBinding configures C-b a to jump to the activity feed window.
// This creates the feed window if it doesn't exist, or switches to it if it does.
// Uses `gt feed --window` which handles both creation and switching.
//
// IMPORTANT: This binding is conditional - it only runs for Gas Town sessions
// (those matching a registered rig prefix or "hq-"). For non-GT sessions, the
// user's original binding is preserved. If no prior binding existed, the key
// press is silently ignored.
// See: https://github.com/steveyegge/gastown/issues/13
// See: https://github.com/steveyegge/gastown/issues/1548
func (t *Tmux) SetFeedBinding(_ string) error {
	// Skip if already configured — preserves user's original fallback from first call
	if t.isGTBinding("prefix", "a") {
		return nil
	}
	ifShell := fmt.Sprintf("echo '#{session_name}' | grep -Eq '%s'", sessionPrefixPattern())
	fallback := t.getKeyBinding("prefix", "a")
	if fallback == "" {
		// No prior binding — do nothing in non-GT sessions
		fallback = ":"
	}
	_, err := t.run("bind-key", "-T", "prefix", "a",
		"if-shell", ifShell,
		"run-shell 'gt feed --window'",
		fallback)
	return err
}

// SetAgentsBinding configures C-b g to open the agent switcher popup menu.
// This runs `gt agents menu` which displays a tmux popup with all Gas Town agents.
//
// IMPORTANT: This binding is conditional - it only runs for Gas Town sessions
// (those matching a registered rig prefix or "hq-"). For non-GT sessions, the
// user's original binding is preserved. If no prior binding existed, the key
// press is silently ignored.
// See: https://github.com/steveyegge/gastown/issues/1548
func (t *Tmux) SetAgentsBinding(_ string) error {
	// Skip if already configured — preserves user's original fallback from first call
	if t.isGTBinding("prefix", "g") {
		return nil
	}
	ifShell := fmt.Sprintf("echo '#{session_name}' | grep -Eq '%s'", sessionPrefixPattern())
	fallback := t.getKeyBinding("prefix", "g")
	if fallback == "" {
		// No prior binding — do nothing in non-GT sessions
		fallback = ":"
	}
	_, err := t.run("bind-key", "-T", "prefix", "g",
		"if-shell", ifShell,
		"run-shell 'gt agents menu'",
		fallback)
	return err
}
