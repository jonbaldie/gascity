package config

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors for provider resolution.
var (
	// ErrProviderNotFound indicates the provider name is not known.
	ErrProviderNotFound = errors.New("unknown provider")
	// ErrProviderNotInPATH indicates the provider binary is not in PATH.
	ErrProviderNotInPATH = errors.New("provider not found in PATH")
	// ErrUnknownOption indicates an option key not in the schema.
	ErrUnknownOption = errors.New("unknown option")
)

// LookPathFunc is the signature for exec.LookPath (or a test fake).
type LookPathFunc func(string) (string, error)

// ResolveProvider determines the fully-resolved provider for an agent.
//
// Resolution chain:
//  1. agent.StartCommand set? Escape hatch → ResolvedProvider{Command: startCommand}
//  2. Determine provider name: agent.Provider > workspace.Provider > auto-detect
//     (workspace.StartCommand is escape hatch if no provider name found)
//  3. Look up ProviderSpec: cityProviders[name] > BuiltinProviders()[name]
//     (verify binary exists in PATH via lookPath)
//  4. Merge agent-level overrides: non-zero agent fields replace base spec fields
//     (env merges additively — agent env adds to/overrides base env)
//     4b. workspace.StartCommand overrides command (preserves provider settings,
//     clears Args/OptionsSchema/EffectiveDefaults)
//  5. Default prompt_mode to "arg" if still empty
func ResolveProvider(agent *Agent, ws *Workspace, cityProviders map[string]ProviderSpec, lookPath LookPathFunc) (*ResolvedProvider, error) {
	if resolved, ok := resolveAgentStartCommand(agent); ok {
		return resolved, nil
	}
	name, direct, err := resolveProviderSelection(agent, ws, lookPath)
	if err != nil {
		return nil, err
	}
	if direct != nil {
		return direct, nil
	}

	// Step 3: look up the ProviderSpec.
	spec, err := lookupProvider(name, cityProviders, lookPath)
	if err != nil {
		return nil, err
	}

	// Step 4: merge agent-level overrides.
	resolved := specToResolved(name, spec)
	resolved.Kind = resolveProviderKind(name, cityProviders)
	// BuiltinAncestor is the chain-derived family name (e.g. "claude"
	// for a custom provider with base = "builtin:claude"). Runtime sites
	// that branch on provider family should consume this field instead
	// of the raw Name. See engdocs/design/provider-inheritance.md
	// §Kind / provider-family propagation.
	resolved.BuiltinAncestor = BuiltinFamily(name, cityProviders)
	mergeAgentOverrides(resolved, agent)

	// Step 4b: workspace.start_command overrides the resolved command when
	// the agent doesn't set its own. Unlike the escape hatch at step 2
	// (which returns a bare provider for the no-provider case), this path
	// preserves all provider settings (PromptMode, ProcessNames, etc.)
	// while replacing the command. Args, OptionsSchema, and
	// EffectiveDefaults are cleared because start_command is the complete
	// command line — appending schema-derived flags would conflict with
	// the user's explicit command.
	applyWorkspaceStartCommand(resolved, agent, ws)

	// Step 5: default prompt_mode.
	if resolved.PromptMode == "" {
		resolved.PromptMode = "arg"
	}

	return resolved, nil
}

func resolveAgentStartCommand(agent *Agent) (*ResolvedProvider, bool) {
	if agent.StartCommand == "" {
		return nil, false
	}
	mode := strings.TrimSpace(agent.PromptMode)
	if mode == "" {
		mode = "none"
	}
	return &ResolvedProvider{Command: agent.StartCommand, PromptMode: mode, PromptFlag: agent.PromptFlag}, true
}

