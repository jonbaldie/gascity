package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/spf13/cobra"
)

const rigDeferredStoreInitWait = 30 * time.Second

var (
	rigReloadControllerConfig = reloadControllerConfig
	rigWaitForStoreAccessible = waitForRigStoreAccessible
)

func newRigCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rig",
		Short: "Manage rigs (projects)",
		Long: `Manage rigs (external project directories) registered with the city.

Rigs are project directories that the city orchestrates. Each rig gets
its own beads database, agent hooks, and cross-rig routing. Agents
are scoped to rigs via their "dir" field.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Fprintln(stderr, "gc rig: missing subcommand (add, list, remove, restart, resume, set-endpoint, status, suspend)") //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc rig: unknown subcommand %q\n", args[0]) //nolint:errcheck // best-effort stderr
			}
			return errExit
		},
	}
	cmd.AddCommand(
		newRigAddCmd(stdout, stderr),
		newRigListCmd(stdout, stderr),
		newRigRemoveCmd(stdout, stderr),
		newRigRestartCmd(stdout, stderr),
		newRigResumeCmd(stdout, stderr),
		newRigSetEndpointCmd(stdout, stderr),
		newRigStatusCmd(stdout, stderr),
		newRigSuspendCmd(stdout, stderr),
	)
	return cmd
}

func newRigAddCmd(stdout, stderr io.Writer) *cobra.Command {
	var includes []string
	var startSuspended bool
	var nameFlag string
	var prefixFlag string
	var adoptFlag bool
	cmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Register a project as a rig",
		Long: `Register an external project directory as a rig.

Initializes beads database, installs agent hooks if configured,
generates cross-rig routes, and appends the rig to city.toml.
If the target directory doesn't exist, it is created. Use --include
to apply a pack directory that defines the rig's agent configuration;
repeat the flag to compose multiple packs for one rig.

Use --name to set the rig name explicitly (default: directory basename).
Use --prefix to set the bead ID prefix explicitly (default: derived from name).
Use --start-suspended to add the rig in a suspended state (dormant-by-default).
The rig's agents won't spawn until explicitly resumed with "gc rig resume".

Use --adopt to register a directory that already has a fully initialized
.beads/ directory (must include both metadata.json and config.yaml).
Skips beads init; the git repo check remains informational.`,
		Example: `  gc rig add /path/to/project
  gc rig add /path/to/project --name myrig
  gc rig add /path/to/project --prefix r1
  gc rig add ./my-project --include packs/gastown
  gc rig add ./my-project --include packs/planner --include packs/architect
  gc rig add ./my-project --include packs/gastown --start-suspended
  gc rig add /path/to/existing --adopt`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigAdd(args, includes, nameFlag, prefixFlag, startSuspended, adoptFlag, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&includes, "include", nil, "pack directory for rig agents (repeatable)")
	cmd.Flags().StringVar(&nameFlag, "name", "", "rig name (default: directory basename)")
	cmd.Flags().StringVar(&prefixFlag, "prefix", "", "bead ID prefix (default: derived from name)")
	cmd.Flags().BoolVar(&startSuspended, "start-suspended", false, "add rig in suspended state (dormant-by-default)")
	cmd.Flags().BoolVar(&adoptFlag, "adopt", false, "adopt existing .beads/ directory (skip init)")
	return cmd
}

func newRigListCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List registered rigs",
		Long: `List all registered rigs with their paths, prefixes, and beads status.

Shows the HQ rig (the city itself) and all configured rigs. Each rig
displays its bead ID prefix and whether its beads database is initialized.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigList(args, jsonFlag, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output in JSON format")
	return cmd
}

// cmdRigAdd registers an external project directory as a rig in the city.
func cmdRigAdd(args []string, includes []string, nameOverride, prefixOverride string, startSuspended, adopt bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc rig add: missing path") //nolint:errcheck // best-effort stderr
		return 1
	}

	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig add: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	rigPath, err := resolveRigAddPath(cityPath, args[0])
	if err != nil {
		fmt.Fprintf(stderr, "gc rig add: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return runRigAdd(fsys.OSFS{}, rigAddRequest{
		cityPath:       cityPath,
		rigPath:        rigPath,
		includes:       includes,
		nameOverride:   nameOverride,
		prefixOverride: prefixOverride,
		startSuspended: startSuspended,
		adopt:          adopt,
		stdout:         stdout,
		stderr:         stderr,
	})
}

func resolveRigAddPath(cityPath, rigArg string) (string, error) {
	rigArg = strings.TrimSpace(rigArg)
	if rigArg == "" {
		return "", fmt.Errorf("missing path")
	}
	if filepath.IsAbs(rigArg) {
		return filepath.Clean(rigArg), nil
	}
	if strings.HasPrefix(rigArg, ".") {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return filepath.Clean(filepath.Join(wd, rigArg)), nil
	}
	return filepath.Clean(filepath.Join(cityPath, rigArg)), nil
}

// runRigAdd is the pure logic for "gc rig add". Operations are ordered so that
// city.toml is written last — if any earlier step fails, config is unchanged.
// This prevents partial-state bugs where city.toml lists a rig but the rig's
// infrastructure (beads, routes) was never created.
type rigAddRequest struct {
	cityPath       string
	rigPath        string
	includes       []string
	nameOverride   string
	prefixOverride string
	startSuspended bool
	adopt          bool
	stdout         io.Writer
	stderr         io.Writer
}

