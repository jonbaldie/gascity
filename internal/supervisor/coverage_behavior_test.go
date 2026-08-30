package supervisor

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSupervisorConfigBoundaryValuesAndNormalization(t *testing.T) {
	for _, value := range []string{"0s", "-1s", "not-a-duration"} {
		if got := (SectionPatrol{PatrolInterval: value}).PatrolIntervalDuration(); got != 10*time.Second {
			t.Fatalf("PatrolIntervalDuration(%q) = %v, want 10s", value, got)
		}
	}
	publication := PublicationConfig{
		Provider:         " Hosted ",
		TenantSlug:       " .Acme. ",
		PublicBaseDomain: " .Apps.Example.COM. ",
		TenantBaseDomain: " .Tenant.Example.COM. ",
	}
	if got := ProviderOrDefault(publication); got != "hosted" {
		t.Fatalf("ProviderOrDefault() = %q, want hosted", got)
	}
	if got := TenantSlugOrDefault(publication); got != "acme" {
		t.Fatalf("TenantSlugOrDefault() = %q, want acme", got)
	}
	if got := BaseDomainForVisibility(publication, " PUBLIC "); got != "apps.example.com" {
		t.Fatalf("BaseDomainForVisibility(public) = %q, want apps.example.com", got)
	}
	if got := BaseDomainForVisibility(publication, "tenant"); got != "tenant.example.com" {
		t.Fatalf("BaseDomainForVisibility(tenant) = %q, want tenant.example.com", got)
	}
	if got := BaseDomainForVisibility(publication, "unknown"); got != "" {
		t.Fatalf("BaseDomainForVisibility(unknown) = %q, want empty", got)
	}
}

func TestIsTestBinaryChecksEitherTestMarker(t *testing.T) {
	original := os.Args[0]
	t.Cleanup(func() { os.Args[0] = original })
	os.Args[0] = "runner.test.child"
	if !isTestBinary() {
		t.Fatal("isTestBinary() = false for path containing .test, want true")
	}
	os.Args[0] = "runner"
	if isTestBinary() {
		t.Fatal("isTestBinary() = true for ordinary path, want false")
	}
}

func TestLoadConfigReturnsReadAndParseErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "supervisor.toml")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("Mkdir config path: %v", err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("LoadConfig(directory) error = nil, want read error")
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove config directory: %v", err)
	}
	if err := os.WriteFile(path, []byte("[supervisor\nport = 8372\n"), 0o644); err != nil {
		t.Fatalf("Write malformed config: %v", err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("LoadConfig(malformed) error = nil, want parse error")
	}
}

func TestPublicationStoreNormalizesServicesAndWrapsErrors(t *testing.T) {
	if refs, found, err := LoadCityPublicationRefs("  ", "/city"); err != nil || found || refs != nil {
		t.Fatalf("blank publication path = (%#v, %v, %v), want (nil, false, nil)", refs, found, err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "publications.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"cities":{"/city":{"services":[
{"service_name":"  API  ","visibility":" PUBLIC ","url":" https://api.example "},
{"service_name":"   ","visibility":"private","url":"ignored"}
]}}}`), 0o644); err != nil {
		t.Fatalf("Write publication store: %v", err)
	}
	refs, found, err := LoadCityPublicationRefs(path, "/city")
	if err != nil || !found {
		t.Fatalf("LoadCityPublicationRefs = (%#v, %v, %v), want store", refs, found, err)
	}
	want := map[string]PublishedServiceRef{"API": {
		ServiceName: "API", Visibility: "public", URL: "https://api.example",
	}}
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("normalized refs = %#v, want %#v", refs, want)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove publication store: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("Mkdir publication path: %v", err)
	}
	if _, _, err := LoadCityPublicationRefs(path, "/city"); err == nil {
		t.Fatal("LoadCityPublicationRefs(directory) error = nil, want read error")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove publication directory: %v", err)
	}
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatalf("Write malformed publication store: %v", err)
	}
	_, _, err = LoadCityPublicationRefs(path, "/city")
	if err == nil {
		t.Fatal("LoadCityPublicationRefs(malformed) error = nil, want decode error")
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("malformed publication error = %T %v, want wrapped JSON syntax error", err, err)
	}
}

func TestRegistryHelperBranchesAndErrorPaths(t *testing.T) {
	entries := []CityEntry{{Path: "/one", Name: "alpha"}, {Path: "/two", Name: "beta"}}
	if err := checkCityNameConflict(entries, 0, "beta"); err == nil {
		t.Fatal("checkCityNameConflict() error = nil for another entry with duplicate name")
	}
	if err := checkCityNameConflict(entries, 0, "alpha"); err != nil {
		t.Fatalf("checkCityNameConflict() for current entry = %v, want nil", err)
	}

	city := filepath.Join(t.TempDir(), "city")
	state := &rigState{name: "demo", cities: map[string]bool{"/city": true}}
	entry := reconcileExistingRigEntry(RigEntry{Path: "/rig", Name: "old", DefaultCity: " /old/"}, "/rig", state)
	if entry.Name != "demo" || entry.DefaultCity != "/city" {
		t.Fatalf("reconcileExistingRigEntry(stale default) = %#v, want renamed and auto-defaulted", entry)
	}
	entry = reconcileExistingRigEntry(RigEntry{Path: "/rig", Name: "old", DefaultCity: "/city/"}, "/rig", &rigState{name: "demo", cities: map[string]bool{"/city": true, "/other": true}})
	if entry.DefaultCity != "/city" {
		t.Fatalf("reconcileExistingRigEntry(valid default) = %#v, want normalized default", entry)
	}

	kept := []RigEntry{}
	added := appendNewRigEntries(kept, map[string]bool{}, map[string]*rigState{
		"/rig": {name: "demo", cities: map[string]bool{city: true}},
	})
	if len(added) != 1 || added[0].Path != "/rig" || added[0].Name != "demo" || added[0].DefaultCity != city {
		t.Fatalf("appendNewRigEntries() = %#v, want complete rig entry", added)
	}

	desired := map[string]*rigState{"/real/rig": state}
	if path, got, ok := desiredRigStateForEntry(desired, "/real/rig/"); !ok || path != "/real/rig" || got != state {
		t.Fatalf("desiredRigStateForEntry equivalent path = (%q, %p, %v), want desired state", path, got, ok)
	}
}

func TestRegistryReportsFilesystemAndParseErrors(t *testing.T) {
	dir := t.TempDir()
	malformed := filepath.Join(dir, "malformed.toml")
	if err := os.WriteFile(malformed, []byte("cities = ["), 0o644); err != nil {
		t.Fatalf("Write malformed registry: %v", err)
	}
	if _, err := NewRegistry(malformed).List(); err == nil {
		t.Fatal("List(malformed) error = nil, want parse error")
	}

	blocker := filepath.Join(dir, "registry-parent")
	if err := os.WriteFile(blocker, []byte("file"), 0o644); err != nil {
		t.Fatalf("Write registry parent blocker: %v", err)
	}
	r := NewRegistry(filepath.Join(blocker, "cities.toml"))
	if err := r.Register(t.TempDir(), "city"); err == nil {
		t.Fatal("Register(blocked parent) error = nil, want filesystem error")
	} else {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("Register(blocked parent) error = %T %v, want wrapped path error", err, err)
		}
	}

	directory := filepath.Join(dir, "registry-directory")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatalf("Mkdir registry directory: %v", err)
	}
	if _, err := NewRegistry(directory).List(); err == nil {
		t.Fatal("List(directory) error = nil, want filesystem error")
	}
}