func resolveProviderSelection(agent *Agent, ws *Workspace, lookPath LookPathFunc) (string, *ResolvedProvider, error) {
	name := agent.Provider
	if name == "" && ws != nil {
		name = ws.Provider
	}
	if name != "" {
		return name, nil, nil
	}
	if ws != nil && ws.StartCommand != "" {
		return "", &ResolvedProvider{Command: ws.StartCommand, PromptMode: "none"}, nil
	}
	detected, err := detectProviderName(lookPath)
	if err != nil {
		return "", nil, err
	}
	return detected, nil, nil
}

func applyWorkspaceStartCommand(resolved *ResolvedProvider, agent *Agent, ws *Workspace) {
	if agent.StartCommand != "" || ws == nil || ws.StartCommand == "" {
		return
	}
	resolved.Command = ws.StartCommand
	resolved.Args = nil
	resolved.OptionsSchema = nil
	resolved.EffectiveDefaults = nil
}

// ResolveInstallHooks returns the hook providers to install for an agent.
// Agent-level overrides workspace-level (replace, not additive).
// Returns nil if neither specifies hooks.
func ResolveInstallHooks(agent *Agent, ws *Workspace) []string {
	if len(agent.InstallAgentHooks) > 0 {
		return agent.InstallAgentHooks
	}
	if ws != nil {
		return ws.InstallAgentHooks
	}
	return nil
}

// lookupProvider finds a ProviderSpec by name, checking city-level providers
// first, then built-in presets. Verifies the binary exists in PATH.
//
// When a city-level provider's Command matches a built-in provider name,
// the built-in is used as a base and city-level fields override it. This
// lets custom provider tiers (e.g. [providers.fast] command = "copilot")
// inherit PromptMode, PromptFlag, ReadyPromptPrefix, etc.
func lookupProvider(name string, cityProviders map[string]ProviderSpec, lookPath LookPathFunc) (*ProviderSpec, error) {
	// City-level providers take precedence.
	if cityProviders != nil {
		if spec, ok := cityProviders[name]; ok {
			return resolveCityProvider(name, spec, cityProviders, lookPath)
		}
	}

	// Fall back to built-in presets.
	builtins := BuiltinProviders()
	if spec, ok := builtins[name]; ok {
		if _, err := lookPath(pathCheckBinary(spec)); err != nil {
			return nil, fmt.Errorf("%w: %q", ErrProviderNotInPATH, name)
		}
		return &spec, nil
	}

	return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, name)
}

func resolveCityProvider(name string, spec ProviderSpec, cityProviders map[string]ProviderSpec, lookPath LookPathFunc) (*ProviderSpec, error) {
	if err := verifyCityProviderBinary(name, spec, lookPath); err != nil {
		return nil, err
	}
	if spec.Base != nil {
		return resolveCityProviderBase(name, spec, cityProviders)
	}
	return mergeCityProviderWithBuiltin(name, spec)
}

func verifyCityProviderBinary(name string, spec ProviderSpec, lookPath LookPathFunc) error {
	if spec.Command == "" {
		return nil
	}
	if _, err := lookPath(pathCheckBinary(spec)); err != nil {
		return fmt.Errorf("%w: provider %q command %q", ErrProviderNotInPATH, name, pathCheckBinary(spec))
	}
	return nil
}

func resolveCityProviderBase(name string, spec ProviderSpec, cityProviders map[string]ProviderSpec) (*ProviderSpec, error) {
	if strings.TrimSpace(*spec.Base) == "" {
		return &spec, nil
	}
	resolved, err := ResolveProviderChain(name, spec, cityProviders)
	if err != nil {
		return nil, err
	}
	merged := resolvedChainToSpec(resolved, spec)
	return &merged, nil
}

func mergeCityProviderWithBuiltin(name string, spec ProviderSpec) (*ProviderSpec, error) {
	builtins := BuiltinProviders()
	if base, ok := builtins[name]; ok {
		merged := MergeProviderOverBuiltin(base, spec)
		return &merged, nil
	}
	if base, ok := builtins[spec.Command]; ok {
		merged := MergeProviderOverBuiltin(base, spec)
		return &merged, nil
	}
	return &spec, nil
}

