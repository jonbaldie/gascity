package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
)

// Provenance tracks where each configuration element originated during
// composition. Built into the merge API from the start — retrofitting
// provenance later is expensive.
type Provenance struct {
	// Root is the path to the root city.toml.
	Root string
	// Sources lists all source files in load order (root first).
	Sources []string
	// Imports maps import binding names to the source that added them.
	// Implicit imports use the sentinel value "(implicit)".
	Imports map[string]string
	// Agents maps agent QualifiedName → source file path.
	Agents map[string]string
	// Rigs maps rig name → source file path.
	Rigs map[string]string
	// Workspace maps workspace field name → source file path.
	Workspace map[string]string
	// Warnings collects non-fatal collision warnings from composition.
	Warnings []string
}

// LoadOptions controls optional config-loading behavior.
type LoadOptions struct {
	// SuppressDeprecatedOrderWarnings suppresses only legacy order-path
	// migration warnings produced while discovering pack orders.
	SuppressDeprecatedOrderWarnings bool
}

// composeLoadState carries the mutable state shared by the composition
// stages. Keeping the stages on one small context makes the load order clear
// without making the public loader responsible for every merge detail.
type composeLoadState struct {
	fs   fsys.FS
	path string
	root *City
	meta toml.MetaData
	prov *Provenance

	cityRoot                string
	opts                    LoadOptions
	cityAgentsForProvenance []Agent
	cityImportCount         int
	packExists              bool
	rootPackIncludes        []string
	rootPackGlobals         []ResolvedPackGlobal
	rootPackRequires        []PackRequirement
	packIncludes            []string
}

// LoadWithIncludes loads a city.toml and merges all included fragments.
// Includes are NOT recursive — fragments cannot include other fragments.
// Extra includes (from CLI -f flags) are appended after the root's
// include list and processed identically.
// Returns the fully-merged config, provenance tracking, and any error.
func LoadWithIncludes(fs fsys.FS, path string, extraIncludes ...string) (*City, *Provenance, error) {
	return LoadWithIncludesOptions(fs, path, LoadOptions{}, extraIncludes...)
}

// LoadWithIncludesOptions loads a city.toml with the supplied load options.
func LoadWithIncludesOptions(fs fsys.FS, path string, opts LoadOptions, extraIncludes ...string) (*City, *Provenance, error) {
	state, err := newComposeLoadState(fs, path, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := mergeCityPack(state); err != nil {
		return nil, nil, err
	}

	// V2 guidance: when pack.toml exists, city.toml imports should move
	// to pack.toml (imports are definition, city.toml is deployment).
	// Warn but don't error — city.toml imports still work for compatibility.
	if state.packExists && state.cityImportCount > 0 {
		state.prov.Warnings = append(state.prov.Warnings,
			fmt.Sprintf("city.toml declares %d [imports] — consider moving them to pack.toml (imports are definition, city.toml is deployment)", state.cityImportCount))
	}

	// Track root's resources.
	trackRootResources(state)

	// Extract includes for processing. CLI -f files are appended after.
	// Preserve the original Include value so Marshal() round-trips it.
	// Pack includes (pack.toml paths) are separated and handled later
	// via Workspace.Includes → ExpandCityPacks.
	includes := partitionIncludes(state, extraIncludes)

	if err := mergeFragments(state, includes); err != nil {
		return nil, nil, err
	}

	// Inject system pack includes into Workspace.Includes. These are
	// appended AFTER user includes so user packs override system pack
	// fallbacks via the normal dedup/fallback resolution.
	// Skip packs already reachable from user includes or top-level imports
	// (avoids duplicate agent errors when a user pack transitively includes
	// a system pack).
	addPackIncludes(state)
	adjustPatchPaths(&state.root.Patches, state.cityRoot, state.cityRoot)
	adjustRigOverridePaths(state.root.Rigs, state.cityRoot, state.cityRoot)
	resolveNamedPacks(state.root, state.cityRoot)
	if err := addImplicitImports(state); err != nil {
		return nil, nil, err
	}

	// Expand and finalize the composed configuration in the documented order.
	cityTopoFormulas, cityReqs, _, rigFormulaDirs, err := expandComposedPacks(state)
	if err != nil {
		return nil, nil, err
	}
	if err := finalizeComposition(state, cityTopoFormulas, cityReqs, rigFormulaDirs); err != nil {
		return nil, nil, err
	}
	return state.root, state.prov, nil
}

func newComposeLoadState(fs fsys.FS, path string, opts LoadOptions) (*composeLoadState, error) {
	data, err := fs.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("loading config %q: %w", path, err)
	}
	root, meta, warnings, err := parseWithMeta(data, path)
	if err != nil {
		return nil, fmt.Errorf("loading config %q: %w", path, err)
	}
	prov := newProvenance(path)
	prov.Warnings = append(prov.Warnings, warnings...)
	return &composeLoadState{
		fs:                      fs,
		path:                    path,
		root:                    root,
		meta:                    meta,
		prov:                    prov,
		cityRoot:                filepath.Dir(path),
		opts:                    opts,
		cityAgentsForProvenance: root.Agents,
		cityImportCount:         len(root.Imports),
	}, nil
}

func trackRootResources(s *composeLoadState) {
	trackAgents(s.prov, s.cityAgentsForProvenance, s.path)
	trackRigs(s.prov, s.root.Rigs, s.path)
	trackWorkspace(s.prov, s.meta, s.path)
}

func partitionIncludes(s *composeLoadState, extraIncludes []string) []string {
	original := s.root.Include
	includes := append([]string(nil), original...)
	for _, include := range extraIncludes {
		info, err := s.fs.Stat(include)
		if err == nil && info.IsDir() {
			s.packIncludes = append(s.packIncludes, include)
			continue
		}
		includes = append(includes, include)
	}
	s.root.Include = original
	return includes
}

