package contract

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
	"gopkg.in/yaml.v3"
)

func TestContractErrorHelpers(t *testing.T) {
	if IsManagedRuntimeUnavailable(ErrManagedRuntimeUnavailable) == false {
		t.Fatal("IsManagedRuntimeUnavailable() = false for sentinel")
	}
	if IsManagedRuntimeUnavailable(errors.New("other")) {
		t.Fatal("IsManagedRuntimeUnavailable() = true for unrelated error")
	}

	sentinel := errors.New("sentinel")
	err := &InvalidCanonicalConfigError{Path: "/tmp/config.yaml", Err: sentinel}
	if got := err.Error(); !strings.Contains(got, "/tmp/config.yaml") || !strings.Contains(got, "sentinel") {
		t.Fatalf("InvalidCanonicalConfigError.Error() = %q", got)
	}
	if !errors.Is(err, sentinel) {
		t.Fatal("InvalidCanonicalConfigError should unwrap its cause")
	}
}

func TestConnectionTargetWithDatabase(t *testing.T) {
	scope := t.TempDir()
	metadataPath := filepath.Join(scope, ".beads", "metadata.json")
	base := ConfigState{EndpointOrigin: EndpointOriginExplicit, DoltUser: " user "}

	cases := []struct {
		name string
		data string
		want string
	}{
		{name: "missing", want: "beads"},
		{name: "empty", data: `{"dolt_database":"  "}`, want: "beads"},
		{name: "pinned", data: `{"dolt_database":" frontend "}`, want: "frontend"},
		{name: "malformed", data: `{`, want: "beads"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			if tc.data != "" {
				fs.Files[metadataPath] = []byte(tc.data)
			}
			got, err := connectionTargetWithDatabase(fs, scope, base)
			if err != nil {
				t.Fatalf("connectionTargetWithDatabase() error = %v", err)
			}
			if got.Database != tc.want || got.User != "user" {
				t.Fatalf("target = %+v, want database %q and original user", got, tc.want)
			}
		})
	}

	fs := fsys.NewFake()
	fs.Errors[metadataPath] = errors.New("metadata read failed")
	if _, err := connectionTargetWithDatabase(fs, scope, base); err == nil || !strings.Contains(err.Error(), "metadata read failed") {
		t.Fatalf("connectionTargetWithDatabase() error = %v, want metadata error", err)
	}
}

func TestResolveConnectionTargetEndpointRejectsUnknownOrigin(t *testing.T) {
	_, err := resolveConnectionTargetEndpoint(fsys.NewFake(), "/city", "/rig", DoltConnectionTarget{}, ConfigState{EndpointOrigin: "unknown"})
	if err == nil || !strings.Contains(err.Error(), "unsupported endpoint origin") {
		t.Fatalf("resolveConnectionTargetEndpoint() error = %v", err)
	}
}

func TestResolveAuthoritativeCityConfigState(t *testing.T) {
	cases := []struct {
		name       string
		existing   ConfigState
		host       string
		port       string
		wantOK     bool
		wantOrigin EndpointOrigin
		wantStatus EndpointStatus
		wantHost   string
		wantPort   string
	}{
		{
			name:       "managed clears endpoint",
			existing:   ConfigState{EndpointOrigin: EndpointOriginManagedCity, DoltHost: "stale", DoltPort: "1", DoltUser: "old"},
			wantOK:     true,
			wantOrigin: EndpointOriginManagedCity,
			wantStatus: EndpointStatusVerified,
		},
		{
			name:       "canonical fills endpoint and status",
			existing:   ConfigState{EndpointOrigin: EndpointOriginCityCanonical},
			host:       "db.example.com",
			port:       "4406",
			wantOK:     true,
			wantOrigin: EndpointOriginCityCanonical,
			wantStatus: EndpointStatusUnverified,
			wantHost:   "db.example.com",
			wantPort:   "4406",
		},
		{
			name:       "legacy external becomes canonical",
			existing:   ConfigState{IssuePrefix: "gc"},
			host:       "db.example.com",
			port:       "4406",
			wantOK:     true,
			wantOrigin: EndpointOriginCityCanonical,
			wantStatus: EndpointStatusUnverified,
			wantHost:   "db.example.com",
			wantPort:   "4406",
		},
		{name: "empty legacy is not authoritative", existing: ConfigState{}, wantOK: false},
		{name: "unsupported origin is not authoritative", existing: ConfigState{EndpointOrigin: EndpointOriginExplicit}, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := resolveAuthoritativeCityConfigState(tc.existing, tc.host, tc.port)
			if err != nil {
				t.Fatalf("resolveAuthoritativeCityConfigState() error = %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v; state = %+v", ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.EndpointOrigin != tc.wantOrigin || got.EndpointStatus != tc.wantStatus || got.DoltHost != tc.wantHost || got.DoltPort != tc.wantPort || got.DoltUser != "" {
				t.Fatalf("state = %+v", got)
			}
		})
	}
}

func TestResolveAuthoritativeInheritedRigConfigWithoutAuthoritativeCity(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	cases := []struct {
		name       string
		existing   ConfigState
		host       string
		port       string
		wantStatus EndpointStatus
		wantHost   string
		wantPort   string
	}{
		{name: "empty endpoint verifies and clears user", existing: ConfigState{DoltUser: "stale"}, wantStatus: EndpointStatusVerified},
		{name: "external endpoint is unverified", existing: ConfigState{DoltUser: "user"}, host: "db.example.com", port: "4406", wantStatus: EndpointStatusUnverified, wantHost: "db.example.com", wantPort: "4406"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := resolveAuthoritativeInheritedRigConfig(fs, city, "fe", tc.existing, tc.host, tc.port)
			if err != nil || !ok {
				t.Fatalf("resolveAuthoritativeInheritedRigConfig() = (%+v, %v, %v)", got, ok, err)
			}
			if got.EndpointStatus != tc.wantStatus || got.DoltHost != tc.wantHost || got.DoltPort != tc.wantPort {
				t.Fatalf("state = %+v", got)
			}
			if tc.wantHost == "" && got.DoltUser != "" {
				t.Fatalf("empty inherited endpoint kept user %q", got.DoltUser)
			}
		})
	}
}