// MergeProviderOverBuiltin layers city-level provider fields over a built-in
// base. Non-zero city fields override; zero-value fields inherit the built-in
// defaults. Slice fields (Args, ProcessNames, OptionsSchema) replace entirely
// when non-nil. Map fields (Env, PermissionModes) merge additively (city keys
// override base keys).
//
// Capability bools (EmitsPermissionWarning, SupportsACP, SupportsHooks)
// are tri-state *bool: nil = inherit base, &true = enable, &false =
// explicit disable. A child that sets `supports_hooks = false` now
// suppresses the feature even when inherited from a built-in with &true.
func MergeProviderOverBuiltin(base, city ProviderSpec) ProviderSpec {
	result := base
	mergeProviderControlFields(&result, city)
	mergeProviderBasicScalars(&result, city)
	mergeProviderCapabilities(&result, city)
	mergeProviderSessionScalars(&result, city)
	pruneOptionDefaults := mergeProviderSlices(&result, base, city)
	mergeProviderMaps(&result, base, city, pruneOptionDefaults)
	return result
}

func mergeProviderControlFields(result *ProviderSpec, city ProviderSpec) {
	if city.Base != nil {
		b := *city.Base
		result.Base = &b
	}
	if city.OptionsSchemaMerge != "" {
		result.OptionsSchemaMerge = city.OptionsSchemaMerge
	}
}

func mergeProviderBasicScalars(result *ProviderSpec, city ProviderSpec) {
	if city.DisplayName != "" {
		result.DisplayName = city.DisplayName
	}
	if city.Command != "" {
		result.Command = city.Command
	}
	if city.PromptMode != "" {
		result.PromptMode = city.PromptMode
	}
	if city.PromptFlag != "" {
		result.PromptFlag = city.PromptFlag
	}
	if city.ReadyDelayMs != 0 {
		result.ReadyDelayMs = city.ReadyDelayMs
	}
	if city.ReadyPromptPrefix != "" {
		result.ReadyPromptPrefix = city.ReadyPromptPrefix
	}
}

func mergeProviderCapabilities(result *ProviderSpec, city ProviderSpec) {
	if city.EmitsPermissionWarning != nil {
		result.EmitsPermissionWarning = city.EmitsPermissionWarning
	}
	if city.PathCheck != "" {
		result.PathCheck = city.PathCheck
	}
	if city.SupportsACP != nil {
		result.SupportsACP = city.SupportsACP
	}
	if city.SupportsHooks != nil {
		result.SupportsHooks = city.SupportsHooks
	}
}

func mergeProviderSessionScalars(result *ProviderSpec, city ProviderSpec) {
	if city.InstructionsFile != "" {
		result.InstructionsFile = city.InstructionsFile
	}
	if city.ResumeFlag != "" {
		result.ResumeFlag = city.ResumeFlag
	}
	if city.ResumeStyle != "" {
		result.ResumeStyle = city.ResumeStyle
	}
	if city.ResumeCommand != "" {
		result.ResumeCommand = city.ResumeCommand
	}
	if city.SessionIDFlag != "" {
		result.SessionIDFlag = city.SessionIDFlag
	}
	if city.TitleModel != "" {
		result.TitleModel = city.TitleModel
	}
	if city.ACPCommand != "" {
		result.ACPCommand = city.ACPCommand
	}
}

func mergeProviderSlices(result *ProviderSpec, base, city ProviderSpec) map[string]bool {
	if city.Args != nil {
		result.Args = city.Args
	}
	if city.ArgsAppend != nil {
		result.ArgsAppend = append(append([]string(nil), base.ArgsAppend...), city.ArgsAppend...)
		result.Args = append(append([]string(nil), result.Args...), city.ArgsAppend...)
	}
	if city.ProcessNames != nil {
		result.ProcessNames = city.ProcessNames
	}
	pruneOptionDefaults := mergeProviderOptionsSchema(result, base, city)
	if city.PrintArgs != nil {
		result.PrintArgs = city.PrintArgs
	}
	if city.ACPArgs != nil {
		result.ACPArgs = city.ACPArgs
	}
	return pruneOptionDefaults
}

