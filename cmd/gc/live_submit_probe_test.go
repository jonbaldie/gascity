//go:build liveprobe

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

func preferRealBDOnPath(t *testing.T) {
	t.Helper()
	skipSlowCmdGCTest(t, "requires a live bd-managed session probe; run make test-cmd-gc-process for full coverage")

	currentPath := os.Getenv("PATH")
	pathEntries := filepath.SplitList(currentPath)
	for _, dir := range pathEntries {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, "bd")
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		cmd := exec.Command(candidate, "update", "--help")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Setenv("PATH", dir+string(os.PathListSeparator)+currentPath)
			return
		}
		if strings.Contains(string(out), `unknown subcommand "update"`) {
			continue
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+currentPath)
		return
	}

	t.Fatalf("no real bd binary found on PATH")
}

func resolveLiveProbeSessionID(cityPath string, cfg *config.City, store beads.Store, target, sessionID string) (string, error) {
	if sessionID != "" {
		return sessionID, nil
	}
	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, target)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, session.ErrSessionNotFound) {
		return "", err
	}
	return ensureSessionIDForTemplateWithOptions(cityPath, cfg, store, target, nil, ensureSessionForTemplateOptions{})
}

func TestLiveClaudeInterruptNow(t *testing.T) {
	preferRealBDOnPath(t)

	cityPath := os.Getenv("GC_LIVE_CITY")
	if cityPath == "" {
		cityPath = "/tmp/gc-claude-it"
	}
	target := os.Getenv("GC_LIVE_TARGET")
	if target == "" {
		target = "mayor"
	}
	sessionID := os.Getenv("GC_LIVE_SESSION_ID")

	cfg, err := loadCityConfig(cityPath)
	if err != nil {
		t.Fatalf("loadCityConfig(%q): %v", cityPath, err)
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt(%q): %v", cityPath, err)
	}
	sp, err := newSessionProviderByName(cfg.Session.Provider, cfg.Session, cfg.Workspace.Name, cityPath)
	if err != nil {
		t.Fatalf("newSessionProviderByName: %v", err)
	}
	mgr := newSessionManagerWithConfig(cityPath, store, sp, cfg)
	id, err := resolveLiveProbeSessionID(cityPath, cfg, store, target, sessionID)
	if err != nil {
		t.Fatalf("resolveLiveProbeSessionID(%q): %v", target, err)
	}
	info, err := mgr.Get(id)
	if err != nil {
		t.Fatalf("mgr.Get(%q): %v", id, err)
	}
	resumeCmd, hints := buildResumeCommand(t.TempDir(), cfg, info, "", io.Discard)
	socket := cfg.Session.Socket
	if socket == "" {
		socket = cfg.Workspace.Name
	}

	// Best-effort reset to an idle prompt before the probe.
	_ = tmuxSendKeys(socket, target, "C-c")
	_ = waitForPane(socket, target, 10*time.Second, func(text string) bool {
		return strings.Contains(text, "\n❯")
	})

	base := fmt.Sprintf("%d", time.Now().UnixNano())
	firstToken := "GC_LIVE_CLAUDE_1_" + base
	secondToken := "GC_LIVE_CLAUDE_2_" + base

	firstMessage := fmt.Sprintf("Use Bash to run sleep 20. After it finishes, reply with %s and nothing else.", firstToken)
	if _, err := mgr.Submit(context.Background(), id, firstMessage, resumeCmd, hints, session.SubmitIntentDefault); err != nil {
		t.Fatalf("first Submit(default): %v", err)
	}
	time.Sleep(4 * time.Second)

	secondMessage := fmt.Sprintf("Reply with %s and nothing else.", secondToken)
	if _, err := mgr.Submit(context.Background(), id, secondMessage, resumeCmd, hints, session.SubmitIntentInterruptNow); err != nil {
		t.Fatalf("second Submit(interrupt_now): %v", err)
	}

	if err := waitForPane(socket, target, 90*time.Second, func(text string) bool {
		return strings.Contains(text, "\n● "+secondToken)
	}); err != nil {
		t.Fatalf("waiting for second token %q: %v", secondToken, err)
	}

	pane, err := capturePane(socket, target, 220)
	if err != nil {
		t.Fatalf("capturePane(final): %v", err)
	}
	if strings.Contains(pane, "\n● "+firstToken) {
		t.Fatalf("saw first completion token after interrupt_now:\n%s", pane)
	}
}