// mergeCityPack reads the optional pack.toml that lives beside city.toml and
// merges its definition-layer resources into the deployment config.
func mergeCityPack(s *composeLoadState) error {
	packPath := filepath.Join(s.cityRoot, packFile)
	packData, err := s.fs.ReadFile(packPath)
	if err != nil {
		return nil
	}
	s.packExists = true
	pc, md, warnings, err := parsePackConfigWithMetadata(packData, packPath)
	if err != nil {
		return fmt.Errorf("parsing city pack.toml: %w", err)
	}
	if fatal := fatalUndecodedWarnings(md, packPath); len(fatal) > 0 {
		return fmt.Errorf("parsing city pack.toml: %s", strings.Join(fatal, "; "))
	}
	s.prov.Warnings = append(s.prov.Warnings, warnings...)
	if err := validatePackMeta(&pc.Pack); err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}

	cityAgents := append([]Agent(nil), s.root.Agents...)
	s.cityAgentsForProvenance = cityAgents
	s.rootPackIncludes = append([]string(nil), pc.Pack.Includes...)
	s.rootPackRequires = append([]PackRequirement(nil), pc.Pack.Requires...)
	packAgents := cityPackAgents(pc.Agents, cityAgents)
	if err := mergeCityPackBase(s, pc, md, packPath); err != nil {
		return err
	}
	if err := discoverCityPackResources(s, pc, packPath, packAgents, cityAgents); err != nil {
		return err
	}
	return nil
}

func mergeFragments(s *composeLoadState, includes []string) error {
	for _, include := range includes {
		fragPath, err := resolveIncludedFragmentPath(include, s.cityRoot)
		if err != nil {
			return fmt.Errorf("resolving include %q: %w", include, err)
		}
		data, err := s.fs.ReadFile(fragPath)
		if err != nil {
			return fmt.Errorf("loading fragment %q: %w", include, err)
		}
		fragment, meta, warnings, err := parseWithMeta(data, fragPath)
		if err != nil {
			return fmt.Errorf("fragment %q: %w", include, err)
		}
		s.prov.Warnings = append(s.prov.Warnings, warnings...)
		if len(fragment.Include) > 0 {
			return fmt.Errorf("fragment %q: includes are not allowed in fragments (no recursive includes)", include)
		}
		fragDir := filepath.Dir(fragPath)
		adjustAgentPaths(fragment.Agents, fragDir, s.cityRoot)
		adjustPatchPaths(&fragment.Patches, fragDir, s.cityRoot)
		adjustRigOverridePaths(fragment.Rigs, fragDir, s.cityRoot)
		mergeFragment(s.root, fragment, meta, fragPath, s.prov)
		s.prov.Sources = append(s.prov.Sources, fragPath)
	}
	return nil
}

func resolveIncludedFragmentPath(include, cityRoot string) (string, error) {
	if isRemoteInclude(include) || isGitHubTreeURL(include) {
		return resolvePackRef(include, cityRoot, cityRoot)
	}
	return resolveConfigPath(include, cityRoot, cityRoot), nil
}

func addPackIncludes(s *composeLoadState) {
	s.root.Workspace.Includes = append(s.rootPackIncludes, s.root.Workspace.Includes...)
	existing := resolvedPackNames(s.root.Workspace.Includes, s.root.Imports, s.fs, s.cityRoot)
	for _, include := range s.packIncludes {
		name := readPackNameFromDir(include)
		if name != "" && existing[name] {
			continue
		}
		s.root.Workspace.Includes = append(s.root.Workspace.Includes, include)
	}
}

func addImplicitImports(s *composeLoadState) error {
	imports, source, err := ReadImplicitImports()
	if err != nil {
		return err
	}
	if len(imports) == 0 {
		return nil
	}
	names := bootstrapImportNames(imports)
	if collisions := collidesWithImplicitImports(s.root.Imports, names); len(collisions) > 0 {
		return fmt.Errorf("gc: city pack declares [imports.%s] which shadows the bootstrap implicit import(s) with the same name; rename one side", strings.Join(collisions, ", "))
	}
	added := addBootstrapImports(s, imports, names)
	if added && source != "" {
		s.prov.Sources = append(s.prov.Sources, source)
	}
	return nil
}

func addBootstrapImports(s *composeLoadState, imports map[string]ImplicitImport, names []string) bool {
	if s.root.Imports == nil {
		s.root.Imports = make(map[string]Import)
	}
	if s.root.ImplicitImportBindings == nil {
		s.root.ImplicitImportBindings = make(map[string]bool)
	}
	if s.root.BootstrapImportBindings == nil {
		s.root.BootstrapImportBindings = make(map[string]bool)
	}
	bootstrapSet := make(map[string]bool, len(names))
	for _, name := range names {
		bootstrapSet[name] = true
	}
	added := false
	for name, implicit := range imports {
		if !bootstrapSet[name] {
			continue
		}
		if _, exists := s.root.Imports[name]; exists {
			continue
		}
		s.root.Imports[name] = resolveImplicitImport(implicit)
		s.prov.Imports[name] = "(implicit)"
		s.root.ImplicitImportBindings[name] = true
		s.root.BootstrapImportBindings[name] = true
		added = true
	}
	return added
}

func expandComposedPacks(s *composeLoadState) ([]string, []PackRequirement, []string, map[string][]string, error) {
	cityFormulas, requirements, shadows, err := expandCityPacks(s.root, s.fs, s.cityRoot, s.opts)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	requirements = append(requirements, s.rootPackRequires...)
	s.prov.Warnings = append(s.prov.Warnings, shadows...)
	if len(s.root.LoadWarnings) > 0 {
		s.prov.Warnings = appendUnique(s.prov.Warnings, s.root.LoadWarnings...)
	}
	trackCityPackAgents(s)
	rigFormulaDirs := make(map[string][]string)
	if !HasPackRigs(s.root.Rigs) {
		return cityFormulas, requirements, shadows, rigFormulaDirs, nil
	}
	if err := expandPacks(s.root, s.fs, s.cityRoot, rigFormulaDirs, s.opts); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("expanding packs: %w", err)
	}
	if len(s.root.LoadWarnings) > 0 {
		s.prov.Warnings = appendUnique(s.prov.Warnings, s.root.LoadWarnings...)
	}
	trackRigPackAgents(s)
	return cityFormulas, requirements, shadows, rigFormulaDirs, nil
}

func trackCityPackAgents(s *composeLoadState) {
	for _, ref := range s.root.Workspace.Includes {
		topoDir, _ := resolvePackRef(ref, s.cityRoot, s.cityRoot)
		topoPath := filepath.Join(topoDir, packFile)
		for i := range s.root.Agents {
			agent := &s.root.Agents[i]
			if agent.Dir == "" {
				if _, tracked := s.prov.Agents[agent.QualifiedName()]; !tracked {
					s.prov.Agents[agent.QualifiedName()] = topoPath
				}
			}
		}
	}
}