func mergeProviderOptionsSchema(result *ProviderSpec, base, city ProviderSpec) map[string]bool {
	if city.OptionsSchema == nil {
		return nil
	}
	if city.OptionsSchemaMerge == "by_key" {
		var pruned map[string]bool
		result.OptionsSchema, pruned = mergeOptionsSchemaByKey(base.OptionsSchema, city.OptionsSchema)
		return pruned
	}
	result.OptionsSchema = city.OptionsSchema
	return optionKeysRemovedByReplacement(base.OptionsSchema, city.OptionsSchema)
}

func mergeProviderMaps(result *ProviderSpec, base, city ProviderSpec, pruneOptionDefaults map[string]bool) {
	if city.PermissionModes != nil {
		result.PermissionModes = mergeStringMap(base.PermissionModes, city.PermissionModes)
	}
	if city.Env != nil {
		result.Env = mergeStringMap(base.Env, city.Env)
	}
	if city.OptionDefaults != nil {
		result.OptionDefaults = mergeStringMap(base.OptionDefaults, city.OptionDefaults)
	}
	if len(pruneOptionDefaults) > 0 && result.OptionDefaults != nil {
		result.OptionDefaults = removeOptionDefaults(result.OptionDefaults, pruneOptionDefaults)
	}
}

func mergeStringMap(base, overlay map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overlay {
		merged[k] = v
	}
	return merged
}

func removeOptionDefaults(values map[string]string, removed map[string]bool) map[string]string {
	kept := make(map[string]string, len(values))
	for k, v := range values {
		if !removed[k] {
			kept[k] = v
		}
	}
	return kept
}

func mergeOptionsSchemaByKey(base, city []ProviderOption) ([]ProviderOption, map[string]bool) {
	out := make([]ProviderOption, 0, len(base)+len(city))
	index := make(map[string]int, len(base)+len(city))
	pruned := make(map[string]bool)
	out = appendBaseOptions(out, index, base)
	out = appendCityOptions(out, index, pruned, city)
	return out, pruned
}

func appendBaseOptions(out []ProviderOption, index map[string]int, base []ProviderOption) []ProviderOption {
	for _, opt := range base {
		if opt.Key != "" {
			index[opt.Key] = len(out)
		}
		out = append(out, opt)
	}
	return out
}

func appendCityOptions(out []ProviderOption, index map[string]int, pruned map[string]bool, city []ProviderOption) []ProviderOption {
	for _, opt := range city {
		if opt.Omit {
			out = omitOption(out, index, opt.Key)
			if opt.Key != "" {
				pruned[opt.Key] = true
			}
			continue
		}
		out = appendOrReplaceOption(out, index, opt)
	}
	return out
}

func omitOption(out []ProviderOption, index map[string]int, key string) []ProviderOption {
	idx, ok := index[key]
	if !ok {
		return out
	}
	out = append(out[:idx], out[idx+1:]...)
	delete(index, key)
	for k, v := range index {
		if v > idx {
			index[k] = v - 1
		}
	}
	return out
}

func appendOrReplaceOption(out []ProviderOption, index map[string]int, opt ProviderOption) []ProviderOption {
	if idx, ok := index[opt.Key]; ok && opt.Key != "" {
		out[idx] = opt
		return out
	}
	if opt.Key != "" {
		index[opt.Key] = len(out)
	}
	return append(out, opt)
}

func optionKeysRemovedByReplacement(base, replacement []ProviderOption) map[string]bool {
	if len(base) == 0 {
		return nil
	}
	kept := make(map[string]bool, len(replacement))
	for _, opt := range replacement {
		if opt.Key != "" {
			kept[opt.Key] = true
		}
	}
	removed := make(map[string]bool)
	for _, opt := range base {
		if opt.Key != "" && !kept[opt.Key] {
			removed[opt.Key] = true
		}
	}
	return removed
}