type rigAddPreparation struct {
	rigAddRequest
	name                  string
	hasGit                bool
	tomlPath              string
	cfg                   *config.City
	rootDefaultRigImports []config.BoundImport
	defaultRigIncludes    []string
	reAdd                 bool
	reAddNeedsConfigWrite bool
	existingRigIdx        int
	existingRig           *config.Rig
	prefix                string
	cleanup               func()
}

func writeRigAddReAddSummary(p rigAddPreparation, w func(string)) {
	w(fmt.Sprintf("Re-initializing rig '%s'...", p.name))
	if p.startSuspended && p.startSuspended != p.existingRig.Suspended {
		fmt.Fprintf(p.stderr, "gc rig add: warning: --start-suspended ignored (existing: suspended=%v); edit city.toml to change\n", p.existingRig.Suspended) //nolint:errcheck // best-effort stderr
	}
	if len(p.includes) > 0 && !slices.Equal(p.existingRig.Includes, p.includes) {
		fmt.Fprintf(p.stderr, "gc rig add: warning: --include flags %v ignored (existing: %v); edit city.toml to change\n", p.includes, p.existingRig.Includes) //nolint:errcheck // best-effort stderr
	}
	if p.prefixOverride != "" && strings.ToLower(p.prefixOverride) != p.existingRig.EffectivePrefix() {
		fmt.Fprintf(p.stderr, "gc rig add: warning: --prefix=%s ignored (existing: %s); edit city.toml to change\n", p.prefixOverride, p.existingRig.EffectivePrefix()) //nolint:errcheck // best-effort stderr
	}
}

func writeRigAddNewSummary(p rigAddPreparation, w func(string)) {
	switch {
	case len(p.includes) > 0:
		w(fmt.Sprintf("  Include: %s", strings.Join(p.includes, ", ")))
	default:
		if len(p.rootDefaultRigImports) > 0 {
			w(fmt.Sprintf("  Import: %s (default)", formatBoundImports(p.rootDefaultRigImports)))
		}
		if len(p.defaultRigIncludes) > 0 {
			w(fmt.Sprintf("  Include: %s (default)", strings.Join(p.defaultRigIncludes, ", ")))
		}
	}
}

func writeRigAddSummary(p rigAddPreparation) {
	w := func(s string) { fmt.Fprintln(p.stdout, s) } //nolint:errcheck // best-effort stdout
	if p.reAdd {
		writeRigAddReAddSummary(p, w)
	} else {
		w(fmt.Sprintf("Adding rig '%s'...", p.name))
	}
	if p.hasGit {
		w(fmt.Sprintf("  Detected git repo at %s", p.rigPath))
	}
	w(fmt.Sprintf("  Prefix: %s", p.prefix))
	if !p.reAdd {
		writeRigAddNewSummary(p, w)
	}
}

func initializeRigAddBeads(p rigAddPreparation) (bool, bool) {
	if p.adopt {
		if err := prepareRigAdoptProviderState(p.cityPath, p.rigPath); err != nil {
			fmt.Fprintf(p.stderr, "gc rig add: prepare adopted rig store: %v\n", err) //nolint:errcheck // best-effort stderr
			return false, false
		}
		fmt.Fprintln(p.stdout, "  Adopted existing beads database") //nolint:errcheck // best-effort stdout
		return false, true
	}
	deferred, err := initDirIfReady(p.cityPath, p.rigPath, p.prefix)
	if err != nil {
		fmt.Fprintf(p.stderr, "gc rig add: %v\n", err) //nolint:errcheck // best-effort stderr
		return false, false
	}
	if !deferred {
		fmt.Fprintln(p.stdout, "  Initialized beads database") //nolint:errcheck // best-effort stdout
		return false, true
	}
	if cityUsesBdStoreContract(p.cityPath) && os.Getenv("GC_DOLT") == "skip" {
		fmt.Fprintln(p.stdout, "  Beads init deferred to controller") //nolint:errcheck // best-effort stdout
		return true, true
	}
	if err := initAndHookDir(p.cityPath, p.rigPath, p.prefix); err != nil {
		fmt.Fprintln(p.stdout, "  Beads init deferred to controller") //nolint:errcheck // best-effort stdout
		return true, true
	}
	fmt.Fprintln(p.stdout, "  Initialized beads database") //nolint:errcheck // best-effort stdout
	return true, true
}

func initializeRigAddInfrastructure(p rigAddPreparation) (bool, bool) {
	writeRigAddSummary(p)
	return initializeRigAddBeads(p)
}

func buildReAddedRigConfig(p rigAddPreparation) *config.City {
	if !p.reAddNeedsConfigWrite {
		return p.cfg
	}
	next := *p.cfg
	next.Rigs = append([]config.Rig{}, p.cfg.Rigs...)
	next.Rigs[p.existingRigIdx].Path = p.rigPath
	return &next
}

