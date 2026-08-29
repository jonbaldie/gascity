package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/spf13/cobra"
)

// newInternalCmd builds the hidden `gc internal` subcommand tree. These
// commands are invoked by the supervisor, session PreStart hooks, and
// other SDK infrastructure — not by humans. The parent command is
// hidden from --help to reduce accidental direct use.
func newInternalCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "internal",
		Short:  "Internal gc subcommands (not for direct human use)",
		Hidden: true,
	}
	cmd.AddCommand(newInternalMaterializeSkillsCmd(stdout, stderr))
	cmd.AddCommand(newInternalProjectMCPCmd(stdout, stderr))
	cmd.AddCommand(newInternalEnsureWorktreeCmd(stdout, stderr))
	return cmd
}

// newInternalMaterializeSkillsCmd materializes skills for one agent
// into one working directory. Invoked from a session PreStart when the
// runtime is stage-2-eligible (subprocess, tmux) and the session's
// WorkDir differs from the agent's scope root. See
// engdocs/proposals/skill-materialization.md for the two-stage design.
//
// This is a thin wrapper over internal/materialize.Run:
// resolve city config → find named agent → look up its vendor sink →
// build desired set → materialize. Never invoked by humans directly.
func newInternalMaterializeSkillsCmd(stdout, stderr io.Writer) *cobra.Command {
	var agentName, workdir, sharedCatalogSnapshot, sharedCatalogSnapshotFile string
	cmd := &cobra.Command{
		Use:    "materialize-skills",
		Short:  "Materialize skills for one agent into one workdir",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runInternalMaterializeSkills(agentName, workdir, sharedCatalogSnapshot, sharedCatalogSnapshotFile, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&agentName, "agent", "", "qualified agent identity (dir/name or name)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "agent working directory (skills materialize into workdir/.<vendor>/skills/)")
	cmd.Flags().StringVar(&sharedCatalogSnapshot, "shared-catalog-snapshot", "", "base64-encoded shared catalog snapshot from the controller")
	cmd.Flags().StringVar(&sharedCatalogSnapshotFile, "shared-catalog-snapshot-file", "", "path to a file containing the base64-encoded shared catalog snapshot (preferred over --shared-catalog-snapshot for large catalogs to avoid argv/env limits)")
	return cmd
}

func validateMaterializeSkillsFlags(agentName, workdir string) error {
	if strings.TrimSpace(agentName) == "" {
		return fmt.Errorf("--agent is required")
	}
	if strings.TrimSpace(workdir) == "" {
		return fmt.Errorf("--workdir is required")
	}
	return nil
}

type materializeSkillsAgentContext struct {
	cityPath string
	cfg      *config.City
	agent    config.Agent
}

func loadMaterializeSkillsAgent(agentName string, stderr io.Writer) (materializeSkillsAgentContext, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return materializeSkillsAgentContext{}, err
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return materializeSkillsAgentContext{}, err
	}
	agent, ok := resolveAgentIdentity(cfg, agentName, currentRigContext(cfg))
	if !ok {
		return materializeSkillsAgentContext{}, fmt.Errorf("unknown agent %q", agentName)
	}
	return materializeSkillsAgentContext{cityPath: cityPath, cfg: cfg, agent: agent}, nil
}

func readExplicitSharedCatalogSnapshot(path, snapshot string, stderr io.Writer) string {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: reading --shared-catalog-snapshot-file %q: %v (falling back to live catalog)\n", path, err) //nolint:errcheck // best-effort stderr
		return snapshot
	}
	return string(data)
}

func resolveSharedCatalogSnapshot(workdir, agentName, snapshot, snapshotFile string, stderr io.Writer) *materialize.CityCatalog {
	// Resolve snapshot source: explicit file → deterministic workdir-local
	// file → inline value → environment variable.
	explicitSnapshotFile := strings.TrimSpace(snapshotFile)
	defaultSnapshotFile := ""
	if explicitSnapshotFile == "" {
		defaultSnapshotFile = skillSnapshotFilePath(workdir, agentName)
	}
	if explicitSnapshotFile != "" {
		snapshot = readExplicitSharedCatalogSnapshot(explicitSnapshotFile, snapshot, stderr)
	}
	if strings.TrimSpace(snapshot) == "" && defaultSnapshotFile != "" {
		if data, err := os.ReadFile(defaultSnapshotFile); err == nil {
			snapshot = string(data)
		}
	}
	if strings.TrimSpace(snapshot) == "" {
		snapshot = os.Getenv(sharedSkillCatalogSnapshotEnvVar)
	}
	if strings.TrimSpace(snapshot) == "" {
		return nil
	}
	cat, err := decodeSharedCatalogSnapshot(snapshot)
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: decoding shared catalog snapshot: %v (falling back to live catalog)\n", err) //nolint:errcheck // best-effort stderr
		return nil
	}
	return &cat
}

