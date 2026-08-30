package doltauth

import (
	"bufio"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads/contract"
)

func TestAuthScopeRootCleansEquivalentPaths(t *testing.T) {
	target := contract.DoltConnectionTarget{EndpointOrigin: contract.EndpointOriginExplicit}
	if got := AuthScopeRoot("/city", "/city/rig/..", target); got != "/city" {
		t.Fatalf("AuthScopeRoot() = %q, want city root", got)
	}
}

func TestResolveFromEnvHandlesHostAndPortCombinations(t *testing.T) {
	t.Setenv("GC_DOLT_USER", "")
	t.Setenv("GC_DOLT_PASSWORD", "")
	t.Setenv("BEADS_CREDENTIALS_FILE", "")
	for name, env := range map[string]map[string]string{
		"host and port":     {"GC_DOLT_HOST": "db.example", "GC_DOLT_PORT": "3307"},
		"host without port": {"GC_DOLT_HOST": "db.example"},
		"invalid port":      {"GC_DOLT_HOST": "db.example", "GC_DOLT_PORT": "not-a-port"},
		"zero port":         {"GC_DOLT_HOST": "db.example", "GC_DOLT_PORT": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ResolveFromEnv(t.TempDir(), "fallback", env); got.User != "fallback" || got.Password != "" {
				t.Fatalf("ResolveFromEnv() = %#v, want fallback user and empty password", got)
			}
		})
	}
}

func TestResolveFromEnvTrimsProjectedValues(t *testing.T) {
	scope := t.TempDir()
	path := writeCredentialsFile(t, "db.example", 3307, "credential-secret")
	t.Setenv("BEADS_CREDENTIALS_FILE", path)
	t.Setenv("GC_DOLT_USER", "")
	t.Setenv("GC_DOLT_PASSWORD", "")
	got := ResolveFromEnv(scope, " fallback ", map[string]string{
		"GC_DOLT_HOST": " db.example ",
		"GC_DOLT_PORT": " 3307 ",
	})
	if got.User != "fallback" || got.Password != "credential-secret" {
		t.Fatalf("ResolveFromEnv() = %#v, want trimmed values", got)
	}
}

func TestReadStoreLocalPasswordHandlesMissingAndEmptyScope(t *testing.T) {
	if got := ReadStoreLocalPassword(""); got != "" {
		t.Fatalf("ReadStoreLocalPassword(empty) = %q, want empty", got)
	}
	if got := ReadStoreLocalPassword(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("ReadStoreLocalPassword(missing) = %q, want empty", got)
	}
}

