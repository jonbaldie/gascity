package subprocess

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestSubprocessProviderNoOpAndBestEffortMethods(t *testing.T) {
	p := newTestProvider(t)
	if p.IsAttached("missing") {
		t.Fatal("IsAttached returned true for subprocess provider")
	}
	if err := p.Attach("missing"); err == nil {
		t.Fatal("Attach succeeded for subprocess provider")
	}
	if err := p.Nudge("missing", runtime.TextContent("hello")); err != nil {
		t.Fatalf("Nudge: %v", err)
	}
	if err := p.SendKeys("missing", "hello"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	if err := p.RunLive("missing", runtime.Config{}); err != nil {
		t.Fatalf("RunLive: %v", err)
	}
	if got, err := p.Peek("missing", 10); err != nil || got != "" {
		t.Fatalf("Peek = (%q, %v), want empty result", got, err)
	}
	if got, err := p.GetLastActivity("missing"); err != nil || !got.IsZero() {
		t.Fatalf("GetLastActivity = (%v, %v), want zero time", got, err)
	}
	if err := p.ClearScrollback("missing"); err != nil {
		t.Fatalf("ClearScrollback: %v", err)
	}
	if got := p.Capabilities(); got != (runtime.ProviderCapabilities{}) {
		t.Fatalf("Capabilities = %#v, want zero capabilities", got)
	}
	if got := p.SleepCapability("missing"); got != runtime.SessionSleepCapabilityTimedOnly {
		t.Fatalf("SleepCapability = %q, want timed_only", got)
	}

	if err := p.CopyTo("missing", filepath.Join(t.TempDir(), "not-there"), "x"); err != nil {
		t.Fatalf("CopyTo unknown session: %v", err)
	}
	validSrc := filepath.Join(t.TempDir(), "valid-source.txt")
	if err := os.WriteFile(validSrc, []byte("not copied"), 0o644); err != nil {
		t.Fatalf("WriteFile valid source: %v", err)
	}
	if err := p.CopyTo("missing", validSrc, ""); err != nil {
		t.Fatalf("CopyTo unknown session with valid source: %v", err)
	}

	workDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "source.txt")
	if err := os.WriteFile(src, []byte("copied"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	p.workDirs["known"] = workDir
	if err := p.CopyTo("known", src, "nested/destination.txt"); err != nil {
		t.Fatalf("CopyTo known session: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(workDir, "nested", "destination.txt"))
	if err != nil {
		t.Fatalf("ReadFile copied file: %v", err)
	}
	if string(got) != "copied" {
		t.Fatalf("copied contents = %q, want copied", got)
	}
}

func TestSubprocessMetadataMissingAndFilesystemErrors(t *testing.T) {
	p := newTestProvider(t)
	if got, err := p.GetMeta("missing", "key"); err != nil || got != "" {
		t.Fatalf("GetMeta missing = (%q, %v), want empty result", got, err)
	}
	if err := p.RemoveMeta("missing", "key"); err != nil {
		t.Fatalf("RemoveMeta missing: %v", err)
	}

	metaPath := p.metaPath("broken", "key")
	if err := os.MkdirAll(metaPath, 0o755); err != nil {
		t.Fatalf("MkdirAll metadata path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(metaPath, "child"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile metadata child: %v", err)
	}
	if err := p.SetMeta("broken", "key", "value"); err == nil {
		t.Fatal("SetMeta succeeded when metadata path was a directory")
	}
	if _, err := p.GetMeta("broken", "key"); err == nil {
		t.Fatal("GetMeta succeeded when metadata path was a directory")
	}
	if err := p.RemoveMeta("broken", "key"); err == nil {
		t.Fatal("RemoveMeta succeeded when metadata path was a non-empty directory")
	}
}

func TestSubprocessEnvironmentPreservesAndSortsOverrides(t *testing.T) {
	base := os.Environ()
	if got := subprocessEnvironment(nil); !reflect.DeepEqual(got, base) {
		t.Fatal("subprocessEnvironment(nil) changed the inherited environment")
	}
	got := subprocessEnvironment(map[string]string{"GC_TEST_B": "2", "GC_TEST_A": "1"})
	if len(got) < 2 || got[len(got)-2:] == nil {
		t.Fatal("subprocessEnvironment did not append overrides")
	}
	if got[len(got)-2] != "GC_TEST_A=1" || got[len(got)-1] != "GC_TEST_B=2" {
		t.Fatalf("override order = %#v, want sorted A then B", got[len(got)-2:])
	}
}

func TestSubprocessCommandConfiguresDetachedOutput(t *testing.T) {
	cmd, err := startSubprocessCommand("default-command", runtime.Config{})
	if err != nil {
		t.Fatalf("startSubprocessCommand default command: %v", err)
	}
	stdout, ok := cmd.Stdout.(*os.File)
	if !ok || stdout.Name() != os.DevNull {
		t.Fatalf("Stdout = %v, want %s", cmd.Stdout, os.DevNull)
	}
	stderr, ok := cmd.Stderr.(*os.File)
	if !ok || stderr.Name() != os.DevNull {
		t.Fatalf("Stderr = %v, want %s", cmd.Stderr, os.DevNull)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("default command Wait: %v", err)
	}

	workDir := t.TempDir()
	cmd, err = startSubprocessCommand("configured-command", runtime.Config{Command: "true", WorkDir: workDir})
	if err != nil {
		t.Fatalf("startSubprocessCommand configured command: %v", err)
	}
	if cmd.Dir != workDir {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, workDir)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("configured command Wait: %v", err)
	}
}

func TestSubprocessStartAndInterruptFailurePaths(t *testing.T) {
	if _, err := startSubprocessCommand("bad-workdir", runtime.Config{
		Command: "true",
		WorkDir: filepath.Join(t.TempDir(), "missing"),
	}); err == nil || !strings.Contains(err.Error(), "starting session") {
		t.Fatalf("startSubprocessCommand invalid workdir = %v, want start error", err)
	}

	p := newTestProvider(t)
	if err := p.Interrupt("missing"); err != nil {
		t.Fatalf("Interrupt missing = %v, want nil", err)
	}
	if !p.ProcessAlive("missing", nil) {
		t.Fatal("ProcessAlive with no process names returned false")
	}
	if p.ProcessAlive("missing", []string{"agent"}) {
		t.Fatal("ProcessAlive returned true for an unknown named process")
	}
}

func TestSubprocessStopRemovesDeadInMemoryProcess(t *testing.T) {
	p := newTestProvider(t)
	done := make(chan struct{})
	close(done)
	p.procs["dead"] = &sessionConn{done: done}
	if err := p.Stop("dead"); err != nil {
		t.Fatalf("Stop dead in-memory process: %v", err)
	}
	if _, ok := p.procs["dead"]; ok {
		t.Fatal("dead in-memory process remained tracked after Stop")
	}
}

func TestSubprocessStartReportsSocketSetupFailures(t *testing.T) {
	file, err := os.CreateTemp("/tmp", "gc-file-")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	dirFile := file.Name()
	if err := file.Close(); err != nil {
		t.Fatalf("Close dir blocker: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(dirFile) })
	p := NewProviderWithDir(dirFile)
	workDir := t.TempDir()
	err = p.Start(context.Background(), "socket-failure", runtime.Config{Command: "sleep 30", WorkDir: workDir})
	if err == nil || !strings.Contains(err.Error(), "creating control socket") {
		t.Fatalf("Start with invalid socket directory = %v, want socket setup error", err)
	}
	if _, ok := p.workDirs["socket-failure"]; ok {
		t.Fatal("failed socket setup retained the session work directory")
	}
}

func TestSubprocessPathHelpersAndDirectoryErrors(t *testing.T) {
	p := newTestProvider(t)
	if got := p.socketNameForEntry(p.dir, "missing"); got != "missing" {
		t.Fatalf("socketNameForEntry missing = %q, want key", got)
	}
	if err := os.WriteFile(filepath.Join(p.dir, "empty.name"), []byte(" \n"), 0o644); err != nil {
		t.Fatalf("WriteFile empty name: %v", err)
	}
	if got := p.socketNameForEntry(p.dir, "empty"); got != "empty" {
		t.Fatalf("socketNameForEntry empty = %q, want key", got)
	}
	if err := os.WriteFile(filepath.Join(p.dir, "named.name"), []byte("session-name\n"), 0o644); err != nil {
		t.Fatalf("WriteFile named name: %v", err)
	}
	if got := p.socketNameForEntry(p.dir, "named"); got != "session-name" {
		t.Fatalf("socketNameForEntry named = %q, want session-name", got)
	}

	name := "running-helper"
	lis, err := net.Listen("unix", p.sockPath(name))
	if err != nil {
		t.Fatalf("Listen running helper: %v", err)
	}
	defer func() {
		_ = lis.Close()
		_ = os.Remove(p.sockPath(name))
	}()
	servePing := make(chan struct{})
	go func() {
		defer close(servePing)
		conn, acceptErr := lis.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close() //nolint:errcheck
		_, _ = bufio.NewReader(conn).ReadString('\n')
		_, _ = conn.Write([]byte("ok\n"))
	}()
	if err := os.WriteFile(p.sockNamePath(name), []byte(name), 0o644); err != nil {
		t.Fatalf("WriteFile running name: %v", err)
	}
	if got, ok := p.runningSocketName(p.dir, filepath.Base(p.sockPath(name)), "other-", map[string]bool{}); ok || got != "" {
		t.Fatalf("runningSocketName prefix mismatch = (%q, %v), want empty false", got, ok)
	}
	if got, ok := p.runningSocketName(p.dir, filepath.Base(p.sockPath(name)), "", map[string]bool{name: true}); ok || got != "" {
		t.Fatalf("runningSocketName seen duplicate = (%q, %v), want empty false", got, ok)
	}
	if got, ok := p.runningSocketName(p.dir, filepath.Base(p.sockPath(name)), "", map[string]bool{}); !ok || got != name {
		t.Fatalf("runningSocketName live socket = (%q, %v), want %q true", got, ok, name)
	}
	<-servePing

	missingDir := filepath.Join(t.TempDir(), "missing")
	if got, err := p.listRunningInDir(missingDir, "", map[string]bool{}); err != nil || got != nil {
		t.Fatalf("listRunningInDir missing = (%#v, %v), want nil result", got, err)
	}
	filePath := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(filePath, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile directory blocker: %v", err)
	}
	if _, err := p.listRunningInDir(filePath, "", map[string]bool{}); err == nil {
		t.Fatal("listRunningInDir regular file succeeded, want read error")
	}
	if got, ok := p.runningSocketName(p.dir, "not-a-socket.txt", "", map[string]bool{}); ok || got != "" {
		t.Fatalf("runningSocketName non-socket = (%q, %v), want empty false", got, ok)
	}
	p.dir = filePath
	if _, err := p.ListRunning(""); err == nil {
		t.Fatal("ListRunning regular file succeeded, want read error")
	}
}

func TestSubprocessControlSocketStaleAndSetupErrors(t *testing.T) {
	p := newTestProvider(t)
	name := "stale"
	stale, err := net.Listen("unix", p.sockPath(name))
	if err != nil {
		t.Fatalf("Listen stale socket: %v", err)
	}
	if err := stale.Close(); err != nil {
		t.Fatalf("Close stale socket: %v", err)
	}
	done := make(chan struct{})
	lis, err := p.startControlSocket(name, exec.Command("true"), done)
	if err != nil {
		t.Fatalf("startControlSocket stale socket: %v", err)
	}
	if err := lis.Close(); err != nil {
		t.Fatalf("Close control socket: %v", err)
	}
	_ = os.Remove(p.sockPath(name))
	_ = os.Remove(p.sockNamePath(name))

	writeFailure := "write-failure"
	namePath := p.sockNamePath(writeFailure)
	if err := os.MkdirAll(namePath, 0o755); err != nil {
		t.Fatalf("MkdirAll name path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(namePath, "child"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile name child: %v", err)
	}
	if _, err := p.startControlSocket(writeFailure, exec.Command("true"), make(chan struct{})); err == nil {
		t.Fatal("startControlSocket wrote through directory name path")
	}

	listenFailure := "listen-failure"
	socketPath := p.sockPath(listenFailure)
	if err := os.MkdirAll(socketPath, 0o755); err != nil {
		t.Fatalf("MkdirAll socket path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(socketPath, "child"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile socket child: %v", err)
	}
	if _, err := p.startControlSocket(listenFailure, exec.Command("true"), make(chan struct{})); err == nil {
		t.Fatal("startControlSocket listened on a directory path")
	}
	if _, err := os.Stat(p.sockNamePath(listenFailure)); !os.IsNotExist(err) {
		t.Fatalf("listen failure name marker stat error = %v, want removed marker", err)
	}
}

func TestSubprocessHandleSessionConnReplies(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	for _, tc := range []struct {
		name     string
		command  string
		wantText string
		wantNone bool
	}{
		{name: "ping", command: "ping", wantText: "ok\n"},
		{name: "pid", command: "pid", wantText: stringPID(cmd.Process.Pid)},
		{name: "unknown", command: "unknown", wantNone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, client := net.Pipe()
			done := make(chan struct{})
			go func() {
				handleSessionConn(server, cmd, done)
			}()
			if _, err := client.Write([]byte(tc.command + "\n")); err != nil {
				t.Fatalf("write command: %v", err)
			}
			got, err := io.ReadAll(client)
			_ = client.Close()
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			if tc.wantNone {
				if len(got) != 0 {
					t.Fatalf("unknown command response = %q, want empty", got)
				}
				return
			}
			if string(got) != tc.wantText {
				t.Fatalf("response = %q, want %q", got, tc.wantText)
			}
		})
	}

	server, client := net.Pipe()
	closed := make(chan struct{})
	done := make(chan struct{})
	go func() {
		handleSessionConn(server, cmd, done)
		close(closed)
	}()
	_ = client.Close()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("handleSessionConn did not return after the client closed")
	}
}

func TestSubprocessSocketRequestResponseErrors(t *testing.T) {
	if err := runSocketResponse(t, "ok\n", false); err != nil {
		t.Fatalf("ok response: %v", err)
	}
	if err := runSocketResponse(t, "nope\n", false); err == nil || !strings.Contains(err.Error(), "unexpected response") {
		t.Fatalf("unexpected response error = %v", err)
	}
	if err := runSocketResponse(t, "", true); err == nil || !strings.Contains(err.Error(), "unexpected response") {
		t.Fatalf("closed response error = %v", err)
	}
	if err := runSocketResponse(t, strings.Repeat("x", 128*1024), false); err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("oversized response error = %v, want scanner token error", err)
	}
}

func TestSubprocessSocketUnavailableAndStaleCleanup(t *testing.T) {
	if !isUnavailableSocketError(os.ErrNotExist) ||
		!isUnavailableSocketError(syscall.ECONNREFUSED) ||
		!isUnavailableSocketError(errors.Join(errors.New("wrapped"), syscall.ENOENT)) {
		t.Fatal("known unavailable socket errors were not recognized")
	}
	if isUnavailableSocketError(errors.New("permission denied")) {
		t.Fatal("ordinary socket error was treated as unavailable")
	}

	p := newTestProvider(t)
	name := "stale-cleanup"
	stale, err := net.Listen("unix", p.sockPath(name))
	if err != nil {
		t.Fatalf("Listen stale socket: %v", err)
	}
	if err := stale.Close(); err != nil {
		t.Fatalf("Close stale socket: %v", err)
	}
	if err := os.WriteFile(p.sockNamePath(name), []byte(name), 0o644); err != nil {
		t.Fatalf("WriteFile name marker: %v", err)
	}
	if err := p.stopBySocket(name); err != nil {
		t.Fatalf("stopBySocket stale session: %v", err)
	}
	if _, err := os.Stat(p.sockNamePath(name)); !os.IsNotExist(err) {
		t.Fatalf("name marker stat error = %v, want removed marker", err)
	}
	if _, err := os.Stat(p.sockPath(name)); !os.IsNotExist(err) {
		t.Fatalf("stale socket stat error = %v, want removed socket", err)
	}
}

func runSocketResponse(t *testing.T, response string, closeWithoutResponse bool) error {
	t.Helper()
	path := filepath.Join(shortTempDir(t), "reply.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() {
		_ = lis.Close()
		_ = os.Remove(path)
	})
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck
		_, _ = bufio.NewReader(conn).ReadString('\n')
		if closeWithoutResponse {
			return
		}
		_, _ = conn.Write([]byte(response))
	}()
	gotErr := sendSocketRequest(path, "ping", time.Second)
	<-accepted
	return gotErr
}

func stringPID(pid int) string {
	return strconv.Itoa(pid) + "\n"
}
