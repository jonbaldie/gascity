package tmux

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// sessionNudgeLocks serializes nudges to the same session.
// This prevents interleaving when multiple nudges arrive concurrently,
// which can cause garbled input and missed Enter keys.
// Uses channel-based semaphores instead of sync.Mutex to support
// timed lock acquisition — preventing permanent lockout if a nudge hangs.
var sessionNudgeLocks sync.Map

// getSessionNudgeSem returns the channel semaphore for serializing nudges to a session.
// Creates a new semaphore if one doesn't exist for this session.
// The semaphore is a buffered channel of size 1 — send to acquire, receive to release.
func getSessionNudgeSem(session string) chan struct{} {
	sem := make(chan struct{}, 1)
	actual, _ := sessionNudgeLocks.LoadOrStore(session, sem)
	return actual.(chan struct{})
}

// acquireNudgeLock attempts to acquire the per-session nudge lock with a timeout.
// Returns true if the lock was acquired, false if the timeout expired.
func acquireNudgeLock(session string, timeout time.Duration) bool {
	sem := getSessionNudgeSem(session)
	select {
	case sem <- struct{}{}:
		return true
	case <-time.After(timeout):
		return false
	}
}

// releaseNudgeLock releases the per-session nudge lock.
func releaseNudgeLock(session string) {
	sem := getSessionNudgeSem(session)
	select {
	case <-sem:
	default:
		// Lock wasn't held — shouldn't happen, but don't block
	}
}

// submitEnterAndConfirm sends Enter and confirms the message submitted by
// observing the agent transition to its busy/processing state. It re-sends
// Enter only while the pane remains idle (submission not yet observed), so a
// turn that already started can never receive a second Enter.
//
// Returns:
//   - (true, nil)  — the agent went busy: the message submitted.
//   - (false, nil) — Enter was delivered to tmux but busy was never observed
//     within the budget (best-effort at this seam; NudgeSession maps this to
//     ErrNudgeSubmitUnconfirmed for verify-eligible providers).
//   - (false, err) — every Enter attempt failed at the tmux layer.
//
// All side effects are injected so the decision logic is unit-testable without
// a live tmux server.
func submitEnterAndConfirm(sendEnter func() error, wake func(), busy func() (bool, error), sleep func(time.Duration)) (bool, error) {
	var lastErr error
	for send := 0; send < submitEnterMaxSends; send++ {
		if send > 0 {
			// Re-confirm the pane is still idle before re-sending. A turn that
			// already submitted (busy) must never receive a second Enter.
			if isBusy, err := busy(); err == nil && isBusy {
				return true, nil
			}
			sleep(submitReEnterBackoff)
		}
		if err := sendEnter(); err != nil {
			lastErr = err
			continue
		}
		lastErr = nil // a later send succeeded; don't surface an earlier transient failure
		wake()
		for poll := 0; poll < submitConfirmPollsPerSend; poll++ {
			if isBusy, err := busy(); err == nil && isBusy {
				return true, nil
			}
			sleep(submitConfirmPollInterval)
		}
	}
	return false, lastErr
}

// paneBusy reports whether the target pane shows an active processing indicator
// (Claude's live spinner / "esc to interrupt"). Used to confirm a submitted turn.
func (t *Tmux) paneBusy(target string) (bool, error) {
	lines, err := t.CapturePaneLines(target, promptObservationLines)
	if err != nil {
		return false, err
	}
	return paneContainsBusyIndicator(lines), nil
}

// submitVerifyEligible reports whether the target runs a provider whose busy
// indicator is reliable enough to confirm a submit.
func (t *Tmux) submitVerifyEligible(target string) bool {
	if provider, err := t.GetEnvironment(target, "GC_PROVIDER"); err == nil {
		if submitVerifyEligibleFamily(strings.ToLower(strings.TrimSpace(provider))) {
			return true
		}
	}
	for _, family := range submitVerifyEligibleFamilies {
		if t.targetLooksLikeProvider(target, family) {
			return true
		}
	}
	return false
}

// submitVerifyEligibleFamilies are the provider families whose busy indicator
// paneContainsBusyIndicator can actually read: claude and codex both surface
// "esc to interrupt" (or equivalent) while processing.
//
// Eligibility is what makes an unconfirmed submit an ERROR instead of a silent
// success. Adding a family here is a promise about its busy indicator: a
// provider whose indicator is unreadable would report every delivery as
// unconfirmed and burn the queue's attempts re-pasting messages that already
// landed.
var submitVerifyEligibleFamilies = []string{"claude", "codex"}

func submitVerifyEligibleFamily(family string) bool {
	for _, eligible := range submitVerifyEligibleFamilies {
		if family == eligible {
			return true
		}
	}
	return false
}

func (t *Tmux) nudgeTarget(session string) string {
	if agentPane, err := t.FindAgentPane(session); err == nil && agentPane != "" {
		return agentPane
	}
	return session
}

func (t *Tmux) prepareNudge(session, target, message string) error {
	if _, err := t.run("send-keys", "-t", target, "C-u"); err != nil {
		return err
	}
	time.Sleep(nudgeClearSettle)
	if err := t.sendKeysLiteralWithRetry(target, message, t.cfg.NudgeReadyTimeout); err != nil {
		return err
	}
	time.Sleep(500 * time.Millisecond)
	if t.shouldSendEscapeBeforeEnter(target) {
		_, _ = t.run("send-keys", "-t", target, "Escape")
		time.Sleep(100 * time.Millisecond)
	}
	t.WakePaneIfDetached(session)
	return nil
}