func buildNewRigConfig(p rigAddPreparation) (*config.City, bool) {
	storedPrefix := ""
	if p.prefixOverride != "" {
		storedPrefix = strings.ToLower(p.prefixOverride)
	}
	rig := config.Rig{
		Name:      p.name,
		Path:      p.rigPath,
		Prefix:    storedPrefix,
		Suspended: p.startSuspended,
	}
	switch {
	case len(p.includes) > 0:
		rig.Includes = slices.Clone(p.includes)
	default:
		if len(p.rootDefaultRigImports) > 0 {
			rig.Imports = make(map[string]config.Import, len(p.rootDefaultRigImports))
			for _, bound := range p.rootDefaultRigImports {
				rig.Imports[bound.Binding] = bound.Import
			}
		}
		if len(p.defaultRigIncludes) > 0 {
			rig.Includes = slices.Clone(p.defaultRigIncludes)
		}
	}
	next := *p.cfg
	next.Rigs = append(append([]config.Rig{}, p.cfg.Rigs...), rig)
	if err := config.ValidateRigs(next.Rigs, config.EffectiveHQPrefix(&next)); err != nil {
		fmt.Fprintf(p.stderr, "gc rig add: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, false
	}
	return &next, true
}

func buildRigAddNextConfig(p rigAddPreparation) (*config.City, bool) {
	if p.reAdd {
		return buildReAddedRigConfig(p), true
	}
	return buildNewRigConfig(p)
}

func normalizeRigAddRequest(req rigAddRequest) (rigAddRequest, bool) {
	if req.prefixOverride != "" && strings.Contains(req.prefixOverride, "-") {
		fmt.Fprintf(req.stderr, "gc rig add: --prefix %q must not contain hyphens (conflicts with bead ID format)\n", req.prefixOverride) //nolint:errcheck // best-effort stderr
		return req, false
	}
	cleaned := req.includes[:0:0]
	for _, inc := range req.includes {
		if trimmed := strings.TrimSpace(inc); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	req.includes = cleaned
	return req, true
}

func ensureRigAddDirectory(fs fsys.FS, req rigAddRequest) bool {
	fi, err := fs.Stat(req.rigPath)
	if err != nil {
		if req.adopt {
			fmt.Fprintf(req.stderr, "gc rig add: --adopt requires an existing directory: %s\n", req.rigPath) //nolint:errcheck // best-effort stderr
			return false
		}
		if err := fs.MkdirAll(req.rigPath, 0o755); err != nil {
			fmt.Fprintf(req.stderr, "gc rig add: creating %s: %v\n", req.rigPath, err) //nolint:errcheck // best-effort stderr
			return false
		}
	} else if !fi.IsDir() {
		fmt.Fprintf(req.stderr, "gc rig add: %s is not a directory\n", req.rigPath) //nolint:errcheck // best-effort stderr
		return false
	}
	return true
}

func validateRigAddAdoption(fs fsys.FS, req rigAddRequest) bool {
	if !req.adopt {
		return true
	}
	metaPath := filepath.Join(req.rigPath, ".beads", "metadata.json")
	if _, err := fs.Stat(metaPath); err != nil {
		fmt.Fprintf(req.stderr, "gc rig add: --adopt requires .beads/metadata.json in %s\n", req.rigPath) //nolint:errcheck // best-effort stderr
		return false
	}
	if _, ok := readBeadsPrefix(fs, req.rigPath); !ok {
		fmt.Fprintf(req.stderr, "gc rig add: --adopt requires a valid issue_prefix in .beads/config.yaml in %s\n", req.rigPath) //nolint:errcheck // best-effort stderr
		return false
	}
	return true
}

func loadRigAddPreparation(fs fsys.FS, req rigAddRequest) (p rigAddPreparation, ok bool) {
	p.rigAddRequest = req
	p.cleanup = func() {}
	p.name = req.nameOverride
	if p.name == "" {
		p.name = filepath.Base(req.rigPath)
	}
	_, gitErr := fs.Stat(filepath.Join(req.rigPath, ".git"))
	p.hasGit = gitErr == nil
	p.tomlPath = filepath.Join(req.cityPath, "city.toml")
	cfg, err := loadCityConfigForEditFS(fs, p.tomlPath)
	if err != nil {
		fmt.Fprintf(req.stderr, "gc rig add: loading config: %v\n", err) //nolint:errcheck // best-effort stderr
		return p, false
	}
	p.cfg = cfg
	if cityUsesBdStoreContract(req.cityPath) && (cfg.Dolt.Host != "" || cfg.Dolt.Port != 0) {
		cityDoltConfigs.Store(req.cityPath, cfg.Dolt)
		p.cleanup = func() { cityDoltConfigs.Delete(req.cityPath) }
	}
	rootDefaultRigImports, err := config.LoadRootPackDefaultRigImports(fs, req.cityPath)
	if err != nil {
		p.cleanup()
		fmt.Fprintf(req.stderr, "gc rig add: loading root pack defaults: %v\n", err) //nolint:errcheck // best-effort stderr
		return p, false
	}
	p.rootDefaultRigImports = rootDefaultRigImports
	p.defaultRigIncludes = append([]string{}, cfg.Workspace.DefaultRigIncludes...)
	return p, true
}

func findRigAddExisting(p *rigAddPreparation) bool {
	for i, r := range p.cfg.Rigs {
		if r.Name != p.name {
			continue
		}
		p.existingRigIdx = i
		p.existingRig = &p.cfg.Rigs[i]
		existPath := r.Path
		if strings.TrimSpace(existPath) == "" {
			p.reAdd = true
			p.reAddNeedsConfigWrite = true
			break
		}
		if !filepath.IsAbs(existPath) {
			existPath = filepath.Join(p.cityPath, existPath)
		}
		if filepath.Clean(existPath) != filepath.Clean(p.rigPath) {
			fmt.Fprintf(p.stderr, "gc rig add: rig %q already registered at %s (not %s)\n", p.name, r.Path, p.rigPath) //nolint:errcheck // best-effort stderr
			return false
		}
		p.reAdd = true
		break
	}
	return true
}

func resolveRigAddPrefix(p *rigAddPreparation) {
	switch {
	case p.reAdd:
		p.prefix = p.existingRig.EffectivePrefix()
	case p.prefixOverride != "":
		p.prefix = strings.ToLower(p.prefixOverride)
	default:
		p.prefix = config.DeriveBeadsPrefix(p.name)
	}
}

func reportRigAddPrefixMismatch(p rigAddPreparation, existingPrefix string) {
	switch {
	case p.reAdd:
		fmt.Fprintf(p.stderr, "gc rig add: rig %q has bead prefix %q but city.toml has %q; "+ //nolint:errcheck // best-effort stderr
			"edit city.toml to set prefix = %q, or remove %s/.beads to reinitialize\n",
			p.name, existingPrefix, p.prefix, existingPrefix, p.rigPath)
	case p.adopt:
		fmt.Fprintf(p.stderr, "gc rig add: --adopt: rig %q already has bead prefix %q (requested %q); "+ //nolint:errcheck // best-effort stderr
			"use --prefix %s (or omit --prefix) to match the existing store\n",
			p.name, existingPrefix, p.prefix, existingPrefix)
	default:
		fmt.Fprintf(p.stderr, "gc rig add: rig %q already has bead prefix %q (requested %q); "+ //nolint:errcheck // best-effort stderr
			"use --prefix %s to match, or remove %s/.beads to reinitialize\n",
			p.name, existingPrefix, p.prefix, existingPrefix, p.rigPath)
	}
}

func validateRigAddBeadPrefix(fs fsys.FS, p rigAddPreparation) bool {
	existingPrefix, ok := readBeadsPrefix(fs, p.rigPath)
	if !ok || existingPrefix == p.prefix {
		return true
	}
	reportRigAddPrefixMismatch(p, existingPrefix)
	return false
}

func guardFreshRigAddStore(fs fsys.FS, p rigAddPreparation) bool {
	if p.reAdd || p.adopt {
		return true
	}
	beadsPath := filepath.Join(p.rigPath, ".beads")
	fi, err := fs.Stat(beadsPath)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(p.stderr, "gc rig add: checking %s: %v\n", beadsPath, err) //nolint:errcheck // best-effort stderr
		return false
	}
	if err == nil && fi.IsDir() {
		fmt.Fprintf(p.stderr, "gc rig add: %s/.beads already exists; "+ //nolint:errcheck // best-effort stderr
			"use --adopt to register the existing store, or remove %s/.beads to reinitialize\n",
			p.rigPath, p.rigPath)
		return false
	}
	return true
}

func prepareRigAdd(fs fsys.FS, req rigAddRequest) (p rigAddPreparation, ok bool) {
	if req, ok = normalizeRigAddRequest(req); !ok {
		return p, false
	}
	if !ensureRigAddDirectory(fs, req) || !validateRigAddAdoption(fs, req) {
		return p, false
	}
	p, ok = loadRigAddPreparation(fs, req)
	if !ok {
		return p, false
	}
	defer func() {
		if !ok {
			p.cleanup()
		}
	}()
	if !findRigAddExisting(&p) {
		return p, false
	}
	resolveRigAddPrefix(&p)
	if !validateRigAddBeadPrefix(fs, p) || !guardFreshRigAddStore(fs, p) {
		return p, false
	}
	return p, true
}

func runRigAdd(fs fsys.FS, req rigAddRequest) int {
	prep, ok := prepareRigAdd(fs, req)
	if !ok {
		return 1
	}
	defer prep.cleanup()
	deferred, ok := initializeRigAddInfrastructure(prep)
	if !ok {
		return 1
	}
	nextCfg, ok := buildRigAddNextConfig(prep)
	if !ok {
		return 1
	}
	return finishRigAdd(fs, rigAddCommitContext{
		rigAddRequest:         prep.rigAddRequest,
		cfg:                   prep.cfg,
		nextCfg:               nextCfg,
		tomlPath:              prep.tomlPath,
		name:                  prep.name,
		deferred:              deferred,
		reAdd:                 prep.reAdd,
		reAddNeedsConfigWrite: prep.reAddNeedsConfigWrite,
	})
}

type rigAddCommitContext struct {
	rigAddRequest
	cfg                   *config.City
	nextCfg               *config.City
	tomlPath              string
	name                  string
	deferred              bool
	reAdd                 bool
	reAddNeedsConfigWrite bool
}

func finishRigAdd(fs fsys.FS, c rigAddCommitContext) int {
	snapshots, ok := commitRigAddConfig(fs, c)
	if !ok {
		return 1
	}
	c.cfg = c.nextCfg
	if !writeRigAddRoutes(fs, c, snapshots) {
		return 1
	}
	installRigAddArtifacts(fs, c)
	resolveRigAddFormulas(c)
	finishRigAddRuntime(fs, c)
	return 0
}

func commitRigAddConfig(fs fsys.FS, c rigAddCommitContext) ([]fileSnapshot, bool) {
	snapshots, err := snapshotRigAddTopologyFiles(fs, c.cityPath, c.nextCfg)
	if err != nil {
		fmt.Fprintf(c.stderr, "gc rig add: snapshot canonical files: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, false
	}
	if !c.reAdd || c.reAddNeedsConfigWrite {
		if err := normalizeCanonicalBdScopeFiles(c.cityPath, c.nextCfg); err != nil {
			writeRigAddRollbackError(fs, c.stderr, snapshots, "canonicalizing rig topology", err)
			return nil, false
		}

		if err := writeCityConfigForEditFS(fs, c.tomlPath, c.nextCfg); err != nil {
			writeRigAddRollbackError(fs, c.stderr, snapshots, "writing config", err)
			return nil, false
		}
	}
	return snapshots, true
}

func writeRigAddRoutes(fs fsys.FS, c rigAddCommitContext, snapshots []fileSnapshot) bool {
	allRigs := collectRigRoutes(c.cityPath, c.cfg)
	if err := writeAllRigRoutes(allRigs); err != nil {
		writeRigAddRollbackError(fs, c.stderr, snapshots, "writing routes", err)
		return false
	}
	fmt.Fprintln(c.stdout, "  Generated routes.jsonl for cross-rig routing") //nolint:errcheck // best-effort stdout
	return true
}

func installRigAddArtifacts(fs fsys.FS, c rigAddCommitContext) {
	if c.adopt {
		if err := installBeadHooks(c.rigPath); err != nil {
			fmt.Fprintf(c.stderr, "gc rig add: installing bead hooks: %v\n", err) //nolint:errcheck // best-effort stderr
		}
	}
	if err := ensureGitignoreEntries(fs, c.rigPath, rigGitignoreEntries); err != nil {
		fmt.Fprintf(c.stderr, "gc rig add: writing .gitignore: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	if ih := c.cfg.Workspace.InstallAgentHooks; len(ih) > 0 {
		resolver := func(name string) string { return config.BuiltinFamily(name, c.cfg.Providers) }
		if err := hooks.InstallWithResolver(fs, c.cityPath, c.rigPath, ih, resolver); err != nil {
			fmt.Fprintf(c.stderr, "gc rig add: installing agent hooks: %v\n", err) //nolint:errcheck // best-effort stderr
		}
	}
}

func resolveRigAddFormulas(c rigAddCommitContext) {
	reloadedCfg, prov, _ := config.LoadWithIncludes(fsys.OSFS{}, c.tomlPath)
	emitLoadCityConfigWarnings(c.stderr, prov)
	if reloadedCfg == nil {
		return
	}
	layers, ok := reloadedCfg.FormulaLayers.Rigs[c.name]
	if !ok || len(layers) == 0 {
		layers = reloadedCfg.FormulaLayers.City
	}
	if len(layers) == 0 {
		return
	}
	if err := ResolveFormulas(c.rigPath, layers); err != nil {
		fmt.Fprintf(c.stderr, "gc rig add: resolving formulas: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

func finishRigAddRuntime(fs fsys.FS, c rigAddCommitContext) {
	if err := writeBeadsEnvGTRoot(fs, c.rigPath, c.cityPath); err != nil {
		fmt.Fprintf(c.stderr, "gc rig add: warning: writing .beads/.env: %v\n", err) //nolint:errcheck // best-effort stderr
	}

	if err := rigReloadControllerConfig(c.cityPath); err == nil && c.deferred && cityUsesBdStoreContract(c.cityPath) {
		if waitErr := rigWaitForStoreAccessible(c.cityPath, c.rigPath, rigDeferredStoreInitWait); waitErr != nil {
			fmt.Fprintf(c.stderr, "gc rig add: warning: controller init still pending for rig %q: %v\n", c.name, waitErr) //nolint:errcheck // best-effort stderr
		}
	}

	switch {
	case c.reAdd:
		fmt.Fprintln(c.stdout, "Rig re-initialized.") //nolint:errcheck // best-effort stdout
	case c.startSuspended:
		fmt.Fprintln(c.stdout, "Rig added (suspended — use 'gc rig resume' to activate).") //nolint:errcheck // best-effort stdout
	default:
		fmt.Fprintln(c.stdout, "Rig added.") //nolint:errcheck // best-effort stdout
	}
}

func formatBoundImports(imports []config.BoundImport) string {
	parts := make([]string, 0, len(imports))
	for _, bound := range imports {
		part := bound.Binding
		if source := strings.TrimSpace(bound.Import.Source); source != "" {
			part += "=" + source
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func snapshotRigAddTopologyFiles(fs fsys.FS, cityPath string, cfg *config.City) ([]fileSnapshot, error) {
	snapshots := make([]fileSnapshot, 0, len(cfg.Rigs)*3+5)
	cityToml, err := snapshotOptionalFile(fs, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, cityToml)
	siteToml, err := snapshotOptionalFile(fs, config.SiteBindingPath(cityPath))
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, siteToml)
	citySnapshots, err := snapshotRigCanonicalFiles(fs, cityPath)
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, citySnapshots...)
	cityPort, err := snapshotOptionalFile(fs, filepath.Join(cityPath, ".beads", "dolt-server.port"))
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, cityPort)
	rigSnapshots, err := snapshotRigAddRigFiles(fs, cityPath, cfg.Rigs)
	if err != nil {
		return nil, err
	}
	return append(snapshots, rigSnapshots...), nil
}

func snapshotRigAddRigFiles(fs fsys.FS, cityPath string, rigs []config.Rig) ([]fileSnapshot, error) {
	snapshots := make([]fileSnapshot, 0, len(rigs)*3)
	seen := map[string]struct{}{}
	for _, rig := range rigs {
		rigPath := rig.Path
		if !filepath.IsAbs(rigPath) {
			rigPath = filepath.Join(cityPath, rigPath)
		}
		rigPath = filepath.Clean(rigPath)
		if _, ok := seen[rigPath]; ok {
			continue
		}
		seen[rigPath] = struct{}{}
		rigSnapshots, err := snapshotRigCanonicalFiles(fs, rigPath)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, rigSnapshots...)
		rigPort, err := snapshotOptionalFile(fs, filepath.Join(rigPath, ".beads", "dolt-server.port"))
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, rigPort)
	}
	return snapshots, nil
}

func writeRigAddRollbackError(fs fsys.FS, stderr io.Writer, snapshots []fileSnapshot, action string, cause error) {
	if restoreErr := restoreSnapshots(fs, snapshots); restoreErr != nil {
		fmt.Fprintf(stderr, "gc rig add: %s: %v (rollback failed: %v)\n", action, cause, restoreErr) //nolint:errcheck // best-effort stderr
		return
	}
	fmt.Fprintf(stderr, "gc rig add: %s: %v\n", action, cause) //nolint:errcheck // best-effort stderr
}

var writeAllRigRoutes = writeAllRoutes

func waitForRigStoreAccessible(cityPath, rigPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		store, err := openStoreAtForCity(rigPath, cityPath)
		if err == nil {
			pingErr := store.Ping()
			if pingErr == nil {
				return nil
			}
			lastErr = pingErr
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = fmt.Errorf("timed out waiting for rig store to become accessible")
			}
			return lastErr
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func prepareRigAdoptProviderState(cityPath, rigPath string) error {
	if rawBeadsProvider(cityPath) != "file" {
		return nil
	}
	if !fileStoreUsesScopedRoots(cityPath) {
		return nil
	}
	return ensurePersistedScopeLocalFileStore(rigPath)
}

// findEnclosingRig returns the rig whose path is a prefix of dir. It does
// prefix matching so that subdirectories of a rig are recognized.
func findEnclosingRig(dir string, rigs []config.Rig) (name, rigPath string, found bool) {
	cleanDir := normalizePathForCompare(dir)
	bestName, bestPath := "", ""
	for _, r := range rigs {
		if strings.TrimSpace(r.Path) == "" {
			continue
		}
		cleanRig := normalizePathForCompare(r.Path)
		if pathWithinScope(cleanDir, cleanRig) {
			if len(cleanRig) > len(bestPath) {
				bestName = r.Name
				bestPath = cleanRig
				found = true
			}
		}
	}
	if found {
		return bestName, bestPath, true
	}
	return "", "", false
}

// cmdRigList lists all registered rigs in the current city.
func cmdRigList(args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	_ = args // no arguments used yet
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig list: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return doRigList(fsys.OSFS{}, cityPath, jsonOutput, stdout, stderr)
}

// RigListJSON is the JSON output format for "gc rig list --json".
type RigListJSON struct {
	CityPath string        `json:"city_path"`
	CityName string        `json:"city_name"`
	Rigs     []RigListItem `json:"rigs"`
}

// RigListItem is one rig entry in the JSON output.
type RigListItem struct {
	Name string `json:"name"`
	// Path is the absolute filesystem path to the rig directory, resolved from
	// city.toml by resolveRigPaths. Always absolute in output, regardless of
	// the relative form stored in city.toml.
	Path      string `json:"path"`
	Prefix    string `json:"prefix"`
	HQ        bool   `json:"hq"`
	Suspended bool   `json:"suspended"`
	Beads     string `json:"beads"`
}

// doRigList is the pure logic for "gc rig list". It reads rigs from city.toml
// and prints each with its prefix and beads status. Accepts an injected FS for
// testability.
//
// Rig paths are resolved to absolute form via resolveRigPaths before output;
// both JSON and text output reflect the on-disk absolute path regardless of
// how the rig path is declared in city.toml. The cityPath parameter must be
// absolute.
func doRigList(fs fsys.FS, cityPath string, jsonOutput bool, stdout, stderr io.Writer) int {
	cfg, err := loadCityConfigFS(fs, filepath.Join(cityPath, "city.toml"), stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc rig list: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	resolveRigPaths(cityPath, cfg.Rigs)

	hqPrefix := config.EffectiveHQPrefix(cfg)
	cityName := cfg.EffectiveCityName()

	if jsonOutput {
		result := RigListJSON{
			CityPath: cityPath,
			CityName: cityName,
		}
		result.Rigs = append(result.Rigs, RigListItem{
			Name:   cityName,
			Path:   cityPath,
			Prefix: hqPrefix,
			HQ:     true,
			Beads:  rigBeadsStatus(fs, cityPath),
		})
		for i := range cfg.Rigs {
			result.Rigs = append(result.Rigs, RigListItem{
				Name:      cfg.Rigs[i].Name,
				Path:      cfg.Rigs[i].Path,
				Prefix:    cfg.Rigs[i].EffectivePrefix(),
				Suspended: cfg.Rigs[i].Suspended,
				Beads:     rigBeadsStatus(fs, cfg.Rigs[i].Path),
			})
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			fmt.Fprintf(stderr, "gc rig list: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		return 0
	}

	w := func(s string) { fmt.Fprintln(stdout, s) } //nolint:errcheck // best-effort stdout
	w("")
	w(fmt.Sprintf("Rigs in %s:", cityPath))

	// HQ rig (the city itself).
	hqBeads := rigBeadsStatus(fs, cityPath)
	displayName := loadedCityName(cfg, cityPath)
	w("")
	w(fmt.Sprintf("  %s (HQ):", displayName))
	w(fmt.Sprintf("    Prefix: %s", hqPrefix))
	w(fmt.Sprintf("    Beads:  %s", hqBeads))

	// Configured rigs.
	for i := range cfg.Rigs {
		prefix := cfg.Rigs[i].EffectivePrefix()
		beads := rigBeadsStatus(fs, cfg.Rigs[i].Path)
		header := cfg.Rigs[i].Name
		if cfg.Rigs[i].Suspended {
			header += " (suspended)"
		}
		w("")
		w(fmt.Sprintf("  %s:", header))
		w(fmt.Sprintf("    Path:   %s", cfg.Rigs[i].Path))
		w(fmt.Sprintf("    Prefix: %s", prefix))
		w(fmt.Sprintf("    Beads:  %s", beads))
	}
	return 0
}

// rigBeadsStatus returns a human-readable beads status for a directory.
func rigBeadsStatus(fs fsys.FS, dir string) string {
	metaPath := filepath.Join(dir, ".beads", "metadata.json")
	if _, err := fs.Stat(metaPath); err == nil {
		return "initialized"
	}
	return "not initialized"
}

func newRigSuspendCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "suspend [name]",
		Short: "Suspend a rig (reconciler will skip its agents)",
		Long: `Suspend a rig by setting suspended=true in city.toml.

All agents scoped to the suspended rig are effectively suspended —
the reconciler skips them and gc hook returns empty. The rig's beads
database remains accessible. Use "gc rig resume" to restore.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigSuspend(args, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

// cmdRigSuspend is the CLI entry point for suspending a rig.
func cmdRigSuspend(args []string, stdout, stderr io.Writer) int {
	ctx, err := resolveContext()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig suspend: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	rigName := ctx.RigName
	if len(args) > 0 {
		rigName = args[0]
	}
	if rigName == "" {
		fmt.Fprintln(stderr, "gc rig suspend: missing rig name") //nolint:errcheck // best-effort stderr
		return 1
	}
	cityPath := ctx.CityPath
	if c := apiClient(cityPath); c != nil {
		err := c.SuspendRig(rigName)
		if err == nil {
			fmt.Fprintf(stdout, "Suspended rig '%s'\n", rigName) //nolint:errcheck // best-effort stdout
			return 0
		}
		if !api.ShouldFallback(err) {
			fmt.Fprintf(stderr, "gc rig suspend: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		// Connection error — fall through to direct mutation.
	}
	return doRigSuspend(fsys.OSFS{}, cityPath, rigName, stdout, stderr)
}

// doRigSuspend sets suspended=true on the named rig in city.toml.
// Accepts an injected FS for testability.
func doRigSuspend(fs fsys.FS, cityPath, rigName string, stdout, stderr io.Writer) int {
	tomlPath := filepath.Join(cityPath, "city.toml")
	cfg, err := loadCityConfigForEditFS(fs, tomlPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc rig suspend: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	found := false
	for i := range cfg.Rigs {
		if cfg.Rigs[i].Name == rigName {
			cfg.Rigs[i].Suspended = true
			found = true
			break
		}
	}
	if !found {
		fmt.Fprintln(stderr, rigNotFoundMsg("gc rig suspend", rigName, cfg)) //nolint:errcheck // best-effort stderr
		return 1
	}

	if err := writeCityConfigForEditFS(fs, tomlPath, cfg); err != nil {
		fmt.Fprintf(stderr, "gc rig suspend: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	fmt.Fprintf(stdout, "Suspended rig '%s'\n", rigName) //nolint:errcheck // best-effort stdout
	return 0
}

func newRigResumeCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "resume [name]",
		Short: "Resume a suspended rig",
		Long: `Resume a suspended rig by clearing suspended in city.toml.

The reconciler will start the rig's agents on its next tick.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigResume(args, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

// cmdRigResume is the CLI entry point for resuming a suspended rig.
func cmdRigResume(args []string, stdout, stderr io.Writer) int {
	ctx, err := resolveContext()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig resume: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	rigName := ctx.RigName
	if len(args) > 0 {
		rigName = args[0]
	}
	if rigName == "" {
		fmt.Fprintln(stderr, "gc rig resume: missing rig name") //nolint:errcheck // best-effort stderr
		return 1
	}
	cityPath := ctx.CityPath
	if c := apiClient(cityPath); c != nil {
		err := c.ResumeRig(rigName)
		if err == nil {
			fmt.Fprintf(stdout, "Resumed rig '%s'\n", rigName) //nolint:errcheck // best-effort stdout
			return 0
		}
		if !api.ShouldFallback(err) {
			fmt.Fprintf(stderr, "gc rig resume: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		// Connection error — fall through to direct mutation.
	}
	return doRigResume(fsys.OSFS{}, cityPath, rigName, stdout, stderr)
}

// doRigResume clears suspended on the named rig in city.toml.
// Accepts an injected FS for testability.
func doRigResume(fs fsys.FS, cityPath, rigName string, stdout, stderr io.Writer) int {
	tomlPath := filepath.Join(cityPath, "city.toml")
	cfg, err := loadCityConfigForEditFS(fs, tomlPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc rig resume: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	found := false
	for i := range cfg.Rigs {
		if cfg.Rigs[i].Name == rigName {
			cfg.Rigs[i].Suspended = false
			found = true
			break
		}
	}
	if !found {
		fmt.Fprintln(stderr, rigNotFoundMsg("gc rig resume", rigName, cfg)) //nolint:errcheck // best-effort stderr
		return 1
	}

	if err := writeCityConfigForEditFS(fs, tomlPath, cfg); err != nil {
		fmt.Fprintf(stderr, "gc rig resume: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	fmt.Fprintf(stdout, "Resumed rig '%s'\n", rigName) //nolint:errcheck // best-effort stdout
	return 0
}

func newRigRemoveCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a rig from the city",
		Long: `Remove a rig from the current city's configuration.

Removes the rig entry from city.toml and removes its machine-local path
binding from .gc/site.toml.`,
		Example: `  gc rig remove myrig`,
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigRemove(args[0], stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

// cmdRigRemove removes a rig from the current city and its local site binding.
func cmdRigRemove(rigName string, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig remove: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	tomlPath := filepath.Join(cityPath, "city.toml")
	cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, tomlPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc rig remove: loading config: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// Find and remove the rig from config.
	found := false
	filtered := cfg.Rigs[:0]
	for _, r := range cfg.Rigs {
		if r.Name == rigName {
			found = true
			continue
		}
		filtered = append(filtered, r)
	}
	if !found {
		fmt.Fprintln(stderr, rigNotFoundMsg("gc rig remove", rigName, cfg)) //nolint:errcheck // best-effort stderr
		return 1
	}
	cfg.Rigs = filtered

	// Write updated config.
	if err := writeCityConfigForEditFS(fsys.OSFS{}, tomlPath, cfg); err != nil {
		fmt.Fprintf(stderr, "gc rig remove: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// Regenerate routes.
	resolveRigPaths(cityPath, cfg.Rigs)
	allRigs := collectRigRoutes(cityPath, cfg)
	if err := writeAllRoutes(allRigs); err != nil {
		fmt.Fprintf(stderr, "gc rig remove: warning: writing routes: %v\n", err) //nolint:errcheck // best-effort stderr
	}

	_ = reloadControllerConfig(cityPath)
	fmt.Fprintf(stdout, "Removed rig '%s'\n", rigName) //nolint:errcheck // best-effort stdout
	return 0
}

// writeBeadsEnvGTRoot writes or updates GT_ROOT in <rigPath>/.beads/.env.
// Preserves existing entries, only replaces the GT_ROOT line.
func writeBeadsEnvGTRoot(fs fsys.FS, rigPath, cityPath string) error {
	envPath := filepath.Join(rigPath, ".beads", ".env")

	// Read existing .env content (may not exist).
	existing, err := fs.ReadFile(envPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading %s: %w", envPath, err)
	}

	content := replaceBeadsEnvGTRoot(existing, cityPath)
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	if err := ensureBeadsDir(fs, filepath.Join(rigPath, ".beads")); err != nil {
		return fmt.Errorf("creating .beads dir: %w", err)
	}
	return fs.WriteFile(envPath, []byte(content), 0o644)
}

func replaceBeadsEnvGTRoot(existing []byte, cityPath string) string {
	lines := make([]string, 0)
	found := false
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.HasPrefix(line, "GT_ROOT=") {
			lines = append(lines, fmt.Sprintf("GT_ROOT=%s", cityPath))
			found = true
			continue
		}
		lines = append(lines, line)
	}
	if !found {
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		lines = append(lines, fmt.Sprintf("GT_ROOT=%s", cityPath))
	}
	return strings.Join(lines, "\n")
}

// readBeadsPrefix reads the issue_prefix from an existing .beads/config.yaml
// in the given rig directory. Returns the prefix and true if found, or empty
// string and false if the file doesn't exist or has no prefix. Checks both
// the underscore form (issue_prefix) and dash form (issue-prefix) since the
// lifecycle code writes both.
func readBeadsPrefix(fs fsys.FS, rigPath string) (string, bool) {
	prefix, ok, err := contract.ReadIssuePrefix(fs, filepath.Join(rigPath, ".beads", "config.yaml"))
	if err != nil || !ok {
		return "", false
	}
	return strings.ToLower(prefix), true
}