// resolveProviderKind determines the canonical builtin provider name for a
// given provider name. If the name is a builtin, it returns itself. If
// it's a custom alias whose Command matches a builtin, it returns the
// builtin name. Otherwise returns the name as-is (no known builtin base).
//
// Limitation: wrapper aliases that use an intermediary launcher
// (e.g., command = "aimux", args = ["run", "gemini"]) are not resolved
// to the underlying builtin provider. The kind will be "aimux" rather
// than "gemini". Fixing this requires a deeper design decision about
// how to parse args for wrapped providers and is deferred.
func resolveProviderKind(name string, cityProviders map[string]ProviderSpec) string {
	builtins := BuiltinProviders()
	if _, ok := builtins[name]; ok {
		return name
	}
	if cityProviders != nil {
		if spec, ok := cityProviders[name]; ok && spec.Command != "" {
			if _, ok := builtins[spec.Command]; ok {
				return spec.Command
			}
		}
	}
	return name
}

// BuiltinFamily returns the built-in ancestor for a provider name,
// resolving the chain if the name refers to a custom provider with
// `base` set. Returns the name itself when it's a built-in, or "" when
// the name is fully custom with no built-in ancestor (including when
// chain resolution fails — callers should treat "" as "family
// undetermined" rather than silently widening the match).
//
// Runtime sites that branch on provider family (soft-escape interrupt,
// default submit, hook handler, skill-sink vendor) MUST consume this
// helper (or ResolvedProvider.BuiltinAncestor when available) instead
// of comparing the raw provider name. This lets a wrapped custom
// provider (e.g. [providers.my-fast-claude] base = "builtin:claude")
// be recognized as claude-family.
func BuiltinFamily(name string, cityProviders map[string]ProviderSpec) string {
	builtins := BuiltinProviders()
	if cityProviders != nil {
		if spec, ok := cityProviders[name]; ok {
			// A city provider with an explicit base declaration owns its
			// family identity, even when it shadows a built-in name.
			if spec.Base != nil {
				return builtinFamilyWithExplicitBase(name, spec, cityProviders)
			}
			// Phase A legacy auto-inheritance: no `base` declared. Same-name
			// shadowing and command-match both retain the legacy built-in family.
			return legacyBuiltinFamily(name, spec, builtins)
		}
	}
	// Direct built-in match when there is no city-level shadowing provider.
	if _, ok := builtins[name]; ok {
		return name
	}
	return ""
}

func builtinFamilyWithExplicitBase(name string, spec ProviderSpec, cityProviders map[string]ProviderSpec) string {
	if strings.TrimSpace(*spec.Base) == "" {
		return ""
	}
	resolved, err := ResolveProviderChain(name, spec, cityProviders)
	if err != nil {
		return ""
	}
	return resolved.BuiltinAncestor
}

func legacyBuiltinFamily(name string, spec ProviderSpec, builtins map[string]ProviderSpec) string {
	if _, ok := builtins[name]; ok {
		return name
	}
	if _, ok := builtins[spec.Command]; ok {
		return spec.Command
	}
	return ""
}