type liveGeminiProbe struct {
	mgr       *session.Manager
	id        string
	resumeCmd string
	hints     runtime.Config
	socket    string
	target    string
}

func setupLiveGeminiProbe(t *testing.T) liveGeminiProbe {
	t.Helper()
	preferRealBDOnPath(t)
	cityPath := os.Getenv("GC_LIVE_CITY")
	if cityPath == "" {
		cityPath = "/tmp/gc-gemini-it"
	}
	target := os.Getenv("GC_LIVE_TARGET")
	if target == "" {
		target = "mayor"
	}
	sessionID := os.Getenv("GC_LIVE_SESSION_ID")
	cfg, err := loadCityConfig(cityPath)
	if err != nil {
		t.Fatalf("loadCityConfig(%q): %v", cityPath, err)
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt(%q): %v", cityPath, err)
	}
	sp, err := newSessionProviderByName(cfg.Session.Provider, cfg.Session, cfg.Workspace.Name, cityPath)
	if err != nil {
		t.Fatalf("newSessionProviderByName: %v", err)
	}
	mgr := newSessionManagerWithConfig(cityPath, store, sp, cfg)
	id, err := resolveLiveProbeSessionID(cityPath, cfg, store, target, sessionID)
	if err != nil {
		t.Fatalf("resolveLiveProbeSessionID(%q): %v", target, err)
	}
	info, err := mgr.Get(id)
	if err != nil {
		t.Fatalf("mgr.Get(%q): %v", id, err)
	}
	resumeCmd, hints := buildResumeCommand(t.TempDir(), cfg, info, "", io.Discard)
	socket := cfg.Session.Socket
	if socket == "" {
		socket = cfg.Workspace.Name
	}
	_ = tmuxSendKeys(socket, target, "Escape")
	_ = waitForPane(socket, target, 10*time.Second, func(text string) bool {
		return strings.Contains(text, "Type your message or @path/to/file")
	})
	return liveGeminiProbe{mgr: mgr, id: id, resumeCmd: resumeCmd, hints: hints, socket: socket, target: target}
}

func geminiReplyPrompt(token string) string {
	return fmt.Sprintf("Reply with %s and nothing else.", token)
}

func geminiTokenMatcher(token string) func(string) bool {
	return func(text string) bool {
		return paneHasTrimmedLine(text, "✦ "+token)
	}
}

func submitLiveGemini(t *testing.T, p liveGeminiProbe, prompt string, intent session.SubmitIntent) session.SubmitOutcome {
	t.Helper()
	outcome, err := p.mgr.Submit(context.Background(), p.id, prompt, p.resumeCmd, p.hints, intent)
	if err != nil {
		t.Fatalf("Submit(%v): %v", intent, err)
	}
	return outcome
}

func waitLiveGeminiToken(t *testing.T, p liveGeminiProbe, timeout time.Duration, token string) {
	t.Helper()
	if err := waitForPane(p.socket, p.target, timeout, geminiTokenMatcher(token)); err != nil {
		t.Fatalf("waiting for token %q: %v", token, err)
	}
}

func waitLiveGeminiLine(t *testing.T, p liveGeminiProbe, timeout time.Duration, line string) {
	t.Helper()
	if err := waitForPane(p.socket, p.target, timeout, func(text string) bool {
		return paneHasTrimmedLine(text, line)
	}); err != nil {
		t.Fatalf("waiting for %q: %v", line, err)
	}
}

func captureLiveGeminiPane(t *testing.T, p liveGeminiProbe, lines int) string {
	t.Helper()
	pane, err := capturePane(p.socket, p.target, lines)
	if err != nil {
		t.Fatalf("capturePane: %v", err)
	}
	return pane
}

func assertLiveGeminiBusyThenSecond(t *testing.T, pane, done, second, label string) {
	t.Helper()
	if !paneHasTrimmedLine(pane, done) || !paneHasTrimmedLine(pane, "✦ "+second) {
		t.Fatalf("%s path missing tokens:\n%s", label, pane)
	}
	if paneTrimmedLineIndex(pane, "✦ "+second) < paneTrimmedLineIndex(pane, done) {
		t.Fatalf("%s completed out of order:\n%s", label, pane)
	}
}

