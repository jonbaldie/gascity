package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	iofs "io/fs"
	"log"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/orders"
)

// packFile is the expected filename inside a pack directory.
const packFile = "pack.toml"

// currentPackSchema is the supported pack schema version.
const currentPackSchema = 2

// packConfig is the TOML structure of a pack.toml file.
// It has a [pack] metadata header and agent definitions.
type packConfig struct {
	Pack PackMeta `toml:"pack"`
	packConfigAgents
	packConfigResources
}

type packConfigAgents struct {
	Imports        map[string]Import `toml:"imports,omitempty"`
	AgentDefaults  AgentDefaults     `toml:"agent_defaults,omitempty"`
	AgentsDefaults AgentDefaults     `toml:"agents,omitempty" jsonschema:"-"`
	Defaults       packDefaults      `toml:"defaults,omitempty"`
	Agents         []Agent           `toml:"agent"`
	NamedSessions  []NamedSession    `toml:"named_session,omitempty"`
}

type packConfigResources struct {
	Services  []Service               `toml:"service,omitempty"`
	Providers map[string]ProviderSpec `toml:"providers,omitempty"`
	Formulas  FormulasConfig          `toml:"formulas,omitempty"`
	Patches   Patches                 `toml:"patches,omitempty"`
	Doctor    []PackDoctorEntry       `toml:"doctor,omitempty"`
	Commands  []PackCommandEntry      `toml:"commands,omitempty"`
	Global    PackGlobal              `toml:"global,omitempty"`
}

type packDefaults struct {
	Rig packRigDefaults `toml:"rig,omitempty"`
}

type packRigDefaults struct {
	Imports map[string]Import `toml:"imports,omitempty"`
}

// ExpandPacks resolves pack references on all rigs. For each rig
// with pack fields set (V1 includes or V2 [rigs.imports.X]), it loads
// the pack directories, stamps agents with dir = rig.Name and
// BindingName from imports, resolves paths relative to the pack
// directory, and appends the agents to the city config.
//
// Overrides from the rig are applied to the stamped agents (after all
// packs for the rig are expanded). All expansion happens before
// validation — downstream sees a flat City struct.
//
// rigFormulaDirs is populated with per-rig pack formula directories
// (Layer 3). cityRoot is the city directory (parent of city.toml), used
// for path resolution.
func ExpandPacks(cfg *City, fs fsys.FS, cityRoot string, rigFormulaDirs map[string][]string) error {
	return expandPacks(cfg, fs, cityRoot, rigFormulaDirs, LoadOptions{})
}

func expandPacks(cfg *City, fs fsys.FS, cityRoot string, rigFormulaDirs map[string][]string, opts LoadOptions) error {
	var expanded []Agent
	for i := range cfg.Rigs {
		rig := &cfg.Rigs[i]
		if len(rig.Includes) == 0 && len(rig.Imports) == 0 {
			continue
		}
		state, err := expandRigPacks(cfg, fs, cityRoot, rigFormulaDirs, rig, opts)
		if err != nil {
			return err
		}
		expanded = append(expanded, state.agents...)
		cfg.NamedSessions = append(cfg.NamedSessions, state.namedSessions...)
	}
	cfg.Agents = append(cfg.Agents, expanded...)
	return nil
}

type rigPackExpansion struct {
	agents        []Agent
	namedSessions []NamedSession
	topoDirs      []string
	graphDirs     []string
	importDirs    []string
	globals       []ResolvedPackGlobal
}

type rigPackExpansionContext struct {
	cfg            *City
	fs             fsys.FS
	cityRoot       string
	rigFormulaDirs map[string][]string
	rig            *Rig
	cache          *packLoadCache
	opts           LoadOptions
	state          *rigPackExpansion
}

func expandRigPacks(cfg *City, fs fsys.FS, cityRoot string, rigFormulaDirs map[string][]string, rig *Rig, opts LoadOptions) (rigPackExpansion, error) {
	state := rigPackExpansion{}
	ctx := &rigPackExpansionContext{
		cfg:            cfg,
		fs:             fs,
		cityRoot:       cityRoot,
		rigFormulaDirs: rigFormulaDirs,
		rig:            rig,
		cache:          &packLoadCache{results: make(map[string]*packLoadResult)},
		opts:           opts,
		state:          &state,
	}
	if err := ctx.expandTopologyPacks(); err != nil {
		return rigPackExpansion{}, err
	}
	if err := ctx.expandImports(); err != nil {
		return rigPackExpansion{}, err
	}
	if err := ctx.finalize(); err != nil {
		return rigPackExpansion{}, err
	}
	return state, nil
}

func (ctx *rigPackExpansionContext) expandTopologyPacks() error {
	for _, ref := range ctx.rig.Includes {
		if err := ctx.expandTopologyPack(ref); err != nil {
			return err
		}
	}
	return nil
}

func (ctx *rigPackExpansionContext) expandTopologyPack(ref string) error {
	topoDir, err := resolvePackRef(ref, ctx.cityRoot, ctx.cityRoot)
	if err != nil {
		return fmt.Errorf("rig %q pack %q: %w", ctx.rig.Name, ref, err)
	}
	topoPath := filepath.Join(topoDir, packFile)
	if isRemoteRef(ref) {
		if _, sErr := ctx.fs.Stat(topoPath); sErr != nil {
			log.Printf("rig %q pack %q: not found, skipping: %v", ctx.rig.Name, ref, sErr)
			return nil
		}
	}
	agents, namedSessions, providers, services, topoDirs, reqs, globals, err := loadPackWithCacheOptions(
		ctx.fs, topoPath, topoDir, ctx.cityRoot, ctx.rig.Name, nil, ctx.cache, ctx.opts)
	if err != nil {
		return fmt.Errorf("rig %q pack %q: %w", ctx.rig.Name, ref, err)
	}
	ctx.cfg.LoadWarnings = appendUnique(ctx.cfg.LoadWarnings, cachedPackWarnings(ctx.cache, topoDir)...)
	if len(services) > 0 {
		return fmt.Errorf("rig %q pack %q: [[service]] is only allowed in city-scoped packs", ctx.rig.Name, ref)
	}
	ctx.state.globals = append(ctx.state.globals, globals...)
	if err := appendRigPackDiscovery(ctx.cfg, ctx.fs, ctx.cache, topoPath, topoDir, ctx.rig.Name, ref); err != nil {
		return err
	}
	if err := validateRigPackRequirements(ctx.rig.Name, "pack", "", agents, reqs); err != nil {
		return err
	}
	ctx.state.topoDirs = appendUnique(ctx.state.topoDirs, topoDirs...)
	ctx.state.graphDirs = appendUniqueLastWins(ctx.state.graphDirs, topoDirs...)
	agents = filterAgentsByScope(agents, false)
	namedSessions = filterNamedSessionsByScope(namedSessions, false)
	appendFormulaDirs(ctx.fs, topoDirs, ctx.rigFormulaDirs, ctx.rig.Name)
	ctx.state.agents = append(ctx.state.agents, agents...)
	ctx.state.namedSessions = append(ctx.state.namedSessions, namedSessions...)
	mergePackProviders(ctx.cfg, providers)
	return nil
}

func appendRigPackDiscovery(cfg *City, fs fsys.FS, cache *packLoadCache, topoPath, topoDir, rigName, ref string) error {
	packName := tcPackName(fs, topoPath)
	cfg.PackCommands = appendDiscoveredCommands(cfg.PackCommands, stampDefaultBinding(cachedPackCommands(cache, topoDir), packName)...)
	cfg.PackDoctors = appendDiscoveredDoctors(cfg.PackDoctors, cachedPackDoctors(cache, topoDir)...)
	skills := cachedPackSkills(cache, topoDir)
	if packName == "" && len(skills) > 0 {
		return fmt.Errorf("rig %q pack %q: discovered skills require [pack].name for binding", rigName, ref)
	}
	if cfg.RigPackSkills == nil {
		cfg.RigPackSkills = make(map[string][]DiscoveredSkillCatalog)
	}
	cfg.RigPackSkills[rigName] = appendDiscoveredSkills(cfg.RigPackSkills[rigName], stampSkillBinding(skills, packName)...)
	return nil
}

func (ctx *rigPackExpansionContext) expandImports() error {
	importNames := make([]string, 0, len(ctx.rig.Imports))
	for name := range ctx.rig.Imports {
		importNames = append(importNames, name)
	}
	sort.Strings(importNames)
	for _, bindingName := range importNames {
		if err := ctx.expandImport(bindingName, ctx.rig.Imports[bindingName]); err != nil {
			return err
		}
	}
	return nil
}

func (ctx *rigPackExpansionContext) expandImport(bindingName string, imp Import) error {
	impDir, err := resolvePackRef(imp.Source, ctx.cityRoot, ctx.cityRoot)
	if err != nil {
		return fmt.Errorf("rig %q import %q: %w", ctx.rig.Name, bindingName, err)
	}
	impPath := filepath.Join(impDir, packFile)
	resources, warnings, mcpTopoDirs, err := loadImportedPackResources(
		ctx.fs, impPath, impDir, ctx.cityRoot, ctx.rig.Name, nil, imp, ctx.cache, ctx.opts)
	if err != nil {
		return fmt.Errorf("rig %q import %q: %w", ctx.rig.Name, bindingName, err)
	}
	ctx.cfg.LoadWarnings = appendUnique(ctx.cfg.LoadWarnings, warnings...)
	if len(resources.services) > 0 {
		return fmt.Errorf("rig %q import %q: [[service]] is only allowed in city-scoped packs", ctx.rig.Name, bindingName)
	}
	ctx.state.globals = append(ctx.state.globals, resources.globals...)
	stampImportedPackResources(resources, bindingName, imp.Export, true)
	if ctx.cfg.RigPackSkills == nil {
		ctx.cfg.RigPackSkills = make(map[string][]DiscoveredSkillCatalog)
	}
	ctx.cfg.RigPackSkills[ctx.rig.Name] = appendDiscoveredSkills(ctx.cfg.RigPackSkills[ctx.rig.Name], resources.skills...)
	packName, err := readImportedPackName(ctx.fs, impPath, fmt.Sprintf("rig %q import %q", ctx.rig.Name, bindingName))
	if err != nil {
		return err
	}
	stampImportedPackProvenance(resources, packName, false, false)
	if err := validateRigPackRequirements(ctx.rig.Name, "import", bindingName, resources.agents, resources.requires); err != nil {
		return err
	}
	ctx.state.topoDirs = appendUnique(ctx.state.topoDirs, resources.topoDirs...)
	ctx.state.importDirs = prependUniqueBlock(ctx.state.importDirs, mcpTopoDirs...)
	ctx.cfg.RigImportMCPBindings = stampRigImportMCPBindings(ctx.cfg.RigImportMCPBindings, ctx.rig.Name, mcpTopoDirs, bindingName)
	resources.agents = filterAgentsByScope(resources.agents, false)
	resources.namedSessions = filterNamedSessionsByScope(resources.namedSessions, false)
	appendFormulaDirs(ctx.fs, resources.topoDirs, ctx.rigFormulaDirs, ctx.rig.Name)
	ctx.state.agents = append(ctx.state.agents, resources.agents...)
	ctx.state.namedSessions = append(ctx.state.namedSessions, resources.namedSessions...)
	ctx.cfg.PackDoctors = appendDiscoveredDoctors(ctx.cfg.PackDoctors, resources.doctors...)
	mergePackProviders(ctx.cfg, resources.providers)
	return nil
}

