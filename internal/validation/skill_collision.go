// Package validation hosts startup-time validators that guard against
// configurations the Gas City runtime cannot safely materialize. The
// validators are pure: they take a parsed *config.City and return
// diagnostic structs, never touching I/O.
package validation

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
)

// supportedSkillVendors lists the providers whose skill sinks the
// materializer writes under a scope root. Providers outside this set
// have no sink (see "Vendor mapping" in
// engdocs/proposals/skill-materialization.md), so their agent-local
// skills cannot collide.
var supportedSkillVendors = map[string]struct{}{
	"claude":   {},
	"codex":    {},
	"gemini":   {},
	"opencode": {},
}

// citySentinel is the ScopeRoot marker used for city-scoped groupings.
// The validator operates on an in-memory *config.City and does not know
// the filesystem path of the city root; callers that want to substitute
// a real path (e.g. the doctor check) can do so when formatting errors.
const citySentinel = "<city>"

// SkillCollision describes an agent-local skill name provided by two
// or more agents sharing the same scope root and vendor.
type SkillCollision struct {
	// ScopeRoot is the scope root the colliding agents materialize
	// into. For rig-scoped agents this is the rig's configured path
	// (which may be relative to the city root). For city-scoped
	// agents this is the sentinel "<city>".
	ScopeRoot string
	// Vendor is the provider whose sink the collision lands in
	// (one of "claude", "codex", "gemini", "opencode").
	Vendor string
	// SkillName is the colliding agent-local skill name.
	SkillName string
	// AgentNames lists, in sorted order, every agent providing the
	// same agent-local skill name into this (ScopeRoot, Vendor) sink.
	AgentNames []string
}

type skillBucketKey struct{ scope, vendor string }

// ValidateSkillCollisions groups agents by (scope-root, vendor), builds
// the multi-map agent-local-skill-name → [agent-names], and returns one
// SkillCollision entry per name with more than one agent. Returns nil
// when there are no collisions.
//
// Scope-root derivation mirrors the spec:
//   - agent.Scope == "city" → scope root = city sentinel
//   - agent.Scope == "rig"  → scope root = rig path (from agent.Dir
//     looked up in cfg.Rigs); if no matching rig is found the agent's
//     Dir is used as-is (supports inline agents with a custom Dir)
//   - empty scope is treated as "rig" (the default)
//
// Agents whose provider is not in the skill-sink vendor set contribute
// nothing — they have no sink, so they cannot collide. Agents with no
// SkillsDir or whose SkillsDir holds no skills also contribute nothing.
//
// Collisions are returned sorted by (ScopeRoot, Vendor, SkillName) so
// tests and user-facing output are stable.
func ValidateSkillCollisions(cfg *config.City) []SkillCollision {
	if cfg == nil || len(cfg.Agents) == 0 {
		return nil
	}

	rigPath := skillRigPaths(cfg)
	buckets := collectSkillBuckets(cfg, rigPath)
	return buildSkillCollisions(buckets)
}

func skillRigPaths(cfg *config.City) map[string]string {
	rigPath := make(map[string]string, len(cfg.Rigs))
	for _, rig := range cfg.Rigs {
		rigPath[rig.Name] = rig.Path
	}
	return rigPath
}

func collectSkillBuckets(cfg *config.City, rigPath map[string]string) map[skillBucketKey]map[string]map[string]struct{} {
	// buckets: scope+vendor → skillName → set of agent names.
	buckets := make(map[skillBucketKey]map[string]map[string]struct{})
	for i := range cfg.Agents {
		addAgentSkills(buckets, &cfg.Agents[i], cfg.Workspace.Provider, rigPath)
	}
	return buckets
}

func addAgentSkills(buckets map[skillBucketKey]map[string]map[string]struct{}, a *config.Agent, workspaceProvider string, rigPath map[string]string) {
	vendor := effectiveSkillVendor(a.Provider, workspaceProvider)
	if _, ok := supportedSkillVendors[vendor]; !ok {
		return
	}
	scope := scopeRootFor(a, rigPath)
	if scope == "" {
		return
	}
	names := listAgentLocalSkills(a.SkillsDir)
	if len(names) == 0 {
		return
	}
	bucket := ensureSkillBucket(buckets, skillBucketKey{scope: scope, vendor: vendor})
	for _, name := range names {
		agents := bucket[name]
		if agents == nil {
			agents = make(map[string]struct{})
			bucket[name] = agents
		}
		agents[a.QualifiedName()] = struct{}{}
	}
}

func effectiveSkillVendor(provider, workspaceProvider string) string {
	vendor := strings.TrimSpace(provider)
	if vendor == "" {
		return workspaceProvider
	}
	return vendor
}

func ensureSkillBucket(buckets map[skillBucketKey]map[string]map[string]struct{}, key skillBucketKey) map[string]map[string]struct{} {
	bucket := buckets[key]
	if bucket == nil {
		bucket = make(map[string]map[string]struct{})
		buckets[key] = bucket
	}
	return bucket
}

func buildSkillCollisions(buckets map[skillBucketKey]map[string]map[string]struct{}) []SkillCollision {
	var collisions []SkillCollision
	for key, bucket := range buckets {
		for skillName, agents := range bucket {
			collision, ok := makeSkillCollision(key, skillName, agents)
			if ok {
				collisions = append(collisions, collision)
			}
		}
	}
	sort.Slice(collisions, func(i, j int) bool { return lessSkillCollision(collisions[i], collisions[j]) })
	return collisions
}

func makeSkillCollision(key skillBucketKey, skillName string, agents map[string]struct{}) (SkillCollision, bool) {
	if len(agents) < 2 {
		return SkillCollision{}, false
	}
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return SkillCollision{
		ScopeRoot:  key.scope,
		Vendor:     key.vendor,
		SkillName:  skillName,
		AgentNames: names,
	}, true
}

func lessSkillCollision(left, right SkillCollision) bool {
	if left.ScopeRoot != right.ScopeRoot {
		return left.ScopeRoot < right.ScopeRoot
	}
	if left.Vendor != right.Vendor {
		return left.Vendor < right.Vendor
	}
	return left.SkillName < right.SkillName
}

// scopeRootFor returns the scope-root key for an agent. Empty scope is
// treated as rig-scoped per the spec. Rig-scoped agents resolve their
// rig by Dir against cfg.Rigs; if no rig matches, Dir is used as-is
// (inline-agent case). Rig-scoped agents with empty Dir collapse to
// the city sentinel — which is defensive; a well-formed expanded
// config always stamps Dir = rigName for rig-scoped agents.
func scopeRootFor(a *config.Agent, rigPath map[string]string) string {
	scope := a.Scope
	if scope == "" {
		scope = "rig"
	}
	switch scope {
	case "city":
		return citySentinel
	case "rig":
		if a.Dir == "" {
			// No rig stamped — fall back to city sentinel so we
			// at least bucket the agent somewhere. In practice
			// pack expansion sets Dir for rig-scoped agents.
			return citySentinel
		}
		if path, ok := rigPath[a.Dir]; ok && path != "" {
			return path
		}
		return a.Dir
	default:
		// Unknown scope values are validated elsewhere
		// (config.ValidateAgents). Treat as rig for best-effort
		// bucketing.
		return a.Dir
	}
}

// listAgentLocalSkills returns the sorted list of skill names under the
// agent's local skills directory. A subdirectory counts as a skill if
// it contains a SKILL.md file (case-sensitive — matches the vendor
// convention and every existing caller).
func listAgentLocalSkills(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "SKILL.md")); err != nil {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}
