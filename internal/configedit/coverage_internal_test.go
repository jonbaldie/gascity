package configedit

import (
	"errors"
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

func TestApplyProviderUpdateCoversOptionalFields(t *testing.T) {
	merge := "by_key"
	spec := config.ProviderSpec{}
	patch := ProviderUpdate{
		Args:               []string{"--model", "fast"},
		ACPArgs:            []string{"--acp"},
		ArgsAppend:         []string{"--verbose"},
		Env:                map[string]string{"MODE": "test"},
		OptionsSchemaMerge: &merge,
		OptionsSchema: []config.ProviderOption{{
			Key: "model", Label: "Model", Type: "select",
		}},
	}
	applyProviderUpdate(&spec, patch)
	if !reflect.DeepEqual(spec.Args, patch.Args) {
		t.Fatalf("Args = %#v, want %#v", spec.Args, patch.Args)
	}
	if !reflect.DeepEqual(spec.ACPArgs, patch.ACPArgs) {
		t.Fatalf("ACPArgs = %#v, want %#v", spec.ACPArgs, patch.ACPArgs)
	}
	if !reflect.DeepEqual(spec.ArgsAppend, patch.ArgsAppend) {
		t.Fatalf("ArgsAppend = %#v, want %#v", spec.ArgsAppend, patch.ArgsAppend)
	}
	if !reflect.DeepEqual(spec.Env, patch.Env) {
		t.Fatalf("Env = %#v, want %#v", spec.Env, patch.Env)
	}
	if spec.OptionsSchemaMerge != merge {
		t.Fatalf("OptionsSchemaMerge = %q, want %q", spec.OptionsSchemaMerge, merge)
	}
	if !reflect.DeepEqual(spec.OptionsSchema, patch.OptionsSchema) {
		t.Fatalf("OptionsSchema = %#v, want %#v", spec.OptionsSchema, patch.OptionsSchema)
	}

	var empty config.ProviderSpec
	applyProviderUpdateEnv(&empty, map[string]string{})
	if empty.Env != nil {
		t.Fatalf("empty Env update allocated a map: %#v", empty.Env)
	}
}

func TestMergeOrderOverrideCopiesEveryField(t *testing.T) {
	old := func(v string) *string { return &v }
	dst := &config.OrderOverride{
		Name:     "nightly",
		Interval: old("old-interval"),
		Schedule: old("old-schedule"),
		Check:    old("old-check"),
		On:       old("old-on"),
		Pool:     old("old-pool"),
		Timeout:  old("old-timeout"),
	}
	src := config.OrderOverride{
		Interval: old("new-interval"),
		Schedule: old("new-schedule"),
		Check:    old("new-check"),
		On:       old("new-on"),
		Pool:     old("new-pool"),
		Timeout:  old("new-timeout"),
	}
	mergeOrderOverride(dst, src)
	for field, got := range map[string]*string{
		"interval": dst.Interval,
		"schedule": dst.Schedule,
		"check":    dst.Check,
		"on":       dst.On,
		"pool":     dst.Pool,
		"timeout":  dst.Timeout,
	} {
		if got == nil {
			t.Fatalf("%s was not updated: %#v", field, got)
		}
	}
	if *dst.Interval != "new-interval" || *dst.Schedule != "new-schedule" || *dst.Check != "new-check" || *dst.On != "new-on" || *dst.Pool != "new-pool" || *dst.Timeout != "new-timeout" {
		t.Fatalf("merged override = %#v", dst)
	}
}

func TestNormalizeOrderOverrideHandlesNilAndLegacyGate(t *testing.T) {
	normalizeOrderOverrideForWrite(nil)
	gate := "cooldown"
	ov := &config.OrderOverride{Gate: &gate}
	normalizeOrderOverrideForWrite(ov)
	if ov.Trigger == nil || *ov.Trigger != gate {
		t.Fatalf("Trigger = %#v, want %q", ov.Trigger, gate)
	}
	if ov.Gate != nil {
		t.Fatalf("Gate = %#v, want nil", ov.Gate)
	}
}

func TestPatchIdentityChecksRequireBothKeys(t *testing.T) {
	for _, tc := range []struct {
		name        string
		existing    config.AgentPatch
		wantPatches int
	}{
		{name: "target/worker", existing: config.AgentPatch{Dir: "other", Name: "worker"}, wantPatches: 2},
		{name: "target/worker", existing: config.AgentPatch{Dir: "target", Name: "other"}, wantPatches: 2},
	} {
		t.Run(tc.existing.Dir+"/"+tc.existing.Name, func(t *testing.T) {
			cfg := &config.City{Patches: config.Patches{Agents: []config.AgentPatch{tc.existing}}}
			if err := AddOrUpdateAgentPatch(cfg, tc.name, func(p *config.AgentPatch) { p.Provider = stringPtr("new") }); err != nil {
				t.Fatal(err)
			}
			if len(cfg.Patches.Agents) != tc.wantPatches {
				t.Fatalf("patches = %#v, want %d entries", cfg.Patches.Agents, tc.wantPatches)
			}
		})
	}
}

func TestAgentDeclaredInPackChecksDirAndName(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["city/pack.toml"] = []byte("[[agent]]\ndir = \"other\"\nname = \"worker\"\n")
	if agentDeclaredInCityPack(fs, "city", "target", "worker") {
		t.Fatal("agent with a different dir should not match")
	}
	fs.Files["city/pack.toml"] = []byte("[[agent]]\ndir = \"target\"\nname = \"other\"\n")
	if agentDeclaredInCityPack(fs, "city", "target", "worker") {
		t.Fatal("agent with a different name should not match")
	}
}

func TestStripAgentPatchSuspendedLeavesUnsetPatch(t *testing.T) {
	keep := config.AgentPatch{Dir: "", Name: "worker", Provider: stringPtr("codex")}
	remove := config.AgentPatch{Dir: "", Name: "worker", Suspended: boolPtr(true)}
	cfg := &config.City{Patches: config.Patches{Agents: []config.AgentPatch{keep, remove}}}
	if !StripAgentPatchSuspended(cfg, "worker") {
		t.Fatal("expected matching suspended patch to be changed")
	}
	if len(cfg.Patches.Agents) != 1 || cfg.Patches.Agents[0].Suspended != nil || cfg.Patches.Agents[0].Provider == nil {
		t.Fatalf("patches after strip = %#v", cfg.Patches.Agents)
	}
}

func TestValidateForEditPreservesValidationSentinel(t *testing.T) {
	bad := &config.City{Agents: []config.Agent{{Name: ""}}}
	err := validateForEdit(bad)
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Fatalf("agent validation error = %v, want ErrValidation", err)
	}
}

func stringPtr(v string) *string { return &v }