func TestSimpleEnvAssignmentSupportsCommentsExportsAndMismatches(t *testing.T) {
	tests := []struct {
		line string
		key  string
		want string
		ok   bool
	}{
		{line: "", key: "KEY", ok: false},
		{line: " # comment", key: "KEY", ok: false},
		{line: "export KEY=value", key: "KEY", want: "value", ok: true},
		{line: "KEY = \"value\"", key: "KEY", want: "value", ok: true},
		{line: "OTHER=value", key: "KEY", ok: false},
		{line: "KEY", key: "KEY", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			got, ok := simpleEnvAssignment(tt.line, tt.key)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("simpleEnvAssignment() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestReadStoreLocalPasswordUsesLastAssignmentAndUnquotes(t *testing.T) {
	scope := t.TempDir()
	beadsDir := filepath.Join(scope, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	contents := "# comment\nBEADS_DOLT_PASSWORD=first\nexport BEADS_DOLT_PASSWORD=\"second\\nvalue\"\nBEADS_DOLT_PASSWORD='last'\n"
	if err := os.WriteFile(filepath.Join(beadsDir, ".env"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadStoreLocalPassword(scope); got != "last" {
		t.Fatalf("ReadStoreLocalPassword() = %q, want last", got)
	}
}

func TestUnquoteSimpleEnvValueHandlesShortUnquotedAndInvalidQuoted(t *testing.T) {
	for value, want := range map[string]string{
		"":            "",
		"x":           "x",
		"xy":          "xy",
		"plain":       "plain",
		"'value'":     "value",
		"\"a\\nb\"":   "a\nb",
		"\"bad\\q\"":  "bad\\q",
		"'mismatch\"": "'mismatch\"",
		"\"mismatch'": "\"mismatch'",
	} {
		if got := unquoteSimpleEnvValue(value); got != want {
			t.Errorf("unquoteSimpleEnvValue(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestProjectedPortRejectsInvalidValues(t *testing.T) {
	for _, value := range []string{"", " ", "not-a-number", "0", "-1"} {
		if got, ok := projectedPort(map[string]string{"GC_DOLT_PORT": value}); got != 0 || ok {
			t.Errorf("projectedPort(%q) = (%d, %v), want (0, false)", value, got, ok)
		}
	}
	if got, ok := projectedPort(map[string]string{"GC_DOLT_PORT": "3307"}); got != 3307 || !ok {
		t.Fatalf("projectedPort(valid) = (%d, %v), want (3307, true)", got, ok)
	}
}

func TestReadCredentialsPasswordSkipsMalformedAndStopsAtNextSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	contents := strings.Join([]string{
		"not a section",
		"[db:3306] trailing", // malformed section
		"password=wrong",
		"[db:3306]",
		"not-password=value",
		"password = right # inline comment is part of value here",
		"[other:3306]",
		"password=other",
	}, "\n")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadCredentialsPassword(path, "db", 3306); got != "right" {
		t.Fatalf("ReadCredentialsPassword() = %q, want right", got)
	}
	if got := ReadCredentialsPassword(path, "missing", 3306); got != "" {
		t.Fatalf("ReadCredentialsPassword(missing) = %q, want empty", got)
	}
}

func TestCredentialParsingHelpers(t *testing.T) {
	if got := credentialLine(" password = value # comment"); got != "password = value" {
		t.Fatalf("credentialLine() = %q", got)
	}
	for _, line := range []string{"", "x", "[missing", "missing]"} {
		if got, ok := credentialSection(line); ok || got != "" {
			t.Errorf("credentialSection(%q) = (%q, %v), want empty false", line, got, ok)
		}
	}
	if got, ok := credentialSection("[]"); !ok || got != "" {
		t.Fatalf("credentialSection(empty) = (%q, %v), want empty true", got, ok)
	}
	if got, ok := credentialSection("[db:3306]"); !ok || got != "db:3306" {
		t.Fatalf("credentialSection(valid) = (%q, %v)", got, ok)
	}
	for _, line := range []string{"", "password", "user=value", "passwordx=value"} {
		if got, ok := credentialPassword(line); ok || got != "" {
			t.Errorf("credentialPassword(%q) = (%q, %v), want empty false", line, got, ok)
		}
	}
	if got, ok := credentialPassword(" password = secret "); !ok || got != "secret" {
		t.Fatalf("credentialPassword(valid) = (%q, %v)", got, ok)
	}
}

func TestScanSimpleEnvValueReturnsLastMatchingValue(t *testing.T) {
	scanner := bufio.NewScanner(strings.NewReader("KEY=one\nOTHER=x\nKEY=two\n"))
	if got := scanSimpleEnvValue(scanner, "KEY"); got != "two" {
		t.Fatalf("scanSimpleEnvValue() = %q, want two", got)
	}
}

func TestResolvePasswordReturnsEmptyForInvalidTarget(t *testing.T) {
	for _, target := range [][2]interface{}{{"", 3306}, {"db", 0}, {"db", -1}} {
		if got := resolvePassword(t.TempDir(), target[0].(string), target[1].(int), "missing"); got != "" {
			t.Errorf("resolvePassword(%v) = %q, want empty", target, got)
		}
	}
}

func TestResolvePasswordTrimsHostAndUsesDefaultCredentialsPath(t *testing.T) {
	home := t.TempDir()
	credentials := filepath.Join(home, ".config", "beads", "credentials")
	if err := os.MkdirAll(filepath.Dir(credentials), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, []byte("[db.example:3307]\npassword=default-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("BEADS_CREDENTIALS_FILE", "")
	t.Setenv("GC_DOLT_PASSWORD", "")
	if got := resolvePassword(filepath.Join(t.TempDir(), "missing"), " db.example ", 3307, ""); got != "default-secret" {
		t.Fatalf("resolvePassword() = %q, want default-secret", got)
	}
	if got := resolvePassword(t.TempDir(), " ", 3307, credentials); got != "" {
		t.Fatalf("resolvePassword(empty host) = %q, want empty", got)
	}
}

func TestFilterCredentialFileWithNoPasswordReturnsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte("[db:3306]\nuser=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadCredentialsPassword(path, "db", 3306); got != "" {
		t.Fatalf("ReadCredentialsPassword() = %q, want empty", got)
	}
}

func TestResolveUserUsesFallbackWhenOverrideBlank(t *testing.T) {
	t.Setenv("GC_DOLT_USER", "  ")
	if got := resolveUser(" fallback "); got != "fallback" {
		t.Fatalf("resolveUser() = %q, want fallback", got)
	}
}

func TestResolveUsesExplicitPasswordBeforeLocalStore(t *testing.T) {
	scope := t.TempDir()
	writeStorePassword(t, scope, "local")
	t.Setenv("GC_DOLT_PASSWORD", " explicit ")
	if got := resolvePassword(scope, "db", 3306, "missing"); got != "explicit" {
		t.Fatalf("resolvePassword() = %q, want explicit", got)
	}
}

func TestDefaultCredentialsPathIsAbsoluteWhenAvailable(t *testing.T) {
	if got := DefaultCredentialsPath(); got != "" && !filepath.IsAbs(got) {
		t.Fatalf("DefaultCredentialsPath() = %q, want absolute path", got)
	}
}

func TestReadCredentialsPasswordMissingFile(t *testing.T) {
	if got := ReadCredentialsPassword(filepath.Join(t.TempDir(), "missing"), "db", 3306); got != "" {
		t.Fatalf("ReadCredentialsPassword() = %q, want empty", got)
	}
}

func TestResolveFromEnvNoPortClearsPort(t *testing.T) {
	got := ResolveFromEnv(t.TempDir(), "fallback", map[string]string{"GC_DOLT_PORT": ""})
	if !reflect.DeepEqual(got, Resolved{User: "fallback"}) {
		t.Fatalf("ResolveFromEnv() = %#v, want fallback only", got)
	}
}