// detectProviderName scans PATH for known built-in provider binaries.
// Returns the first found in priority order (see BuiltinProviderOrder).
func detectProviderName(lookPath LookPathFunc) (string, error) {
	builtins := BuiltinProviders()
	order := BuiltinProviderOrder()
	for _, name := range order {
		spec := builtins[name]
		if _, err := lookPath(pathCheckBinary(spec)); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("no supported agent CLI found in PATH (looked for: %s)", strings.Join(order, ", "))
}

// specToResolved converts a ProviderSpec to a ResolvedProvider.
func specToResolved(name string, spec *ProviderSpec) *ResolvedProvider {
	rp := newResolvedProvider(name, spec)
	rp.OptionsSchema = deepCopyProviderOptions(spec.OptionsSchema)
	if rp.InstructionsFile == "" {
		rp.InstructionsFile = "AGENTS.md"
	}
	var inferredDefaults map[string]string
	rp.Args, inferredDefaults = resolvedProviderArgs(spec)
	rp.EffectiveDefaults = resolvedProviderDefaults(spec, rp.OptionsSchema, inferredDefaults)
	copyResolvedProviderCollections(rp, spec)
	return rp
}

func newResolvedProvider(name string, spec *ProviderSpec) *ResolvedProvider {
	return &ResolvedProvider{
		Command:       spec.Command,
		PromptMode:    spec.PromptMode,
		PromptFlag:    spec.PromptFlag,
		ResumeFlag:    spec.ResumeFlag,
		ResumeStyle:   spec.ResumeStyle,
		ResumeCommand: spec.ResumeCommand,
		SessionIDFlag: spec.SessionIDFlag,
		ResolvedProviderTransport: ResolvedProviderTransport{
			Name:        name,
			SupportsACP: derefBool(spec.SupportsACP),
			ACPCommand:  spec.ACPCommand,
		},
		ResolvedProviderOptions: ResolvedProviderOptions{
			TitleModel: spec.TitleModel,
		},
		ResolvedProviderState: ResolvedProviderState{
			ReadyDelayMs:           spec.ReadyDelayMs,
			ReadyPromptPrefix:      spec.ReadyPromptPrefix,
			EmitsPermissionWarning: derefBool(spec.EmitsPermissionWarning),
			SupportsHooks:          derefBool(spec.SupportsHooks),
			InstructionsFile:       spec.InstructionsFile,
		},
	}
}

func resolvedProviderArgs(spec *ProviderSpec) ([]string, map[string]string) {
	args := cloneNonEmptyStrings(spec.Args)
	if len(spec.OptionsSchema) == 0 || len(args) == 0 {
		return args, nil
	}
	inferredDefaults := cloneStringMap(spec.OptionDefaults)
	allFlags := CollectAllSchemaFlags(spec.OptionsSchema)
	args = stripArgsSlice(args, allFlags, spec.OptionsSchema, inferredDefaults)
	return args, inferredDefaults
}

func resolvedProviderDefaults(spec *ProviderSpec, schema []ProviderOption, inferred map[string]string) map[string]string {
	if inferred == nil {
		return ComputeEffectiveDefaults(schema, spec.OptionDefaults, nil)
	}
	return ComputeEffectiveDefaults(schema, inferred, nil)
}

func copyResolvedProviderCollections(rp *ResolvedProvider, spec *ProviderSpec) {
	if len(spec.ProcessNames) > 0 {
		rp.ProcessNames = cloneStrings(spec.ProcessNames)
	}
	if len(spec.Env) > 0 {
		rp.Env = cloneStringMap(spec.Env)
	}
	if len(spec.PermissionModes) > 0 {
		rp.PermissionModes = cloneStringMap(spec.PermissionModes)
	}
	if len(spec.PrintArgs) > 0 {
		rp.PrintArgs = cloneStrings(spec.PrintArgs)
	}
	rp.ACPArgs = cloneStrings(spec.ACPArgs)
}

func cloneNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return cloneStrings(values)
}