func trackRigPackAgents(s *composeLoadState) {
	for _, rig := range s.root.Rigs {
		for _, ref := range rig.Includes {
			topoDir, _ := resolvePackRef(ref, s.cityRoot, s.cityRoot)
			topoPath := filepath.Join(topoDir, packFile)
			for i := range s.root.Agents {
				agent := &s.root.Agents[i]
				if agent.Dir == rig.Name {
					s.prov.Agents[agent.QualifiedName()] = topoPath
				}
			}
		}
	}
}

func finalizeComposition(s *composeLoadState, cityFormulas []string, requirements []PackRequirement, rigFormulaDirs map[string][]string) error {
	if !s.root.Patches.IsEmpty() {
		if err := ApplyPatches(s.root, s.root.Patches); err != nil {
			return fmt.Errorf("applying patches: %w", err)
		}
		s.root.Patches = Patches{}
	}
	s.root.PackGlobals = append(s.root.PackGlobals, s.rootPackGlobals...)
	applyPackGlobals(s.root)
	if err := validateCityRequirements(requirements, s.root.Agents); err != nil {
		return err
	}
	localFormulas := citylayout.ResolveFormulasDir(s.cityRoot, s.root.FormulasDir())
	s.root.FormulaLayers = ComputeFormulaLayers(cityFormulas, localFormulas, rigFormulaDirs, s.root.Rigs, s.cityRoot)
	InjectImplicitAgents(s.root)
	resetInheritedDefaultFormulas(s.root)
	ApplyAgentDefaults(s.root)
	NormalizeSessionSleepFields(s.root)
	if err := applyBindingsAndValidation(s); err != nil {
		return err
	}
	populateAgentLocalAssetDirs(s.fs, s.root, s.cityRoot)
	loadNamepools(s.fs, s.root, s.cityRoot)
	if s.root.Daemon.GraphWorkflows && !s.root.Daemon.FormulaV2 {
		s.root.Daemon.FormulaV2 = true
	}
	if warning := WarnDeprecatedAttachmentFields(s.root); warning != "" {
		s.prov.Warnings = append(s.prov.Warnings, warning)
	}
	return nil
}

func resetInheritedDefaultFormulas(root *City) {
	if root.AgentDefaults.DefaultSlingFormula == "" {
		return
	}
	for i := range root.Agents {
		if root.Agents[i].BindingName == "" {
			root.Agents[i].InheritedDefaultSlingFormula = nil
		}
	}
}

func applyBindingsAndValidation(s *composeLoadState) error {
	warnings, err := ApplySiteBindings(s.fs, s.cityRoot, s.root)
	if err != nil {
		return err
	}
	s.prov.Warnings = append(s.prov.Warnings, warnings...)
	if err := ValidateNamedSessions(s.root); err != nil {
		return err
	}
	s.prov.Warnings = append(s.prov.Warnings, ValidateDurations(s.root, s.path)...)
	s.prov.Warnings = append(s.prov.Warnings, ValidateSemantics(s.root, s.path)...)
	s.prov.Warnings = append(s.prov.Warnings, DetectLegacyProviderInheritance(s.root, s.path)...)
	if err := BuildResolvedProviderCache(s.root); err != nil {
		return fmt.Errorf("%s: provider cache build failed: %w", s.path, err)
	}
	return nil
}

func cityPackAgents(packAgents, cityAgents []Agent) []Agent {
	cityNames := make(map[string]bool, len(cityAgents))
	for _, agent := range cityAgents {
		cityNames[agent.Name] = true
	}
	filtered := make([]Agent, 0, len(packAgents))
	for _, agent := range packAgents {
		if !cityNames[agent.Name] {
			filtered = append(filtered, agent)
		}
	}
	return filtered
}

func mergeCityPackBase(s *composeLoadState, pc packConfig, md toml.MetaData, packPath string) error {
	mergePackImports(s.root, pc.Imports)
	defaultRigIncludes, err := defaultRigIncludesFromPackDefaults(pc.Defaults, md)
	if err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}
	if len(defaultRigIncludes) > 0 {
		s.root.Workspace.DefaultRigIncludes = append(defaultRigIncludes, s.root.Workspace.DefaultRigIncludes...)
	}
	mergeCityPackProviders(s.root, pc.Providers)
	s.root.NamedSessions = append(pc.NamedSessions, s.root.NamedSessions...)
	if err := mergePackServices(s.root, pc.Services, s.cityRoot); err != nil {
		return err
	}
	s.root.Patches.Agents = append(pc.Patches.Agents, s.root.Patches.Agents...)
	s.root.Patches.Rigs = append(pc.Patches.Rigs, s.root.Patches.Rigs...)
	s.root.Patches.Providers = append(pc.Patches.Providers, s.root.Patches.Providers...)
	if s.root.Formulas.Dir == "" {
		s.root.Formulas = pc.Formulas
	}
	mergedDefaults := pc.AgentDefaults
	mergeAgentDefaults(&mergedDefaults, s.root.AgentDefaults, packPath, nil)
	s.root.AgentDefaults = mergedDefaults
	if len(pc.Global.SessionLive) > 0 {
		s.rootPackGlobals = append(s.rootPackGlobals, ResolvedPackGlobal{
			SessionLive: resolveConfigDirInCommands(pc.Global.SessionLive, s.cityRoot),
			PackName:    pc.Pack.Name,
		})
	}
	trackAgents(s.prov, pc.Agents, packPath)
	s.prov.Sources = append(s.prov.Sources, packPath)
	return nil
}

func mergePackImports(root *City, imports map[string]Import) {
	if len(imports) == 0 {
		return
	}
	if root.Imports == nil {
		root.Imports = make(map[string]Import)
	}
	for name, imp := range imports {
		if _, exists := root.Imports[name]; !exists {
			root.Imports[name] = imp
		}
	}
}

func mergeCityPackProviders(root *City, providers map[string]ProviderSpec) {
	if len(providers) == 0 {
		return
	}
	if root.Providers == nil {
		root.Providers = make(map[string]ProviderSpec)
	}
	for name, provider := range providers {
		if _, exists := root.Providers[name]; !exists {
			root.Providers[name] = provider
		}
	}
}