func loadImportedPackResources(fs fsys.FS, impPath, impDir, cityRoot, rigName string, seen map[string]bool, imp Import, cache *packLoadCache, opts LoadOptions) (*packLoadResult, []string, []string, error) {
	agents, namedSessions, providers, services, topoDirs, reqs, globals, err := loadPackWithCacheOptions(
		fs, impPath, impDir, cityRoot, rigName, seen, cache, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	resources := &packLoadResult{
		agents: agents, namedSessions: namedSessions, providers: providers, services: services,
		topoDirs: topoDirs, requires: reqs, globals: globals,
		commands: cachedPackCommands(cache, impDir), doctors: cachedPackDoctors(cache, impDir),
		skills: cachedPackSkills(cache, impDir),
	}
	warnings := cachedPackWarnings(cache, impDir)
	mcpTopoDirs := topoDirs
	if !imp.ImportIsTransitive() {
		warnings = cachedPackLocalWarnings(cache, impDir)
		filterImportedPackResources(resources, cache, impDir)
		mcpTopoDirs = filterPackDirsByRoot(resources.topoDirs, impDir)
	}
	return resources, warnings, mcpTopoDirs, nil
}

func filterImportedPackResources(resources *packLoadResult, cache *packLoadCache, impDir string) {
	absImpDir, _ := filepath.Abs(impDir)
	direct := make([]Agent, 0, len(resources.agents))
	for _, agent := range resources.agents {
		absSrc, _ := filepath.Abs(agent.SourceDir)
		if absSrc == absImpDir {
			direct = append(direct, agent)
		}
	}
	resources.agents = direct
	resources.namedSessions = filterNamedSessionsBySourceDir(resources.namedSessions, impDir)
	resources.services = filterServicesBySourceDir(resources.services, impDir)
	resources.commands = filterCommandsByPackDir(resources.commands, impDir)
	resources.doctors = filterDoctorsByPackDir(resources.doctors, impDir)
	resources.providers = cachedPackLocalProviders(cache, impDir)
	resources.topoDirs = cachedPackLocalTopoDirs(cache, impDir)
	resources.requires = cachedPackLocalRequires(cache, impDir)
	resources.globals = cachedPackLocalGlobals(cache, impDir)
	resources.skills = filterSkillsByPackDir(resources.skills, impDir)
}

func stampImportedPackResources(resources *packLoadResult, bindingName string, export, forceBinding bool) {
	stampImportedAgentBindings(resources.agents, bindingName, export, forceBinding)
	stampImportedSessionBindings(resources.namedSessions, bindingName, export, forceBinding)
	stampImportedCommandBindings(resources.commands, bindingName, export)
	stampImportedDoctorBindings(resources.doctors, bindingName, export)
	resources.agents = requalifyImportedDependencies(resources.agents)
	resources.skills = stampImportedSkillBinding(resources.skills, bindingName, export)
}

func stampImportedAgentBindings(agents []Agent, bindingName string, export, forceBinding bool) {
	for i := range agents {
		if agents[i].BindingName == "" || export || forceBinding {
			agents[i].BindingName = bindingName
		}
	}
}

func stampImportedSessionBindings(sessions []NamedSession, bindingName string, export, forceBinding bool) {
	for i := range sessions {
		if sessions[i].BindingName == "" || export || forceBinding {
			sessions[i].BindingName = bindingName
		}
	}
}

func stampImportedCommandBindings(commands []DiscoveredCommand, bindingName string, export bool) {
	for i := range commands {
		if commands[i].BindingName == "" || export {
			commands[i].BindingName = bindingName
		}
	}
}

func stampImportedDoctorBindings(doctors []DiscoveredDoctor, bindingName string, export bool) {
	for i := range doctors {
		if doctors[i].BindingName == "" || export {
			doctors[i].BindingName = bindingName
		}
	}
}

func requalifyImportedDependencies(agents []Agent) []Agent {
	for i := range agents {
		if agents[i].BindingName == "" || len(agents[i].DependsOn) == 0 {
			continue
		}
		for j, dep := range agents[i].DependsOn {
			_, depName := ParseQualifiedName(dep)
			if strings.Contains(depName, ".") {
				continue
			}
			if agents[i].Dir != "" {
				agents[i].DependsOn[j] = agents[i].Dir + "/" + agents[i].BindingName + "." + depName
			} else {
				agents[i].DependsOn[j] = agents[i].BindingName + "." + depName
			}
		}
	}
	return agents
}

func readImportedPackName(fs fsys.FS, path, context string) (string, error) {
	data, err := fs.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: reading %s: %w", context, path, err)
	}
	name, err := decodePackName(data)
	if err != nil {
		return "", fmt.Errorf("%s: parsing %s: %w", context, path, err)
	}
	return name, nil
}

func stampImportedPackProvenance(resources *packLoadResult, packName string, includeDoctors, includeSkills bool) {
	stampAgentProvenance(resources.agents, packName)
	stampCommandProvenance(resources.commands, packName)
	if includeDoctors {
		stampDoctorProvenance(resources.doctors, packName)
	}
	if includeSkills {
		stampSkillProvenance(resources.skills, packName)
	}
}

func stampAgentProvenance(agents []Agent, packName string) {
	for i := range agents {
		if agents[i].PackName == "" {
			agents[i].PackName = packName
		}
	}
}

func stampCommandProvenance(commands []DiscoveredCommand, packName string) {
	for i := range commands {
		if commands[i].PackName == "" {
			commands[i].PackName = packName
		}
	}
}

func stampDoctorProvenance(doctors []DiscoveredDoctor, packName string) {
	for i := range doctors {
		if doctors[i].PackName == "" {
			doctors[i].PackName = packName
		}
	}
}

func stampSkillProvenance(skills []DiscoveredSkillCatalog, packName string) {
	for i := range skills {
		if skills[i].PackName == "" {
			skills[i].PackName = packName
		}
	}
}

func validateRigPackRequirements(rigName, kind, bindingName string, agents []Agent, reqs []PackRequirement) error {
	for _, req := range reqs {
		if req.Scope != "rig" || packProvidesAgent(agents, req.Agent) {
			continue
		}
		if kind == "import" {
			return fmt.Errorf("rig %q: import %q requires rig agent %q — not found", rigName, bindingName, req.Agent)
		}
		return fmt.Errorf("rig %q: pack requires rig agent %q — include a pack that provides it", rigName, req.Agent)
	}
	return nil
}

func packProvidesAgent(agents []Agent, name string) bool {
	for _, agent := range agents {
		if agent.Name == name {
			return true
		}
	}
	return false
}

func appendFormulaDirs(fs fsys.FS, topoDirs []string, dst map[string][]string, key string) {
	if dst == nil {
		return
	}
	for _, topoDir := range topoDirs {
		formulaDir := filepath.Join(topoDir, "formulas")
		if _, err := fs.Stat(formulaDir); err == nil {
			dst[key] = append(dst[key], formulaDir)
		}
	}
}

func mergePackProviders(cfg *City, providers map[string]ProviderSpec) {
	if len(providers) == 0 {
		return
	}
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]ProviderSpec)
	}
	for name, spec := range providers {
		if _, exists := cfg.Providers[name]; !exists {
			cfg.Providers[name] = spec
		}
	}
}

func stampRigImportMCPBindings(dst map[string]map[string]string, rigName string, dirs []string, binding string) map[string]map[string]string {
	if dst == nil {
		dst = make(map[string]map[string]string)
	}
	dst[rigName] = stampMCPDirBindings(dst[rigName], dirs, binding)
	return dst
}

func (ctx *rigPackExpansionContext) finalize() error {
	ctx.storePackDirs()
	ctx.storeOverlayDirs()
	ctx.state.agents = resolveFallbackAgents(ctx.state.agents)
	if err := checkPackAgentCollisions(ctx.state.agents, ctx.rig.Name); err != nil {
		return err
	}
	if err := ctx.applyOverrides(); err != nil {
		return err
	}
	ctx.storeGlobals()
	return nil
}

func (ctx *rigPackExpansionContext) storePackDirs() {
	if len(ctx.state.topoDirs) > 0 {
		if ctx.cfg.RigPackDirs == nil {
			ctx.cfg.RigPackDirs = make(map[string][]string)
		}
		ctx.cfg.RigPackDirs[ctx.rig.Name] = ctx.state.topoDirs
	}
	if len(ctx.state.graphDirs) > 0 {
		if ctx.cfg.RigPackGraphOnlyDirs == nil {
			ctx.cfg.RigPackGraphOnlyDirs = make(map[string][]string)
		}
		ctx.cfg.RigPackGraphOnlyDirs[ctx.rig.Name] = ctx.state.graphDirs
	}
	if len(ctx.state.importDirs) > 0 {
		if ctx.cfg.RigImportPackDirs == nil {
			ctx.cfg.RigImportPackDirs = make(map[string][]string)
		}
		ctx.cfg.RigImportPackDirs[ctx.rig.Name] = ctx.state.importDirs
	}
}

func (ctx *rigPackExpansionContext) applyOverrides() error {
	allOverrides := append(ctx.rig.Overrides, ctx.rig.RigPatches...)
	if err := applyOverrides(ctx.state.agents, allOverrides, ctx.rig.Name); err != nil {
		return fmt.Errorf("rig %q: %w", ctx.rig.Name, err)
	}
	return nil
}

func (ctx *rigPackExpansionContext) storeGlobals() {
	if len(ctx.state.globals) > 0 {
		if ctx.cfg.RigPackGlobals == nil {
			ctx.cfg.RigPackGlobals = make(map[string][]ResolvedPackGlobal)
		}
		ctx.cfg.RigPackGlobals[ctx.rig.Name] = ctx.state.globals
	}
}

func (ctx *rigPackExpansionContext) storeOverlayDirs() {
	var overlays []string
	for _, dir := range ctx.state.topoDirs {
		overlayDir := filepath.Join(dir, "overlay")
		if info, err := ctx.fs.Stat(overlayDir); err == nil && info.IsDir() {
			overlays = appendUnique(overlays, overlayDir)
		}
	}
	if len(overlays) == 0 {
		return
	}
	if ctx.cfg.RigOverlayDirs == nil {
		ctx.cfg.RigOverlayDirs = make(map[string][]string)
	}
	ctx.cfg.RigOverlayDirs[ctx.rig.Name] = overlays
}

// ExpandCityPacks loads all city-level packs from workspace.includes (V1)
// and city-level [imports.X] (V2). City pack agents are stamped with
// dir="" (city-scoped) and prepended to the agent list. Returns
// (formulaDirs, packRequirements, shadowWarnings, error). cityRoot is
// the city directory.
func ExpandCityPacks(cfg *City, fs fsys.FS, cityRoot string) ([]string, []PackRequirement, []string, error) {
	return expandCityPacks(cfg, fs, cityRoot, LoadOptions{})
}

func expandCityPacks(cfg *City, fs fsys.FS, cityRoot string, opts LoadOptions) ([]string, []PackRequirement, []string, error) {
	if len(cfg.Workspace.Includes) == 0 && len(cfg.Imports) == 0 {
		return nil, nil, nil, nil
	}
	state := &cityPackExpansion{}
	ctx := &cityPackExpansionContext{
		cfg: cfg, fs: fs, cityRoot: cityRoot, opts: opts,
		cache: &packLoadCache{results: make(map[string]*packLoadResult)}, state: state,
	}
	if err := ctx.expandTopologyPacks(); err != nil {
		return nil, nil, nil, err
	}
	if err := ctx.expandImports(); err != nil {
		return nil, nil, nil, err
	}
	shadowWarnings, err := ctx.finalize()
	if err != nil {
		return nil, nil, nil, err
	}
	return state.formulaDirs, state.requires, shadowWarnings, nil
}

type cityPackExpansion struct {
	agents              []Agent
	namedSessions       []NamedSession
	formulaDirs         []string
	packDirs            []string
	graphOnlyDirs       []string
	explicitImportDirs  []string
	implicitImportDirs  []string
	bootstrapImportDirs []string
	requires            []PackRequirement
	globals             []ResolvedPackGlobal
	warnings            []string
}

type cityPackExpansionContext struct {
	cfg      *City
	fs       fsys.FS
	cityRoot string
	opts     LoadOptions
	cache    *packLoadCache
	state    *cityPackExpansion
}

func (ctx *cityPackExpansionContext) expandTopologyPacks() error {
	for _, ref := range ctx.cfg.Workspace.Includes {
		if err := ctx.expandTopologyPack(ref); err != nil {
			return err
		}
	}
	return nil
}

