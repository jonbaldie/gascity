package exec

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestFinishStartupWatchReportsEachTerminalOutcome(t *testing.T) {
	t.Run("scan error before first event", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		done := make(chan error, 1)
		scanErr := errors.New("scan failed")
		finishStartupWatch(scanErr, nil, "", false, first, done)
		result := <-first
		if !errors.Is(result.err, scanErr) || !strings.Contains(result.err.Error(), "startup watcher scan") {
			t.Fatalf("first result = %#v, want wrapped scan error", result)
		}
		if !errors.Is(<-done, scanErr) {
			t.Fatalf("done error does not wrap scan error")
		}
	})

	t.Run("wait error before first event", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		done := make(chan error, 1)
		waitErr := errors.New("watch failed")
		finishStartupWatch(nil, waitErr, "watch stderr", false, first, done)
		result := <-first
		if result.err == nil || !strings.Contains(result.err.Error(), "watch stderr") {
			t.Fatalf("first result = %#v, want stderr error", result)
		}
		if got := (<-done).Error(); !strings.Contains(got, "watch stderr") {
			t.Fatalf("done error = %q, want stderr", got)
		}
	})

	t.Run("unsupported before first event", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		done := make(chan error, 1)
		finishStartupWatch(nil, nil, "", false, first, done)
		if result := <-first; !result.unsupported {
			t.Fatalf("first result = %#v, want unsupported", result)
		}
		if err := <-done; err != nil {
			t.Fatalf("done error = %v, want nil", err)
		}
	})

	t.Run("scan error after first event", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		done := make(chan error, 1)
		finishStartupWatch(errors.New("late scan"), nil, "", true, first, done)
		select {
		case result := <-first:
			t.Fatalf("unexpected first result %#v", result)
		default:
		}
		if got := (<-done).Error(); !strings.Contains(got, "late scan") {
			t.Fatalf("done error = %q, want late scan", got)
		}
	})

	t.Run("wait error after first event", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		done := make(chan error, 1)
		waitErr := errors.New("late wait")
		finishStartupWatch(nil, waitErr, "", true, first, done)
		if err := <-done; !errors.Is(err, waitErr) {
			t.Fatalf("done error = %v, want wait error", err)
		}
	})
}

func TestAwaitStartupWatchHandlesCancellationAndResults(t *testing.T) {
	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		first := make(chan startupWatchFirstResult)
		events := make(chan string)
		done := make(chan error)
		gotEvents, closeWatch, ok, err := awaitStartupWatch(ctx, func() {}, first, events, done, time.Second)
		if gotEvents != nil || closeWatch != nil || ok || !errors.Is(err, context.Canceled) {
			t.Fatalf("await canceled = (%v, %T, %v, %v), want nil, nil, false, canceled", gotEvents, closeWatch, ok, err)
		}
	})

	t.Run("unsupported result", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		first <- startupWatchFirstResult{unsupported: true}
		done := make(chan error, 1)
		done <- nil
		gotEvents, closeWatch, ok, err := awaitStartupWatch(context.Background(), func() {}, first, make(chan string), done, time.Second)
		if gotEvents != nil || closeWatch != nil || ok || err != nil {
			t.Fatalf("await unsupported = (%v, %T, %v, %v), want nil, nil, false, nil", gotEvents, closeWatch, ok, err)
		}
	})

	t.Run("error result", func(t *testing.T) {
		watchErr := errors.New("first event failed")
		first := make(chan startupWatchFirstResult, 1)
		first <- startupWatchFirstResult{err: watchErr}
		done := make(chan error, 1)
		done <- watchErr
		gotEvents, closeWatch, ok, err := awaitStartupWatch(context.Background(), func() {}, first, make(chan string), done, time.Second)
		if gotEvents != nil || closeWatch != nil || ok || !errors.Is(err, watchErr) {
			t.Fatalf("await error = (%v, %T, %v, %v), want wrapped first-event error", gotEvents, closeWatch, ok, err)
		}
	})

	t.Run("event result exposes close function", func(t *testing.T) {
		first := make(chan startupWatchFirstResult, 1)
		first <- startupWatchFirstResult{content: "ready"}
		done := make(chan error, 1)
		done <- nil
		events := make(chan string, 1)
		gotEvents, closeWatch, ok, err := awaitStartupWatch(context.Background(), func() {}, first, events, done, time.Second)
		if gotEvents == nil || closeWatch == nil || !ok || err != nil {
			t.Fatalf("await event = (%v, %T, %v, %v), want stream and close function", gotEvents, closeWatch, ok, err)
		}
		if err := closeWatch(); err != nil {
			t.Fatalf("closeWatch: %v", err)
		}
	})
}

func TestStartupWatchAndProviderErrorHelpers(t *testing.T) {
	if formatStartupWatchError("", nil) != nil {
		t.Fatal("formatStartupWatchError(nil) returned an error")
	}
	plain := errors.New("plain")
	if got := formatStartupWatchError("", plain); !errors.Is(got, plain) {
		t.Fatalf("plain startup error = %v, want original error", got)
	}
	if got := formatStartupWatchError("detail", plain); got == nil || strings.Contains(got.Error(), "plain") || !strings.Contains(got.Error(), "detail") {
		t.Fatalf("formatted startup error = %v, want stderr detail", got)
	}

	for _, message := range []string{"signal: killed", "signal: terminated", "exit status 137", "exit status 143"} {
		if !isCanceledStartupWatchError(errors.New(message)) {
			t.Errorf("isCanceledStartupWatchError(%q) = false", message)
		}
	}
	if isCanceledStartupWatchError(errors.New("ordinary failure")) || isCanceledStartupWatchError(nil) {
		t.Fatal("ordinary or nil startup error was treated as cancellation")
	}

	for _, code := range []string{"exit 2", "exit 1"} {
		err := exec.Command("sh", "-c", code).Run()
		if code == "exit 2" && !isUnknownOperation(err) {
			t.Fatalf("isUnknownOperation(%v) = false", err)
		}
		if code == "exit 1" && isUnknownOperation(err) {
			t.Fatalf("isUnknownOperation(%v) = true", err)
		}
	}
}

func TestProviderReportsScriptErrorsForQueries(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, `
case "$1" in
  list-running) echo "list failed" >&2; exit 1 ;;
  get-last-activity) echo "activity failed" >&2; exit 1 ;;
  start) echo "start failed" >&2; exit 1 ;;
  *) exit 2 ;;
esac
`)
	p := NewProvider(script)
	if _, err := p.ListRunning("prefix"); err == nil || !strings.Contains(err.Error(), "list failed") {
		t.Fatalf("ListRunning error = %v, want script error", err)
	}
	if _, err := p.GetLastActivity("session"); err == nil || !strings.Contains(err.Error(), "activity failed") {
		t.Fatalf("GetLastActivity error = %v, want script error", err)
	}
	if err := p.Start(context.Background(), "session", runtime.Config{}); err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("Start error = %v, want script error", err)
	}
}

func TestRunWithContextDistinguishesGenericStartFailure(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, `echo "ordinary failure" >&2; exit 1`)
	p := NewProvider(script)
	_, err := p.runWithContext(context.Background(), time.Second, nil, "start", "session")
	if err == nil || strings.Contains(err.Error(), "session already exists") || errors.Is(err, runtime.ErrSessionExists) {
		t.Fatalf("runWithContext generic start error = %v, want ordinary error", err)
	}
}