func TestResolveAuthoritativeLegacyRigConfigBranches(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginCityCanonical, EndpointStatus: EndpointStatusVerified, DoltHost: "db.example.com", DoltPort: "4406", DoltUser: "city"})

	cases := []struct {
		name       string
		rawHost    string
		host       string
		port       string
		wantOK     bool
		wantOrigin EndpointOrigin
		wantStatus EndpointStatus
	}{
		{name: "empty", wantOK: false},
		{name: "port only under canonical city", port: "4406", wantOK: false},
		{name: "matching endpoint inherits", rawHost: "db.example.com", host: "db.example.com", port: "4406", wantOK: true, wantOrigin: EndpointOriginInheritedCity, wantStatus: EndpointStatusVerified},
		{name: "different endpoint is explicit", rawHost: "other.example.com", host: "other.example.com", port: "5507", wantOK: true, wantOrigin: EndpointOriginExplicit, wantStatus: EndpointStatusUnverified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := resolveAuthoritativeLegacyRigConfig(fs, city, "fe", ConfigState{DoltHost: tc.rawHost, DoltPort: tc.port, DoltUser: "city"}, tc.rawHost, tc.host, tc.port)
			if err != nil {
				t.Fatalf("resolveAuthoritativeLegacyRigConfig() error = %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v; state = %+v", ok, tc.wantOK, got)
			}
			if ok && (got.EndpointOrigin != tc.wantOrigin || got.EndpointStatus != tc.wantStatus) {
				t.Fatalf("state = %+v", got)
			}
		})
	}

	fsNoCity := fsys.NewFake()
	got, ok, err := resolveAuthoritativeLegacyRigConfig(fsNoCity, city, "fe", ConfigState{DoltPort: "4406"}, "", "", "4406")
	if err != nil || !ok || got.EndpointOrigin != EndpointOriginInheritedCity || got.EndpointStatus != EndpointStatusVerified {
		t.Fatalf("port-only rig without city = (%+v, %v, %v)", got, ok, err)
	}
}

func TestScopeAndFallbackDecisions(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	trig := "/rig"

	if got, err := ScopeUsesExplicitEndpoint(fs, city, trig); err != nil || got {
		t.Fatalf("ScopeUsesExplicitEndpoint(missing) = (%v, %v)", got, err)
	}
	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406"})
	if got, err := ScopeUsesExplicitEndpoint(fs, city, trig); err != nil || !got {
		t.Fatalf("ScopeUsesExplicitEndpoint(explicit) = (%v, %v)", got, err)
	}

	if got, err := AllowsInvalidInheritedCityFallback(fs, city, trig); err != nil || got {
		t.Fatalf("AllowsInvalidInheritedCityFallback(explicit) = (%v, %v)", got, err)
	}
	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginInheritedCity, EndpointStatus: EndpointStatusVerified})
	if got, err := AllowsInvalidInheritedCityFallback(fs, city, trig); err != nil || got {
		t.Fatalf("AllowsInvalidInheritedCityFallback(missing city) = (%v, %v)", got, err)
	}
	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginCityCanonical, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406"})
	if got, err := AllowsInvalidInheritedCityFallback(fs, city, trig); err != nil || !got {
		t.Fatalf("AllowsInvalidInheritedCityFallback(canonical city) = (%v, %v)", got, err)
	}
}

func TestValidateInheritedCityEndpointMirrorBranches(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	trig := "/rig"
	if err := ValidateInheritedCityEndpointMirror(fs, city, trig); err != nil {
		t.Fatalf("missing rig mirror error = %v", err)
	}

	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406"})
	if err := ValidateInheritedCityEndpointMirror(fs, city, trig); err != nil {
		t.Fatalf("explicit rig mirror error = %v", err)
	}

	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginCityCanonical, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "city"})
	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginInheritedCity, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "city"})
	if err := ValidateInheritedCityEndpointMirror(fs, city, trig); err != nil {
		t.Fatalf("matching mirror error = %v", err)
	}
	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginInheritedCity, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "other"})
	if err := ValidateInheritedCityEndpointMirror(fs, city, trig); err == nil || !strings.Contains(err.Error(), "mirror") {
		t.Fatalf("drifting mirror error = %v", err)
	}

	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginManagedCity, EndpointStatus: EndpointStatusVerified})
	writeFakeCanonicalConfig(t, fs, trig, ConfigState{EndpointOrigin: EndpointOriginInheritedCity, EndpointStatus: EndpointStatusVerified})
	if err := ValidateInheritedCityEndpointMirror(fs, city, trig); err != nil {
		t.Fatalf("managed city mirror error = %v", err)
	}
}

func TestInheritedAuthoritativeRigConfigState(t *testing.T) {
	canonical := inheritedAuthoritativeRigConfigState("fe", ConfigState{EndpointOrigin: EndpointOriginCityCanonical, EndpointStatus: EndpointStatusUnverified, DoltHost: " db ", DoltPort: "4406", DoltUser: " user "})
	if canonical.IssuePrefix != "fe" || canonical.EndpointOrigin != EndpointOriginInheritedCity || canonical.EndpointStatus != EndpointStatusUnverified || canonical.DoltHost != " db " || canonical.DoltPort != "4406" || canonical.DoltUser != "user" {
		t.Fatalf("canonical inherited state = %+v", canonical)
	}
	managed := inheritedAuthoritativeRigConfigState("fe", ConfigState{EndpointOrigin: EndpointOriginManagedCity, EndpointStatus: EndpointStatusVerified, DoltHost: "stale"})
	if managed.EndpointStatus != EndpointStatusVerified || managed.DoltHost != "" || managed.DoltPort != "" || managed.DoltUser != "" {
		t.Fatalf("managed inherited state = %+v", managed)
	}
}

