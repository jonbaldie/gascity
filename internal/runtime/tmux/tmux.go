// Package tmux provides a wrapper for tmux session operations via subprocess.
//
// Provenance: tmux session operations were copied from github.com/steveyegge/gastown
// internal/tmux/tmux.go at upstream/main a4387800b619 (2026-02-22).
// External dependencies on gastown's config, constants, and telemetry
// packages were inlined. Methods are grouped by concern across tmux_*.go.
package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const pollInterval = 100 * time.Millisecond

// Config holds configurable timeouts and intervals for the tmux provider.
// All fields have sensible defaults matching the original hardcoded values.
type Config struct {
	SetupTimeout       time.Duration
	NudgeReadyTimeout  time.Duration
	NudgeRetryInterval time.Duration
	NudgeLockTimeout   time.Duration
	// NudgeIdleTimeout is how long Nudge waits for the agent to become idle
	// before sending the message. This prevents interrupting active tool calls.
	// If the agent doesn't become idle within this timeout, the message is
	// sent anyway (immediate fallback). Set to 0 to disable wait-idle and
	// always send immediately.
	NudgeIdleTimeout time.Duration
	DebounceMs       int
	DisplayMs        int
	// SocketName specifies the tmux socket name for per-city isolation.
	// When set, all tmux commands use "tmux -L <socket>" to connect to
	// a dedicated server. Empty means use the default tmux server.
	SocketName string
}

// DefaultConfig returns a Config with the original hardcoded values.
func DefaultConfig() Config {
	return Config{
		SetupTimeout:       10 * time.Second,
		NudgeReadyTimeout:  10 * time.Second,
		NudgeRetryInterval: 500 * time.Millisecond,
		NudgeLockTimeout:   30 * time.Second,
		NudgeIdleTimeout:   30 * time.Second,
		DebounceMs:         500,
		DisplayMs:          5000,
	}
}

// supportedShells lists shell binaries that can be detected in tmux panes.
var supportedShells = []string{"bash", "zsh", "sh", "fish", "tcsh", "ksh"}

// RuntimeConfig holds LLM runtime configuration relevant to tmux operations.
// This is a minimal subset of gastown's config.RuntimeConfig — only the fields
// that WaitForRuntimeReady actually reads.
type RuntimeConfig struct {
	Tmux *RuntimeTmuxConfig
}

// RuntimeTmuxConfig controls tmux heuristics for detecting runtime readiness.
type RuntimeTmuxConfig struct {
	ProcessNames      []string // tmux pane commands indicating runtime is running
	ReadyPromptPrefix string   // prompt prefix to detect readiness (e.g., "> ")
	ReadyDelayMs      int      // fixed delay used when prompt detection unavailable
}

// validSessionNameRe validates session names to prevent shell injection
var validSessionNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Common errors
var (
	ErrNoServer           = errors.New("no tmux server running")
	ErrSessionExists      = errors.New("session already exists")
	ErrSessionNotFound    = errors.New("session not found")
	ErrInvalidSessionName = errors.New("invalid session name")
	ErrIdleTimeout        = errors.New("agent not idle before timeout")
	// ErrNudgeSubmitUnconfirmed indicates the submit Enter was handed to tmux
	// but the agent's busy indicator was never observed within budget: the
	// message may be sitting drafted-but-unsubmitted in the pane. Callers
	// that can retry (the nudge queue dispatcher, the idle-claim backstop)
	// must treat this the same as an undelivered nudge: the queue must not
	// ack the item, so it requeues after the normal retry delay and consumes
	// one of its bounded attempts, exactly like any other delivery failure.
	ErrNudgeSubmitUnconfirmed = errors.New("nudge: submit Enter delivered to tmux but not confirmed (busy state never observed)")
)

const (
	hiddenAttachReadyTimeout = 2 * time.Second
	hiddenAttachMaxLifetime  = 20 * time.Second
	hiddenAttachPollInterval = 50 * time.Millisecond
)

// validateSessionName checks that a session name contains only safe characters.
// Returns ErrInvalidSessionName if the name contains dots, colons, or other
// characters that cause tmux to silently fail or produce cryptic errors.
func validateSessionName(name string) error {
	if name == "" || !validSessionNameRe.MatchString(name) {
		return fmt.Errorf("%w %q: must match %s", ErrInvalidSessionName, name, validSessionNameRe.String())
	}
	return nil
}