func mergePackServices(root *City, services []Service, cityRoot string) error {
	if len(services) == 0 {
		return nil
	}
	packServices := append([]Service(nil), services...)
	for i := range packServices {
		if packServices[i].PublishMode == "direct" {
			return fmt.Errorf("city pack.toml: service %q: packs may not set publish_mode=direct", packServices[i].Name)
		}
		packServices[i].SourceDir = cityRoot
	}
	root.Services = append(packServices, root.Services...)
	return nil
}

func discoverCityPackResources(s *composeLoadState, pc packConfig, packPath string, packAgents, cityAgents []Agent) error {
	packCommands, err := DiscoverPackCommands(s.fs, s.cityRoot, pc.Pack.Name)
	if err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}
	packCommands = append(packCommands, legacyPackCommands(pc.Commands, s.cityRoot, pc.Pack.Name)...)
	if len(packCommands) > 0 {
		s.root.PackCommands = appendDiscoveredCommands(s.root.PackCommands, stampDefaultBinding(packCommands, pc.Pack.Name)...)
	}
	if err := discoverCityPackDoctors(s, pc); err != nil {
		return err
	}
	discoverCityPackAttachments(s)
	skipNames := agentNameSet(packAgents)
	for _, agent := range cityAgents {
		skipNames[agent.Name] = true
	}
	discovered, err := DiscoverPackAgents(s.fs, s.cityRoot, pc.Pack.Name, skipNames)
	if err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}
	trackAgents(s.prov, discovered, packPath)
	s.root.Agents = append([]Agent(nil), packAgents...)
	s.root.Agents = append(s.root.Agents, discovered...)
	s.root.Agents = append(s.root.Agents, cityAgents...)
	return nil
}

func discoverCityPackDoctors(s *composeLoadState, pc packConfig) error {
	doctors, err := DiscoverPackDoctors(s.fs, s.cityRoot, pc.Pack.Name)
	if err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}
	legacy, err := legacyPackDoctors(s.fs, pc.Doctor, s.cityRoot, pc.Pack.Name)
	if err != nil {
		return fmt.Errorf("city pack.toml: %w", err)
	}
	doctors = append(doctors, legacy...)
	if len(doctors) > 0 {
		s.root.PackDoctors = appendDiscoveredDoctors(s.root.PackDoctors, doctors...)
	}
	return nil
}

func discoverCityPackAttachments(s *composeLoadState) {
	if s.root.PackSkillsDir != "" && s.root.PackMCPDir != "" {
		return
	}
	skillsDir, mcpDir := DiscoverPackAttachmentRoots(s.fs, s.cityRoot)
	if s.root.PackSkillsDir == "" {
		s.root.PackSkillsDir = skillsDir
	}
	if s.root.PackMCPDir == "" {
		s.root.PackMCPDir = mcpDir
	}
}

// adjustPatchPaths resolves patch session_setup_script values to absolute
// paths rooted at the declaring config directory. Patches do not retain
// independent source provenance after merge, so runtime cannot otherwise
// distinguish whether a relative override came from the target agent's source
// or from the patch file itself.
func adjustPatchPaths(patches *Patches, declDir, cityRoot string) {
	for i := range patches.Agents {
		p := &patches.Agents[i]
		if p.SessionSetupScript == nil || *p.SessionSetupScript == "" {
			continue
		}
		v := resolveConfigPath(*p.SessionSetupScript, declDir, cityRoot)
		p.SessionSetupScript = &v
	}
}

// adjustRigOverridePaths resolves rig override session_setup_script values to
// absolute paths rooted at the declaring config directory. Once overrides are
// applied to pack-stamped agents, runtime only sees the target agent's
// SourceDir, so relative override paths must be normalized during composition.
func adjustRigOverridePaths(rigs []Rig, declDir, cityRoot string) {
	for i := range rigs {
		adjustAgentOverridePaths(rigs[i].Overrides, declDir, cityRoot)
		adjustAgentOverridePaths(rigs[i].RigPatches, declDir, cityRoot)
	}
}

func adjustAgentOverridePaths(overrides []AgentOverride, declDir, cityRoot string) {
	for i := range overrides {
		ov := &overrides[i]
		if ov.SessionSetupScript == nil || *ov.SessionSetupScript == "" {
			continue
		}
		v := resolveConfigPath(*ov.SessionSetupScript, declDir, cityRoot)
		ov.SessionSetupScript = &v
	}
}

// populateAgentLocalAssetDirs fills Agent.SkillsDir and Agent.MCPDir for
// every agent whose convention path exists on disk but wasn't already
// set by DiscoverPackAgents (e.g., because the agent was explicitly
// declared in pack.toml or city.toml and therefore skipped by the
// convention-discovery pass). Agents whose field is already set keep
// it — so a pack that already carried SkillsDir via discovery isn't
// overwritten.
func populateAgentLocalAssetDirs(fs fsys.FS, root *City, cityRoot string) {
	if root == nil {
		return
	}
	for i := range root.Agents {
		a := &root.Agents[i]
		base := a.SourceDir
		if base == "" {
			base = cityRoot
		}
		applyAgentConventionDefaults(fs, base, a)
	}
}

// collidesWithImplicitImports reports which bootstrap implicit-import
// names are shadowed by an explicit [imports.<name>] entry on the loaded
// city. Returns colliding names in sorted order; an empty slice means
// no collision.
//
// This mirrors internal/bootstrap.CollidesWithBootstrapPack but stays in
// the config package to avoid an import cycle (bootstrap already imports
// config). The two callers agree on the predicate: any user-declared
// binding name equal to an implicit-import binding name is a collision.
//
// Only bootstrap-managed implicit import names should be passed in
// here — user-added implicit imports retain the pre-v0.15.1 "explicit
// wins over implicit" contract and are not subject to the hard stop.
// Callers must pre-filter the name set via bootstrapImportNames.
func collidesWithImplicitImports(userImports map[string]Import, implicitNames []string) []string {
	if len(userImports) == 0 || len(implicitNames) == 0 {
		return nil
	}
	var collisions []string
	seen := make(map[string]struct{}, len(implicitNames))
	for _, name := range implicitNames {
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if _, exists := userImports[name]; exists {
			collisions = append(collisions, name)
		}
	}
	sort.Strings(collisions)
	return collisions
}