// AgentHasHooks reports whether an agent has provider hooks installed
// (either auto-installed or manually). The determination considers:
//
//  1. Explicit override: agent.HooksInstalled is set → use that value.
//  2. Claude-family always has hooks (via --settings override).
//  3. Provider name appears in the resolved install_agent_hooks list.
//  4. Otherwise: no hooks.
//
// cityProviders is consulted via BuiltinFamily so a wrapped custom
// provider (e.g. [providers.claude-max] base = "builtin:claude") is
// recognized as claude-family and gets the same default behavior as
// literal "claude". Passing nil falls back to raw name comparison and
// is only correct when the caller is certain no wrapped alias is in
// play.
func AgentHasHooks(agent *Agent, ws *Workspace, providerName string, cityProviders map[string]ProviderSpec) bool {
	// 1. Explicit override wins.
	if agent.HooksInstalled != nil {
		return *agent.HooksInstalled
	}
	// 2. Claude-family always has hooks via --settings. Use BuiltinFamily
	//    so wrapped custom providers (e.g. claude-max with
	//    base = "builtin:claude") are correctly recognized.
	if BuiltinFamily(providerName, cityProviders) == "claude" {
		return true
	}
	// 3. Check install_agent_hooks (agent-level overrides workspace-level).
	installHooks := ResolveInstallHooks(agent, ws)
	for _, h := range installHooks {
		if h == providerName {
			return true
		}
	}
	return false
}

// mergeAgentOverrides applies non-zero agent-level fields on top of the
// resolved provider. Env merges additively (agent keys add to / override
// base keys). All other fields replace when set.
func mergeAgentOverrides(rp *ResolvedProvider, agent *Agent) {
	mergeAgentProviderFields(rp, agent)
	mergeAgentOverrideMaps(rp, agent)
}

func mergeAgentProviderFields(rp *ResolvedProvider, agent *Agent) {
	mergeAgentCoreFields(rp, agent)
	mergeAgentLifecycleFields(rp, agent)
}

func mergeAgentCoreFields(rp *ResolvedProvider, agent *Agent) {
	if len(agent.Args) > 0 {
		rp.Args = cloneStrings(agent.Args)
	}
	if agent.PromptMode != "" {
		rp.PromptMode = agent.PromptMode
	}
	if agent.PromptFlag != "" {
		rp.PromptFlag = agent.PromptFlag
	}
	if agent.ReadyDelayMs != nil {
		rp.ReadyDelayMs = *agent.ReadyDelayMs
	}
}

func mergeAgentLifecycleFields(rp *ResolvedProvider, agent *Agent) {
	if agent.ReadyPromptPrefix != "" {
		rp.ReadyPromptPrefix = agent.ReadyPromptPrefix
	}
	if len(agent.ProcessNames) > 0 {
		rp.ProcessNames = make([]string, len(agent.ProcessNames))
		copy(rp.ProcessNames, agent.ProcessNames)
	}
	if agent.EmitsPermissionWarning != nil {
		rp.EmitsPermissionWarning = *agent.EmitsPermissionWarning
	}
	if agent.ResumeCommand != "" {
		rp.ResumeCommand = agent.ResumeCommand
	}
}

func mergeAgentOverrideMaps(rp *ResolvedProvider, agent *Agent) {
	if len(agent.Env) > 0 {
		if rp.Env == nil {
			rp.Env = make(map[string]string, len(agent.Env))
		}
		for k, v := range agent.Env {
			rp.Env[k] = v
		}
	}
	if len(agent.OptionDefaults) > 0 {
		if rp.EffectiveDefaults == nil {
			rp.EffectiveDefaults = make(map[string]string)
		}
		for k, v := range agent.OptionDefaults {
			rp.EffectiveDefaults[k] = v
		}
	}
}

// resolvedChainToSpec folds a chain-resolved ResolvedProvider back into
// a ProviderSpec. Used by lookupProvider so downstream callers (agent
// merge, specToResolved) see the inherited fields from the chain walk.
// Preserves the original leaf spec's fields that ResolvedProvider
// doesn't carry (DisplayName, PathCheck).
func resolvedChainToSpec(r ResolvedProvider, leaf ProviderSpec) ProviderSpec {
	out := leaf
	applyResolvedCommandFields(&out, r)
	applyResolvedCapabilities(&out, r, leaf)
	applyResolvedSessionFields(&out, r)
	applyResolvedCollections(&out, r)
	applyResolvedDefaults(&out, r)
	return out
}