func TestValidateConnectionConfigStateBranches(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	trig := "/rig"

	cityCases := []struct {
		name string
		cfg  ConfigState
		want string
	}{
		{name: "managed clean", cfg: ConfigState{EndpointOrigin: EndpointOriginManagedCity}},
		{name: "canonical valid", cfg: ConfigState{EndpointOrigin: EndpointOriginCityCanonical, DoltHost: "db", DoltPort: "4406"}},
		{name: "canonical missing port", cfg: ConfigState{EndpointOrigin: EndpointOriginCityCanonical, DoltHost: "db"}, want: "requires dolt.port"},
		{name: "invalid city origin", cfg: ConfigState{EndpointOrigin: EndpointOriginExplicit}, want: "invalid for city scope"},
	}
	for _, tc := range cityCases {
		t.Run("city/"+tc.name, func(t *testing.T) {
			err := ValidateConnectionConfigState(fs, city, city, tc.cfg)
			if tc.want == "" && err != nil {
				t.Fatalf("ValidateConnectionConfigState() error = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("ValidateConnectionConfigState() error = %v, want %q", err, tc.want)
			}
		})
	}

	rigCases := []struct {
		name string
		cfg  ConfigState
		want string
	}{
		{name: "invalid managed origin", cfg: ConfigState{EndpointOrigin: EndpointOriginManagedCity}, want: "invalid for rig scope"},
		{name: "invalid canonical origin", cfg: ConfigState{EndpointOrigin: EndpointOriginCityCanonical}, want: "invalid for rig scope"},
		{name: "explicit valid", cfg: ConfigState{EndpointOrigin: EndpointOriginExplicit, DoltHost: "db", DoltPort: "4406"}},
		{name: "explicit missing port", cfg: ConfigState{EndpointOrigin: EndpointOriginExplicit, DoltHost: "db"}, want: "requires dolt.port"},
		{name: "inherited without city", cfg: ConfigState{EndpointOrigin: EndpointOriginInheritedCity}},
	}
	for _, tc := range rigCases {
		t.Run("rig/"+tc.name, func(t *testing.T) {
			err := ValidateConnectionConfigState(fs, city, trig, tc.cfg)
			if tc.want == "" && err != nil {
				t.Fatalf("ValidateConnectionConfigState() error = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("ValidateConnectionConfigState() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDeriveRigLegacyExternalOriginBranches(t *testing.T) {
	city := "/city"
	matching := ConfigState{DoltHost: "db", DoltPort: "4406", DoltUser: "user"}

	fs := fsys.NewFake()
	if got := deriveRigLegacyExternalOrigin(fs, city, ConfigState{DoltPort: "4406"}); got != EndpointOriginInheritedCity {
		t.Fatalf("error with port-only config = %q", got)
	}
	if got := deriveRigLegacyExternalOrigin(fs, city, ConfigState{DoltHost: "db", DoltPort: "4406"}); got != EndpointOriginExplicit {
		t.Fatalf("error with host config = %q", got)
	}

	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginManagedCity, EndpointStatus: EndpointStatusVerified})
	if got := deriveRigLegacyExternalOrigin(fs, city, ConfigState{DoltPort: "4406"}); got != EndpointOriginInheritedCity {
		t.Fatalf("managed city port-only config = %q", got)
	}
	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginCityCanonical, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "user"})
	if got := deriveRigLegacyExternalOrigin(fs, city, matching); got != EndpointOriginInheritedCity {
		t.Fatalf("matching canonical city config = %q", got)
	}
	if got := deriveRigLegacyExternalOrigin(fs, city, ConfigState{DoltHost: "other", DoltPort: "4406"}); got != EndpointOriginExplicit {
		t.Fatalf("different canonical city config = %q", got)
	}
}

func TestEndpointComparisonAndNormalizationHelpers(t *testing.T) {
	if !sameExternalEndpoint(ConfigState{DoltHost: "", DoltPort: "4406", DoltUser: " user "}, ConfigState{DoltHost: "127.0.0.1", DoltPort: "4406", DoltUser: "user"}) {
		t.Fatal("loopback endpoint forms should compare equal")
	}
	for _, tc := range []struct {
		name string
		a, b ConfigState
	}{
		{name: "port", a: ConfigState{DoltHost: "db", DoltPort: "1"}, b: ConfigState{DoltHost: "db", DoltPort: "2"}},
		{name: "host", a: ConfigState{DoltHost: "db", DoltPort: "1"}, b: ConfigState{DoltHost: "other", DoltPort: "1"}},
		{name: "user", a: ConfigState{DoltHost: "db", DoltPort: "1", DoltUser: "a"}, b: ConfigState{DoltHost: "db", DoltPort: "1", DoltUser: "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sameExternalEndpoint(tc.a, tc.b) {
				t.Fatal("different endpoint parts should not compare equal")
			}
		})
	}
	for _, tc := range []struct {
		host, port, want string
	}{
		{host: "", port: "4406", want: "127.0.0.1"},
		{host: " db ", port: "", want: "db"},
		{host: "", port: "", want: ""},
	} {
		if got := canonicalExternalHost(tc.host, tc.port); got != tc.want {
			t.Fatalf("canonicalExternalHost(%q, %q) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestPopulateExternalTargetBranches(t *testing.T) {
	base := DoltConnectionTarget{Database: "db", User: "user", EndpointOrigin: EndpointOriginExplicit}
	cases := []struct {
		name string
		cfg  ConfigState
		want string
	}{
		{name: "missing port", cfg: ConfigState{DoltHost: "db"}, want: "missing dolt.port"},
		{name: "invalid port", cfg: ConfigState{DoltHost: "db", DoltPort: "not-port"}, want: "invalid dolt.port"},
		{name: "wildcard host", cfg: ConfigState{DoltHost: "0.0.0.0", DoltPort: "4406"}, want: "bind address"},
		{name: "valid default host", cfg: ConfigState{DoltPort: " 4406 "}},
		{name: "valid explicit host", cfg: ConfigState{DoltHost: " db.example.com ", DoltPort: "4406"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := populateExternalTarget(base, tc.cfg)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("populateExternalTarget() error = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("populateExternalTarget() error = %v", err)
			}
			if !got.External || got.Port != "4406" || got.Database != "db" || got.User != "user" {
				t.Fatalf("target = %+v", got)
			}
			if tc.name == "valid default host" && got.Host != "127.0.0.1" {
				t.Fatalf("default host = %q", got.Host)
			}
			if tc.name == "valid explicit host" && got.Host != "db.example.com" {
				t.Fatalf("explicit host = %q", got.Host)
			}
		})
	}
}

func TestRuntimeStateAndPortReachabilityBranches(t *testing.T) {
	fs := fsys.NewFake()
	city := "/city"
	statePath := filepath.Join(city, ".gc", "runtime", "packs", "dolt", "dolt-state.json")
	if _, err := readManagedRuntimeState(fs, city); err == nil || !strings.Contains(err.Error(), "read dolt runtime state") {
		t.Fatalf("missing runtime state error = %v", err)
	}
	fs.Files[statePath] = []byte(`{`)
	if _, err := readManagedRuntimeState(fs, city); err == nil || !strings.Contains(err.Error(), "parse dolt runtime state") {
		t.Fatalf("malformed runtime state error = %v", err)
	}

	if contractPortReachable("") {
		t.Fatal("empty port should not be reachable")
	}
	if contractPortReachable("1") {
		t.Fatal("closed port should not be reachable")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	if !contractPortReachable(fmt.Sprint(port)) {
		t.Fatal("listening port should be reachable")
	}

	valid := managedRuntimeState{Running: true, PID: os.Getpid(), Port: port, DataDir: filepath.Join(city, ".beads", "dolt")}
	if !validManagedRuntimeState(valid, city) {
		t.Fatal("valid managed runtime state rejected")
	}
	for _, tc := range []managedRuntimeState{
		{PID: os.Getpid(), Port: port, DataDir: valid.DataDir},
		{Running: true, PID: 0, Port: port, DataDir: valid.DataDir},
		{Running: true, PID: os.Getpid(), Port: 0, DataDir: valid.DataDir},
		{Running: true, PID: os.Getpid(), Port: port, DataDir: "/wrong"},
	} {
		if validManagedRuntimeState(tc, city) {
			t.Fatalf("invalid managed runtime state accepted: %+v", tc)
		}
	}
}

func writeFakeCanonicalConfig(t *testing.T, fs *fsys.Fake, dir string, state ConfigState) {
	t.Helper()
	if err := fs.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureCanonicalConfig(fs, filepath.Join(dir, ".beads", "config.yaml"), state); err != nil {
		t.Fatal(err)
	}
}

func TestYAMLAndFallbackHelpers(t *testing.T) {
	if got := fallbackConfigPrefix([]byte("issue-prefix: old\n"), ConfigState{}); got != "old" {
		t.Fatalf("fallbackConfigPrefix() = %q", got)
	}
	if got := fallbackConfigPrefix([]byte("issue-prefix: old\n"), ConfigState{IssuePrefix: " new "}); got != "new" {
		t.Fatalf("fallbackConfigPrefix(state) = %q", got)
	}
	replacements := fallbackConfigReplacements(ConfigState{IssuePrefix: "gc", EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "u"}, "gc")
	for _, key := range []string{"issue_prefix", "issue-prefix", "dolt.auto-start", "gc.endpoint_origin", "gc.endpoint_status", "dolt.host", "dolt.port", "dolt.user"} {
		if replacements[key] == "" {
			t.Fatalf("fallback replacements missing %q", key)
		}
	}
	deletions := fallbackConfigDeletions(ConfigState{})
	for _, key := range []string{"dolt.password", "dolt_port", "dolt_server_port", "dolt.host", "dolt.port", "dolt.user"} {
		if _, ok := deletions[key]; !ok {
			t.Fatalf("fallback deletions missing %q", key)
		}
	}

	lines := []string{"custom: keep", "issue_prefix: old", "issue_prefix: duplicate", "dolt.host: old", "dolt.password: secret", "  nested: keep", ""}
	out, seen, changed := rewriteFallbackConfigLines([]byte(strings.Join(lines, "\n")), map[string]string{"issue_prefix": "issue_prefix: new", "dolt.host": "dolt.host: new"}, map[string]struct{}{"dolt.password": {}})
	if !changed || !seen["issue_prefix"] || !seen["dolt.host"] || strings.Contains(strings.Join(out, "\n"), "dolt.password") {
		t.Fatalf("rewriteFallbackConfigLines() = (%v, %v, %v)", out, seen, changed)
	}
	out, changed = appendFallbackConfigKeys(out, seen, map[string]string{"dolt.auto-start": "dolt.auto-start: false", "issue_prefix": "issue_prefix: new"})
	if !changed || !strings.Contains(strings.Join(out, "\n"), "dolt.auto-start: false") {
		t.Fatalf("appendFallbackConfigKeys() = (%v, %v)", out, changed)
	}
	if got := ensureFallbackConfigTrailingLine([]string{"x"}); len(got) != 2 || got[1] != "" {
		t.Fatalf("ensureFallbackConfigTrailingLine(nonempty) = %#v", got)
	}
	if got := ensureFallbackConfigTrailingLine([]string{"x", ""}); len(got) != 2 {
		t.Fatalf("ensureFallbackConfigTrailingLine(empty) = %#v", got)
	}
	if got := ensureFallbackConfigTrailingLine(nil); len(got) != 1 || got[0] != "" {
		t.Fatalf("ensureFallbackConfigTrailingLine(nil) = %#v", got)
	}

	if key, value, ok := topLevelConfigLine("  nested: value"); ok || key != "" || value != "" {
		t.Fatalf("nested config line parsed as top-level: %q %q %v", key, value, ok)
	}
	for _, line := range []string{"", "# comment", "not a mapping"} {
		if _, _, ok := topLevelConfigLine(line); ok {
			t.Fatalf("invalid config line parsed: %q", line)
		}
	}
	if key, value, ok := topLevelConfigLine("key : value:with:colons "); !ok || key != "key" || value != "value:with:colons" {
		t.Fatalf("topLevelConfigLine() = %q, %q, %v", key, value, ok)
	}
}

func TestYAMLNodeHelpers(t *testing.T) {
	root := &yaml.Node{Kind: yaml.MappingNode}
	if setString(root, "name", "value") != true || setString(root, "name", "value") {
		t.Fatal("setString should report only the first change")
	}
	if !setBool(root, "enabled", true) || !setBool(root, "disabled", false) {
		t.Fatal("setBool should add both values")
	}
	if !setPort(root, "numeric", "4406") || !setPort(root, "text", "four") {
		t.Fatal("setPort should add numeric and text values")
	}
	if got, ok := configStringValue(root, "missing", "name"); !ok || got != "value" {
		t.Fatalf("configStringValue() = %q, %v", got, ok)
	}
	if findValue(nil, "name") != nil || findValue(&yaml.Node{Kind: yaml.ScalarNode}, "name") != nil {
		t.Fatal("findValue should reject non-mapping roots")
	}
	if mappingRoot(root) != root {
		t.Fatal("mappingRoot changed a mapping root")
	}
	doc := newConfigDoc()
	if mappingRoot(doc) != doc.Content[0] {
		t.Fatal("mappingRoot did not unwrap document")
	}
	if !deleteKeys(root, "name", "missing") || deleteKeys(root, "missing") {
		t.Fatal("deleteKeys change tracking is incorrect")
	}
	if deleteKeys(nil, "name") || deleteKeys(&yaml.Node{Kind: yaml.ScalarNode}, "name") || deleteKeys(root) {
		t.Fatal("deleteKeys should reject invalid roots and empty keys")
	}

	if got, changed := replacementScalar(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "same"}, "same", "!!str"); changed || got.Value != "same" {
		t.Fatalf("replacementScalar unchanged = %+v, %v", got, changed)
	}
	if got, changed := replacementScalar(&yaml.Node{Kind: yaml.MappingNode}, "new", "!!str"); !changed || got.Kind != yaml.ScalarNode || got.Value != "new" {
		t.Fatalf("replacementScalar replacement = %+v, %v", got, changed)
	}
	if setScalar(nil, "x", "y", "!!str") || setScalar(&yaml.Node{Kind: yaml.ScalarNode}, "x", "y", "!!str") {
		t.Fatal("setScalar should reject invalid roots")
	}
	if !deleteKeys(root, "enabled", "disabled", "numeric", "text") {
		t.Fatal("deleteKeys should remove managed values")
	}

	for _, tc := range []struct {
		value any
		want  string
	}{
		{value: nil, want: ""},
		{value: "  value ", want: "value"},
		{value: 42, want: "42"},
	} {
		if got := trimmedString(tc.value); got != tc.want {
			t.Fatalf("trimmedString(%#v) = %q, want %q", tc.value, got, tc.want)
		}
	}
}

func TestReadEndpointStatusBranches(t *testing.T) {
	path := "/city/.beads/config.yaml"
	fs := fsys.NewFake()
	if status, ok, err := ReadEndpointStatus(fs, path); err != nil || ok || status != "" {
		t.Fatalf("missing status = (%q, %v, %v)", status, ok, err)
	}

	for _, want := range []EndpointStatus{EndpointStatusVerified, EndpointStatusUnverified} {
		fs.Files[path] = []byte("gc.endpoint_status: " + string(want) + "\n")
		status, ok, err := ReadEndpointStatus(fs, path)
		if err != nil || !ok || status != want {
			t.Fatalf("canonical status = (%q, %v, %v), want %q", status, ok, err, want)
		}
	}
	fs.Files[path] = []byte("gc.endpoint_status: unknown\n")
	if status, ok, err := ReadEndpointStatus(fs, path); err != nil || ok || status != "" {
		t.Fatalf("unknown status = (%q, %v, %v)", status, ok, err)
	}
	fs.Files[path] = []byte("gc.endpoint_status: verified\n: malformed\n")
	if status, ok, err := ReadEndpointStatus(fs, path); err != nil || !ok || status != EndpointStatusVerified {
		t.Fatalf("malformed fallback status = (%q, %v, %v)", status, ok, err)
	}
	fs.Files[path] = []byte("nested:\n  gc.endpoint_status: verified\n: malformed\n")
	if _, ok, err := ReadEndpointStatus(fs, path); err == nil || ok {
		t.Fatalf("nested malformed status = (%v, %v), want error and no value", ok, err)
	}

	fs.Errors[path] = errors.New("status read failed")
	if _, _, err := ReadEndpointStatus(fs, path); err == nil || !strings.Contains(err.Error(), "status read failed") {
		t.Fatalf("injected status read error = %v", err)
	}
}

func TestReadConfigStateBranches(t *testing.T) {
	path := "/city/.beads/config.yaml"
	fs := fsys.NewFake()
	if state, ok, err := ReadConfigState(fs, path); err != nil || ok || state != (ConfigState{}) {
		t.Fatalf("missing config = (%+v, %v, %v)", state, ok, err)
	}
	fs.Files[path] = []byte("issue_prefix: gc\ngc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: db\ndolt.port: 4406\ndolt.user: root\n")
	state, ok, err := ReadConfigState(fs, path)
	if err != nil || !ok || state != (ConfigState{IssuePrefix: "gc", EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified, DoltHost: "db", DoltPort: "4406", DoltUser: "root"}) {
		t.Fatalf("canonical config = (%+v, %v, %v)", state, ok, err)
	}
	fs.Files[path] = []byte("issue-prefix: old\ngc.endpoint_origin: inherited_city\ngc.endpoint_status: unverified\ndolt.host: db\ndolt.port: 4406\ndolt.user: u\n: malformed\n")
	state, ok, err = ReadConfigState(fs, path)
	if err != nil || !ok || state.IssuePrefix != "old" || state.EndpointOrigin != EndpointOriginInheritedCity || state.EndpointStatus != EndpointStatusUnverified || state.DoltHost != "db" || state.DoltPort != "4406" || state.DoltUser != "u" {
		t.Fatalf("malformed fallback config = (%+v, %v, %v)", state, ok, err)
	}
	fs.Errors[path] = errors.New("config read failed")
	if _, _, err := ReadConfigState(fs, path); err == nil || !strings.Contains(err.Error(), "config read failed") {
		t.Fatalf("injected config read error = %v", err)
	}

	fromData := readConfigStateFromData([]byte("issue-prefix: fe\ngc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: db\ndolt.port: 4406\ndolt.user: agent\n"))
	if fromData.IssuePrefix != "fe" || fromData.EndpointOrigin != EndpointOriginExplicit || fromData.EndpointStatus != EndpointStatusVerified || fromData.DoltHost != "db" || fromData.DoltPort != "4406" || fromData.DoltUser != "agent" {
		t.Fatalf("readConfigStateFromData() = %+v", fromData)
	}
	if got := scanConfigValueFromData([]byte("dolt.port: 4406\n"), "dolt.port:"); got != "4406" {
		t.Fatalf("scanConfigValueFromData() = %q", got)
	}
}

func TestReadIssuePrefixAndAutoStartErrorBranches(t *testing.T) {
	path := "/city/.beads/config.yaml"
	fs := fsys.NewFake()
	fs.Files[path] = []byte("issue_prefix:   \nissue-prefix: fe\ndolt.auto-start: true\n")
	if prefix, ok, err := ReadIssuePrefix(fs, path); err != nil || !ok || prefix != "fe" {
		t.Fatalf("fallback prefix = (%q, %v, %v)", prefix, ok, err)
	}
	if disabled, err := ReadAutoStartDisabled(fs, path); err != nil || disabled {
		t.Fatalf("enabled auto-start = (%v, %v)", disabled, err)
	}
	fs.Files[path] = []byte("dolt.auto-start: false\n: malformed\n")
	if disabled, err := ReadAutoStartDisabled(fs, path); err != nil || !disabled {
		t.Fatalf("malformed fallback auto-start = (%v, %v)", disabled, err)
	}
	fs.Files[path] = []byte("other: value\n: malformed\n")
	if _, _, err := ReadIssuePrefix(fs, path); err == nil {
		t.Fatal("ReadIssuePrefix should report malformed config without a prefix")
	}
	if _, err := ReadAutoStartDisabled(fs, path); err == nil {
		t.Fatal("ReadAutoStartDisabled should report malformed config without a flag")
	}
	fs.Errors[path] = errors.New("config unavailable")
	if _, _, err := ReadIssuePrefix(fs, path); err == nil || !strings.Contains(err.Error(), "config unavailable") {
		t.Fatalf("ReadIssuePrefix injected error = %v", err)
	}
	if _, err := ReadAutoStartDisabled(fs, path); err == nil || !strings.Contains(err.Error(), "config unavailable") {
		t.Fatalf("ReadAutoStartDisabled injected error = %v", err)
	}
}

func TestReadDoltDatabaseBranches(t *testing.T) {
	path := "/city/.beads/metadata.json"
	fs := fsys.NewFake()
	if value, ok, err := ReadDoltDatabase(fs, path); err != nil || ok || value != "" {
		t.Fatalf("missing metadata = (%q, %v, %v)", value, ok, err)
	}
	for _, data := range []string{`{"dolt_database":"  "}`, `{}`, `{}` + "\n"} {
		fs.Files[path] = []byte(data)
		if value, ok, err := ReadDoltDatabase(fs, path); err != nil || ok || value != "" {
			t.Fatalf("metadata without database = (%q, %v, %v)", value, ok, err)
		}
	}
	fs.Files[path] = []byte(`{"dolt_database": "  frontend  "}`)
	if value, ok, err := ReadDoltDatabase(fs, path); err != nil || !ok || value != "frontend" {
		t.Fatalf("metadata database = (%q, %v, %v)", value, ok, err)
	}
	fs.Files[path] = []byte(`[1,2,3]`)
	if value, ok, err := ReadDoltDatabase(fs, path); err != nil || ok || value != "" {
		t.Fatalf("non-object metadata = (%q, %v, %v)", value, ok, err)
	}
	fs.Files[path] = []byte(`{`)
	if value, ok, err := ReadDoltDatabase(fs, path); err != nil || ok || value != "" {
		t.Fatalf("malformed metadata = (%q, %v, %v)", value, ok, err)
	}
	fs.Errors[path] = errors.New("metadata unavailable")
	if _, _, err := ReadDoltDatabase(fs, path); err == nil || !strings.Contains(err.Error(), "metadata unavailable") {
		t.Fatalf("ReadDoltDatabase injected error = %v", err)
	}
}

func TestMetadataDocumentAndScalarHelpers(t *testing.T) {
	path := "/city/.beads/metadata.json"
	fs := fsys.NewFake()
	meta, err := readMetadataDocument(fs, path)
	if err != nil || len(meta) != 0 {
		t.Fatalf("missing metadata document = (%v, %v)", meta, err)
	}
	fs.Files[path] = []byte(`{`)
	meta, err = readMetadataDocument(fs, path)
	if err != nil || len(meta) != 0 {
		t.Fatalf("malformed metadata document = (%v, %v)", meta, err)
	}
	fs.Files[path] = []byte(`{"custom":"value"}`)
	meta, err = readMetadataDocument(fs, path)
	if err != nil || trimmedString(meta["custom"]) != "value" {
		t.Fatalf("valid metadata document = (%v, %v)", meta, err)
	}
	fs.Errors[path] = errors.New("metadata unavailable")
	if _, err := readMetadataDocument(fs, path); err == nil || !strings.Contains(err.Error(), "metadata unavailable") {
		t.Fatalf("readMetadataDocument injected error = %v", err)
	}

	if !applyMetadataDefaults(meta, MetadataState{Database: " new-db ", Backend: "", DoltMode: "server", DoltDatabase: "frontend"}) {
		t.Fatal("applyMetadataDefaults should report changed values")
	}
	if removeDeprecatedMetadataKeys(map[string]any{}) {
		t.Fatal("removeDeprecatedMetadataKeys should report no change for clean metadata")
	}
	if !removeDeprecatedMetadataKeys(map[string]any{"dolt_host": "old"}) {
		t.Fatal("removeDeprecatedMetadataKeys should report removed values")
	}
}

func TestReadConfigDocAndMarshalHelpers(t *testing.T) {
	path := "/city/.beads/config.yaml"
	fs := fsys.NewFake()
	if _, err := readConfigDoc(fs, path); err == nil {
		t.Fatal("readConfigDoc should report a missing file")
	}
	if doc, missing, err := loadCanonicalConfig(fs, path); err != nil || !missing || doc.Kind != yaml.DocumentNode {
		t.Fatalf("loadCanonicalConfig(missing) = (%+v, %v, %v)", doc, missing, err)
	}
	fs.Files[path] = []byte("   \n")
	doc, err := readConfigDoc(fs, path)
	if err != nil || mappingRoot(doc).Kind != yaml.MappingNode {
		t.Fatalf("empty config doc = (%+v, %v)", doc, err)
	}
	fs.Files[path] = []byte("- item\n")
	if _, err := readConfigDoc(fs, path); err == nil || !isConfigParseError(err) {
		t.Fatalf("sequence config error = %v", err)
	}
	fs.Files[path] = []byte("---\n")
	if _, err := readConfigDoc(fs, path); err == nil || !isConfigParseError(err) {
		t.Fatalf("empty document marker error = %v", err)
	}
	fs.Errors[path] = errors.New("config unavailable")
	if _, err := readConfigDoc(fs, path); err == nil || !strings.Contains(err.Error(), "config unavailable") {
		t.Fatalf("readConfigDoc injected error = %v", err)
	}

	encoded, err := marshalConfigDoc(newConfigDoc())
	if err != nil || len(encoded) == 0 {
		t.Fatalf("marshalConfigDoc() = (%q, %v)", encoded, err)
	}
	if mappingRoot(&yaml.Node{Kind: yaml.ScalarNode}) == nil {
		t.Fatal("mappingRoot should return non-document nodes")
	}
}

func TestCanonicalHelperChangeTracking(t *testing.T) {
	identity := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "issue_prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
		{Kind: yaml.ScalarNode, Value: "issue-prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gc"},
		{Kind: yaml.ScalarNode, Value: "dolt.auto-start"},
		{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"},
	}}
	if !applyCanonicalIdentity(identity, ConfigState{IssuePrefix: "gc"}) {
		t.Fatal("applyCanonicalIdentity should report a changed canonical key")
	}
	identity = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "issue_prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gc"},
		{Kind: yaml.ScalarNode, Value: "issue-prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
		{Kind: yaml.ScalarNode, Value: "dolt.auto-start"},
		{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"},
	}}
	if !applyCanonicalIdentity(identity, ConfigState{IssuePrefix: "gc"}) {
		t.Fatal("applyCanonicalIdentity should report the legacy key change")
	}
	identity = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "issue_prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gc"},
		{Kind: yaml.ScalarNode, Value: "issue-prefix"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gc"},
		{Kind: yaml.ScalarNode, Value: "dolt.auto-start"},
		{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"},
	}}
	if !applyCanonicalIdentity(identity, ConfigState{IssuePrefix: "gc"}) {
		t.Fatal("applyCanonicalIdentity should report the auto-start change")
	}

	endpoint := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "gc.endpoint_origin"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
		{Kind: yaml.ScalarNode, Value: "gc.endpoint_status"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "verified"},
	}}
	if !applyCanonicalEndpoint(endpoint, ConfigState{EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified}) {
		t.Fatal("applyCanonicalEndpoint should report origin change")
	}
	endpoint = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "gc.endpoint_origin"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "explicit"},
		{Kind: yaml.ScalarNode, Value: "gc.endpoint_status"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
	}}
	if !applyCanonicalEndpoint(endpoint, ConfigState{EndpointOrigin: EndpointOriginExplicit, EndpointStatus: EndpointStatusVerified}) {
		t.Fatal("applyCanonicalEndpoint should report status change")
	}

	dolt := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "dolt.host"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
		{Kind: yaml.ScalarNode, Value: "dolt.port"},
		{Kind: yaml.ScalarNode, Tag: "!!int", Value: "4406"},
		{Kind: yaml.ScalarNode, Value: "dolt.user"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "user"},
	}}
	if !applyCanonicalDolt(dolt, ConfigState{DoltHost: "new", DoltPort: "4406", DoltUser: "user"}) {
		t.Fatal("applyCanonicalDolt should report host change")
	}
	dolt = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "dolt.host"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "db"},
		{Kind: yaml.ScalarNode, Value: "dolt.port"},
		{Kind: yaml.ScalarNode, Tag: "!!int", Value: "4406"},
		{Kind: yaml.ScalarNode, Value: "dolt.user"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "old"},
	}}
	if !applyCanonicalDolt(dolt, ConfigState{DoltHost: "db", DoltPort: "4406", DoltUser: "new"}) {
		t.Fatal("applyCanonicalDolt should report user change")
	}

	if got := setBool(&yaml.Node{Kind: yaml.MappingNode}, "enabled", true); !got {
		t.Fatal("setBool(true) should add a true value")
	}
	if got := setPort(&yaml.Node{Kind: yaml.MappingNode}, "port", "4406"); !got {
		t.Fatal("setPort(numeric) should add an integer value")
	}
}

