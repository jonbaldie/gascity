package hooks

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestHooksPureDecisionHelpers(t *testing.T) {
	if got := resolveFamily(nil, "raw"); got != "raw" {
		t.Fatalf("resolveFamily(nil) = %q, want raw", got)
	}
	if got := resolveFamily(func(string) string { return "" }, "raw"); got != "raw" {
		t.Fatalf("resolveFamily(empty) = %q, want raw", got)
	}
	if got := resolveFamily(func(string) string { return "family" }, "raw"); got != "family" {
		t.Fatalf("resolveFamily(mapped) = %q, want family", got)
	}

	for _, provider := range []string{"claude", "codex", "gemini", "opencode", "copilot", "cursor", "pi", "omp"} {
		if err := ValidateWithResolver([]string{provider}, nil); err != nil {
			t.Errorf("ValidateWithResolver(%q) = %v, want nil", provider, err)
		}
	}
	if err := ValidateWithResolver([]string{"wrapped"}, func(string) string { return "claude" }); err != nil {
		t.Fatalf("ValidateWithResolver mapped alias = %v", err)
	}
	if err := ValidateWithResolver([]string{"amp"}, nil); err == nil || !strings.Contains(err.Error(), "no hook mechanism") {
		t.Fatalf("ValidateWithResolver amp = %v, want no-hook error", err)
	}

	if got := overlayManagedNeedsUpgrade("pi", filepath.Join(".pi", "extensions", "gc-hooks.js")); got == nil {
		t.Fatal("overlayManagedNeedsUpgrade did not return Pi upgrader")
	} else if !got([]byte("Gas City hooks for Pi Coding Agent\nmodule.exports = {}")) {
		t.Fatal("Pi upgrader did not recognize legacy object export")
	}
	if got := overlayManagedNeedsUpgrade("gemini", "settings.json"); got != nil {
		t.Fatal("overlayManagedNeedsUpgrade returned an upgrader for Gemini")
	}
}