func (ctx *cityPackExpansionContext) expandTopologyPack(ref string) error {
	topoDir, err := resolvePackRef(ref, ctx.cityRoot, ctx.cityRoot)
	if err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			log.Printf("city pack %q: not found, skipping: %v", ref, err)
			return nil
		}
		return fmt.Errorf("city pack %q: %w", ref, err)
	}
	topoPath := filepath.Join(topoDir, packFile)
	if isRemoteRef(ref) {
		if _, sErr := ctx.fs.Stat(topoPath); sErr != nil {
			log.Printf("city pack %q: not found, skipping: %v", ref, sErr)
			return nil
		}
	}
	agents, namedSessions, providers, services, topoDirs, reqs, globals, err := loadPackWithCacheOptions(
		ctx.fs, topoPath, topoDir, ctx.cityRoot, "", nil, ctx.cache, ctx.opts)
	if err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			log.Printf("city pack %q: not found, skipping: %v", ref, err)
			return nil
		}
		return fmt.Errorf("city pack %q: %w", ref, err)
	}
	ctx.state.warnings = appendUnique(ctx.state.warnings, cachedPackWarnings(ctx.cache, topoDir)...)
	ctx.state.requires = append(ctx.state.requires, reqs...)
	ctx.state.globals = append(ctx.state.globals, globals...)
	ctx.cfg.Services = append(ctx.cfg.Services, services...)
	if err := appendCityPackDiscovery(ctx.cfg, ctx.fs, ctx.cache, topoPath, topoDir, ref); err != nil {
		return err
	}
	ctx.state.packDirs = appendUnique(ctx.state.packDirs, topoDirs...)
	ctx.state.graphOnlyDirs = appendUniqueLastWins(ctx.state.graphOnlyDirs, topoDirs...)
	agents = filterAgentsByScope(agents, true)
	namedSessions = filterNamedSessionsByScope(namedSessions, true)
	ctx.state.agents = append(ctx.state.agents, agents...)
	ctx.state.namedSessions = append(ctx.state.namedSessions, namedSessions...)
	ctx.state.formulaDirs = appendFormulaDirList(ctx.fs, ctx.state.formulaDirs, topoDirs)
	mergePackProviders(ctx.cfg, providers)
	return nil
}

func appendCityPackDiscovery(cfg *City, fs fsys.FS, cache *packLoadCache, topoPath, topoDir, ref string) error {
	packName := tcPackName(fs, topoPath)
	commands := cachedPackCommands(cache, topoDir)
	if packName == "" && len(commands) > 0 {
		return fmt.Errorf("city pack %q: discovered commands require [pack].name for CLI binding", ref)
	}
	cfg.PackCommands = appendDiscoveredCommands(cfg.PackCommands, stampDefaultBinding(commands, packName)...)
	cfg.PackDoctors = appendDiscoveredDoctors(cfg.PackDoctors, cachedPackDoctors(cache, topoDir)...)
	skills := cachedPackSkills(cache, topoDir)
	if packName == "" && len(skills) > 0 {
		return fmt.Errorf("city pack %q: discovered skills require [pack].name for shared binding", ref)
	}
	cfg.PackSkills = appendDiscoveredSkills(cfg.PackSkills, stampSkillBinding(skills, packName)...)
	return nil
}

func appendFormulaDirList(fs fsys.FS, dst, topoDirs []string) []string {
	for _, topoDir := range topoDirs {
		formulaDir := filepath.Join(topoDir, "formulas")
		if _, err := fs.Stat(formulaDir); err == nil {
			dst = append(dst, formulaDir)
		}
	}
	return dst
}

func (ctx *cityPackExpansionContext) expandImports() error {
	importNames := make([]string, 0, len(ctx.cfg.Imports))
	for name := range ctx.cfg.Imports {
		importNames = append(importNames, name)
	}
	sort.Strings(importNames)
	for _, bindingName := range importNames {
		if ctx.cfg.ImplicitImportBindings != nil && ctx.cfg.ImplicitImportBindings[bindingName] {
			continue
		}
		if err := ctx.expandImport(bindingName, ctx.cfg.Imports[bindingName]); err != nil {
			return err
		}
	}
	return nil
}

func (ctx *cityPackExpansionContext) expandImport(bindingName string, imp Import) error {
	impDir, err := resolveImportPackRef(imp.Source, ctx.cityRoot, ctx.cityRoot)
	if err != nil {
		return fmt.Errorf("city import %q: %w", bindingName, err)
	}
	impPath := filepath.Join(impDir, packFile)
	resources, warnings, mcpTopoDirs, err := loadImportedPackResources(
		ctx.fs, impPath, impDir, ctx.cityRoot, "", nil, imp, ctx.cache, ctx.opts)
	if err != nil {
		return fmt.Errorf("city import %q: %w", bindingName, err)
	}
	ctx.state.warnings = appendUnique(ctx.state.warnings, warnings...)
	stampImportedPackResources(resources, bindingName, imp.Export, true)
	packName, err := readImportedPackName(ctx.fs, impPath, fmt.Sprintf("city import %q", bindingName))
	if err != nil {
		return err
	}
	stampImportedPackProvenance(resources, packName, true, false)
	ctx.state.requires = append(ctx.state.requires, resources.requires...)
	ctx.state.globals = append(ctx.state.globals, resources.globals...)
	ctx.cfg.Services = append(ctx.cfg.Services, resources.services...)
	ctx.cfg.PackCommands = appendDiscoveredCommands(ctx.cfg.PackCommands, resources.commands...)
	ctx.cfg.PackDoctors = appendDiscoveredDoctors(ctx.cfg.PackDoctors, resources.doctors...)
	if !slices.Contains(BootstrapManagedImportNames(), bindingName) {
		ctx.cfg.PackSkills = appendDiscoveredSkills(ctx.cfg.PackSkills, resources.skills...)
	}
	ctx.state.packDirs = appendUnique(ctx.state.packDirs, resources.topoDirs...)
	ctx.storeImportDirs(bindingName, mcpTopoDirs)
	resources.agents = filterAgentsByScope(resources.agents, true)
	resources.namedSessions = filterNamedSessionsByScope(resources.namedSessions, true)
	ctx.state.agents = append(ctx.state.agents, resources.agents...)
	ctx.state.namedSessions = append(ctx.state.namedSessions, resources.namedSessions...)
	ctx.state.formulaDirs = appendFormulaDirList(ctx.fs, ctx.state.formulaDirs, resources.topoDirs)
	mergePackProviders(ctx.cfg, resources.providers)
	return nil
}

func (ctx *cityPackExpansionContext) storeImportDirs(bindingName string, dirs []string) {
	switch {
	case ctx.cfg.BootstrapImportBindings != nil && ctx.cfg.BootstrapImportBindings[bindingName]:
		ctx.state.bootstrapImportDirs = prependUniqueBlock(ctx.state.bootstrapImportDirs, dirs...)
		ctx.cfg.BootstrapImportMCPBindings = stampMCPDirBindings(ctx.cfg.BootstrapImportMCPBindings, dirs, bindingName)
	case ctx.cfg.ImplicitImportBindings != nil && ctx.cfg.ImplicitImportBindings[bindingName]:
		ctx.state.implicitImportDirs = prependUniqueBlock(ctx.state.implicitImportDirs, dirs...)
		ctx.cfg.ImplicitImportMCPBindings = stampMCPDirBindings(ctx.cfg.ImplicitImportMCPBindings, dirs, bindingName)
	default:
		ctx.state.explicitImportDirs = prependUniqueBlock(ctx.state.explicitImportDirs, dirs...)
		ctx.cfg.ExplicitImportMCPBindings = stampMCPDirBindings(ctx.cfg.ExplicitImportMCPBindings, dirs, bindingName)
	}
}

func (ctx *cityPackExpansionContext) finalize() ([]string, error) {
	ctx.storePackDirs()
	ctx.storeOverlayDirs()
	ctx.state.agents = resolveFallbackAgents(ctx.state.agents)
	if err := checkPackAgentCollisions(ctx.state.agents, ""); err != nil {
		return nil, err
	}
	ctx.cfg.Agents = resolveFallbackAgents(append(ctx.state.agents, ctx.cfg.Agents...))
	ctx.cfg.NamedSessions = append(ctx.state.namedSessions, ctx.cfg.NamedSessions...)
	shadowWarnings := cityPackShadowWarnings(ctx.cfg, len(ctx.cfg.Imports) > 0)
	ctx.cfg.PackGlobals = append(ctx.cfg.PackGlobals, ctx.state.globals...)
	return appendUnique(shadowWarnings, ctx.state.warnings...), nil
}

func (ctx *cityPackExpansionContext) storePackDirs() {
	ctx.cfg.PackDirs = appendUnique(ctx.cfg.PackDirs, ctx.state.packDirs...)
	ctx.cfg.PackGraphOnlyDirs = appendUniqueLastWins(ctx.cfg.PackGraphOnlyDirs, ctx.state.graphOnlyDirs...)
	ctx.cfg.ExplicitImportPackDirs = appendUniqueLastWins(ctx.cfg.ExplicitImportPackDirs, ctx.state.explicitImportDirs...)
	ctx.cfg.ImplicitImportPackDirs = appendUniqueLastWins(ctx.cfg.ImplicitImportPackDirs, ctx.state.implicitImportDirs...)
	ctx.cfg.BootstrapImportPackDirs = appendUniqueLastWins(ctx.cfg.BootstrapImportPackDirs, ctx.state.bootstrapImportDirs...)
}

func (ctx *cityPackExpansionContext) storeOverlayDirs() {
	for _, dir := range ctx.state.packDirs {
		overlayDir := filepath.Join(dir, "overlay")
		if info, err := ctx.fs.Stat(overlayDir); err == nil && info.IsDir() {
			ctx.cfg.PackOverlayDirs = appendUnique(ctx.cfg.PackOverlayDirs, overlayDir)
		}
	}
}