// bootstrapManagedImportNames lists the implicit-import binding names
// that are managed by the gc binary's bootstrap pack mechanism (see
// internal/bootstrap/bootstrap.go:BootstrapPacks). This list must stay
// in sync with that slice — a Go unit test
// (TestBootstrapManagedNames_MatchesBootstrapPacks in
// internal/bootstrap) asserts the two agree by calling
// BootstrapManagedImportNames() and comparing to BootstrapPackNames().
//
// Only these names participate in the v0.15.1 hard-stop collision gate.
// User-added implicit imports (e.g. custom entries that a user wrote
// into ~/.gc/implicit-import.toml by hand) retain the pre-v0.15.1
// "explicit wins over implicit" contract and are shadowed silently.
var bootstrapManagedImportNames = []string{"registry", "core"}

// BootstrapManagedImportNames returns a copy of the bootstrap-managed
// implicit-import binding names recognized by the composer's collision
// gate. Exported so the bootstrap package's sync test can assert the
// two lists agree.
func BootstrapManagedImportNames() []string {
	out := make([]string, len(bootstrapManagedImportNames))
	copy(out, bootstrapManagedImportNames)
	return out
}

func resolveImplicitImport(imp ImplicitImport) Import {
	out := Import{Source: strings.TrimSpace(imp.Source)}
	if version := strings.TrimSpace(imp.Version); version != "" {
		out.Version = version
	} else if commit := strings.TrimSpace(imp.Commit); commit != "" {
		out.Version = "sha:" + commit
	}
	return out
}

// bootstrapImportNames filters the caller-supplied implicit-import map
// down to the subset of names that are bootstrap-managed. Used by the
// compose-time collision gate so we only hard-stop on names the gc
// binary owns.
func bootstrapImportNames(implicit map[string]ImplicitImport) []string {
	if len(implicit) == 0 {
		return nil
	}
	managed := make(map[string]struct{}, len(bootstrapManagedImportNames))
	for _, name := range bootstrapManagedImportNames {
		managed[name] = struct{}{}
	}
	var names []string
	for name := range implicit {
		if _, ok := managed[name]; ok {
			names = append(names, name)
		}
	}
	return names
}