func TestFallbackConfigChangeTracking(t *testing.T) {
	fs := fsys.NewFake()
	path := "/city/.beads/config.yaml"
	fs.Files[path] = []byte("custom: keep\n: malformed\n")
	changed, err := ensureCanonicalConfigFallback(fs, path, ConfigState{})
	if err != nil || !changed {
		t.Fatalf("ensureCanonicalConfigFallback(append-only) = (%v, %v)", changed, err)
	}
	if text := string(fs.Files[path]); !strings.Contains(text, "dolt.auto-start: false\n") || !strings.HasSuffix(text, "\n") {
		t.Fatalf("fallback output = %q", text)
	}
	fs.Files[path] = []byte("dolt.auto-start: false\n")
	changed, err = ensureCanonicalConfigFallback(fs, path, ConfigState{})
	if err != nil || changed {
		t.Fatalf("ensureCanonicalConfigFallback(idempotent) = (%v, %v)", changed, err)
	}

	replacements := map[string]string{"issue_prefix": "issue_prefix: gc", "dolt.auto-start": "dolt.auto-start: false"}
	out, changed := appendFallbackConfigKeys([]string{"issue_prefix: gc"}, map[string]bool{"issue_prefix": true}, replacements)
	joined := strings.Join(out, "\n")
	if !changed || !strings.Contains(joined, "dolt.auto-start: false") || strings.Count(joined, "issue_prefix: gc") != 1 {
		t.Fatalf("appendFallbackConfigKeys() = (%q, %v)", joined, changed)
	}
	if _, changed := appendFallbackConfigKeys(nil, nil, nil); changed {
		t.Fatal("appendFallbackConfigKeys(nil) should not report a change")
	}

	if _, ok := fallbackConfigReplacements(ConfigState{}, "")["dolt.host"]; ok {
		t.Fatal("empty host should not have a replacement")
	}
	if _, ok := fallbackConfigDeletions(ConfigState{DoltHost: "db", DoltPort: "4406", DoltUser: "u"})["dolt.host"]; ok {
		t.Fatal("present host should not be deleted")
	}

	lines, seen, changed := rewriteFallbackConfigLines([]byte("# comment\n  nested: value\ncustom: keep\n"), replacements, map[string]struct{}{})
	if changed || len(seen) != 0 || strings.Join(lines, "\n") != "# comment\n  nested: value\ncustom: keep\n" {
		t.Fatalf("rewriteFallbackConfigLines(clean) = (%q, %v, %v)", strings.Join(lines, "\n"), seen, changed)
	}
}