func cityPackShadowWarnings(cfg *City, hasImports bool) []string {
	if !hasImports {
		return nil
	}
	importedNames := importedCityAgentNames(cfg.Agents)
	var warnings []string
	for _, agent := range cfg.Agents {
		if warning, ok := cityAgentShadowWarning(cfg.Imports, importedNames, agent); ok {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

func importedCityAgentNames(agents []Agent) map[string]string {
	names := make(map[string]string)
	for _, agent := range agents {
		if agent.BindingName != "" && agent.Dir == "" {
			names[agent.Name] = agent.BindingName
		}
	}
	return names
}

func cityAgentShadowWarning(imports map[string]Import, importedNames map[string]string, agent Agent) (string, bool) {
	if agent.BindingName != "" || agent.Dir != "" || agent.Implicit {
		return "", false
	}
	binding, ok := importedNames[agent.Name]
	if !ok {
		return "", false
	}
	if imp, ok := imports[binding]; ok && imp.Shadow == "silent" {
		return "", false
	}
	return fmt.Sprintf("city agent %q shadows agent of the same name from import %q (set shadow = \"silent\" on [imports.%s] to suppress)", agent.Name, binding, binding), true
}

func resolveImportPackRef(ref, declDir, cityRoot string) (string, error) {
	if isGitHubTreeURL(ref) {
		_, subpath, _ := parseGitHubTreeURL(ref)
		cacheDir, err := resolveInstalledRemoteImport(ref, cityRoot)
		if err != nil {
			return "", err
		}
		if subpath != "" {
			return filepath.Join(cacheDir, subpath), nil
		}
		return cacheDir, nil
	}
	if isRemoteInclude(ref) {
		_, subpath, _ := parseRemoteInclude(ref)
		cacheDir, err := resolveInstalledRemoteImport(ref, cityRoot)
		if err != nil {
			return "", err
		}
		if subpath != "" {
			return filepath.Join(cacheDir, subpath), nil
		}
		return cacheDir, nil
	}
	return resolvePackRef(ref, declDir, cityRoot)
}

// ComputeFormulaLayers builds the FormulaLayers from the resolved formula
// directories. Each layer slice is ordered lowest→highest priority.
//
// Parameters:
//   - cityTopoFormulas: formula dirs from city packs (Layer 1), nil if none
//   - cityLocalFormulas: formula dir from city [formulas] section (Layer 2), "" if none
//   - rigTopoFormulas: map[rigName][]formulaDirs from rig packs (Layer 3)
//   - rigs: rig configs (for rig-local FormulasDir, Layer 4)
//   - cityRoot: city directory for resolving relative paths
func ComputeFormulaLayers(cityTopoFormulas []string, cityLocalFormulas string, rigTopoFormulas map[string][]string, rigs []Rig, cityRoot string) FormulaLayers {
	fl := FormulaLayers{
		Rigs: make(map[string][]string),
	}

	// City layers (apply to city-scoped agents and as base for all rigs).
	var cityLayers []string
	cityLayers = append(cityLayers, cityTopoFormulas...)
	if cityLocalFormulas != "" {
		cityLayers = append(cityLayers, cityLocalFormulas)
	}
	fl.City = cityLayers

	// Per-rig layers: city layers + rig pack + rig local.
	for _, r := range rigs {
		layers := make([]string, len(cityLayers))
		copy(layers, cityLayers)
		if fds, ok := rigTopoFormulas[r.Name]; ok {
			layers = append(layers, fds...)
		}
		if r.FormulasDir != "" {
			rigLocalDir := resolveConfigPath(r.FormulasDir, cityRoot, cityRoot)
			layers = append(layers, rigLocalDir)
		}
		if len(layers) > 0 {
			fl.Rigs[r.Name] = layers
		}
	}

	return fl
}

// resolveFallbackAgents resolves fallback agent collisions. When agents
// from different SourceDirs share a name:
//   - One fallback + one non-fallback: non-fallback wins, fallback removed
//   - Both fallback: first loaded wins (depth-first include order)
//   - Neither fallback: left for checkPackAgentCollisions to error
//
// Agents from the same SourceDir are never in conflict (they're duplicates
// within one pack, handled elsewhere). Order is preserved.
func resolveFallbackAgents(agents []Agent) []Agent {
	groups := groupFallbackAgents(agents)
	remove := fallbackAgentRemovalIndices(groups)
	if len(remove) == 0 {
		return agents
	}
	return filterFallbackAgents(agents, remove)
}

type fallbackAgentEntry struct {
	idx      int
	fallback bool
	srcDir   string
}

func groupFallbackAgents(agents []Agent) map[string][]fallbackAgentEntry {
	groups := make(map[string][]fallbackAgentEntry)
	for i, agent := range agents {
		// Use QualifiedName so agents with different bindings do not collide.
		name := agent.QualifiedName()
		groups[name] = append(groups[name], fallbackAgentEntry{i, agent.Fallback, agent.SourceDir})
	}
	return groups
}

func fallbackAgentRemovalIndices(groups map[string][]fallbackAgentEntry) map[int]bool {
	remove := make(map[int]bool)
	for _, entries := range groups {
		if !hasMultipleFallbackSources(entries) {
			continue
		}
		fallback, nonFallback := splitFallbackEntries(entries)
		for _, entry := range fallbackEntriesToRemove(fallback, nonFallback) {
			remove[entry.idx] = true
		}
	}
	return remove
}

func hasMultipleFallbackSources(entries []fallbackAgentEntry) bool {
	dirs := make(map[string]bool)
	for _, entry := range entries {
		dirs[entry.srcDir] = true
	}
	return len(dirs) >= 2
}

func splitFallbackEntries(entries []fallbackAgentEntry) ([]fallbackAgentEntry, []fallbackAgentEntry) {
	var fallback, nonFallback []fallbackAgentEntry
	for _, entry := range entries {
		if entry.fallback {
			fallback = append(fallback, entry)
		} else {
			nonFallback = append(nonFallback, entry)
		}
	}
	return fallback, nonFallback
}

func fallbackEntriesToRemove(fallback, nonFallback []fallbackAgentEntry) []fallbackAgentEntry {
	if len(nonFallback) > 0 {
		return fallback
	}
	if len(fallback) > 1 {
		return fallback[1:]
	}
	return nil
}

func filterFallbackAgents(agents []Agent, remove map[int]bool) []Agent {
	result := make([]Agent, 0, len(agents)-len(remove))
	for i, a := range agents {
		if !remove[i] {
			result = append(result, a)
		}
	}
	return result
}

// checkPackAgentCollisions detects duplicate agent names within
// pack-expanded agents and returns an error with provenance (which
// pack directories defined the conflicting agents). rigName is used
// for the error message context; pass "" for city-scoped agents.
func checkPackAgentCollisions(agents []Agent, rigName string) error {
	// Map agent qualified name → list of source directories that defined it.
	// Uses QualifiedName so agents with different bindings (e.g.,
	// "gs.mayor" and "maint.mayor") don't collide.
	sources := make(map[string][]string)
	for _, a := range agents {
		src := a.SourceDir
		if src == "" {
			continue // inline agents have no SourceDir
		}
		qn := a.QualifiedName()
		existing := sources[qn]
		if !slices.Contains(existing, src) {
			sources[qn] = append(existing, src)
		}
	}
	for name, dirs := range sources {
		if len(dirs) < 2 {
			continue
		}
		scope := "city"
		if rigName != "" {
			scope = fmt.Sprintf("rig %q", rigName)
		}
		return fmt.Errorf("%s: packs define duplicate agent %q:\n  - %s\nrename one agent in its pack.toml, or use separate rigs",
			scope, name, strings.Join(dirs, "\n  - "))
	}
	return nil
}

// loadPack loads a pack.toml, validates metadata, and returns the
// agent list with dir stamped and paths adjusted, and the ordered pack
// directories.
//
// The topoDirs return is the ordered list: included pack dirs first
// (depth-first), then this pack's dir. Consumers derive resource paths
// from these dirs (e.g., formulas/, prompts/shared/).
//
// The seen set tracks visited pack directories for cycle detection.
// Pass nil for the initial call; it will be initialized automatically.
// Includes are processed recursively: included agents come first (base
// layer), then the parent's own agents (override layer).
// packLoadCache caches results from loadPack to avoid loading the same
// pack directory twice in a diamond-shaped DAG (A→B→D, A→C→D). The
// cache is keyed by absolute directory path.
type packLoadCache struct {
	results map[string]*packLoadResult
}

type packLoadResult struct {
	agents         []Agent
	namedSessions  []NamedSession
	providers      map[string]ProviderSpec
	localProviders map[string]ProviderSpec
	services       []Service
	topoDirs       []string
	localTopoDirs  []string
	requires       []PackRequirement
	localRequires  []PackRequirement
	globals        []ResolvedPackGlobal
	localGlobals   []ResolvedPackGlobal
	commands       []DiscoveredCommand
	doctors        []DiscoveredDoctor
	skills         []DiscoveredSkillCatalog
	packLoadWarnings
}

type packLoadWarnings struct {
	localWarnings []string
	warnings      []string
}

func parsePackConfigWithMeta(data []byte, source string) (packConfig, []string, error) {
	cfg, _, warnings, err := parsePackConfigWithMetadata(data, source)
	return cfg, warnings, err
}

func parsePackConfigWithMetadata(data []byte, source string) (packConfig, toml.MetaData, []string, error) {
	var cfg packConfig
	// The anonymous sections flatten TOML fields while retaining small groups
	// for static analysis and maintainable decoding.
	_ = cfg.packConfigAgents
	_ = cfg.packConfigResources
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return packConfig{}, md, nil, err
	}
	normalizePackAgentDefaultsAlias(&cfg, md)
	warnings := agentDefaultsCompatibilityWarnings(md, source)
	warnings = append(warnings, CheckUndecodedKeys(md, source)...)
	return cfg, md, warnings, nil
}

func normalizePackAgentDefaultsAlias(cfg *packConfig, meta toml.MetaData) {
	if !meta.IsDefined("agents") {
		cfg.AgentsDefaults = AgentDefaults{}
		return
	}
	if meta.IsDefined("agent_defaults") {
		mergeAgentDefaultsAliasPreferCanonical(&cfg.AgentDefaults, cfg.AgentsDefaults, meta)
	} else {
		cfg.AgentDefaults = cfg.AgentsDefaults
	}
	cfg.AgentsDefaults = AgentDefaults{}
}

//nolint:unparam // compatibility wrapper keeps the recursion-set argument at the public helper boundary.
func loadPack(fs fsys.FS, topoPath, topoDir, cityRoot, rigName string, seen map[string]bool) ([]Agent, []NamedSession, map[string]ProviderSpec, []Service, []string, []PackRequirement, []ResolvedPackGlobal, error) {
	return loadPackWithCache(fs, topoPath, topoDir, cityRoot, rigName, seen, nil)
}

func loadPackWithCache(fs fsys.FS, topoPath, topoDir, cityRoot, rigName string, seen map[string]bool, cache *packLoadCache) ([]Agent, []NamedSession, map[string]ProviderSpec, []Service, []string, []PackRequirement, []ResolvedPackGlobal, error) {
	return loadPackWithCacheOptions(fs, topoPath, topoDir, cityRoot, rigName, seen, cache, LoadOptions{})
}

func loadPackWithCacheOptions(fs fsys.FS, topoPath, topoDir, cityRoot, rigName string, seen map[string]bool, cache *packLoadCache, opts LoadOptions) ([]Agent, []NamedSession, map[string]ProviderSpec, []Service, []string, []PackRequirement, []ResolvedPackGlobal, error) {
	var agents []Agent
	var namedSessions []NamedSession
	var providers map[string]ProviderSpec
	var services []Service
	var topoDirs []string
	var requirements []PackRequirement
	var globals []ResolvedPackGlobal
	err := withRepoCacheReadLockForPath(topoDir, func() error {
		var loadErr error
		agents, namedSessions, providers, services, topoDirs, requirements, globals, loadErr = loadPackWithCacheOptionsLocked(
			fs, topoPath, topoDir, cityRoot, rigName, seen, cache, opts)
		return loadErr
	})
	return agents, namedSessions, providers, services, topoDirs, requirements, globals, err
}

func loadPackWithCacheOptionsLocked(fs fsys.FS, topoPath, topoDir, cityRoot, rigName string, seen map[string]bool, cache *packLoadCache, opts LoadOptions) ([]Agent, []NamedSession, map[string]ProviderSpec, []Service, []string, []PackRequirement, []ResolvedPackGlobal, error) {
	seen = ensurePackSeen(seen)
	cache = ensurePackCache(cache)
	absTopoDir := absolutePackDir(topoDir)
	if seen[absTopoDir] {
		return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("cycle detected: pack %q already visited", topoDir)
	}
	if cached, ok := cache.results[absTopoDir]; ok {
		return packResultValues(clonePackLoadResult(cached))
	}
	seen[absTopoDir] = true
	defer func() { delete(seen, absTopoDir) }()

	tc, packWarnings, err := readPackConfig(fs, topoPath)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, nil, err
	}
	ctx := &packLoadContext{
		fs: fs, topoDir: topoDir, cityRoot: cityRoot, rigName: rigName,
		seen: seen, cache: cache, opts: opts, tc: &tc,
		result: &packLoadResult{providers: make(map[string]ProviderSpec)},
	}
	if err := ctx.loadIncludes(); err != nil {
		return nil, nil, nil, nil, nil, nil, nil, err
	}
	if err := ctx.loadImports(); err != nil {
		return nil, nil, nil, nil, nil, nil, nil, err
	}
	if err := ctx.loadOwn(); err != nil {
		return nil, nil, nil, nil, nil, nil, nil, err
	}
	ctx.finish(packWarnings)
	cache.results[absTopoDir] = clonePackLoadResult(ctx.result)
	return packResultValues(ctx.result)
}

type packLoadContext struct {
	fs       fsys.FS
	topoDir  string
	cityRoot string
	rigName  string
	seen     map[string]bool
	cache    *packLoadCache
	opts     LoadOptions
	tc       *packConfig
	result   *packLoadResult
}

func ensurePackSeen(seen map[string]bool) map[string]bool {
	if seen == nil {
		return make(map[string]bool)
	}
	return seen
}

func ensurePackCache(cache *packLoadCache) *packLoadCache {
	if cache == nil {
		return &packLoadCache{results: make(map[string]*packLoadResult)}
	}
	if cache.results == nil {
		cache.results = make(map[string]*packLoadResult)
	}
	return cache
}

func absolutePackDir(topoDir string) string {
	absTopoDir, err := filepath.Abs(topoDir)
	if err != nil {
		return topoDir
	}
	return absTopoDir
}

func readPackConfig(fs fsys.FS, topoPath string) (packConfig, []string, error) {
	data, err := fs.ReadFile(topoPath)
	if err != nil {
		return packConfig{}, nil, fmt.Errorf("loading %s: %w", packFile, err)
	}
	tc, md, packWarnings, err := parsePackConfigWithMetadata(data, topoPath)
	if err != nil {
		return packConfig{}, nil, fmt.Errorf("parsing %s: %w", packFile, err)
	}
	if fatalWarnings := fatalUndecodedWarnings(md, topoPath); len(fatalWarnings) > 0 {
		return packConfig{}, nil, fmt.Errorf("parsing %s: %s", packFile, strings.Join(fatalWarnings, "; "))
	}
	if len(tc.Defaults.Rig.Imports) > 0 {
		return packConfig{}, nil, fmt.Errorf("parsing %s: [defaults.rig.imports] is only supported in a city root pack.toml", packFile)
	}
	if err := validatePackMeta(&tc.Pack); err != nil {
		return packConfig{}, nil, err
	}
	return tc, packWarnings, nil
}

func (ctx *packLoadContext) loadIncludes() error {
	for _, inc := range ctx.tc.Pack.Includes {
		incTopoDir, err := resolvePackRef(inc, ctx.topoDir, ctx.cityRoot)
		if err != nil {
			return fmt.Errorf("include %q: %w", inc, err)
		}
		incTopoPath := filepath.Join(incTopoDir, packFile)
		incAgents, incNamedSessions, incProviders, incServices, incTopoDirs, incReqs, incGlobals, err := loadPackWithCacheOptions(
			ctx.fs, incTopoPath, incTopoDir, ctx.cityRoot, ctx.rigName, ctx.seen, ctx.cache, ctx.opts)
		if err != nil {
			return fmt.Errorf("include %q: %w", inc, err)
		}
		ctx.result.warnings = appendUnique(ctx.result.warnings, cachedPackWarnings(ctx.cache, incTopoDir)...)
		ctx.result.agents = append(ctx.result.agents, incAgents...)
		ctx.result.namedSessions = append(ctx.result.namedSessions, incNamedSessions...)
		ctx.result.services = append(ctx.result.services, incServices...)
		ctx.result.topoDirs = append(ctx.result.topoDirs, incTopoDirs...)
		ctx.result.requires = append(ctx.result.requires, incReqs...)
		ctx.result.globals = append(ctx.result.globals, incGlobals...)
		ctx.result.commands = append(ctx.result.commands, cachedPackCommands(ctx.cache, incTopoDir)...)
		ctx.result.doctors = append(ctx.result.doctors, cachedPackDoctors(ctx.cache, incTopoDir)...)
		ctx.result.skills = append(ctx.result.skills, cachedPackSkills(ctx.cache, incTopoDir)...)
		ctx.result.providers = mergeProviderSpecsFirst(ctx.result.providers, incProviders)
	}
	applyInheritedPackAgentDefaults(ctx.result.agents, ctx.tc.AgentDefaults)
	return nil
}

func (ctx *packLoadContext) loadImports() error {
	importNames := sortedImportNames(ctx.tc.Imports)
	for _, bindingName := range importNames {
		imp := ctx.tc.Imports[bindingName]
		impDir, err := resolvePackRef(imp.Source, ctx.topoDir, ctx.cityRoot)
		if err != nil {
			return fmt.Errorf("import %q: %w", bindingName, err)
		}
		impPath := filepath.Join(impDir, packFile)
		resources, warnings, _, err := loadImportedPackResources(
			ctx.fs, impPath, impDir, ctx.cityRoot, ctx.rigName, ctx.seen, imp, ctx.cache, ctx.opts)
		if err != nil {
			return fmt.Errorf("import %q: %w", bindingName, err)
		}
		ctx.result.warnings = appendUnique(ctx.result.warnings, warnings...)
		stampImportedPackResources(resources, bindingName, imp.Export, false)
		packName, err := readImportedPackName(ctx.fs, impPath, fmt.Sprintf("import %q", bindingName))
		if err != nil {
			return err
		}
		stampImportedPackProvenance(resources, packName, false, true)
		ctx.result.agents = append(ctx.result.agents, resources.agents...)
		ctx.result.namedSessions = append(ctx.result.namedSessions, resources.namedSessions...)
		ctx.result.providers = mergeProviderSpecsFirst(ctx.result.providers, resources.providers)
		ctx.result.services = append(ctx.result.services, resources.services...)
		ctx.result.topoDirs = append(ctx.result.topoDirs, resources.topoDirs...)
		ctx.result.requires = append(ctx.result.requires, resources.requires...)
		ctx.result.globals = append(ctx.result.globals, resources.globals...)
		ctx.result.commands = append(ctx.result.commands, resources.commands...)
		ctx.result.doctors = append(ctx.result.doctors, resources.doctors...)
		ctx.result.skills = append(ctx.result.skills, resources.skills...)
	}
	return nil
}

func sortedImportNames(imports map[string]Import) []string {
	names := make([]string, 0, len(imports))
	for name := range imports {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func mergeProviderSpecsFirst(dst, src map[string]ProviderSpec) map[string]ProviderSpec {
	if dst == nil {
		dst = make(map[string]ProviderSpec)
	}
	for name, spec := range src {
		if _, exists := dst[name]; !exists {
			dst[name] = spec
		}
	}
	return dst
}

func (ctx *packLoadContext) loadOwn() error {
	ctx.result.requires = append(ctx.result.requires, ctx.tc.Pack.Requires...)
	discovered, err := DiscoverPackAgents(ctx.fs, ctx.topoDir, ctx.tc.Pack.Name, agentNameSet(ctx.tc.Agents))
	if err != nil {
		return err
	}
	ctx.tc.Agents = append(ctx.tc.Agents, discovered...)
	applyInheritedPackAgentDefaults(ctx.tc.Agents, ctx.tc.AgentDefaults)
	commands, doctors, skills, err := discoverPackResources(ctx.fs, ctx.topoDir, ctx.tc, ctx.opts)
	if err != nil {
		return err
	}
	ctx.result.agents = append(ctx.result.agents, stampPackAgents(ctx.tc.Agents, ctx.topoDir, ctx.cityRoot, ctx.rigName)...)
	ctx.result.namedSessions = append(ctx.result.namedSessions, stampPackNamedSessions(ctx.tc.NamedSessions, ctx.topoDir, ctx.rigName)...)
	services, err := stampPackServices(ctx.tc.Services, ctx.topoDir)
	if err != nil {
		return err
	}
	ctx.result.services = append(ctx.result.services, services...)
	ctx.result.commands = append(ctx.result.commands, commands...)
	ctx.result.doctors = append(ctx.result.doctors, doctors...)
	ctx.result.skills = append(ctx.result.skills, skills...)
	if !ctx.tc.Patches.IsEmpty() {
		adjustPackPatchPaths(&ctx.tc.Patches, ctx.topoDir, ctx.cityRoot)
		if err := applyPackAgentPatches(ctx.result.agents, ctx.tc.Patches.Agents); err != nil {
			return err
		}
	}
	qualifyPackDependencies(ctx.result.agents)
	for name, spec := range ctx.tc.Providers {
		ctx.result.providers[name] = spec
	}
	ctx.result.topoDirs = append(ctx.result.topoDirs, ctx.topoDir)
	if len(ctx.tc.Global.SessionLive) > 0 {
		ctx.result.localGlobals = append(ctx.result.localGlobals, ResolvedPackGlobal{
			SessionLive: resolveConfigDirInCommands(ctx.tc.Global.SessionLive, ctx.topoDir),
			PackName:    ctx.tc.Pack.Name,
		})
		ctx.result.globals = append(ctx.result.globals, ctx.result.localGlobals...)
	}
	return nil
}

func discoverPackResources(fs fsys.FS, topoDir string, tc *packConfig, opts LoadOptions) ([]DiscoveredCommand, []DiscoveredDoctor, []DiscoveredSkillCatalog, error) {
	commands, err := DiscoverPackCommands(fs, topoDir, tc.Pack.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	commands = append(commands, legacyPackCommands(tc.Commands, topoDir, tc.Pack.Name)...)
	doctors, err := DiscoverPackDoctors(fs, topoDir, tc.Pack.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	legacyDoctors, err := legacyPackDoctors(fs, tc.Doctor, topoDir, tc.Pack.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	doctors = append(doctors, legacyDoctors...)
	skills, err := DiscoverPackSkills(fs, topoDir, tc.Pack.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := orders.ScanRootsWithOptions(fs, []orders.ScanRoot{{
		Dir: filepath.Join(topoDir, "orders"), FormulaLayer: filepath.Join(topoDir, "formulas"),
	}}, nil, orders.ScanOptions{SuppressDeprecatedPathWarnings: opts.SuppressDeprecatedOrderWarnings}); err != nil {
		return nil, nil, nil, err
	}
	return commands, doctors, skills, nil
}

func stampPackAgents(agents []Agent, topoDir, cityRoot, rigName string) []Agent {
	out := make([]Agent, len(agents))
	copy(out, agents)
	for i := range out {
		if out[i].Dir == "" {
			out[i].Dir = rigName
		}
		out[i].SourceDir = topoDir
		if out[i].PromptTemplate != "" {
			out[i].PromptTemplate = adjustFragmentPath(out[i].PromptTemplate, topoDir, cityRoot)
		}
		if out[i].OverlayDir != "" {
			out[i].OverlayDir = adjustFragmentPath(out[i].OverlayDir, topoDir, cityRoot)
		}
	}
	return out
}

func stampPackNamedSessions(sessions []NamedSession, topoDir, rigName string) []NamedSession {
	out := make([]NamedSession, len(sessions))
	copy(out, sessions)
	for i := range out {
		if out[i].Dir == "" {
			out[i].Dir = rigName
		}
		out[i].SourceDir = topoDir
	}
	return out
}

func stampPackServices(services []Service, topoDir string) ([]Service, error) {
	out := make([]Service, len(services))
	copy(out, services)
	for i := range out {
		out[i].SourceDir = topoDir
		if out[i].PublishMode == "direct" {
			return nil, fmt.Errorf("service %q: packs may not set publish_mode=direct", out[i].Name)
		}
	}
	return out, nil
}

func qualifyPackDependencies(agents []Agent) {
	for i := range agents {
		if len(agents[i].DependsOn) == 0 {
			continue
		}
		qualified := make([]string, len(agents[i].DependsOn))
		for j, dep := range agents[i].DependsOn {
			if strings.Contains(dep, "/") || strings.Contains(dep, ".") {
				qualified[j] = dep
				continue
			}
			if agents[i].BindingName != "" {
				dep = agents[i].BindingName + "." + dep
			}
			if agents[i].Dir != "" {
				dep = agents[i].Dir + "/" + dep
			}
			qualified[j] = dep
		}
		agents[i].DependsOn = qualified
	}
}

func (ctx *packLoadContext) finish(packWarnings []string) {
	ctx.result.localProviders = ctx.tc.Providers
	ctx.result.localTopoDirs = []string{ctx.topoDir}
	ctx.result.localRequires = append([]PackRequirement(nil), ctx.tc.Pack.Requires...)
	ctx.result.localWarnings = append([]string(nil), packWarnings...)
	ctx.result.warnings = appendUnique(append([]string(nil), ctx.result.warnings...), packWarnings...)
}

func packResultValues(result *packLoadResult) ([]Agent, []NamedSession, map[string]ProviderSpec, []Service, []string, []PackRequirement, []ResolvedPackGlobal, error) {
	return result.agents, result.namedSessions, result.providers, result.services, result.topoDirs, result.requires, result.globals, nil
}

func clonePackLoadResult(in *packLoadResult) *packLoadResult {
	if in == nil {
		return nil
	}
	return &packLoadResult{
		agents:         deepCopyAgents(in.agents),
		namedSessions:  deepCopyNamedSessions(in.namedSessions),
		providers:      deepCopyProviderSpecs(in.providers),
		localProviders: deepCopyProviderSpecs(in.localProviders),
		services:       deepCopyServices(in.services),
		topoDirs:       append([]string(nil), in.topoDirs...),
		localTopoDirs:  append([]string(nil), in.localTopoDirs...),
		requires:       append([]PackRequirement(nil), in.requires...),
		localRequires:  append([]PackRequirement(nil), in.localRequires...),
		globals:        deepCopyResolvedPackGlobals(in.globals),
		localGlobals:   deepCopyResolvedPackGlobals(in.localGlobals),
		commands:       deepCopyCommands(in.commands),
		doctors:        deepCopyDoctors(in.doctors),
		skills:         deepCopySkills(in.skills),
		packLoadWarnings: packLoadWarnings{
			localWarnings: append([]string(nil), in.localWarnings...),
			warnings:      append([]string(nil), in.warnings...),
		},
	}
}

func deepCopyAgents(in []Agent) []Agent {
	out := make([]Agent, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].Args = append([]string(nil), in[i].Args...)
		out[i].PreStart = append([]string(nil), in[i].PreStart...)
		out[i].ProcessNames = append([]string(nil), in[i].ProcessNames...)
		out[i].Env = deepCopyStringMap(in[i].Env)
		out[i].OptionDefaults = deepCopyStringMap(in[i].OptionDefaults)
		out[i].NamepoolNames = append([]string(nil), in[i].NamepoolNames...)
		out[i].InstallAgentHooks = append([]string(nil), in[i].InstallAgentHooks...)
		out[i].SessionSetup = append([]string(nil), in[i].SessionSetup...)
		out[i].SessionLive = append([]string(nil), in[i].SessionLive...)
		out[i].InjectFragments = append([]string(nil), in[i].InjectFragments...)
		out[i].AppendFragments = append([]string(nil), in[i].AppendFragments...)
		out[i].DependsOn = append([]string(nil), in[i].DependsOn...)
		out[i].MaxActiveSessions = copyIntPtr(in[i].MaxActiveSessions)
		out[i].MinActiveSessions = copyIntPtr(in[i].MinActiveSessions)
		out[i].ReadyDelayMs = copyIntPtr(in[i].ReadyDelayMs)
		out[i].EmitsPermissionWarning = copyBoolPtr(in[i].EmitsPermissionWarning)
		out[i].HooksInstalled = copyBoolPtr(in[i].HooksInstalled)
		out[i].InjectAssignedSkills = copyBoolPtr(in[i].InjectAssignedSkills)
		out[i].DefaultSlingFormula = copyStringPtr(in[i].DefaultSlingFormula)
		out[i].InheritedDefaultSlingFormula = copyStringPtr(in[i].InheritedDefaultSlingFormula)
		out[i].InheritedAppendFragments = append([]string(nil), in[i].InheritedAppendFragments...)
		out[i].Attach = copyBoolPtr(in[i].Attach)
	}
	return out
}

func deepCopyNamedSessions(in []NamedSession) []NamedSession {
	out := make([]NamedSession, len(in))
	copy(out, in)
	return out
}

func deepCopyServices(in []Service) []Service {
	out := make([]Service, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].Process.Command = append([]string(nil), in[i].Process.Command...)
	}
	return out
}

func deepCopyProviderSpecs(in map[string]ProviderSpec) map[string]ProviderSpec {
	if in == nil {
		return nil
	}
	out := make(map[string]ProviderSpec, len(in))
	for name, spec := range in {
		out[name] = deepCopyProviderSpec(spec)
	}
	return out
}

func deepCopyProviderSpec(in ProviderSpec) ProviderSpec {
	out := in
	out.Args = append([]string(nil), in.Args...)
	out.ArgsAppend = append([]string(nil), in.ArgsAppend...)
	out.ProcessNames = append([]string(nil), in.ProcessNames...)
	out.Env = deepCopyStringMap(in.Env)
	out.PermissionModes = deepCopyStringMap(in.PermissionModes)
	out.OptionDefaults = deepCopyStringMap(in.OptionDefaults)
	out.OptionsSchema = deepCopyProviderOptions(in.OptionsSchema)
	out.PrintArgs = append([]string(nil), in.PrintArgs...)
	if in.ACPArgs != nil {
		out.ACPArgs = make([]string, len(in.ACPArgs))
		copy(out.ACPArgs, in.ACPArgs)
	}
	out.Base = copyStringPtr(in.Base)
	out.EmitsPermissionWarning = copyBoolPtr(in.EmitsPermissionWarning)
	out.SupportsACP = copyBoolPtr(in.SupportsACP)
	out.SupportsHooks = copyBoolPtr(in.SupportsHooks)
	return out
}

func deepCopyProviderOptions(in []ProviderOption) []ProviderOption {
	out := make([]ProviderOption, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].Choices = deepCopyOptionChoices(in[i].Choices)
	}
	return out
}

func deepCopyOptionChoices(in []OptionChoice) []OptionChoice {
	out := make([]OptionChoice, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].FlagArgs = append([]string(nil), in[i].FlagArgs...)
		out[i].FlagAliases = cloneStringSlices(in[i].FlagAliases)
	}
	return out
}

func deepCopyResolvedPackGlobals(in []ResolvedPackGlobal) []ResolvedPackGlobal {
	out := make([]ResolvedPackGlobal, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].SessionLive = append([]string(nil), in[i].SessionLive...)
	}
	return out
}

func deepCopyStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyIntPtr(in *int) *int {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func copyBoolPtr(in *bool) *bool {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func copyStringPtr(in *string) *string {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func applyInheritedPackAgentDefaults(agents []Agent, defaults AgentDefaults) {
	for i := range agents {
		if agents[i].BindingName != "" {
			continue
		}
		// Includes compose from the inside out: once an included agent has
		// inherited a scalar default, outer packs do not replace it.
		if defaults.DefaultSlingFormula != "" && agents[i].DefaultSlingFormula == nil && agents[i].InheritedDefaultSlingFormula == nil {
			agents[i].InheritedDefaultSlingFormula = copyStringPtr(&defaults.DefaultSlingFormula)
		}
		if len(defaults.AppendFragments) > 0 {
			agents[i].InheritedAppendFragments = appendUnique(agents[i].InheritedAppendFragments, defaults.AppendFragments...)
		}
	}
}

func cachedPackCommands(cache *packLoadCache, topoDir string) []DiscoveredCommand {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	out := deepCopyCommands(result.commands)
	return out
}

func cachedPackWarnings(cache *packLoadCache, topoDir string) []string {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return append([]string(nil), result.warnings...)
}

func cachedPackLocalWarnings(cache *packLoadCache, topoDir string) []string {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return append([]string(nil), result.localWarnings...)
}

func cachedPackLocalProviders(cache *packLoadCache, topoDir string) map[string]ProviderSpec {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return deepCopyProviderSpecs(result.localProviders)
}

func cachedPackLocalTopoDirs(cache *packLoadCache, topoDir string) []string {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return append([]string(nil), result.localTopoDirs...)
}

func cachedPackLocalRequires(cache *packLoadCache, topoDir string) []PackRequirement {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return append([]PackRequirement(nil), result.localRequires...)
}

func cachedPackLocalGlobals(cache *packLoadCache, topoDir string) []ResolvedPackGlobal {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return deepCopyResolvedPackGlobals(result.localGlobals)
}

func filterNamedSessionsBySourceDir(namedSessions []NamedSession, sourceDir string) []NamedSession {
	if len(namedSessions) == 0 {
		return nil
	}
	absWant, _ := filepath.Abs(sourceDir)
	var out []NamedSession
	for _, named := range namedSessions {
		absDir, _ := filepath.Abs(named.SourceDir)
		if absDir == absWant {
			out = append(out, named)
		}
	}
	return out
}

func cachedPackDoctors(cache *packLoadCache, topoDir string) []DiscoveredDoctor {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	out := deepCopyDoctors(result.doctors)
	return out
}

func cachedPackSkills(cache *packLoadCache, topoDir string) []DiscoveredSkillCatalog {
	if cache == nil {
		return nil
	}
	absDir, err := filepath.Abs(topoDir)
	if err != nil {
		absDir = topoDir
	}
	result, ok := cache.results[absDir]
	if !ok {
		return nil
	}
	return deepCopySkills(result.skills)
}

func filterCommandsByPackDir(commands []DiscoveredCommand, packDir string) []DiscoveredCommand {
	absPackDir, _ := filepath.Abs(packDir)
	var out []DiscoveredCommand
	for _, cmd := range commands {
		absDir, _ := filepath.Abs(cmd.PackDir)
		if absDir == absPackDir {
			out = append(out, cmd)
		}
	}
	return out
}

func filterServicesBySourceDir(services []Service, sourceDir string) []Service {
	absSource, _ := filepath.Abs(sourceDir)
	var out []Service
	for _, service := range services {
		absDir, _ := filepath.Abs(service.SourceDir)
		if absDir == absSource || strings.HasPrefix(absDir, absSource+string(filepath.Separator)) {
			out = append(out, service)
		}
	}
	return out
}

func filterDoctorsByPackDir(doctors []DiscoveredDoctor, packDir string) []DiscoveredDoctor {
	absPackDir, _ := filepath.Abs(packDir)
	var out []DiscoveredDoctor
	for _, check := range doctors {
		absDir, _ := filepath.Abs(check.PackDir)
		if absDir == absPackDir {
			out = append(out, check)
		}
	}
	return out
}

func filterSkillsByPackDir(skills []DiscoveredSkillCatalog, packDir string) []DiscoveredSkillCatalog {
	absPackDir, _ := filepath.Abs(packDir)
	var out []DiscoveredSkillCatalog
	for _, skill := range skills {
		absDir, _ := filepath.Abs(skill.PackDir)
		if absDir == absPackDir {
			out = append(out, skill)
		}
	}
	return out
}

func filterPackDirsByRoot(packDirs []string, rootDir string) []string {
	absRoot, _ := filepath.Abs(rootDir)
	var out []string
	for _, dir := range packDirs {
		absDir, _ := filepath.Abs(dir)
		if absDir == absRoot {
			out = append(out, dir)
		}
	}
	return out
}

func stampMCPDirBindings(dst map[string]string, packDirs []string, binding string) map[string]string {
	if len(packDirs) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]string, len(packDirs))
	}
	for _, dir := range packDirs {
		if _, exists := dst[dir]; exists {
			continue
		}
		dst[dir] = binding
	}
	return dst
}

func agentNameSet(agents []Agent) map[string]bool {
	names := make(map[string]bool, len(agents))
	for _, a := range agents {
		names[a.Name] = true
	}
	return names
}

func appendDiscoveredCommands(dst []DiscoveredCommand, src ...DiscoveredCommand) []DiscoveredCommand {
	for _, cmd := range src {
		duplicate := false
		for _, existing := range dst {
			if slices.Equal(existing.Command, cmd.Command) &&
				existing.BindingName == cmd.BindingName &&
				existing.RunScript == cmd.RunScript {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dst = append(dst, cmd)
		}
	}
	return dst
}

func appendDiscoveredDoctors(dst []DiscoveredDoctor, src ...DiscoveredDoctor) []DiscoveredDoctor {
	for _, check := range src {
		duplicateIdx := -1
		for i, existing := range dst {
			if existing.Name == check.Name &&
				existing.BindingName == check.BindingName &&
				existing.RunScript == check.RunScript {
				duplicateIdx = i
				break
			}
		}
		if duplicateIdx < 0 {
			dst = append(dst, check)
			continue
		}
		// Duplicate detected (same Name + BindingName + RunScript). Merge
		// complementary metadata so a richer source doesn't lose out to an
		// earlier-appended sparse one. Specifically: a convention-discovered
		// entry that lacks an explicit `fix` manifest still wins on Name
		// dedup against a legacy [[doctor]] TOML entry for the same check
		// that declares `fix = "..."`. Without this merge, CanFix would
		// spuriously return false on the winning entry.
		if dst[duplicateIdx].FixScript == "" && check.FixScript != "" {
			dst[duplicateIdx].FixScript = check.FixScript
		}
	}
	return dst
}

func appendDiscoveredSkills(dst []DiscoveredSkillCatalog, src ...DiscoveredSkillCatalog) []DiscoveredSkillCatalog {
	for _, skill := range src {
		duplicate := false
		for _, existing := range dst {
			if existing.SourceDir == skill.SourceDir && existing.BindingName == skill.BindingName {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dst = append(dst, skill)
		}
	}
	return dst
}

func stampDefaultBinding(commands []DiscoveredCommand, defaultBinding string) []DiscoveredCommand {
	out := deepCopyCommands(commands)
	for i := range out {
		if out[i].BindingName == "" {
			out[i].BindingName = defaultBinding
		}
	}
	return out
}

func stampSkillBinding(skills []DiscoveredSkillCatalog, bindingName string) []DiscoveredSkillCatalog {
	out := deepCopySkills(skills)
	for i := range out {
		if out[i].BindingName == "" {
			out[i].BindingName = bindingName
		}
	}
	return out
}

func stampImportedSkillBinding(skills []DiscoveredSkillCatalog, bindingName string, export bool) []DiscoveredSkillCatalog {
	out := deepCopySkills(skills)
	for i := range out {
		if out[i].BindingName == "" || export {
			out[i].BindingName = bindingName
		}
	}
	return out
}

func deepCopyCommands(in []DiscoveredCommand) []DiscoveredCommand {
	out := make([]DiscoveredCommand, len(in))
	for i := range in {
		out[i] = in[i]
		if in[i].Command != nil {
			out[i].Command = append([]string{}, in[i].Command...)
		}
	}
	return out
}

func deepCopyDoctors(in []DiscoveredDoctor) []DiscoveredDoctor {
	out := make([]DiscoveredDoctor, len(in))
	copy(out, in)
	return out
}

func deepCopySkills(in []DiscoveredSkillCatalog) []DiscoveredSkillCatalog {
	out := make([]DiscoveredSkillCatalog, len(in))
	copy(out, in)
	return out
}

func tcPackName(fs fsys.FS, topoPath string) string {
	data, err := fs.ReadFile(topoPath)
	if err != nil {
		return ""
	}
	var meta struct {
		Pack struct {
			Name string `toml:"name"`
		} `toml:"pack"`
	}
	if _, err := toml.Decode(string(data), &meta); err != nil {
		return ""
	}
	return meta.Pack.Name
}

func legacyPackCommands(entries []PackCommandEntry, packDir, packName string) []DiscoveredCommand {
	out := make([]DiscoveredCommand, 0, len(entries))
	for _, entry := range entries {
		runScript := entry.Script
		if runScript != "" && !filepath.IsAbs(runScript) && !strings.Contains(runScript, "{{") {
			runScript = filepath.Join(packDir, runScript)
		}

		helpFile := ""
		if entry.LongDescription != "" {
			helpFile = entry.LongDescription
			if !filepath.IsAbs(helpFile) {
				helpFile = filepath.Join(packDir, helpFile)
			}
		}

		out = append(out, DiscoveredCommand{
			Name:        entry.Name,
			Command:     []string{entry.Name},
			Description: entry.Description,
			RunScript:   runScript,
			HelpFile:    helpFile,
			SourceDir:   packDir,
			PackDir:     packDir,
			PackName:    packName,
		})
	}
	return out
}

func legacyPackDoctors(fs fsys.FS, entries []PackDoctorEntry, packDir, packName string) ([]DiscoveredDoctor, error) {
	out := make([]DiscoveredDoctor, 0, len(entries))
	for _, entry := range entries {
		runScript := entry.Script
		if runScript != "" && !filepath.IsAbs(runScript) {
			runScript = filepath.Join(packDir, runScript)
		}

		fixScript := entry.Fix
		if fixScript != "" {
			resolved, err := resolveContainedDoctorFixPath(packDir, packDir, fixScript)
			if err != nil {
				return nil, fmt.Errorf("doctor %s fix: %w", entry.Name, err)
			}
			if _, err := fs.Stat(resolved); err != nil {
				return nil, fmt.Errorf("doctor %s fix %q: %w", entry.Name, fixScript, err)
			}
			fixScript = resolved
		}

		out = append(out, DiscoveredDoctor{
			Name:        entry.Name,
			Description: entry.Description,
			RunScript:   runScript,
			FixScript:   fixScript,
			SourceDir:   packDir,
			PackDir:     packDir,
			PackName:    packName,
		})
	}
	return out, nil
}

// applyPackGlobals appends [global].session_live commands from packs
// to matching agents. City-level globals affect ALL agents. Rig-level
// globals affect only agents in that rig.
func applyPackGlobals(cfg *City) {
	// City-level globals → all agents.
	for _, g := range cfg.PackGlobals {
		for i := range cfg.Agents {
			cfg.Agents[i].SessionLive = append(
				cfg.Agents[i].SessionLive, g.SessionLive...)
		}
	}
	// Rig-level globals → only that rig's agents.
	for rigName, globals := range cfg.RigPackGlobals {
		for _, g := range globals {
			for i := range cfg.Agents {
				if cfg.Agents[i].Dir == rigName {
					cfg.Agents[i].SessionLive = append(
						cfg.Agents[i].SessionLive, g.SessionLive...)
				}
			}
		}
	}
}

// resolveConfigDirInCommands replaces {{.ConfigDir}} in each command with
// the concrete pack directory path. Other template variables ({{.Session}},
// {{.Agent}}, etc.) are left as-is for per-agent expansion later.
func resolveConfigDirInCommands(cmds []string, configDir string) []string {
	result := make([]string, len(cmds))
	for i, cmd := range cmds {
		result[i] = strings.ReplaceAll(cmd, "{{.ConfigDir}}", configDir)
	}
	return result
}

// adjustPackPatchPaths resolves file-path fields in patches relative to
// the pack directory. session_setup_script is resolved all the way to an
// absolute path because patches do not retain independent source provenance
// after application; prompt_template and overlay_dir keep the existing
// city-root-relative representation used elsewhere in composition.
func adjustPackPatchPaths(patches *Patches, topoDir, cityRoot string) {
	for i := range patches.Agents {
		p := &patches.Agents[i]
		if p.SessionSetupScript != nil && *p.SessionSetupScript != "" {
			v := resolveConfigPath(*p.SessionSetupScript, topoDir, cityRoot)
			p.SessionSetupScript = &v
		}
		if p.PromptTemplate != nil && *p.PromptTemplate != "" {
			v := adjustFragmentPath(*p.PromptTemplate, topoDir, cityRoot)
			p.PromptTemplate = &v
		}
		if p.OverlayDir != nil && *p.OverlayDir != "" {
			v := adjustFragmentPath(*p.OverlayDir, topoDir, cityRoot)
			p.OverlayDir = &v
		}
	}
}

// applyPackAgentPatches applies agent patches to a merged agent slice.
// When a patch has Dir == "", it matches by Name alone — this is the
// normal case for pack authors who don't know which rig will use their
// pack (agents are rig-stamped during recursive loadPack before patches
// run). When Dir is set, both Dir and Name must match.
// Returns an error if a patch targets a nonexistent agent.
func applyPackAgentPatches(agents []Agent, patches []AgentPatch) error {
	for i, p := range patches {
		target := qualifiedNameFromPatch(p.Dir, p.Name)
		found := false
		for j := range agents {
			if p.Dir == "" {
				// Name-only match: pack patches don't know the rig name.
				if agents[j].Name == p.Name {
					applyAgentPatchFields(&agents[j], &patches[i])
					found = true
					break
				}
			} else {
				if agents[j].Dir == p.Dir && agents[j].Name == p.Name {
					applyAgentPatchFields(&agents[j], &patches[i])
					found = true
					break
				}
			}
		}
		if !found {
			return fmt.Errorf("patches.agent[%d]: agent %q not found in pack", i, target)
		}
	}
	return nil
}

// validatePackMeta checks the [pack] header for required fields
// and schema compatibility.
func validatePackMeta(meta *PackMeta) error {
	if meta.Name == "" {
		return fmt.Errorf("[pack] name is required")
	}
	if meta.Schema == 0 {
		return fmt.Errorf("[pack] schema is required")
	}
	if meta.Schema > currentPackSchema {
		return fmt.Errorf("[pack] schema %d not supported (max %d)", meta.Schema, currentPackSchema)
	}
	for i, req := range meta.Requires {
		if req.Agent == "" {
			return fmt.Errorf("[pack] requires[%d]: agent is required", i)
		}
		if req.Scope != "city" && req.Scope != "rig" {
			return fmt.Errorf("[pack] requires[%d]: scope must be \"city\" or \"rig\", got %q", i, req.Scope)
		}
	}
	return nil
}

// appendUnique appends items to dst, skipping any already present.
func appendUnique(dst []string, items ...string) []string {
	seen := setFromSlice(dst)
	for _, item := range items {
		if !seen[item] {
			dst = append(dst, item)
			seen[item] = true
		}
	}
	return dst
}

// appendUniqueLastWins appends items to dst while keeping only the
// highest-precedence occurrence of each path. Re-seeing an item moves it to the
// end of the slice.
func appendUniqueLastWins(dst []string, items ...string) []string {
	for _, item := range items {
		filtered := dst[:0]
		for _, existing := range dst {
			if existing == item {
				continue
			}
			filtered = append(filtered, existing)
		}
		dst = filtered
		dst = append(dst, item)
	}
	return dst
}

// prependUniqueBlock prepends one precedence block ahead of dst, keeping the
// first insertion of any shared path. This lets earlier processed root bindings
// retain ownership of shared dependency dirs while still placing later sibling
// roots at lower precedence under later-wins merges.
func prependUniqueBlock(dst []string, items ...string) []string {
	if len(items) == 0 {
		return dst
	}
	out := make([]string, 0, len(items)+len(dst))
	added := setFromSlice(dst)
	for _, item := range items {
		if added[item] {
			continue
		}
		out = append(out, item)
		added[item] = true
	}
	out = append(out, dst...)
	return out
}

// setFromSlice builds a set from a string slice.
func setFromSlice(ss []string) map[string]bool {
	m := make(map[string]bool, len(ss))
	for _, s := range ss {
		m[s] = true
	}
	return m
}

// filterAgentsByScope filters agents based on their scope and the expansion
// context. If cityExpansion is true, keeps city-scoped and unscoped agents.
// If false, keeps rig-scoped and unscoped agents.
func filterAgentsByScope(agents []Agent, cityExpansion bool) []Agent {
	var result []Agent
	for _, a := range agents {
		switch a.Scope {
		case "city":
			if cityExpansion {
				result = append(result, a)
			}
		case "rig":
			if !cityExpansion {
				result = append(result, a)
			}
		default: // "" — unscoped, include in both contexts
			result = append(result, a)
		}
	}
	return result
}

func filterNamedSessionsByScope(sessions []NamedSession, cityExpansion bool) []NamedSession {
	var result []NamedSession
	for _, s := range sessions {
		switch s.Scope {
		case "city":
			if cityExpansion {
				result = append(result, s)
			}
		case "rig":
			if !cityExpansion {
				result = append(result, s)
			}
		default:
			result = append(result, s)
		}
	}
	return result
}

// applyOverrides applies per-rig overrides to pack-stamped agents.
// Each override targets an agent by name within the pack.
func applyOverrides(agents []Agent, overrides []AgentOverride, _ string) error {
	for i, ov := range overrides {
		if ov.Agent == "" {
			return fmt.Errorf("overrides[%d]: agent name is required", i)
		}
		found := false
		for j := range agents {
			if agents[j].Name == ov.Agent {
				applyAgentOverride(&agents[j], &ov)
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("overrides[%d]: agent %q not found in pack", i, ov.Agent)
		}
	}
	return nil
}

// applyAgentOverride applies a single override to an agent.
func applyAgentOverride(a *Agent, ov *AgentOverride) {
	applyAgentOverrideIdentity(a, ov)
	applyAgentOverrideRuntime(a, ov)
	applyAgentOverrideLists(a, ov)
	applyAgentOverridePresentation(a, ov)
	applyAgentOverrideMaps(a, ov)
	if ov.Pool != nil {
		applyPoolOverride(a, ov.Pool)
	}
}

func applyAgentOverrideIdentity(a *Agent, ov *AgentOverride) {
	if ov.Dir != nil {
		a.Dir = *ov.Dir
	}
	if ov.WorkDir != nil {
		a.WorkDir = *ov.WorkDir
	}
	if ov.Scope != nil {
		a.Scope = *ov.Scope
	}
	if ov.Suspended != nil {
		a.Suspended = *ov.Suspended
	}
}

func applyAgentOverrideRuntime(a *Agent, ov *AgentOverride) {
	applyAgentOverrideSessionFields(a, ov)
	applyAgentOverrideIdleFields(a, ov)
}

func applyAgentOverrideSessionFields(a *Agent, ov *AgentOverride) {
	if ov.PromptTemplate != nil {
		a.PromptTemplate = *ov.PromptTemplate
	}
	if ov.Session != nil {
		a.Session = *ov.Session
	}
	if ov.Provider != nil {
		a.Provider = *ov.Provider
	}
	if ov.StartCommand != nil {
		a.StartCommand = *ov.StartCommand
	}
	if ov.Nudge != nil {
		a.Nudge = *ov.Nudge
	}
}

func applyAgentOverrideIdleFields(a *Agent, ov *AgentOverride) {
	if ov.IdleTimeout != nil {
		a.IdleTimeout = *ov.IdleTimeout
	}
	if ov.SleepAfterIdle != nil {
		a.SleepAfterIdle = NormalizeSleepAfterIdle(*ov.SleepAfterIdle)
		a.SleepAfterIdleSource = "rig_override"
	}
	if ov.HooksInstalled != nil {
		a.HooksInstalled = ov.HooksInstalled
	}
	if ov.InjectAssignedSkills != nil {
		a.InjectAssignedSkills = ov.InjectAssignedSkills
	}
}

func applyAgentOverrideLists(a *Agent, ov *AgentOverride) {
	applyAgentOverrideHookLists(a, ov)
	applyAgentOverrideSessionLists(a, ov)
	applyAgentOverrideFragmentLists(a, ov)
}

func applyAgentOverrideHookLists(a *Agent, ov *AgentOverride) {
	if len(ov.PreStart) > 0 {
		a.PreStart = append([]string(nil), ov.PreStart...)
	}
	if len(ov.PreStartAppend) > 0 {
		a.PreStart = append(a.PreStart, ov.PreStartAppend...)
	}
	if len(ov.InstallAgentHooks) > 0 {
		a.InstallAgentHooks = append([]string(nil), ov.InstallAgentHooks...)
	}
	if len(ov.InstallAgentHooksAppend) > 0 {
		a.InstallAgentHooks = append(a.InstallAgentHooks, ov.InstallAgentHooksAppend...)
	}
}

func applyAgentOverrideSessionLists(a *Agent, ov *AgentOverride) {
	if len(ov.SessionSetup) > 0 {
		a.SessionSetup = append([]string(nil), ov.SessionSetup...)
	}
	if len(ov.SessionSetupAppend) > 0 {
		a.SessionSetup = append(a.SessionSetup, ov.SessionSetupAppend...)
	}
	if ov.SessionSetupScript != nil {
		a.SessionSetupScript = *ov.SessionSetupScript
	}
	if len(ov.SessionLive) > 0 {
		a.SessionLive = append([]string(nil), ov.SessionLive...)
	}
	if len(ov.SessionLiveAppend) > 0 {
		a.SessionLive = append(a.SessionLive, ov.SessionLiveAppend...)
	}
}

func applyAgentOverrideFragmentLists(a *Agent, ov *AgentOverride) {
	if len(ov.DependsOn) > 0 {
		a.DependsOn = append([]string(nil), ov.DependsOn...)
	}
	if len(ov.InjectFragments) > 0 {
		a.InjectFragments = append([]string(nil), ov.InjectFragments...)
	}
	if len(ov.AppendFragments) > 0 {
		a.AppendFragments = append([]string(nil), ov.AppendFragments...)
	}
	if len(ov.InjectFragmentsAppend) > 0 {
		a.InjectFragments = append(a.InjectFragments, ov.InjectFragmentsAppend...)
	}
}

func applyAgentOverridePresentation(a *Agent, ov *AgentOverride) {
	applyAgentOverrideDisplayFields(a, ov)
	applyAgentOverrideScalingFields(a, ov)
}

func applyAgentOverrideDisplayFields(a *Agent, ov *AgentOverride) {
	if ov.OverlayDir != nil {
		a.OverlayDir = *ov.OverlayDir
	}
	if ov.DefaultSlingFormula != nil {
		a.DefaultSlingFormula = ov.DefaultSlingFormula
	}
	if ov.Attach != nil {
		a.Attach = ov.Attach
	}
	if ov.ResumeCommand != nil {
		a.ResumeCommand = *ov.ResumeCommand
	}
	if ov.WakeMode != nil {
		a.WakeMode = *ov.WakeMode
	}
}

func applyAgentOverrideScalingFields(a *Agent, ov *AgentOverride) {
	if ov.MaxActiveSessions != nil {
		a.MaxActiveSessions = ov.MaxActiveSessions
	}
	if ov.MinActiveSessions != nil {
		a.MinActiveSessions = ov.MinActiveSessions
	}
	if ov.ScaleCheck != nil {
		a.ScaleCheck = *ov.ScaleCheck
	}
}

func applyAgentOverrideMaps(a *Agent, ov *AgentOverride) {
	if len(ov.Env) > 0 {
		if a.Env == nil {
			a.Env = make(map[string]string, len(ov.Env))
		}
		for k, v := range ov.Env {
			a.Env[k] = v
		}
	}
	for _, k := range ov.EnvRemove {
		delete(a.Env, k)
	}
	if len(ov.OptionDefaults) > 0 {
		if a.OptionDefaults == nil {
			a.OptionDefaults = make(map[string]string, len(ov.OptionDefaults))
		}
		for k, v := range ov.OptionDefaults {
			a.OptionDefaults[k] = v
		}
	}
}

// PackContentHash computes a SHA-256 hash of all files in a pack
// directory. The hash is deterministic (sorted filenames). Returns empty
// string if the directory cannot be read.
func PackContentHash(fs fsys.FS, topoDir string) string {
	entries, err := fs.ReadDir(topoDir)
	if err != nil {
		return ""
	}

	// Collect all file paths (non-recursive for now).
	var paths []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		paths = append(paths, e.Name())
	}
	sort.Strings(paths)

	h := sha256.New()
	for _, name := range paths {
		data, err := fs.ReadFile(filepath.Join(topoDir, name))
		if err != nil {
			continue
		}
		h.Write([]byte(name)) //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})    //nolint:errcheck // hash.Write never errors
		h.Write(data)         //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})    //nolint:errcheck // hash.Write never errors
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// PackContentHashRecursive computes a SHA-256 hash of all files in a
// pack directory, recursively descending into subdirectories. File
// paths are sorted for determinism and include the relative path from
// topoDir.
func PackContentHashRecursive(fs fsys.FS, topoDir string) string {
	var paths []string
	collectFiles(fs, topoDir, "", &paths)
	sort.Strings(paths)

	h := sha256.New()
	for _, relPath := range paths {
		data, err := fs.ReadFile(filepath.Join(topoDir, relPath))
		if err != nil {
			continue
		}
		h.Write([]byte(relPath)) //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})       //nolint:errcheck // hash.Write never errors
		h.Write(data)            //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})       //nolint:errcheck // hash.Write never errors
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// collectFiles recursively collects file paths relative to base.
func collectFiles(fs fsys.FS, base, prefix string, out *[]string) {
	dir := base
	if prefix != "" {
		dir = filepath.Join(base, prefix)
	}
	entries, err := fs.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		rel := e.Name()
		if prefix != "" {
			rel = prefix + "/" + e.Name()
		}
		if e.IsDir() {
			collectFiles(fs, base, rel, out)
		} else {
			*out = append(*out, rel)
		}
	}
}

// resolveNamedPacks translates named pack references to cache paths.
// If a reference in workspace.includes or rig.includes matches a key
// in cfg.Packs, it is rewritten to the local cache directory path.
// Local path references pass through unchanged.
// Called after merge + patches, before expansion.
func resolveNamedPacks(cfg *City, cityRoot string) {
	if len(cfg.Packs) == 0 {
		return
	}
	// City includes.
	for i, ref := range cfg.Workspace.Includes {
		if src, ok := cfg.Packs[ref]; ok {
			cfg.Workspace.Includes[i] = PackCachePath(cityRoot, ref, src)
		}
	}
	// Rig includes.
	for i := range cfg.Rigs {
		for j, ref := range cfg.Rigs[i].Includes {
			if src, ok := cfg.Packs[ref]; ok {
				cfg.Rigs[i].Includes[j] = PackCachePath(cityRoot, ref, src)
			}
		}
	}
}

// PackDefinesAgent checks whether a pack (recursively through includes)
// defines a rig-scoped agent with the given name. Returns false on error
// (fail-open: caller should add the default polecat).
func PackDefinesAgent(fs fsys.FS, packRef, cityRoot, agentName string) bool {
	topoDir, err := resolvePackRef(packRef, cityRoot, cityRoot)
	if err != nil {
		return false
	}
	topoPath := filepath.Join(topoDir, packFile)

	agents, _, _, _, _, _, _, err := loadPack(fs, topoPath, topoDir, cityRoot, "", nil)
	if err != nil {
		return false
	}

	// Filter to rig-scoped agents only.
	rigAgents := filterAgentsByScope(agents, false)
	for _, a := range rigAgents {
		if a.Name == agentName {
			return true
		}
	}
	return false
}

func decodePackName(data []byte) (string, error) {
	var meta struct {
		Pack struct {
			Name string `toml:"name"`
		} `toml:"pack"`
	}
	if _, err := toml.Decode(string(data), &meta); err != nil {
		return "", err
	}
	return meta.Pack.Name, nil
}

// HasPackRigs reports whether any rig in the config uses a pack.
func HasPackRigs(rigs []Rig) bool {
	for _, r := range rigs {
		if len(r.Includes) > 0 || len(r.Imports) > 0 {
			return true
		}
	}
	return false
}

// PackSummary returns a string summarizing pack usage per rig
// (for provenance/config show output). Only includes rigs with packs.
func PackSummary(cfg *City, fs fsys.FS, cityRoot string) map[string]string {
	result := make(map[string]string)
	for _, r := range cfg.Rigs {
		topoRefs := r.Includes
		if len(topoRefs) == 0 {
			continue
		}
		var summaries []string
		for _, ref := range topoRefs {
			summaries = append(summaries, packSummaryOne(fs, ref, cityRoot))
		}
		result[r.Name] = strings.Join(summaries, "; ")
	}
	return result
}

// packSummaryOne builds a summary string for a single pack reference.
func packSummaryOne(fs fsys.FS, ref, cityRoot string) string {
	topoDir, _ := resolvePackRef(ref, cityRoot, cityRoot)
	topoPath := filepath.Join(topoDir, packFile)
	data, err := fs.ReadFile(topoPath)
	if err != nil {
		return ref + " (unreadable)"
	}
	var tc packConfig
	if _, err := toml.Decode(string(data), &tc); err != nil {
		return ref + " (parse error)"
	}
	hash := PackContentHashRecursive(fs, topoDir)
	short := hash
	if len(short) > 12 {
		short = short[:12]
	}
	var parts []string
	parts = append(parts, tc.Pack.Name)
	if tc.Pack.Version != "" {
		parts = append(parts, tc.Pack.Version)
	}
	parts = append(parts, "("+short+")")
	return strings.Join(parts, " ")
}

// PackDoctorInfo pairs a doctor entry with its resolved context.
type PackDoctorInfo struct {
	// PackName is the pack's [pack] name.
	PackName string
	// Entry is the parsed [[doctor]] entry.
	Entry PackDoctorEntry
	// TopoDir is the absolute pack directory (for resolving script paths).
	TopoDir string
}

// LoadPackDoctorEntries reads pack.toml files from each pack
// directory, extracts [[doctor]] entries, and returns them with resolved
// context. Directories are deduplicated by absolute path. Errors in
// individual packs are silently skipped (the pack may have been
// validated elsewhere; doctor should be best-effort).
func LoadPackDoctorEntries(fs fsys.FS, topoDirs []string) []PackDoctorInfo {
	seen := make(map[string]bool)
	var result []PackDoctorInfo

	for _, dir := range topoDirs {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			absDir = dir
		}
		if seen[absDir] {
			continue
		}
		seen[absDir] = true

		topoPath := filepath.Join(dir, packFile)
		data, err := fs.ReadFile(topoPath)
		if err != nil {
			continue
		}

		var tc packConfig
		if _, err := toml.Decode(string(data), &tc); err != nil {
			continue
		}

		for _, entry := range tc.Doctor {
			result = append(result, PackDoctorInfo{
				PackName: tc.Pack.Name,
				Entry:    entry,
				TopoDir:  dir,
			})
		}
	}

	return result
}

// PackCommandInfo pairs a command entry with its resolved context.
type PackCommandInfo struct {
	// PackName is the pack's [pack] name.
	PackName string
	// Entry is the parsed [[commands]] entry.
	Entry PackCommandEntry
	// PackDir is the absolute pack directory (for resolving script paths).
	PackDir string
}

// LoadPackCommandEntries reads pack.toml files from each pack directory,
// extracts [[commands]] entries, and returns them with resolved context.
// Directories are deduplicated by absolute path. Errors in individual
// packs are silently skipped (best-effort, same as LoadPackDoctorEntries).
func LoadPackCommandEntries(fs fsys.FS, packDirs []string) []PackCommandInfo {
	seen := make(map[string]bool)
	var result []PackCommandInfo

	for _, dir := range packDirs {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			absDir = dir
		}
		if seen[absDir] {
			continue
		}
		seen[absDir] = true

		tomlPath := filepath.Join(dir, packFile)
		data, err := fs.ReadFile(tomlPath)
		if err != nil {
			continue
		}

		var tc packConfig
		if _, err := toml.Decode(string(data), &tc); err != nil {
			continue
		}

		for _, entry := range tc.Commands {
			result = append(result, PackCommandInfo{
				PackName: tc.Pack.Name,
				Entry:    entry,
				PackDir:  dir,
			})
		}
	}

	return result
}
