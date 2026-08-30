package agentutil

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

type sessionStoreStub struct {
	beads.Store
	listErr error
}

func (s *sessionStoreStub) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Store.List(query)
}

func TestScaleParamsFor(t *testing.T) {
	maxSessions := 3
	minSessions := 2
	got := ScaleParamsFor(&config.Agent{MinActiveSessions: &minSessions, MaxActiveSessions: &maxSessions})
	if got != (ScaleParams{Min: 2, Max: 3}) {
		t.Fatalf("ScaleParamsFor bounded = %#v, want min 2 max 3", got)
	}

	got = ScaleParamsFor(&config.Agent{})
	if got != (ScaleParams{Max: -1}) {
		t.Fatalf("ScaleParamsFor unlimited = %#v, want min 0 max -1", got)
	}
}

func TestLookupSessionName(t *testing.T) {
	store := beads.NewMemStore()
	if _, err := store.Create(beads.Bead{
		Type:   "session",
		Labels: []string{"gc.session"},
		Metadata: map[string]string{
			"gc.template":  "rig/worker",
			"session_name": "city--worker-1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := LookupSessionName(store, "city", "rig/worker", "{{.City}}--{{.Agent}}"); got != "city--worker-1" {
		t.Fatalf("matching session = %q, want city--worker-1", got)
	}

	if got := LookupSessionName(nil, "city", "rig/worker", ""); got != "rig--worker" {
		t.Fatalf("nil store fallback = %q, want rig--worker", got)
	}

	if got := LookupSessionName(store, "city", "other/worker", ""); got != "other--worker" {
		t.Fatalf("non-matching fallback = %q, want other--worker", got)
	}
}

func TestLookupSessionNameIgnoresMissingNamesAndStoreErrors(t *testing.T) {
	store := beads.NewMemStore()
	if _, err := store.Create(beads.Bead{
		Type:   "session",
		Labels: []string{"gc.session"},
		Metadata: map[string]string{
			"gc.template": "rig/worker",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := LookupSessionName(store, "city", "rig/worker", ""); got != "rig--worker" {
		t.Fatalf("empty session fallback = %q, want rig--worker", got)
	}

	listErr := errors.New("list failed")
	broken := &sessionStoreStub{Store: beads.NewMemStore(), listErr: listErr}
	if got := LookupSessionName(broken, "city", "worker", ""); got != "worker" {
		t.Fatalf("store error fallback = %q, want worker", got)
	}
}

func TestExpandAgentsPreservesFixedAgentFacts(t *testing.T) {
	maxSessions := 1
	agent := configuredAgent(config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: &maxSessions}, func(a *config.Agent) {
		a.Suspended = true
		a.Provider = "claude"
		a.Description = "coding worker"
	})
	result := ExpandAgents([]config.Agent{agent}, "city", "", nil)
	if len(result) != 1 {
		t.Fatalf("got %d agents, want 1", len(result))
	}
	got := result[0]
	if got.QualifiedName != "rig/worker" || got.Rig != "rig" || !got.Suspended || got.Provider != "claude" || got.Description != "coding worker" {
		t.Fatalf("expanded fixed agent = %#v, want all configured facts", got)
	}
}

func TestExpandAgentsPreservesPoolFactsAndHandlesUnlimitedDiscovery(t *testing.T) {
	maxSessions := 2
	agent := configuredAgent(config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: &maxSessions}, func(a *config.Agent) {
		a.Suspended = true
		a.Provider = "claude"
		a.Description = "coding worker"
	})
	bounded := ExpandAgents([]config.Agent{agent}, "city", "", nil)
	if len(bounded) != 2 {
		t.Fatalf("bounded count = %d, want 2", len(bounded))
	}
	for _, got := range bounded {
		if got.Rig != "rig" || got.Pool != "rig/worker" || !got.Suspended || got.Provider != "claude" || got.Description != "coding worker" {
			t.Fatalf("bounded agent = %#v, want all configured facts", got)
		}
	}

	sp := partialSessionLister{running: []string{"city--rig--worker-1", "city--rig--worker-2"}}
	unlimited := ExpandAgents([]config.Agent{configuredAgent(config.Agent{Name: "worker", Dir: "rig"}, func(a *config.Agent) {
		a.Suspended = true
		a.Provider = "claude"
		a.Description = "coding worker"
	})}, "city", "{{.City}}--{{.Agent}}", sp)
	if len(unlimited) != 2 {
		t.Fatalf("unlimited count = %d, want 2", len(unlimited))
	}
	if unlimited[0].QualifiedName != "rig/worker-1" || unlimited[1].QualifiedName != "rig/worker-2" {
		t.Fatalf("unlimited names = %#v, want rig/worker-1 and rig/worker-2", unlimited)
	}
	for _, got := range unlimited {
		if got.Rig != "rig" || got.Pool != "rig/worker" || !got.Suspended || got.Provider != "claude" || got.Description != "coding worker" {
			t.Fatalf("unlimited agent = %#v, want all configured facts", got)
		}
	}
}

func TestExpandAgentsUnlimitedAndPoolFallbacks(t *testing.T) {
	maxSessions := -1
	withoutSessions := ExpandAgents([]config.Agent{{Name: "worker", MaxActiveSessions: &maxSessions}}, "city", "", partialSessionLister{})
	if len(withoutSessions) != 0 {
		t.Fatalf("empty unlimited discovery = %#v, want no agents", withoutSessions)
	}

	withoutLister := ExpandAgents([]config.Agent{{Name: "worker", MaxActiveSessions: &maxSessions}}, "city", "", nil)
	if len(withoutLister) != 1 || withoutLister[0].QualifiedName != "worker-1" {
		t.Fatalf("nil lister fallback = %#v, want one worker-1", withoutLister)
	}

	noDir := ExpandAgents([]config.Agent{{Name: "worker", MaxActiveSessions: &maxSessions}}, "city", "", partialSessionLister{running: []string{"worker-1"}})
	if len(noDir) != 1 || noDir[0].QualifiedName != "worker-1" {
		t.Fatalf("unqualified unlimited = %#v, want worker-1", noDir)
	}
}

func TestPoolInstanceNameOverflow(t *testing.T) {
	maxSessions := 2
	a := configuredAgent(config.Agent{Name: "worker", MaxActiveSessions: &maxSessions}, func(a *config.Agent) {
		a.NamepoolNames = []string{"one", "two"}
	})
	if got := PoolInstanceName("worker", 3, a); got != "worker-3" {
		t.Fatalf("overflow name = %q, want worker-3", got)
	}
	if got := PoolInstanceName("worker", 0, a); got != "worker-0" {
		t.Fatalf("zero slot name = %q, want worker-0", got)
	}
}

func TestResolveAgentPoolAndOptionBoundaries(t *testing.T) {
	maxSessions := 3
	unlimited := config.Agent{Name: "worker", Dir: "rig"}
	cfg := &config.City{Agents: []config.Agent{
		{Name: "bounded", Dir: "rig", MaxActiveSessions: &maxSessions},
		unlimited,
		{Name: "fixed", Dir: "rig", MaxActiveSessions: intPtr(1)},
	}}

	for _, input := range []string{"rig/bounded-x", "rig/bounded-0", "rig/bounded-4", "rig/fixed-1"} {
		if _, ok := ResolveAgent(cfg, input, ResolveOpts{AllowPoolMembers: true}); ok {
			t.Fatalf("ResolveAgent(%q) unexpectedly resolved", input)
		}
	}
	if got, ok := ResolveAgent(cfg, "rig/worker-9", ResolveOpts{AllowPoolMembers: true}); !ok || got.Name != "worker-9" {
		t.Fatalf("unlimited qualified pool = %#v, %v; want worker-9", got, ok)
	}
	if got, ok := ResolveAgent(cfg, "bounded-2", ResolveOpts{AllowPoolMembers: true}); !ok || got.Name != "bounded-2" {
		t.Fatalf("bounded bare pool = %#v, %v; want bounded-2", got, ok)
	}
	for _, input := range []string{"bounded-x", "bounded-0", "bounded-4"} {
		if _, ok := ResolveAgent(cfg, input, ResolveOpts{AllowPoolMembers: true}); ok {
			t.Fatalf("ResolveAgent(%q) unexpectedly resolved bare pool member", input)
		}
	}
	if _, ok := ResolveAgent(cfg, "rig/worker-2", ResolveOpts{}); ok {
		t.Fatal("pool member resolved when AllowPoolMembers is false")
	}
}

func TestResolveAgentTemplateAndContextBoundaries(t *testing.T) {
	cfg := &config.City{Agents: []config.Agent{
		{Name: "worker", Dir: "rig1"},
		{Name: "worker", Dir: "rig2"},
		{Name: "solo"},
	}}
	if got, ok := ResolveAgent(cfg, "solo", ResolveOpts{TemplateOnly: true}); !ok || got.Name != "solo" {
		t.Fatalf("template-only bare = %#v, %v; want solo", got, ok)
	}
	if _, ok := ResolveAgent(cfg, "worker", ResolveOpts{TemplateOnly: true}); ok {
		t.Fatal("ambiguous template-only bare name resolved")
	}
	if _, ok := ResolveAgent(cfg, "rig1/worker-2", ResolveOpts{TemplateOnly: true}); ok {
		t.Fatal("template-only pool member resolved")
	}
	if _, ok := ResolveAgent(cfg, "unknown/name", ResolveOpts{TemplateOnly: true}); ok {
		t.Fatal("unknown template-only qualified name resolved")
	}
	if _, ok := ResolveAgent(cfg, "rig1/worker", ResolveOpts{UseAmbientRig: true, RigContext: "rig2"}); !ok {
		t.Fatal("exact qualified name did not resolve")
	}
	if _, ok := ResolveAgent(cfg, "worker", ResolveOpts{UseAmbientRig: true}); ok {
		t.Fatal("bare name without rig context should remain ambiguous")
	}
	if _, ok := ResolveAgent(cfg, "rig1/worker", ResolveOpts{}); !ok {
		t.Fatal("qualified template did not resolve without ambient rig")
	}
}

func TestResolveAgentPoolCopiesAndRejectsAmbiguity(t *testing.T) {
	maxSessions := 2
	src := configuredAgent(config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: &maxSessions}, func(a *config.Agent) {
		a.PreStart = []string{"prepare"}
		a.Env = map[string]string{"MODE": "source"}
	})
	cfg := &config.City{Agents: []config.Agent{src, {Name: "worker-1", Dir: "other"}}}
	if _, ok := ResolveAgent(cfg, "worker-1", ResolveOpts{AllowPoolMembers: true}); ok {
		t.Fatal("ambiguous bare pool member resolved")
	}

	cfg = &config.City{Agents: []config.Agent{src}}
	got, ok := ResolveAgent(cfg, "rig/worker-1", ResolveOpts{AllowPoolMembers: true})
	if !ok {
		t.Fatal("qualified pool member did not resolve")
	}
	got.PreStart[0] = "changed"
	got.Env["MODE"] = "changed"
	if src.PreStart[0] != "prepare" || src.Env["MODE"] != "source" {
		t.Fatal("pool resolution did not copy mutable fields")
	}
}
