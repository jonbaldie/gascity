package tmux

import (
	"fmt"
	"strings"
	"time"
)

// SendKeys sends keystrokes to a session and presses Enter.
// Always sends Enter as a separate command for reliability.
// Uses a debounce delay between paste and Enter to ensure paste completes.
func (t *Tmux) SendKeys(session, keys string) error {
	return t.SendKeysDebounced(session, keys, t.cfg.DebounceMs)
}

// SendKeysDebounced sends keystrokes with a configurable delay before Enter.
// The debounceMs parameter controls how long to wait after paste before sending Enter.
// This prevents race conditions where Enter arrives before paste is processed.
func (t *Tmux) SendKeysDebounced(session, keys string, debounceMs int) error {
	// Send text using literal mode (-l) to handle special chars
	if _, err := t.run("send-keys", "-t", session, "-l", keys); err != nil {
		return err
	}
	// Wait for paste to be processed
	if debounceMs > 0 {
		time.Sleep(time.Duration(debounceMs) * time.Millisecond)
	}
	// Send Enter separately - more reliable than appending to send-keys
	_, err := t.run("send-keys", "-t", session, "Enter")
	return err
}

// SendKeysRaw sends keystrokes without adding Enter.
func (t *Tmux) SendKeysRaw(session, keys string) error {
	_, err := t.run("send-keys", "-t", session, keys)
	return err
}

// SendKeysReplace sends keystrokes, clearing any pending input first.
// This is useful for "replaceable" notifications where only the latest matters.
// Uses Ctrl-U to clear the input line before sending the new message.
// The delay parameter controls how long to wait after clearing before sending (ms).
func (t *Tmux) SendKeysReplace(session, keys string, clearDelayMs int) error {
	// Send Ctrl-U to clear any pending input on the line
	if _, err := t.run("send-keys", "-t", session, "C-u"); err != nil {
		return err
	}

	// Small delay to let the clear take effect
	if clearDelayMs > 0 {
		time.Sleep(time.Duration(clearDelayMs) * time.Millisecond)
	}

	// Now send the actual message
	return t.SendKeys(session, keys)
}

// SendKeysDelayed sends keystrokes after a delay (in milliseconds).
// Useful for waiting for a process to be ready before sending input.
func (t *Tmux) SendKeysDelayed(session, keys string, delayMs int) error {
	time.Sleep(time.Duration(delayMs) * time.Millisecond)
	return t.SendKeys(session, keys)
}

// SendKeysDelayedDebounced sends keystrokes after a pre-delay, with a custom debounce before Enter.
// Use this when sending input to a process that needs time to initialize AND the message
// needs extra time between paste and Enter (e.g., Claude prompt injection).
// preDelayMs: time to wait before sending text (for process readiness)
// debounceMs: time to wait between text paste and Enter key (for paste completion)
func (t *Tmux) SendKeysDelayedDebounced(session, keys string, preDelayMs, debounceMs int) error {
	if preDelayMs > 0 {
		time.Sleep(time.Duration(preDelayMs) * time.Millisecond)
	}
	return t.SendKeysDebounced(session, keys, debounceMs)
}

// IsSessionAttached returns true if the session has any clients attached.
func (t *Tmux) IsSessionAttached(target string) bool {
	attached, err := t.run("display-message", "-t", target, "-p", "#{session_attached}")
	return err == nil && attached == "1"
}

// WakePane triggers a SIGWINCH in a pane by resizing it slightly then restoring.
// This wakes up Claude Code's event loop by simulating a terminal resize.
//
// When Claude runs in a detached tmux session, its TUI library may not process
// stdin until a terminal event occurs. Attaching triggers SIGWINCH which wakes
// the event loop. This function simulates that by doing a resize dance.
//
// Note: This always performs the resize. Use WakePaneIfDetached to skip
// attached sessions where the wake is unnecessary.
func (t *Tmux) WakePane(target string) {
	// Resize pane down by 1 row, then up by 1 row
	// This triggers SIGWINCH without changing the final pane size
	_, _ = t.run("resize-pane", "-t", target, "-y", "-1")
	time.Sleep(50 * time.Millisecond)
	_, _ = t.run("resize-pane", "-t", target, "-y", "+1")
}

// WakePaneIfDetached triggers a SIGWINCH only if the session is detached.
// This avoids unnecessary latency on attached sessions where Claude is
// already processing terminal events.
func (t *Tmux) WakePaneIfDetached(target string) {
	if t.IsSessionAttached(target) {
		return
	}
	t.WakePane(target)
}

func (t *Tmux) providerEnv(target string) string {
	provider, err := t.GetEnvironment(target, "GC_PROVIDER")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(provider)
}

// CloseHiddenAttachClient tears down the short-lived hidden client used to
// make detached Gemini Ctrl-C interrupts behave like a real attached terminal.
func (t *Tmux) CloseHiddenAttachClient(target string) {
	t.hiddenAttachMu.Lock()
	client := t.hiddenAttachClients[target]
	delete(t.hiddenAttachClients, target)
	t.hiddenAttachMu.Unlock()

	if client == nil {
		return
	}
	client.cancel()
	_ = client.stdin.Close()
	select {
	case <-client.done:
	case <-time.After(500 * time.Millisecond):
	}
}

// isTransientSendKeysError returns true if the error from tmux send-keys is
// transient and safe to retry. "not in a mode" occurs when the target pane's
// TUI hasn't initialized its input handling yet (common during cold startup).
func isTransientSendKeysError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "not in a mode")
}

// sendKeysLiteralWithRetry sends literal text to a tmux target, retrying on
// transient errors (e.g., "not in a mode" during agent TUI startup).
// This is the core retry loop used by both NudgeSession and NudgePane.
//
// Returns nil on success, or the last error after all retries are exhausted.
// Non-transient errors (session not found, no server) fail immediately.
//
// Related upstream issues:
//   - #1216: Nudge delivery reliability (input collision — NOT addressed here)
//   - #1275: Graceful nudge delivery (work interruption — NOT addressed here)
//
// This function ONLY addresses the startup race where the agent TUI hasn't
// initialized yet, causing tmux send-keys to fail with "not in a mode".
func (t *Tmux) sendKeysLiteralWithRetry(target, text string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	interval := t.cfg.NudgeRetryInterval
	var lastErr error

	for time.Now().Before(deadline) {
		_, err := t.run("send-keys", "-t", target, "-l", text)
		if err == nil {
			return nil
		}
		if !isTransientSendKeysError(err) {
			return err // non-transient (session gone, no server) — fail fast
		}
		lastErr = err
		// Clamp sleep to remaining time so we don't overshoot the deadline.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		sleep := interval
		if sleep > remaining {
			sleep = remaining
		}
		time.Sleep(sleep)
		// Grow interval by 1.5x, capped at 2s to stay responsive.
		// 500ms → 750ms → 1125ms → 1687ms → 2s (capped)
		interval = interval * 3 / 2
		if interval > 2*time.Second {
			interval = 2 * time.Second
		}
	}
	return fmt.Errorf("agent not ready for input after %s: %w", timeout, lastErr)
}