// validateCityRequirements checks that all city-scoped pack requirements
// are satisfied by the expanded agent list.
func validateCityRequirements(reqs []PackRequirement, agents []Agent) error {
	for _, req := range reqs {
		if req.Scope != "city" {
			continue
		}
		found := false
		for _, a := range agents {
			if a.Name == req.Agent {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("pack requires city agent %q — include a pack that provides it", req.Agent)
		}
	}
	return nil
}

// mergeFragment merges a fragment into the base config in-place.
// Arrays concatenate, providers deep-merge, workspace per-field merges.
func mergeFragment(base, fragment *City, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	// Agents and named sessions: concatenate.
	trackAgents(prov, fragment.Agents, fragPath)
	base.Agents = append(base.Agents, fragment.Agents...)
	base.NamedSessions = append(base.NamedSessions, fragment.NamedSessions...)

	// Rigs: concatenate.
	trackRigs(prov, fragment.Rigs, fragPath)
	base.Rigs = append(base.Rigs, fragment.Rigs...)

	// Services: concatenate.
	base.Services = append(base.Services, fragment.Services...)

	// Providers: deep-merge per-field.
	mergeProviders(base, fragment, fragMeta, fragPath, prov)

	// Workspace: per-field merge.
	mergeWorkspace(base, fragment, fragMeta, fragPath, prov)

	// Packs: additive merge.
	mergePacks(base, fragment, fragPath, prov)

	// Patches: accumulate from fragments (applied after all merges).
	base.Patches.Agents = append(base.Patches.Agents, fragment.Patches.Agents...)
	base.Patches.Rigs = append(base.Patches.Rigs, fragment.Patches.Rigs...)
	base.Patches.Providers = append(base.Patches.Providers, fragment.Patches.Providers...)

	mergeFragmentCoreSections(base, fragment, fragMeta)
	mergeFragmentRuntimeSections(base, fragment, fragMeta)
	mergeSessionSleep(base, fragment, fragMeta, fragPath, prov)
	mergeFragmentPolicySections(base, fragment, fragMeta, fragPath, prov)
}

func mergeFragmentCoreSections(base, fragment *City, meta toml.MetaData) {
	if meta.IsDefined("beads") {
		base.Beads = fragment.Beads
	}
	if meta.IsDefined("dolt") {
		base.Dolt = fragment.Dolt
	}
	if meta.IsDefined("formulas") {
		base.Formulas = fragment.Formulas
	}
	if meta.IsDefined("daemon") {
		base.Daemon = fragment.Daemon
	}
	if meta.IsDefined("session") {
		base.Session = fragment.Session
	}
}

func mergeFragmentRuntimeSections(base, fragment *City, meta toml.MetaData) {
	if meta.IsDefined("mail") {
		base.Mail = fragment.Mail
	}
	if meta.IsDefined("events") {
		base.Events = fragment.Events
	}
	if meta.IsDefined("orders") {
		base.Orders = fragment.Orders
	}
	if meta.IsDefined("api") {
		base.API = fragment.API
	}
}

func mergeFragmentPolicySections(base, fragment *City, meta toml.MetaData, fragPath string, prov *Provenance) {
	if meta.IsDefined("convergence") {
		base.Convergence = fragment.Convergence
	}
	if meta.IsDefined("agent_defaults") || meta.IsDefined("agents") {
		mergeAgentDefaults(&base.AgentDefaults, fragment.AgentDefaults, fragPath, prov)
	}
}

type sessionSleepField struct {
	key string
	get func() string
	set func()
}

func sessionSleepMergeFields(base, fragment *City) []sessionSleepField {
	return []sessionSleepField{
		{
			key: "interactive_resume",
			get: func() string { return base.SessionSleep.InteractiveResume },
			set: func() { base.SessionSleep.InteractiveResume = fragment.SessionSleep.InteractiveResume },
		},
		{
			key: "interactive_fresh",
			get: func() string { return base.SessionSleep.InteractiveFresh },
			set: func() { base.SessionSleep.InteractiveFresh = fragment.SessionSleep.InteractiveFresh },
		},
		{
			key: "noninteractive",
			get: func() string { return base.SessionSleep.NonInteractive },
			set: func() { base.SessionSleep.NonInteractive = fragment.SessionSleep.NonInteractive },
		},
	}
}

func mergeSessionSleep(base, fragment *City, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	for _, field := range sessionSleepMergeFields(base, fragment) {
		if !fragMeta.IsDefined("session_sleep", field.key) {
			continue
		}
		if field.get() != "" {
			prov.Warnings = append(prov.Warnings,
				fmt.Sprintf("session_sleep.%s redefined by %q", field.key, fragPath))
		}
		field.set()
	}
}

// mergePacks additively merges fragment packs into base.
// New pack names are added. Duplicate names generate a warning.
func mergePacks(base, fragment *City, fragPath string, prov *Provenance) {
	if len(fragment.Packs) == 0 {
		return
	}
	if base.Packs == nil {
		base.Packs = make(map[string]PackSource)
	}
	for name, src := range fragment.Packs {
		if _, exists := base.Packs[name]; exists {
			prov.Warnings = append(prov.Warnings,
				fmt.Sprintf("pack %q redefined by %q", name, fragPath))
		}
		base.Packs[name] = src
	}
}

// mergeProviders deep-merges fragment providers into base providers.
// New providers are added. Existing providers are merged per-field with
// collision warnings.
func mergeProviders(base, fragment *City, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	if len(fragment.Providers) == 0 {
		return
	}
	if base.Providers == nil {
		base.Providers = make(map[string]ProviderSpec)
	}
	for name, fragSpec := range fragment.Providers {
		baseSpec, exists := base.Providers[name]
		if !exists {
			base.Providers[name] = fragSpec
			continue
		}
		base.Providers[name] = deepMergeProvider(
			baseSpec, fragSpec, name, fragMeta, fragPath, prov)
	}
}

// deepMergeProvider merges fragment provider fields into base field by field.
// Only explicitly-defined fields in the fragment override the base.
// Warns when both define the same field (accidental collision).
func deepMergeProvider(base, frag ProviderSpec, name string, fragMeta toml.MetaData, fragPath string, prov *Provenance) ProviderSpec {
	result := base
	mergeProviderScalars(&result, base, frag, name, fragMeta, fragPath, prov)
	mergeProviderOverrideSlices(&result, base, frag, name, fragMeta, fragPath, prov)
	mergeProviderEnv(&result, base, frag, name, fragMeta, fragPath, prov)
	return result
}

type providerScalarField struct {
	key     string
	hasBase func() bool
	apply   func()
}

func mergeProviderScalars(result *ProviderSpec, base, frag ProviderSpec, name string, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	scalars := []providerScalarField{
		{
			"display_name",
			func() bool { return base.DisplayName != "" },
			func() { result.DisplayName = frag.DisplayName },
		},
		{
			"command",
			func() bool { return base.Command != "" },
			func() { result.Command = frag.Command },
		},
		{
			"prompt_mode",
			func() bool { return base.PromptMode != "" },
			func() { result.PromptMode = frag.PromptMode },
		},
		{
			"prompt_flag",
			func() bool { return base.PromptFlag != "" },
			func() { result.PromptFlag = frag.PromptFlag },
		},
		{
			"ready_delay_ms",
			func() bool { return base.ReadyDelayMs != 0 },
			func() { result.ReadyDelayMs = frag.ReadyDelayMs },
		},
		{
			"ready_prompt_prefix",
			func() bool { return base.ReadyPromptPrefix != "" },
			func() { result.ReadyPromptPrefix = frag.ReadyPromptPrefix },
		},
		{
			"emits_permission_warning",
			func() bool { return base.EmitsPermissionWarning != nil },
			func() { result.EmitsPermissionWarning = frag.EmitsPermissionWarning },
		},
	}
	for _, sf := range scalars {
		if fragMeta.IsDefined("providers", name, sf.key) {
			if sf.hasBase() {
				prov.Warnings = append(prov.Warnings,
					fmt.Sprintf("provider %q.%s redefined by %q", name, sf.key, fragPath))
			}
			sf.apply()
		}
	}
}

func mergeProviderOverrideSlices(result *ProviderSpec, base, frag ProviderSpec, name string, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	if fragMeta.IsDefined("providers", name, "args") {
		if len(base.Args) > 0 {
			prov.Warnings = append(prov.Warnings,
				fmt.Sprintf("provider %q.args redefined by %q", name, fragPath))
		}
		result.Args = make([]string, len(frag.Args))
		copy(result.Args, frag.Args)
	}
	if fragMeta.IsDefined("providers", name, "process_names") {
		if len(base.ProcessNames) > 0 {
			prov.Warnings = append(prov.Warnings,
				fmt.Sprintf("provider %q.process_names redefined by %q", name, fragPath))
		}
		result.ProcessNames = make([]string, len(frag.ProcessNames))
		copy(result.ProcessNames, frag.ProcessNames)
	}
}

func mergeProviderEnv(result *ProviderSpec, base, frag ProviderSpec, name string, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	if fragMeta.IsDefined("providers", name, "env") {
		cloned := make(map[string]string, len(result.Env)+len(frag.Env))
		for k, v := range result.Env {
			cloned[k] = v
		}
		for k, v := range frag.Env {
			if _, exists := base.Env[k]; exists {
				prov.Warnings = append(prov.Warnings,
					fmt.Sprintf("provider %q.env.%s redefined by %q", name, k, fragPath))
			}
			cloned[k] = v
		}
		result.Env = cloned
	}
}

// mergeWorkspace per-field merges fragment workspace into base.
// Uses IsDefined() which works correctly for regular tables (not
// arrays-of-tables).
func mergeWorkspace(base, fragment *City, fragMeta toml.MetaData, fragPath string, prov *Provenance) {
	type wsField struct {
		key string
		get func() string
		set func()
	}
	fields := []wsField{
		{
			"name",
			func() string { return base.Workspace.Name },
			func() { base.Workspace.Name = fragment.Workspace.Name },
		},
		{
			"provider",
			func() string { return base.Workspace.Provider },
			func() { base.Workspace.Provider = fragment.Workspace.Provider },
		},
		{
			"start_command",
			func() string { return base.Workspace.StartCommand },
			func() { base.Workspace.StartCommand = fragment.Workspace.StartCommand },
		},
		{
			"session_template",
			func() string { return base.Workspace.SessionTemplate },
			func() { base.Workspace.SessionTemplate = fragment.Workspace.SessionTemplate },
		},
	}
	for _, f := range fields {
		if fragMeta.IsDefined("workspace", f.key) {
			if f.get() != "" {
				prov.Warnings = append(prov.Warnings,
					fmt.Sprintf("workspace.%s redefined by %q", f.key, fragPath))
			}
			f.set()
			prov.Workspace[f.key] = fragPath
		}
	}
	// install_agent_hooks is a []string — handle outside the wsField loop.
	if fragMeta.IsDefined("workspace", "install_agent_hooks") {
		if len(base.Workspace.InstallAgentHooks) > 0 {
			prov.Warnings = append(prov.Warnings,
				fmt.Sprintf("workspace.install_agent_hooks redefined by %q", fragPath))
		}
		base.Workspace.InstallAgentHooks = append([]string(nil), fragment.Workspace.InstallAgentHooks...)
		prov.Workspace["install_agent_hooks"] = fragPath
	}
	// includes is a []string — additive merge (append, not replace).
	if fragMeta.IsDefined("workspace", "includes") {
		base.Workspace.Includes = append(
			base.Workspace.Includes, fragment.Workspace.Includes...)
		prov.Workspace["includes"] = fragPath
	}
	// default_rig_includes is a []string — additive merge (append, not replace).
	if fragMeta.IsDefined("workspace", "default_rig_includes") {
		base.Workspace.DefaultRigIncludes = append(
			base.Workspace.DefaultRigIncludes, fragment.Workspace.DefaultRigIncludes...)
		prov.Workspace["default_rig_includes"] = fragPath
	}
	// global_fragments is a []string — additive merge (append, not replace).
	if fragMeta.IsDefined("workspace", "global_fragments") {
		base.Workspace.GlobalFragments = append(
			base.Workspace.GlobalFragments, fragment.Workspace.GlobalFragments...)
		prov.Workspace["global_fragments"] = fragPath
	}
}

// resolveConfigPath resolves a path for composition. Paths prefixed with
// "//" resolve relative to the city root (Bazel convention). Other relative
// paths resolve relative to declDir.
func resolveConfigPath(p, declDir, cityRoot string) string {
	if strings.HasPrefix(p, "//") {
		return filepath.Join(cityRoot, strings.TrimPrefix(p, "//"))
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(declDir, p)
}

// adjustAgentPaths converts relative prompt_template, overlay_dir, and
// namepool paths in fragment agents to be city-root-relative, based on the
// fragment's directory. session_setup_script is left as-authored so runtime
// resolution can interpret it relative to SourceDir. SourceDir is always set
// so session_setup templates and runtime path resolution know the declaring
// config directory.
func adjustAgentPaths(agents []Agent, fragDir, cityRoot string) {
	for i := range agents {
		agents[i].SourceDir = fragDir
		if agents[i].PromptTemplate != "" {
			agents[i].PromptTemplate = adjustFragmentPath(
				agents[i].PromptTemplate, fragDir, cityRoot)
		}
		if agents[i].OverlayDir != "" {
			agents[i].OverlayDir = adjustFragmentPath(
				agents[i].OverlayDir, fragDir, cityRoot)
		}
		if agents[i].Namepool != "" {
			agents[i].Namepool = adjustFragmentPath(
				agents[i].Namepool, fragDir, cityRoot)
		}
	}
}

// loadNamepools loads namepool files for all agents with a configured
// namepool path. Called after all path adjustment and composition is complete.
func loadNamepools(fs fsys.FS, cfg *City, cityRoot string) {
	for i := range cfg.Agents {
		if cfg.Agents[i].Namepool == "" {
			continue
		}
		path := cfg.Agents[i].Namepool
		if !filepath.IsAbs(path) {
			path = filepath.Join(cityRoot, path)
		}
		names, err := LoadNamepool(fs, path)
		if err != nil {
			continue // silent fallback to numeric names
		}
		cfg.Agents[i].NamepoolNames = names
	}
}

// adjustFragmentPath converts a fragment-relative path to city-root-relative.
// "//" paths resolve to city root. Absolute paths pass through unchanged.
func adjustFragmentPath(p, fragDir, cityRoot string) string {
	if p == "" {
		return p
	}
	if strings.HasPrefix(p, "//") {
		return strings.TrimPrefix(p, "//")
	}
	if filepath.IsAbs(p) {
		return p
	}
	// Fragment-relative → absolute → city-root-relative.
	abs := filepath.Join(fragDir, p)
	rel, err := filepath.Rel(cityRoot, abs)
	if err != nil {
		return abs
	}
	return rel
}

// parseWithMeta parses TOML data into a City, preserving metadata for
// field-level merge decisions. Also returns warnings for unknown keys.
func parseWithMeta(data []byte, source string) (*City, toml.MetaData, []string, error) {
	var cfg City
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, md, nil, fmt.Errorf("parsing config: %w", err)
	}
	normalizeAgentDefaultsAlias(&cfg, md)
	warnings := agentDefaultsCompatibilityWarnings(md, source)
	normalizeLegacyOrderOverrideAliases(&cfg)
	warnings = append(warnings, CheckUndecodedKeys(md, source)...)
	return &cfg, md, warnings, nil
}

// LoadRootPackDefaultRigImports loads the canonical [defaults.rig.imports]
// entries from the root pack without expanding the full config.
func LoadRootPackDefaultRigImports(fs fsys.FS, cityRoot string) ([]BoundImport, error) {
	packPath := filepath.Join(cityRoot, packFile)
	packData, err := fs.ReadFile(packPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("loading city pack.toml: %w", err)
	}
	var pc packConfig
	md, err := toml.Decode(string(packData), &pc)
	if err != nil {
		return nil, fmt.Errorf("parsing city pack.toml: %w", err)
	}
	if warnings := fatalUndecodedWarnings(md, packPath); len(warnings) > 0 {
		return nil, fmt.Errorf("parsing city pack.toml: %s", strings.Join(warnings, "; "))
	}
	return defaultRigImportsFromPackDefaults(pc.Defaults, md)
}

func defaultRigImportsFromPackDefaults(defaults packDefaults, md toml.MetaData) ([]BoundImport, error) {
	if len(defaults.Rig.Imports) == 0 {
		return nil, nil
	}

	names := orderedDefaultRigImportNames(defaults.Rig.Imports, md)
	imports := make([]BoundImport, 0, len(names))
	for _, name := range names {
		imp := defaults.Rig.Imports[name]
		if strings.TrimSpace(imp.Source) == "" {
			return nil, fmt.Errorf("defaults.rig.imports.%s.source is required", name)
		}
		imports = append(imports, BoundImport{Binding: name, Import: imp})
	}
	return imports, nil
}

func defaultRigIncludesFromPackDefaults(defaults packDefaults, md toml.MetaData) ([]string, error) {
	imports, err := defaultRigImportsFromPackDefaults(defaults, md)
	if err != nil {
		return nil, err
	}
	includes := make([]string, 0, len(imports))
	for _, bound := range imports {
		includes = append(includes, bound.Import.Source)
	}
	return includes, nil
}

func orderedDefaultRigImportNames(imports map[string]Import, md toml.MetaData) []string {
	if len(imports) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(imports))
	names := defaultRigImportNamesFromMetadata(imports, md, seen)
	return appendUnseenRigImportNames(names, imports, seen)
}