func runInternalMaterializeSkills(agentName, workdir, sharedCatalogSnapshot, sharedCatalogSnapshotFile string, stdout, stderr io.Writer) error {
	if err := validateMaterializeSkillsFlags(agentName, workdir); err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	ctx, err := loadMaterializeSkillsAgent(agentName, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	sharedCatalog := resolveSharedCatalogSnapshot(workdir, agentName, sharedCatalogSnapshot, sharedCatalogSnapshotFile, stderr)
	return materializeSkillsIntoWorkdir(ctx.cfg, &ctx.agent, workdir, sharedCatalog, stdout, stderr)
}

func encodeSharedCatalogSnapshot(cat materialize.CityCatalog) (string, error) {
	data, err := json.Marshal(cat)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func decodeSharedCatalogSnapshot(encoded string) (materialize.CityCatalog, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return materialize.CityCatalog{}, err
	}
	var cat materialize.CityCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return materialize.CityCatalog{}, err
	}
	return cat, nil
}

type materializeSkillsPlan struct {
	provider   string
	sinkDir    string
	desired    []materialize.SkillEntry
	ownedRoots []string
}

func materializeCityCatalog(cfg *config.City, agent *config.Agent, sharedCatalog *materialize.CityCatalog, stderr io.Writer) materialize.CityCatalog {
	if sharedCatalog != nil {
		return cloneCityCatalog(*sharedCatalog)
	}
	rigName := agentRigScopeName(agent, cfg.Rigs)
	cat, err := loadSharedSkillCatalog(cfg, rigName)
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: shared skill catalog unavailable for %q: %v\n", agent.QualifiedName(), err) //nolint:errcheck // best-effort stderr
		cat.Entries = nil
		cat.Shadowed = nil
	}
	return cat
}

func materializeOwnedRoots(cityCat materialize.CityCatalog, agentCat materialize.AgentCatalog) []string {
	owned := append([]string{}, cityCat.OwnedRoots...)
	if agentCat.OwnedRoot != "" {
		owned = append(owned, agentCat.OwnedRoot)
	}
	return owned
}

func buildMaterializeSkillsPlan(cfg *config.City, agent *config.Agent, workdir string, sharedCatalog *materialize.CityCatalog, stderr io.Writer) (materializeSkillsPlan, bool, error) {
	provider := effectiveAgentProviderFamily(agent, cfg.Workspace.Provider, cfg.Providers)
	vendorSink, sinkOK := materialize.VendorSink(provider)
	if !sinkOK {
		return materializeSkillsPlan{provider: provider}, false, nil
	}
	cityCat := materializeCityCatalog(cfg, agent, sharedCatalog, stderr)
	agentCat, err := materialize.LoadAgentCatalog(agent.SkillsDir)
	if err != nil {
		return materializeSkillsPlan{}, true, err
	}
	absWorkdir, err := filepath.Abs(workdir)
	if err != nil {
		return materializeSkillsPlan{}, true, fmt.Errorf("resolving workdir %q: %w", workdir, err)
	}
	return materializeSkillsPlan{
		provider:   provider,
		sinkDir:    filepath.Join(absWorkdir, vendorSink),
		desired:    materialize.EffectiveSet(cityCat, agentCat),
		ownedRoots: materializeOwnedRoots(cityCat, agentCat),
	}, true, nil
}

func writeMaterializeSkillsResult(res materialize.Result, sinkDir string, stdout, stderr io.Writer) {
	// Log summary to stdout for diagnostic capture. Skipped and warnings to
	// stderr because they indicate something the operator may investigate.
	if len(res.Materialized) > 0 {
		fmt.Fprintf(stdout, "materialized %d skill(s) into %s: %s\n", //nolint:errcheck // best-effort stdout
			len(res.Materialized), sinkDir, strings.Join(res.Materialized, ", "))
	}
	if len(res.LegacyMigrated) > 0 {
		fmt.Fprintf(stdout, "legacy stubs migrated: %s\n", strings.Join(res.LegacyMigrated, ", ")) //nolint:errcheck // best-effort stdout
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(stderr, "warning: skipped skill %q at %s — %s\n", s.Name, s.Path, s.Reason) //nolint:errcheck // best-effort stderr
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w) //nolint:errcheck // best-effort stderr
	}
}

func materializeSkillsIntoWorkdir(cfg *config.City, agent *config.Agent, workdir string, sharedCatalog *materialize.CityCatalog, stdout, stderr io.Writer) error {
	if cfg == nil || agent == nil {
		fmt.Fprintln(stderr, "gc internal materialize-skills: missing city config or agent") //nolint:errcheck // best-effort stderr
		return errExit
	}

	plan, sinkOK, err := buildMaterializeSkillsPlan(cfg, agent, workdir, sharedCatalog, stderr)
	if !sinkOK {
		// Providers outside the v0.15.1 four-vendor set (copilot,
		// cursor, pi, omp, or an unknown provider) have no sink.
		// Log once per session spawn per the spec and exit
		// successfully — this is not an error condition.
		fmt.Fprintf(stdout, "gc internal materialize-skills: provider %q has no skill sink in v0.15.1; skipping\n", plan.provider) //nolint:errcheck // best-effort stdout
		return nil
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}

	res, err := materialize.Run(materialize.Request{
		SinkDir:     plan.sinkDir,
		Desired:     plan.desired,
		OwnedRoots:  plan.ownedRoots,
		LegacyNames: materialize.LegacyStubNames(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "gc internal materialize-skills: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	writeMaterializeSkillsResult(res, plan.sinkDir, stdout, stderr)
	return nil
}