func TestConfigParseErrorAndNodeEdgeCases(t *testing.T) {
	path := "/city/.beads/config.yaml"
	fs := fsys.NewFake()
	fs.Files[path] = []byte("- item\n")
	_, err := readConfigDoc(fs, path)
	var parseErr *configParseError
	if !errors.As(err, &parseErr) || parseErr.path != path || parseErr.Unwrap() == nil || !strings.Contains(parseErr.Error(), path) {
		t.Fatalf("config parse error = (%T, %v)", err, err)
	}

	emptyDoc := &yaml.Node{Kind: yaml.DocumentNode}
	if mappingRoot(emptyDoc) != emptyDoc {
		t.Fatal("mappingRoot should preserve a document without content")
	}
	odd := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "key"}}}
	if findValue(odd, "key") != nil {
		t.Fatal("findValue should ignore an incomplete mapping pair")
	}
	nonMappingWithContent := &yaml.Node{Kind: yaml.ScalarNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "key"}, {Kind: yaml.ScalarNode, Value: "value"}}}
	if findValue(nonMappingWithContent, "key") != nil {
		t.Fatal("findValue should reject non-mapping roots")
	}
	current := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!str", Value: "same"}
	if got, changed := replacementScalar(current, "same", "!!str"); !changed || got.Kind != yaml.ScalarNode {
		t.Fatalf("replacementScalar(non-scalar) = (%+v, %v)", got, changed)
	}

	root := &yaml.Node{Kind: yaml.MappingNode}
	if !setScalar(root, "key", "value", "!!str") {
		t.Fatal("setScalar should add a missing key")
	}
	value := findValue(root, "key")
	if value == nil || value.Kind != yaml.ScalarNode || value.Tag != "!!str" || value.Value != "value" {
		t.Fatalf("setScalar value = %+v", value)
	}
}

