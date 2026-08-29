// Package exec implements [mail.Provider] by delegating each operation to
// a user-supplied script via fork/exec. This follows the Git credential
// helper pattern: a single script receives the operation name as its first
// argument and communicates via JSON on stdin/stdout.
package exec //nolint:revive // internal package, always imported with alias

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/mail"
)

type writeOps struct {
	owner *Provider
}

type readOps struct {
	owner *Provider
}

type lifecycleOps struct {
	owner *Provider
}

// Provider implements [mail.Provider] by delegating to a user-supplied script.
type Provider struct {
	writeOps
	readOps
	lifecycleOps

	script  string
	timeout time.Duration
	ready   sync.Once // ensure-running called once
}

// NewProvider returns an exec mail provider that delegates to the given script.
func NewProvider(script string) *Provider {
	p := &Provider{
		script:  script,
		timeout: 30 * time.Second,
	}
	p.writeOps.owner = p
	p.readOps.owner = p
	p.lifecycleOps.owner = p
	return p
}

// Send delegates to: script send <to> with JSON {"from":"...","subject":"...","body":"..."} on stdin.
func (o *writeOps) Send(from, to, subject, body string) (mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	data, err := marshalSendInput(from, subject, body)
	if err != nil {
		return mail.Message{}, err
	}
	out, err := runScript(p, data, "send", to)
	if err != nil {
		return mail.Message{}, err
	}
	return unmarshalMessage(out)
}

// Inbox delegates to: script inbox <recipient>
func (o *readOps) Inbox(recipient string) ([]mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "inbox", recipient)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return unmarshalMessages(out)
}

// Get delegates to: script get <id>
func (o *readOps) Get(id string) (mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "get", id)
	if err != nil {
		return mail.Message{}, err
	}
	return unmarshalMessage(out)
}

// Read delegates to: script read <id>
func (o *readOps) Read(id string) (mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "read", id)
	if err != nil {
		return mail.Message{}, err
	}
	return unmarshalMessage(out)
}

// MarkRead delegates to: script mark-read <id>
func (o *writeOps) MarkRead(id string) error {
	p := o.owner
	p.ensureRunning()
	_, err := runScript(p, nil, "mark-read", id)
	return err
}

// MarkUnread delegates to: script mark-unread <id>
func (o *writeOps) MarkUnread(id string) error {
	p := o.owner
	p.ensureRunning()
	_, err := runScript(p, nil, "mark-unread", id)
	return err
}

// Archive delegates to: script archive <id>
// If the script writes "already archived" to stderr and exits non-zero,
// the error wraps [mail.ErrAlreadyArchived].
func (o *writeOps) Archive(id string) error {
	p := o.owner
	p.ensureRunning()
	_, err := runScript(p, nil, "archive", id)
	if err != nil && strings.Contains(err.Error(), "already archived") {
		return fmt.Errorf("exec mail archive: %w", mail.ErrAlreadyArchived)
	}
	return err
}

// Delete delegates to: script delete <id>
func (o *writeOps) Delete(id string) error {
	p := o.owner
	p.ensureRunning()
	_, err := runScript(p, nil, "delete", id)
	if err != nil && strings.Contains(err.Error(), "already archived") {
		return fmt.Errorf("exec mail delete: %w", mail.ErrAlreadyArchived)
	}
	return err
}

// All delegates to: script all <recipient>
func (o *readOps) All(recipient string) ([]mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "all", recipient)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return unmarshalMessages(out)
}

// Check delegates to: script check <recipient>
func (o *readOps) Check(recipient string) ([]mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "check", recipient)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return unmarshalMessages(out)
}

// Reply delegates to: script reply <id> with JSON {"from":"...","subject":"...","body":"..."} on stdin.
func (o *writeOps) Reply(id, from, subject, body string) (mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	data, err := marshalReplyInput(from, subject, body)
	if err != nil {
		return mail.Message{}, err
	}
	out, err := runScript(p, data, "reply", id)
	if err != nil {
		return mail.Message{}, err
	}
	return unmarshalMessage(out)
}

// Thread delegates to: script thread <thread-id>
func (o *readOps) Thread(threadID string) ([]mail.Message, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "thread", threadID)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return unmarshalMessages(out)
}

// Count delegates to: script count <recipient>
func (o *readOps) Count(recipient string) (int, int, error) {
	p := o.owner
	p.ensureRunning()
	out, err := runScript(p, nil, "count", recipient)
	if err != nil {
		return 0, 0, err
	}
	if out == "" {
		return 0, 0, nil
	}
	return unmarshalCount(out)
}

// ensureRunning calls "ensure-running" on the script once per provider
// lifetime. Exit 2 (unknown op) is treated as success.
func (o *lifecycleOps) ensureRunning() {
	p := o.owner
	p.ready.Do(func() {
		_, _ = runScript(p, nil, "ensure-running")
	})
}

// run executes the script with the given args, optionally piping stdinData
// to its stdin. Returns the trimmed stdout on success.
//
// Exit code 2 is treated as success (unknown operation — forward compatible).
// Any other non-zero exit code returns an error wrapping stderr.
func runScript(p *Provider, stdinData []byte, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, p.script, args...)
	cmd.WaitDelay = 2 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if stdinData != nil {
		cmd.Stdin = bytes.NewReader(stdinData)
	}

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if exitErr.ExitCode() == 2 {
				return "", nil
			}
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return "", fmt.Errorf("exec mail provider %s %s: %s", p.script, strings.Join(args, " "), errMsg)
	}

	return strings.TrimRight(stdout.String(), "\n"), nil
}

// Compile-time interface check.
var _ mail.Provider = (*Provider)(nil)