func (t *Tmux) submitNudgeEnter(session, target string) error {
	sendEnter := func() error {
		_, err := t.run("send-keys", "-t", target, "Enter")
		return err
	}
	wake := func() { t.WakePaneIfDetached(session) }
	if t.submitVerifyEligible(target) {
		return t.submitVerifiedNudge(session, target, sendEnter, wake)
	}
	return submitBestEffortNudge(sendEnter, wake)
}

func (t *Tmux) submitVerifiedNudge(session, target string, sendEnter func() error, wake func()) error {
	confirmed, err := submitEnterAndConfirm(sendEnter, wake, func() (bool, error) { return t.paneBusy(target) }, time.Sleep)
	if err != nil {
		return fmt.Errorf("failed to send Enter: %w", err)
	}
	if !confirmed {
		return fmt.Errorf("%w: session %q", ErrNudgeSubmitUnconfirmed, session)
	}
	return nil
}

func submitBestEffortNudge(sendEnter func() error, wake func()) error {
	var lastErr error
	for attempt := 0; attempt < submitEnterMaxSends; attempt++ {
		if attempt > 0 {
			time.Sleep(submitReEnterBackoff)
		}
		if err := sendEnter(); err != nil {
			lastErr = err
			continue
		}
		wake()
		return nil
	}
	return fmt.Errorf("failed to send Enter after %d attempts: %w", submitEnterMaxSends, lastErr)
}

// NudgeSession sends a message to a Claude Code session reliably.
// This is the canonical way to send messages to Claude sessions.
// Uses: clear pending input + literal mode + 500ms debounce + separate Enter.
// After sending, triggers SIGWINCH to wake Claude in detached sessions.
// For verify-eligible providers (claude/codex), confirms the agent went busy
// after Enter; an unconfirmed submit returns ErrNudgeSubmitUnconfirmed so
// callers do not treat a stranded draft as clean delivery.
//
// If the agent TUI hasn't initialized yet (cold startup), retries with backoff
// up to NudgeReadyTimeout before giving up. See sendKeysLiteralWithRetry.
//
// IMPORTANT: Nudges to the same session are serialized to prevent interleaving.
// If multiple goroutines try to nudge the same session concurrently, they will
// queue up and execute one at a time. This prevents garbled input when
// SessionStart hooks and nudges arrive simultaneously.
func (t *Tmux) NudgeSession(session, message string) error {
	if !acquireNudgeLock(session, t.cfg.NudgeLockTimeout) {
		return fmt.Errorf("nudge lock timeout for session %q: previous nudge may be hung", session)
	}
	defer releaseNudgeLock(session)

	target := t.nudgeTarget(session)
	if err := t.prepareNudge(session, target, message); err != nil {
		return err
	}
	return t.submitNudgeEnter(session, target)
}

// NudgePane sends a message to a specific pane reliably.
// Same pattern as NudgeSession but targets a pane ID (e.g., "%9") instead of session name.
// After sending, triggers SIGWINCH to wake Claude in detached sessions.
// Nudges to the same pane are serialized to prevent interleaving.
func (t *Tmux) NudgePane(pane, message string) error {
	// Serialize nudges to this pane to prevent interleaving.
	// Use a timed lock to avoid permanent blocking if a previous nudge hung.
	if !acquireNudgeLock(pane, t.cfg.NudgeLockTimeout) {
		return fmt.Errorf("nudge lock timeout for pane %q: previous nudge may be hung", pane)
	}
	defer releaseNudgeLock(pane)

	// 1. Send text in literal mode with retry on transient errors
	if err := t.sendKeysLiteralWithRetry(pane, message, t.cfg.NudgeReadyTimeout); err != nil {
		return err
	}

	// 2. Wait 500ms for paste to complete (tested, required)
	time.Sleep(500 * time.Millisecond)

	// 3. See NudgeSession for why Escape is provider-specific.
	if t.shouldSendEscapeBeforeEnter(pane) {
		_, _ = t.run("send-keys", "-t", pane, "Escape")
		time.Sleep(100 * time.Millisecond)
	}

	// 4. Wake detached panes before Enter. See NudgeSession for why this
	// happens before and after submit.
	t.WakePaneIfDetached(pane)

	// 5. Send Enter with retry (critical for message submission)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if _, err := t.run("send-keys", "-t", pane, "Enter"); err != nil {
			lastErr = err
			continue
		}
		// 6. Wake again so the submitted turn is processed promptly.
		t.WakePaneIfDetached(pane)
		return nil
	}
	return fmt.Errorf("failed to send Enter after 3 attempts: %w", lastErr)
}

func (t *Tmux) shouldSendEscapeBeforeEnter(target string) bool {
	provider, err := t.GetEnvironment(target, "GC_PROVIDER")
	if err == nil {
		switch strings.TrimSpace(provider) {
		case "claude", "codex", "gemini":
			return false
		default:
			// Unrecognized provider (custom alias) — fall through to
			// process-tree detection instead of assuming escape is needed.
		}
	}
	if t.targetLooksLikeNoEscapeProvider(target) {
		return false
	}
	return true
}

func (t *Tmux) targetLooksLikeNoEscapeProvider(target string) bool {
	noEscapeProviders := []string{"claude", "codex", "gemini"}
	return t.targetLooksLikeAnyProvider(target, noEscapeProviders...)
}

func (t *Tmux) targetLooksLikeProvider(target, provider string) bool {
	return t.targetLooksLikeAnyProvider(target, provider)
}

func (t *Tmux) targetLooksLikeAnyProvider(target string, providers ...string) bool {
	pid, err := t.GetPanePID(target)
	if err != nil || strings.TrimSpace(pid) == "" {
		return false
	}
	if processMatchesNames(pid, providers) {
		return true
	}
	return hasDescendantWithNames(pid, providers, 0)
}