func TestLegacyEndpointStatusAndPortCleanup(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  ConfigState
		want bool
	}{
		{name: "complete", cfg: ConfigState{EndpointOrigin: EndpointOriginManagedCity, EndpointStatus: EndpointStatusVerified}, want: true},
		{name: "origin only", cfg: ConfigState{EndpointOrigin: EndpointOriginManagedCity}},
		{name: "status only", cfg: ConfigState{EndpointStatus: EndpointStatusVerified}},
		{name: "empty", cfg: ConfigState{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := legacyConfigComplete(tc.cfg); got != tc.want {
				t.Fatalf("legacyConfigComplete() = %v, want %v", got, tc.want)
			}
		})
	}

	fs := fsys.NewFake()
	city := "/city"
	writeFakeCanonicalConfig(t, fs, city, ConfigState{EndpointOrigin: EndpointOriginManagedCity, EndpointStatus: EndpointStatusVerified})
	if got := inheritedLegacyEndpointStatus(fs, city); got != EndpointStatusVerified {
		t.Fatalf("inheritedLegacyEndpointStatus() = %q", got)
	}
	fs.Files[filepath.Join(city, ".beads", "config.yaml")] = []byte("issue_prefix: gc\ngc.endpoint_origin: city_canonical\ndolt.host: db\ndolt.port: 4406\n")
	if got := inheritedLegacyEndpointStatus(fs, city); got != EndpointStatusUnverified {
		t.Fatalf("inheritedLegacyEndpointStatus(no status) = %q", got)
	}
	delete(fs.Files, filepath.Join(city, ".beads", "config.yaml"))
	if got := inheritedLegacyEndpointStatus(fs, city); got != EndpointStatusUnverified {
		t.Fatalf("inheritedLegacyEndpointStatus(missing) = %q", got)
	}

	original := ConfigState{DoltPort: "4406", DoltUser: "stale"}
	derived := ConfigState{EndpointOrigin: EndpointOriginInheritedCity, EndpointStatus: EndpointStatusVerified, DoltPort: "4406", DoltUser: "stale"}
	cleaned := clearInvalidInheritedPort(fs, city, false, original, derived)
	if cleaned.DoltHost != "" || cleaned.DoltPort != "" || cleaned.DoltUser != "" || cleaned.EndpointStatus != EndpointStatusVerified {
		t.Fatalf("clearInvalidInheritedPort() = %+v", cleaned)
	}
	if got := clearInvalidInheritedPort(fs, city, true, original, derived); got.DoltPort != "4406" {
		t.Fatalf("city cleanup should preserve port: %+v", got)
	}
}