func TestLiveGeminiSubmitIntents(t *testing.T) {
	p := setupLiveGeminiProbe(t)
	base := fmt.Sprintf("%d", time.Now().UnixNano())

	idleToken := "GC_LIVE_GEM_IDLE_" + base
	submitLiveGemini(t, p, geminiReplyPrompt(idleToken), session.SubmitIntentDefault)
	waitLiveGeminiToken(t, p, 90*time.Second, idleToken)

	defaultDone := "GC_LIVE_GEM_DEFAULT_DONE_" + base
	defaultSecond := "GC_LIVE_GEM_DEFAULT_2_" + base
	submitLiveGemini(t, p, geminiBusyTurnPrompt("default", 180, defaultDone), session.SubmitIntentDefault)
	time.Sleep(1 * time.Second)
	submitLiveGemini(t, p, geminiReplyPrompt(defaultSecond), session.SubmitIntentDefault)
	waitLiveGeminiLine(t, p, 180*time.Second, defaultDone)
	waitLiveGeminiToken(t, p, 90*time.Second, defaultSecond)
	assertLiveGeminiBusyThenSecond(t, captureLiveGeminiPane(t, p, 320), defaultDone, defaultSecond, "default")

	followUpDone := "GC_LIVE_GEM_FOLLOW_DONE_" + base
	followUpSecond := "GC_LIVE_GEM_FOLLOW_2_" + base
	submitLiveGemini(t, p, geminiBusyTurnPrompt("follow", 180, followUpDone), session.SubmitIntentDefault)
	time.Sleep(1 * time.Second)
	outcome := submitLiveGemini(t, p, geminiReplyPrompt(followUpSecond), session.SubmitIntentFollowUp)
	if !outcome.Queued {
		t.Fatalf("follow_up outcome = %#v, want queued", outcome)
	}
	waitLiveGeminiLine(t, p, 180*time.Second, followUpDone)
	waitLiveGeminiToken(t, p, 90*time.Second, followUpSecond)
	assertLiveGeminiBusyThenSecond(t, captureLiveGeminiPane(t, p, 360), followUpDone, followUpSecond, "follow_up")

	interruptDone := "GC_LIVE_GEM_INTERRUPT_DONE_" + base
	interruptSecond := "GC_LIVE_GEM_INTERRUPT_2_" + base
	submitLiveGemini(t, p, geminiBusyTurnPrompt("interrupt", 180, interruptDone), session.SubmitIntentDefault)
	time.Sleep(1 * time.Second)
	submitLiveGemini(t, p, geminiReplyPrompt(interruptSecond), session.SubmitIntentInterruptNow)
	waitLiveGeminiToken(t, p, 90*time.Second, interruptSecond)
	pane := captureLiveGeminiPane(t, p, 420)
	if paneHasTrimmedLine(pane, interruptDone) {
		t.Fatalf("saw interrupted first token after interrupt_now:\n%s", pane)
	}
}

func geminiBusyTurnPrompt(label string, count int, completionMarker string) string {
	if count <= 0 {
		count = 1
	}
	base := fmt.Sprintf(
		"Write exactly %d numbered lines of the form '%s line N'. Do not use code fences or extra commentary.",
		count,
		label,
	)
	if completionMarker == "" {
		return base
	}
	return fmt.Sprintf(
		"Write exactly %d numbered lines of the form '%s line N'. After the numbered lines, write one final line exactly %s and nothing after it. Do not use code fences or extra commentary.",
		count,
		label,
		completionMarker,
	)
}

func paneHasTrimmedLine(text, want string) bool {
	return paneTrimmedLineIndex(text, want) >= 0
}

func paneTrimmedLineIndex(text, want string) int {
	for i, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == want {
			return i
		}
	}
	return -1
}

func waitForPane(socket, target string, timeout time.Duration, predicate func(string) bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		text, err := capturePane(socket, target, 220)
		if err == nil && predicate(text) {
			return nil
		}
		time.Sleep(1 * time.Second)
	}
	return fmt.Errorf("timeout after %s", timeout)
}

func capturePane(socket, target string, lines int) (string, error) {
	cmd := exec.Command("tmux", "-L", socket, "capture-pane", "-p", "-t", target, "-S", fmt.Sprintf("-%d", lines))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func tmuxSendKeys(socket, target string, keys ...string) error {
	args := []string{"-L", socket, "send-keys", "-t", target}
	args = append(args, keys...)
	cmd := exec.Command("tmux", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
