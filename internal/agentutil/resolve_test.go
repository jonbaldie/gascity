package agentutil

import (
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func intPtr(v int) *int { return &v }

func TestResolveAgentLiteralQualified(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "worker", Dir: "myrig"},
			{Name: "mayor"},
		},
	}
	a, ok := ResolveAgent(cfg, "myrig/worker", ResolveOpts{})
	if !ok {
		t.Fatal("expected to resolve myrig/worker")
	}
	if a.QualifiedName() != "myrig/worker" {
		t.Errorf("got %q", a.QualifiedName())
	}
}

func TestResolveAgentBareName(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "mayor"},
		},
	}
	a, ok := ResolveAgent(cfg, "mayor", ResolveOpts{})
	if !ok {
		t.Fatal("expected to resolve mayor")
	}
	if a.Name != "mayor" {
		t.Errorf("got %q", a.Name)
	}
}

func TestResolveAgentAmbiguousBareNameFails(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "claude", Dir: "rig1"},
			{Name: "claude", Dir: "rig2"},
		},
	}
	_, ok := ResolveAgent(cfg, "claude", ResolveOpts{})
	if ok {
		t.Error("expected ambiguous bare name to fail")
	}
}

func TestResolveAgentWithRigContext(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "claude", Dir: "rig1"},
			{Name: "claude", Dir: "rig2"},
		},
	}
	// With rig context, bare name should prefer the contextual rig.
	a, ok := ResolveAgent(cfg, "claude", ResolveOpts{
		UseAmbientRig: true,
		RigContext:    "rig1",
	})
	if !ok {
		t.Fatal("expected to resolve with rig context")
	}
	if a.QualifiedName() != "rig1/claude" {
		t.Errorf("got %q, want rig1/claude", a.QualifiedName())
	}
}

func TestResolveAgentTemplateOnlyRejectsPoolMember(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "polecat", Dir: "myrig", MaxActiveSessions: intPtr(3)},
		},
	}
	// Template mode: "myrig/polecat-2" should fail (pool member, not template).
	_, ok := ResolveAgent(cfg, "myrig/polecat-2", ResolveOpts{TemplateOnly: true})
	if ok {
		t.Error("expected TemplateOnly to reject pool member")
	}
}

func TestResolveAgentPoolMemberAllowed(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "polecat", Dir: "myrig", MaxActiveSessions: intPtr(3)},
		},
	}
	// Dispatch mode: pool members should resolve.
	a, ok := ResolveAgent(cfg, "myrig/polecat-2", ResolveOpts{AllowPoolMembers: true})
	if !ok {
		t.Fatal("expected pool member to resolve")
	}
	if a.Name != "polecat-2" {
		t.Errorf("got name %q, want polecat-2", a.Name)
	}
}

func TestResolveAgentTemplateOnlyAcceptsTemplate(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "worker", Dir: "myrig", MaxActiveSessions: intPtr(1)},
		},
	}
	a, ok := ResolveAgent(cfg, "myrig/worker", ResolveOpts{TemplateOnly: true})
	if !ok {
		t.Fatal("expected template to resolve")
	}
	if a.Name != "worker" {
		t.Errorf("got %q", a.Name)
	}
}

func TestResolveAgentNotFound(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			{Name: "mayor"},
		},
	}
	_, ok := ResolveAgent(cfg, "nonexistent", ResolveOpts{})
	if ok {
		t.Error("expected not found")
	}
}

func TestDeepCopyAgentDoesNotShareMutableFields(t *testing.T) {
	srcValue := configuredAgent(config.Agent{Name: "source", Dir: "rig-a"}, func(agent *config.Agent) {
		agent.PreStart = []string{"prepare"}
		agent.Args = []string{"--verbose"}
		agent.ProcessNames = []string{"agent"}
		agent.Env = map[string]string{"MODE": "source"}
		agent.OptionDefaults = map[string]string{"model": "source"}
		agent.SessionSetup = []string{"setup"}
		agent.SessionLive = []string{"live"}
		agent.NamepoolNames = []string{"first"}
	})
	src := &srcValue

	got := DeepCopyAgent(src, "copy", "rig-b")
	got.PreStart[0] = "changed"
	got.Args[0] = "--quiet"
	got.ProcessNames[0] = "changed-agent"
	got.Env["MODE"] = "copy"
	got.OptionDefaults["model"] = "copy"
	got.SessionSetup[0] = "changed-setup"
	got.SessionLive[0] = "changed-live"
	got.NamepoolNames[0] = "changed-name"

	if got.Name != "copy" || got.Dir != "rig-b" {
		t.Fatalf("copy identity = %q/%q, want copy/rig-b", got.Dir, got.Name)
	}
	if src.PreStart[0] != "prepare" || src.Args[0] != "--verbose" || src.ProcessNames[0] != "agent" ||
		src.Env["MODE"] != "source" || src.OptionDefaults["model"] != "source" ||
		src.SessionSetup[0] != "setup" || src.SessionLive[0] != "live" || src.NamepoolNames[0] != "first" {
		t.Fatal("copy changes modified the source agent")
	}
}