func TestPiHookNeedsUpgradeDecisionTable(t *testing.T) {
	legacyHeader := "// Gas City hooks for Pi Coding Agent.\n"
	for _, tc := range []struct {
		name string
		data string
		want bool
	}{
		{name: "unmanaged", data: "module.exports = {}", want: false},
		{name: "managed current", data: legacyHeader + `pi.on("session_start", () => {});`, want: false},
		{name: "object export", data: legacyHeader + "module.exports = {}", want: true},
		{name: "created event", data: legacyHeader + `"session.created"`, want: true},
		{name: "compacted event", data: legacyHeader + `"session.compacted"`, want: true},
		{name: "deleted event", data: legacyHeader + `"session.deleted"`, want: true},
		{name: "system transform", data: legacyHeader + `"experimental.chat.system.transform"`, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := piHookNeedsUpgrade([]byte(tc.data)); got != tc.want {
				t.Fatalf("piHookNeedsUpgrade = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReadEmbeddedAndCodexUpgradeHelpers(t *testing.T) {
	base, err := readEmbedded()
	if err != nil || len(base) == 0 {
		t.Fatalf("readEmbedded() = %d bytes, %v", len(base), err)
	}
	if empty, err := readEmbedded(""); err != nil || !bytes.Equal(empty, base) {
		t.Fatalf("readEmbedded(\"\") = (%d bytes, %v), want default", len(empty), err)
	}
	if _, err := readEmbedded("config/does-not-exist.json"); err == nil || !strings.Contains(err.Error(), "reading embedded") {
		t.Fatalf("readEmbedded missing = %v, want contextual error", err)
	}

	for _, tc := range []struct {
		command string
		want    string
	}{
		{command: "gc prime --hook", want: "gc prime --hook --hook-format codex"},
		{command: "gc nudge drain --inject", want: "gc nudge drain --inject --hook-format codex"},
		{command: "gc mail check --inject", want: "gc mail check --inject --hook-format codex"},
		{command: "gc hook --inject", want: "gc hook --inject --hook-format codex"},
	} {
		got, changed := upgradeCodexHookCommand("prefix " + tc.command + " suffix")
		if !changed || !strings.Contains(got, tc.want) {
			t.Fatalf("upgradeCodexHookCommand(%q) = (%q, %v), want %q true", tc.command, got, changed, tc.want)
		}
	}
	if got, changed := upgradeCodexHookCommand("already --hook-format codex"); changed || got != "" {
		t.Fatalf("already upgraded command = (%q, %v), want empty false", got, changed)
	}
	if got, changed := upgradeCodexHookCommand("ordinary command"); changed || got != "" {
		t.Fatalf("ordinary command = (%q, %v), want empty false", got, changed)
	}

	root := map[string]any{
		"command": "gc prime --hook",
		"nested": []any{
			map[string]any{"command": "gc hook --inject"},
			"plain",
		},
	}
	if !upgradeCodexHookValue(root) {
		t.Fatal("upgradeCodexHookValue map returned false for nested commands")
	}
	if !strings.Contains(root["command"].(string), "--hook-format codex") {
		t.Fatal("top-level command was not upgraded")
	}
	if !upgradeCodexHookValue([]any{map[string]any{"command": "gc mail check --inject"}}) {
		t.Fatal("upgradeCodexHookValue array returned false")
	}
	for _, value := range []any{nil, "plain", 42} {
		if upgradeCodexHookValue(value) {
			t.Errorf("upgradeCodexHookValue(%#v) = true, want false", value)
		}
	}
	if upgradeCodexHookObjectCommand(map[string]any{"command": 42}, 42) {
		t.Fatal("non-string command was upgraded")
	}

	data, changed, err := upgradeCodexHookCommands([]byte(`{"hooks":[{"command":"gc prime --hook"}]}`))
	if err != nil || !changed || !strings.Contains(string(data), "--hook-format codex") {
		t.Fatalf("upgradeCodexHookCommands changed = (%q, %v, %v)", data, changed, err)
	}
	if data, changed, err := upgradeCodexHookCommands([]byte(`{"hooks":[{"command":"ordinary"}]}`)); err != nil || changed || data != nil {
		t.Fatalf("upgradeCodexHookCommands unchanged = (%q, %v, %v), want nil false nil", data, changed, err)
	}
	if _, changed, err := upgradeCodexHookCommands([]byte(`{"broken"`)); err == nil || changed {
		t.Fatalf("upgradeCodexHookCommands malformed = (%v, %v), want error false", changed, err)
	}
}

func TestHooksLegacySelectionAndCandidateStates(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{"custom":true}`)
	state, data, err := readClaudeSettingsCandidate(fs, "/city/.claude/settings.json")
	if state != candidateFound || string(data) != `{"custom":true}` || err != nil {
		t.Fatalf("found candidate = (%v, %q, %v)", state, data, err)
	}
	state, data, err = readClaudeSettingsCandidate(fs, "/city/missing.json")
	if state != candidateMissing || data != nil || err != nil {
		t.Fatalf("missing candidate = (%v, %q, %v)", state, data, err)
	}
	injected := errors.New("read failed")
	fs.Errors["/city/broken.json"] = injected
	state, data, err = readClaudeSettingsCandidate(fs, "/city/broken.json")
	if state != candidateUnreadable || data != nil || !errors.Is(err, injected) {
		t.Fatalf("unreadable candidate = (%v, %q, %v)", state, data, err)
	}

	base := []byte(`{"base":true}`)
	if path, got, kind, err := selectLegacyClaudeSettingsOverride("hook", candidateUnreadable, nil, "runtime", candidateFound, []byte(`{"x":true}`), base); err != nil || path != "" || got != nil || kind != claudeSettingsSourceNone {
		t.Fatalf("unreadable hook selection = (%q, %q, %v, %v)", path, got, kind, err)
	}
	if path, got, kind, err := selectLegacyClaudeSettingsOverride("hook", candidateFound, []byte(`{"hook":true}`), "runtime", candidateMissing, nil, base); err != nil || path != "hook" || string(got) != `{"hook":true}` || kind != claudeSettingsSourceLegacyHook {
		t.Fatalf("legacy hook selection = (%q, %q, %v, %v)", path, got, kind, err)
	}
	if path, got, kind, err := selectLegacyClaudeSettingsOverride("hook", candidateMissing, nil, "runtime", candidateFound, []byte(`{"runtime":true}`), base); err != nil || path != "runtime" || string(got) != `{"runtime":true}` || kind != claudeSettingsSourceLegacyRuntime {
		t.Fatalf("legacy runtime selection = (%q, %q, %v, %v)", path, got, kind, err)
	}
	if path, got, kind, err := selectLegacyClaudeSettingsOverride("hook", candidateFound, base, "runtime", candidateFound, base, base); err != nil || path != "" || got != nil || kind != claudeSettingsSourceNone {
		t.Fatalf("identical legacy selection = (%q, %q, %v, %v)", path, got, kind, err)
	}
}

func TestHooksManagedFileHelperPolicies(t *testing.T) {
	data := []byte("data")
	if !managedFileIsCurrent(data, nil, data) || managedFileIsCurrent(data, errors.New("read"), data) || managedFileIsCurrent([]byte("other"), nil, data) {
		t.Fatal("managedFileIsCurrent returned the wrong result")
	}
	fs := fsys.NewFake()
	fs.Dirs["/city"] = true
	fs.Files["/city/settings.json"] = data
	if err := writeManagedFile(fs, "/city/settings.json", data, forceOverwrite); err != nil {
		t.Fatalf("writeManagedFile current: %v", err)
	}
	if len(fs.Calls) != 1 || fs.Calls[0].Method != "ReadFile" {
		t.Fatalf("current managed file calls = %#v, want read only", fs.Calls)
	}

	if !preserveUnreadableManagedFile(fs, "/city/settings.json", errors.New("unreadable"), preserveUnreadable) {
		t.Fatal("preserveUnreadableManagedFile did not preserve an existing file")
	}
	if preserveUnreadableManagedFile(fs, "/city/settings.json", nil, preserveUnreadable) {
		t.Fatal("preserveUnreadableManagedFile preserved a readable file")
	}
	if preserveUnreadableManagedFile(fs, "/city/settings.json", errors.New("unreadable"), forceOverwrite) {
		t.Fatal("force overwrite policy preserved an unreadable file")
	}

	if err := writeManagedData(fs, "/city/nested/hooks.json", data); err != nil {
		t.Fatalf("writeManagedData: %v", err)
	}
	injected := errors.New("mkdir failed")
	fs.Errors["/blocked"] = injected
	if err := writeManagedData(fs, "/blocked/file", data); !errors.Is(err, injected) {
		t.Fatalf("writeManagedData mkdir error = %v, want %v", err, injected)
	}
	injected = errors.New("write failed")
	fs.Errors["/city/error.json"] = injected
	if err := writeManagedData(fs, "/city/error.json", data); !errors.Is(err, injected) {
		t.Fatalf("writeManagedData write error = %v, want %v", err, injected)
	}
}

func TestRestoreManagedFilePermissions(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/settings.json"] = []byte("data")
	fs.Modes["/settings.json"] = 0o200
	if err := restoreManagedFilePermissions(fs, "/settings.json", errors.New("unreadable"), forceOverwrite); err != nil {
		t.Fatalf("restoreManagedFilePermissions chmod: %v", err)
	}
	if got := fs.Modes["/settings.json"]; got != 0o600 {
		t.Fatalf("restored mode = %o, want 600", got)
	}

	fs.Modes["/settings.json"] = 0o644
	fs.Calls = nil
	if err := restoreManagedFilePermissions(fs, "/settings.json", errors.New("unreadable"), forceOverwrite); err != nil {
		t.Fatalf("readable permissions: %v", err)
	}
	if len(fs.Calls) != 1 || fs.Calls[0].Method != "Stat" {
		t.Fatalf("readable permissions calls = %#v, want stat only", fs.Calls)
	}
	for _, tc := range []struct {
		name    string
		readErr error
		policy  writeManagedFilePolicy
	}{
		{name: "preserve", readErr: errors.New("unreadable"), policy: preserveUnreadable},
		{name: "readable", readErr: nil, policy: forceOverwrite},
		{name: "missing", readErr: os.ErrNotExist, policy: forceOverwrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := restoreManagedFilePermissions(fs, "/settings.json", tc.readErr, tc.policy); err != nil {
				t.Fatalf("restoreManagedFilePermissions = %v", err)
			}
		})
	}

	statErr := errors.New("stat failed")
	fs.Errors["/broken.json"] = statErr
	if err := restoreManagedFilePermissions(fs, "/broken.json", errors.New("unreadable"), forceOverwrite); !errors.Is(err, statErr) {
		t.Fatalf("stat error = %v, want %v", err, statErr)
	}
	chmodErr := errors.New("chmod failed")
	fs.Files["/chmod.json"] = []byte("data")
	fs.Modes["/chmod.json"] = 0o200
	chmodFS := hooksChmodErrorFS{Fake: fs, err: chmodErr}
	if err := restoreManagedFilePermissions(chmodFS, "/chmod.json", errors.New("unreadable"), forceOverwrite); !errors.Is(err, chmodErr) {
		t.Fatalf("chmod error = %v, want %v", err, chmodErr)
	}
}

type hooksChmodErrorFS struct {
	*fsys.Fake
	err error
}

func (f hooksChmodErrorFS) Chmod(string, os.FileMode) error {
	return f.err
}
