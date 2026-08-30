package tmux

import (
	"context"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// AcceptStartupDialogs dismisses all Claude Code startup dialogs that can block
// automated sessions. Delegates to the shared [runtime.AcceptStartupDialogs]
// with tmux-specific peek and send-keys callbacks.
//
// Call this after starting Claude and waiting for it to initialize (WaitForCommand),
// but before sending any prompts. Idempotent: safe to call on sessions without dialogs.
func (t *Tmux) AcceptStartupDialogs(ctx context.Context, sess string) error {
	return t.DismissKnownDialogs(ctx, sess, 8*time.Second)
}

// DismissKnownDialogs dismisses known trust, permissions, and rate-limit
// dialogs using a bounded timeout.
func (t *Tmux) DismissKnownDialogs(ctx context.Context, sess string, timeout time.Duration) error {
	return runtime.AcceptStartupDialogsWithTimeout(ctx, timeout,
		func(lines int) (string, error) { return t.CapturePane(sess, lines) },
		func(keys ...string) error {
			for _, k := range keys {
				if _, err := t.run("send-keys", "-t", sess, k); err != nil {
					return err
				}
			}
			return nil
		},
	)
}
