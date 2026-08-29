package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/validation"
)

// runStage1SkillMaterialization performs stage-1 skill materialization
// for every eligible agent in cfg. Stage 1 materializes at each
// agent's scope root (city or rig path). Session-worktree
// materialization (stage 2) is a separate PreStart-based path wired
// in by template_resolve.go via skill_integration.go.
//
// Stage-1 runs in the gc controller process on the host filesystem,
// so eligibility is "can the agent read from this host scope root?"
// — broader than the stage-2 "runtime executes host-side PreStart"
// gate. tmux and subprocess are both eligible (both read files from
// the host). k8s and acp are not (k8s pods don't share the scope
// root; acp runs in-process and doesn't read from it). Hybrid is
// per-session-routed; conservatively ineligible until v0.15.2.
//
// Catalog load happens once per scope per call and feeds every
// agent's materialization in this tick. Per-agent errors
// (LoadAgentCatalog, MaterializeAgent) are logged to stderr and do
// not abort the pass — the supervisor should continue reconciling
// every other agent. Shared-catalog load failures are also logged and
// then downgraded to an empty shared desired set, while preserving
// owned-root cleanup so stale gc-managed symlinks can still be pruned.
func runStage1SkillMaterialization(cityPath string, cfg *config.City, stderr io.Writer) error {
	if cfg == nil {
		return nil
	}
	materializer := stage1SkillMaterializer{
		cityPath: cityPath,
		cfg:      cfg,
		stderr:   stderr,
		catalogs: make(map[string]materialize.CityCatalog),
	}
	for i := range cfg.Agents {
		materializer.materializeAgent(&cfg.Agents[i])
	}
	return nil
}

type stage1SkillMaterializer struct {
	cityPath string
	cfg      *config.City
	stderr   io.Writer
	catalogs map[string]materialize.CityCatalog
}

func (m *stage1SkillMaterializer) materializeAgent(agent *config.Agent) {
	if !canStage1Materialize(m.cfg.Session.Provider, agent) {
		return
	}
	provider := effectiveAgentProviderFamily(agent, m.cfg.Workspace.Provider, m.cfg.Providers)
	vendor, ok := materialize.VendorSink(provider)
	if !ok {
		return
	}

	agentCat := m.loadAgentCatalog(agent)
	rigName := agentRigScopeName(agent, m.cfg.Rigs)
	cityCat := m.loadCatalog(rigName)
	desired := materialize.EffectiveSet(cityCat, agentCat)
	sinkDir := m.agentSinkDir(agent, vendor)
	owned := stage1OwnedRoots(cityCat, agentCat)
	if len(desired) == 0 && len(owned) == 0 {
		return
	}

	res, err := materialize.Run(materialize.Request{
		SinkDir:     sinkDir,
		Desired:     desired,
		OwnedRoots:  owned,
		LegacyNames: materialize.LegacyStubNames(),
	})
	if err != nil {
		m.logMaterializationError(agent, sinkDir, err)
		return
	}
	m.logMaterializationResult(agent, res)
}

func (m *stage1SkillMaterializer) loadCatalog(rigName string) materialize.CityCatalog {
	if cat, ok := m.catalogs[rigName]; ok {
		return cat
	}
	result := loadSharedSkillCatalogWithFallback(m.cityPath, m.cfg, rigName)
	cat := result.Catalog
	m.logCatalogError(rigName, result.Err)
	if result.Err != nil && result.Mode == sharedCatalogLoadDirect {
		cat.Entries = nil
		cat.Shadowed = nil
	}
	m.catalogs[rigName] = cat
	return cat
}

func (m *stage1SkillMaterializer) loadAgentCatalog(agent *config.Agent) materialize.AgentCatalog {
	cat, err := materialize.LoadAgentCatalog(agent.SkillsDir)
	if err == nil {
		return cat
	}
	fmt.Fprintf(m.stderr, "gc: stage-1 materialize-skills for agent %q: LoadAgentCatalog %q: %v\n", //nolint:errcheck // best-effort stderr
		agent.QualifiedName(), agent.SkillsDir, err)
	// Continue with an empty agent catalog rather than skipping the whole
	// materialization — the shared catalog still delivers.
	return materialize.AgentCatalog{}
}

func (m *stage1SkillMaterializer) logCatalogError(rigName string, err error) {
	if err == nil || m.stderr == nil {
		return
	}
	if rigName == "" {
		fmt.Fprintf(m.stderr, "gc: stage-1 materialize-skills: load shared skill catalog for city scope: %v\n", err) //nolint:errcheck // best-effort stderr
		return
	}
	fmt.Fprintf(m.stderr, "gc: stage-1 materialize-skills: load shared skill catalog for rig %q: %v\n", rigName, err) //nolint:errcheck // best-effort stderr
}

func (m *stage1SkillMaterializer) agentSinkDir(agent *config.Agent, vendor string) string {
	// Use the un-canonicalized scope root so materialization writes into the
	// operator-intended location. Canonicalization happens during comparison.
	scopeRoot := resolveAgentScopeRoot(agent, m.cityPath, m.cfg.Rigs)
	if !filepath.IsAbs(scopeRoot) {
		scopeRoot = filepath.Join(m.cityPath, scopeRoot)
	}
	return filepath.Join(scopeRoot, vendor)
}

func stage1OwnedRoots(cityCat materialize.CityCatalog, agentCat materialize.AgentCatalog) []string {
	owned := append([]string{}, cityCat.OwnedRoots...)
	if agentCat.OwnedRoot != "" {
		owned = append(owned, agentCat.OwnedRoot)
	}
	return owned
}

func (m *stage1SkillMaterializer) logMaterializationError(agent *config.Agent, sinkDir string, err error) {
	fmt.Fprintf(m.stderr, "gc: stage-1 materialize-skills for agent %q at %s: %v\n", //nolint:errcheck // best-effort stderr
		agent.QualifiedName(), sinkDir, err)
}

func (m *stage1SkillMaterializer) logMaterializationResult(agent *config.Agent, res materialize.Result) {
	for _, skipped := range res.Skipped {
		fmt.Fprintf(m.stderr, "gc: agent %q skipped skill %q at %s — %s\n", //nolint:errcheck // best-effort stderr
			agent.QualifiedName(), skipped.Name, skipped.Path, skipped.Reason)
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(m.stderr, "gc: agent %q stage-1 materialize warning: %s\n", //nolint:errcheck // best-effort stderr
			agent.QualifiedName(), warning)
	}
}

// checkSkillCollisions runs the skill-collision validator before
// materialization. Two agents sharing the same (scope-root, vendor)
// sink cannot both provide an agent-local skill under the same name
// — one of them would overwrite the other's symlink with a different
// target. Returns a formatted error suitable for direct display to
// the operator; nil when there are no collisions.
//
// `gc start` uses this as a hard gate (returning an error fails
// start). The supervisor tick runs it on every reconcile and fails
// the tick's materialize step on violation, leaving previously-
// materialized skills in place.
//
// cityPath is used to rewrite the "<city>" sentinel in the formatted
// error to the operator-visible city root.
func checkSkillCollisions(cfg *config.City, cityPath string) error {
	if cfg == nil {
		return nil
	}
	collisions := validation.ValidateSkillCollisions(cfg)
	if len(collisions) == 0 {
		return nil
	}
	return fmt.Errorf("%s", doctor.FormatSkillCollisions(collisions, cityPath))
}