func applyResolvedCommandFields(out *ProviderSpec, r ResolvedProvider) {
	out.Command = r.Command
	out.Args = cloneIfNonNil(r.Args)
	if r.PromptMode != "" {
		out.PromptMode = r.PromptMode
	}
	if r.PromptFlag != "" {
		out.PromptFlag = r.PromptFlag
	}
	if r.ReadyDelayMs != 0 {
		out.ReadyDelayMs = r.ReadyDelayMs
	}
	if r.ReadyPromptPrefix != "" {
		out.ReadyPromptPrefix = r.ReadyPromptPrefix
	}
	if r.ProcessNames != nil {
		out.ProcessNames = cloneStrings(r.ProcessNames)
	}
}

func cloneIfNonNil(values []string) []string {
	if values == nil {
		return nil
	}
	return cloneStrings(values)
}

func applyResolvedCapabilities(out *ProviderSpec, r ResolvedProvider, leaf ProviderSpec) {
	if leaf.EmitsPermissionWarning == nil && providerBoolFieldSet(r, "emits_permission_warning") {
		v := r.EmitsPermissionWarning
		out.EmitsPermissionWarning = &v
	}
	if leaf.SupportsACP == nil && providerBoolFieldSet(r, "supports_acp") {
		v := r.SupportsACP
		out.SupportsACP = &v
	}
	if leaf.SupportsHooks == nil && providerBoolFieldSet(r, "supports_hooks") {
		v := r.SupportsHooks
		out.SupportsHooks = &v
	}
}

func applyResolvedSessionFields(out *ProviderSpec, r ResolvedProvider) {
	applyResolvedResumeFields(out, r)
	applyResolvedIdentityFields(out, r)
}

func applyResolvedResumeFields(out *ProviderSpec, r ResolvedProvider) {
	if r.InstructionsFile != "" {
		out.InstructionsFile = r.InstructionsFile
	}
	if r.ResumeFlag != "" {
		out.ResumeFlag = r.ResumeFlag
	}
	if r.ResumeStyle != "" {
		out.ResumeStyle = r.ResumeStyle
	}
	if r.ResumeCommand != "" {
		out.ResumeCommand = r.ResumeCommand
	}
}

func applyResolvedIdentityFields(out *ProviderSpec, r ResolvedProvider) {
	if r.SessionIDFlag != "" {
		out.SessionIDFlag = r.SessionIDFlag
	}
	if r.TitleModel != "" {
		out.TitleModel = r.TitleModel
	}
	if r.ACPCommand != "" {
		out.ACPCommand = r.ACPCommand
	}
	if r.ACPArgs != nil {
		out.ACPArgs = cloneStrings(r.ACPArgs)
	}
}

func applyResolvedCollections(out *ProviderSpec, r ResolvedProvider) {
	if r.PrintArgs != nil {
		out.PrintArgs = cloneStrings(r.PrintArgs)
	}
	if r.Env != nil {
		out.Env = cloneStringMap(r.Env)
	}
	if r.PermissionModes != nil {
		out.PermissionModes = cloneStringMap(r.PermissionModes)
	}
	if r.OptionsSchema != nil {
		out.OptionsSchema = deepCopyProviderOptions(r.OptionsSchema)
	}
}

func applyResolvedDefaults(out *ProviderSpec, r ResolvedProvider) {
	if r.EffectiveDefaults != nil {
		if out.OptionDefaults == nil {
			out.OptionDefaults = make(map[string]string, len(r.EffectiveDefaults))
		}
		for k, v := range r.EffectiveDefaults {
			if _, ok := out.OptionDefaults[k]; !ok {
				out.OptionDefaults[k] = v
			}
		}
	}
}

func providerBoolFieldSet(r ResolvedProvider, field string) bool {
	if r.Provenance.FieldLayer == nil {
		return false
	}
	_, ok := r.Provenance.FieldLayer[field]
	return ok
}