func defaultRigImportNamesFromMetadata(imports map[string]Import, md toml.MetaData, seen map[string]bool) []string {
	names := make([]string, 0, len(imports))
	for _, key := range md.Keys() {
		name, ok := defaultRigImportName(key)
		if !ok {
			continue
		}
		if _, ok := imports[name]; !ok {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func defaultRigImportName(key toml.Key) (string, bool) {
	if len(key) < 4 {
		return "", false
	}
	if key[0] != "defaults" || key[1] != "rig" || key[2] != "imports" {
		return "", false
	}
	return key[3], true
}

func appendUnseenRigImportNames(names []string, imports map[string]Import, seen map[string]bool) []string {
	if len(names) == len(imports) {
		return names
	}
	remaining := make([]string, 0, len(imports)-len(names))
	for name := range imports {
		if !seen[name] {
			remaining = append(remaining, name)
		}
	}
	sort.Strings(remaining)
	return append(names, remaining...)
}

func newProvenance(rootPath string) *Provenance {
	return &Provenance{
		Root:      rootPath,
		Sources:   []string{rootPath},
		Imports:   make(map[string]string),
		Agents:    make(map[string]string),
		Rigs:      make(map[string]string),
		Workspace: make(map[string]string),
	}
}

func trackAgents(prov *Provenance, agents []Agent, source string) {
	for _, a := range agents {
		prov.Agents[a.QualifiedName()] = source
	}
}

func trackRigs(prov *Provenance, rigs []Rig, source string) {
	for _, r := range rigs {
		prov.Rigs[r.Name] = source
	}
}

func trackWorkspace(prov *Provenance, meta toml.MetaData, source string) {
	for _, f := range []string{"name", "provider", "start_command", "session_template", "install_agent_hooks"} {
		if meta.IsDefined("workspace", f) {
			prov.Workspace[f] = source
		}
	}
}

// resolvedPackNames collects pack names that are reachable from a set of
// top-level include paths and imports. It walks both legacy [pack].includes
// and V2 [imports] transitively so builtin system-pack injection can be
// skipped when a user pack already brings the same pack into the city
// closure.
func resolvedPackNames(includes []string, imports map[string]Import, sysFS fsys.FS, cityRoot string) map[string]bool {
	state := resolvedPackNameState{
		sysFS:    sysFS,
		cityRoot: cityRoot,
		names:    make(map[string]bool, len(includes)+len(imports)),
		seenDirs: make(map[string]bool),
	}
	for _, inc := range includes {
		visitResolvedPackName(&state, inc, cityRoot)
	}
	for _, imp := range imports {
		visitResolvedPackName(&state, imp.Source, cityRoot)
	}
	return state.names
}

type resolvedPackNameState struct {
	sysFS    fsys.FS
	cityRoot string
	names    map[string]bool
	seenDirs map[string]bool
}

type resolvedPackMetadata struct {
	name     string
	includes []string
	imports  map[string]Import
}

func visitResolvedPackName(state *resolvedPackNameState, ref, declDir string) {
	dir, err := resolvePackRef(ref, declDir, state.cityRoot)
	if err != nil {
		return
	}
	absDir, absErr := filepath.Abs(dir)
	if absErr != nil {
		absDir = dir
	}
	if state.seenDirs[absDir] {
		return
	}
	state.seenDirs[absDir] = true
	metadata, ok := readResolvedPackMetadata(state.sysFS, dir)
	if !ok {
		return
	}
	state.names[metadata.name] = true
	for _, sub := range metadata.includes {
		visitResolvedPackName(state, sub, dir)
	}
	for _, imp := range metadata.imports {
		visitResolvedPackName(state, imp.Source, dir)
	}
}

func readResolvedPackMetadata(sysFS fsys.FS, dir string) (resolvedPackMetadata, bool) {
	data, err := sysFS.ReadFile(filepath.Join(dir, packFile))
	if err != nil {
		return resolvedPackMetadata{}, false
	}
	var pc struct {
		Pack struct {
			Name     string   `toml:"name"`
			Includes []string `toml:"includes"`
		} `toml:"pack"`
		Imports map[string]Import `toml:"imports"`
	}
	if _, decErr := toml.Decode(string(data), &pc); decErr != nil || pc.Pack.Name == "" {
		return resolvedPackMetadata{}, false
	}
	return resolvedPackMetadata{
		name:     pc.Pack.Name,
		includes: pc.Pack.Includes,
		imports:  pc.Imports,
	}, true
}

// readPackNameFromDir reads [pack].name from pack.toml in the given directory.
func readPackNameFromDir(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, packFile))
	if err != nil {
		return ""
	}
	var pc struct {
		Pack struct {
			Name string `toml:"name"`
		} `toml:"pack"`
	}
	if _, err := toml.Decode(string(data), &pc); err != nil {
		return ""
	}
	return pc.Pack.Name
}