// executor runs tmux subprocess commands.
// Abstracted for unit testing of argument construction (socket flags, etc.).
type executor interface {
	execute(_ []string) (string, error)
	executeCtx(_ context.Context, _ []string) (string, error)
}

// realExecutor runs actual tmux subprocesses.
type realExecutor struct{}

func (realExecutor) execute(args []string) (string, error) {
	cmd := exec.Command("tmux", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "", wrapError(err, stderr.String(), args)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// NewTmux creates a new Tmux wrapper with default configuration.
func NewTmux() *Tmux {
	return &Tmux{cfg: DefaultConfig(), exec: realExecutor{}}
}

// NewTmuxWithConfig creates a new Tmux wrapper with the given configuration.
func NewTmuxWithConfig(cfg Config) *Tmux {
	return &Tmux{cfg: cfg, exec: realExecutor{}}
}

// run executes a tmux command and returns stdout.
// All commands include -u flag for UTF-8 support regardless of locale settings.
// When SocketName is configured, -L <socket> is injected after -u.
// See: https://github.com/steveyegge/gastown/issues/1219
func (t *Tmux) run(args ...string) (string, error) {
	allArgs := []string{"-u"}
	if t.cfg.SocketName != "" {
		allArgs = append(allArgs, "-L", t.cfg.SocketName)
	}
	allArgs = append(allArgs, args...)

	return t.exec.execute(allArgs)
}

// wrapError wraps tmux errors with context.
func wrapError(err error, stderr string, args []string) error {
	stderr = strings.TrimSpace(stderr)
	if classified := classifyTmuxError(stderr); classified != nil {
		return classified
	}
	if stderr != "" {
		return fmt.Errorf("tmux %s: %s", args[0], stderr)
	}
	return fmt.Errorf("tmux %s: %w", args[0], err)
}

func classifyTmuxError(stderr string) error {
	if strings.Contains(stderr, "no server running") ||
		strings.Contains(stderr, "error connecting to") ||
		strings.Contains(stderr, "no current target") ||
		strings.Contains(stderr, "server exited unexpectedly") {
		return ErrNoServer
	}
	if strings.Contains(stderr, "duplicate session") {
		return ErrSessionExists
	}
	if strings.Contains(stderr, "session not found") ||
		strings.Contains(stderr, "can't find session") ||
		strings.Contains(stderr, "can't find pane") {
		return ErrSessionNotFound
	}
	return nil
}

// Verified-submit tuning. After the message is pasted, the submit Enter can be
// dropped when it races an unfinished bracketed paste or a detached-pane wake,
// leaving the text drafted but never submitted. For providers with a reliable
// "busy" indicator we confirm the submit landed and re-send Enter only while
// the pane is still idle — an already-submitted turn (busy) is never
// re-entered, so this cannot double-submit.
const (
	submitEnterMaxSends       = 3
	submitConfirmPollsPerSend = 4
	submitConfirmPollInterval = 150 * time.Millisecond
	submitReEnterBackoff      = 200 * time.Millisecond
	nudgeClearSettle          = 50 * time.Millisecond
)

const (
	// SessionHealthy means the session exists and the agent process is alive.
	SessionHealthy ZombieStatus = iota
	// SessionDead means the tmux session does not exist.
	SessionDead
	// AgentDead means the tmux session exists but the agent process has died.
	AgentDead
	// AgentHung means the tmux session and agent process exist but there has
	// been no tmux activity for longer than the specified threshold.
	AgentHung
)

// DefaultReadyPromptPrefix is the Claude Code prompt prefix used for idle detection.
// Claude Code uses ❯ (U+276F) as the prompt character.
const (
	DefaultReadyPromptPrefix = "❯ "
	sessionReadyPromptEnvKey = "GC_READY_PROMPT_PREFIX"
	// promptObservationLines widens prompt detection beyond the pane footer.
	// Claude's welcome/idle UI can leave several blank rows below the prompt,
	// so capturing only the last handful of lines misses the ready indicator.
	promptObservationLines = 120
	// codexInterruptBoundaryTailBytes is the transcript tail window scanned for
	// Codex's durable interrupt acknowledgement marker.
	codexInterruptBoundaryTailBytes = 16 * 1024
	// codexInterruptBoundaryRecentLines limits detection to the newest transcript
	// entries so an older interrupt marker does not satisfy a later interrupt.
	codexInterruptBoundaryRecentLines = 12
)

const (
	idleObservationTransient idleObservation = iota
	idleObservationBusy
	idleObservationPrompt
)
