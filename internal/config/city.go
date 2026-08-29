package config

type cityBackends struct {
	Beads BeadsConfig `toml:"beads,omitempty"`
	// Session configures the session provider backend.
	Session SessionConfig `toml:"session,omitempty"`
	// Mail configures the mail provider backend.
	Mail MailConfig `toml:"mail,omitempty"`
	// Events configures the events provider backend.
	Events EventsConfig `toml:"events,omitempty"`
	// Dolt configures optional dolt server connection overrides.
	Dolt DoltConfig `toml:"dolt,omitempty"`
	// Formulas configures formula directory settings.
	Formulas FormulasConfig `toml:"formulas,omitempty"`
	// Daemon configures controller daemon settings.
	Daemon DaemonConfig `toml:"daemon,omitempty"`
	// Orders configures order settings (skip list).
	Orders OrdersConfig `toml:"orders,omitempty"`
	// API configures the optional HTTP API server.
	API APIConfig `toml:"api,omitempty"`
	// ChatSessions configures chat session behavior (auto-suspend).
	ChatSessions ChatSessionsConfig `toml:"chat_sessions,omitempty"`
	// SessionSleep configures idle sleep policy defaults for managed sessions.
	SessionSleep SessionSleepConfig `toml:"session_sleep,omitempty"`
	// Convergence configures convergence loop limits.
	Convergence ConvergenceConfig `toml:"convergence,omitempty"`
}

type cityDefaults struct {
	// Services declares workspace-owned HTTP services mounted on the
	// controller edge under /svc/{name}.
	Services []Service `toml:"service,omitempty"`
	// AgentDefaults provides city-level defaults for agents that don't
	// override them (canonical TOML key: agent_defaults). The runtime
	// currently applies default_sling_formula and append_fragments; the
	// attachment-list fields remain tombstones, and the other fields are
	// parsed/composed but not yet inherited automatically.
	AgentDefaults AgentDefaults `toml:"agent_defaults,omitempty"`
	// AgentsDefaults is a temporary compatibility alias for [agent_defaults].
	// Parse/load normalize it into AgentDefaults and prefer [agent_defaults]
	// when both tables are present.
	AgentsDefaults AgentDefaults `toml:"agents,omitempty" jsonschema:"-"`
	// LoadWarnings accumulates non-fatal warnings discovered while expanding
	// imported packs so LoadWithIncludes can surface them through provenance.
	// Runtime-only — not persisted to TOML or JSON.
	LoadWarnings []string `toml:"-" json:"-"`
	// ResolvedWorkspaceName is the effective city name derived from the
	// config file path when workspace.name is omitted. Runtime-only.
	ResolvedWorkspaceName string `toml:"-" json:"-"`
	// ResolvedWorkspacePrefix is the effective HQ prefix after applying site
	// binding and declared config. Runtime-only.
	ResolvedWorkspacePrefix string `toml:"-" json:"-"`

	// FormulaLayers holds the resolved formula directories per scope.
	// Populated during pack expansion in LoadWithIncludes. Not from TOML.
}

type cityPackDirs struct {
	FormulaLayers FormulaLayers `toml:"-" json:"-"`
	// PackDirs is the ordered, deduplicated list of pack directories
	// from all loaded city packs (includes resolved). Consumers derive
	// resource-specific search paths by scanning subdirectories:
	//   prompts/shared/  — shared prompt templates
	//   formulas/        — formula definitions
	// Populated during pack expansion. Not from TOML.
	PackDirs []string `toml:"-" json:"-"`
	// PackGraphOnlyDirs is the city pack closure rooted at workspace.includes,
	// including nested pack.includes and nested imports reached from those
	// packs, ordered low→high precedence for MCP resolution.
	// Runtime-only — not persisted to TOML or JSON.
	PackGraphOnlyDirs []string `toml:"-" json:"-"`
	// ExplicitImportPackDirs is the ordered low→high city-level explicit-import
	// pack closure used by MCP resolution. Runtime-only.
	ExplicitImportPackDirs []string `toml:"-" json:"-"`
	// ImplicitImportPackDirs is the ordered low→high city-level non-bootstrap
	// implicit-import closure used by MCP resolution. Runtime-only.
	ImplicitImportPackDirs []string `toml:"-" json:"-"`
	// BootstrapImportPackDirs is the ordered low→high bootstrap implicit-import
	// closure used by MCP resolution. Runtime-only.
	BootstrapImportPackDirs []string `toml:"-" json:"-"`
	// RigPackDirs maps rig name to its ordered pack directories.
	// Used when rig packs differ from city packs.
	// Populated during pack expansion. Not from TOML.
	RigPackDirs map[string][]string `toml:"-" json:"-"`
	// RigPackGraphOnlyDirs maps rig name to the rig's pack closure rooted at
	// rig.includes, including nested pack.includes and nested imports reached
	// from those packs, ordered low→high precedence for MCP resolution.
	// Runtime-only.
	RigPackGraphOnlyDirs map[string][]string `toml:"-" json:"-"`
	// RigImportPackDirs maps rig name to the rig's explicit-import closure,
	// ordered low→high precedence for MCP resolution. Runtime-only.
	RigImportPackDirs map[string][]string `toml:"-" json:"-"`
	// PackOverlayDirs is the ordered list of overlay/ directories
	// from all loaded city packs. Contents are copied to each agent's
	// workdir during startup (before the agent's own OverlayDir).
	// Populated during pack expansion. Not from TOML.
	PackOverlayDirs []string `toml:"-" json:"-"`
	// RigOverlayDirs maps rig name to its ordered overlay directories
	// from rig packs. Merged with PackOverlayDirs during agent build.
	// Populated during pack expansion. Not from TOML.
	RigOverlayDirs map[string][]string `toml:"-" json:"-"`
	// PackGlobals holds resolved [global] sections from city-level packs.
	// City-level globals apply to ALL agents. Populated during pack expansion.
	PackGlobals []ResolvedPackGlobal `toml:"-" json:"-"`
	// RigPackGlobals maps rig name to resolved [global] sections from
	// rig-level packs. Rig globals apply only to that rig's agents.
	RigPackGlobals map[string][]ResolvedPackGlobal `toml:"-" json:"-"`
	// PackCommands holds convention-discovered pack commands composed
	// during city expansion. Runtime-only.
	PackCommands []DiscoveredCommand `toml:"-" json:"-"`
	// PackDoctors holds convention-discovered pack doctor checks composed
	// during city and rig expansion. Runtime-only.
}

type cityPackCatalog struct {
	PackDoctors []DiscoveredDoctor `toml:"-" json:"-"`
	// PackSkills holds binding-qualified shared skill catalogs composed
	// from city-level imported packs. Runtime-only.
	PackSkills []DiscoveredSkillCatalog `toml:"-" json:"-"`
	// PackSkillsDir holds the current city pack's shared skills catalog root.
	// Runtime-only — not persisted to TOML or JSON.
	PackSkillsDir string `toml:"-" json:"-"`
	// PackMCPDir holds the current city pack's shared MCP catalog root.
	// Runtime-only — not persisted to TOML or JSON.
	PackMCPDir string `toml:"-" json:"-"`
	// RigPackSkills maps rig name to the binding-qualified shared skill
	// catalogs composed from that rig's imports. Runtime-only.
	RigPackSkills map[string][]DiscoveredSkillCatalog `toml:"-" json:"-"`
	// ImplicitImportBindings records which city-level import bindings were
	// injected from ~/.gc/implicit-import.toml. Runtime-only.
	ImplicitImportBindings map[string]bool `toml:"-" json:"-"`
	// BootstrapImportBindings records which implicit-import bindings are
	// bootstrap-managed. Runtime-only.
	BootstrapImportBindings map[string]bool `toml:"-" json:"-"`
	// ExplicitImportMCPBindings records the city-level explicit-import binding
	// that currently owns each MCP pack dir after precedence flattening.
	// Runtime-only.
	ExplicitImportMCPBindings map[string]string `toml:"-" json:"-"`
	// ImplicitImportMCPBindings records the city-level non-bootstrap implicit
	// binding that currently owns each MCP pack dir after precedence
	// flattening. Runtime-only.
	ImplicitImportMCPBindings map[string]string `toml:"-" json:"-"`
	// BootstrapImportMCPBindings records the bootstrap implicit-import binding
	// that currently owns each MCP pack dir after precedence flattening.
	// Runtime-only.
	BootstrapImportMCPBindings map[string]string `toml:"-" json:"-"`
	// RigImportMCPBindings records, per rig, the rig-import binding that
	// currently owns each MCP pack dir after precedence flattening.
	// Runtime-only.
	RigImportMCPBindings map[string]map[string]string `toml:"-" json:"-"`
	// DefaultRigImports holds the canonical [defaults.rig.imports] entries
	// declared by the city root pack. Runtime-only.
	DefaultRigImports map[string]Import `toml:"-" json:"-"`
	// DefaultRigImportOrder preserves declaration order for
	// [defaults.rig.imports]. Runtime-only.
	DefaultRigImportOrder []string `toml:"-" json:"-"`
	// ResolvedProviders is the eager-resolution cache populated by
	// BuildResolvedProviderCache after compose + patch. Runtime-only.
	ResolvedProviders map[string]ResolvedProvider `toml:"-" json:"-"`
}

// City is the top-level configuration for a Gas City instance.
// Parsed from city.toml at the root of a city directory.
type City struct {
	// Include lists config fragment files to merge into this config.
	// Processed by LoadWithIncludes; not recursive (fragments cannot include).
	Include []string `toml:"include,omitempty"`
	// Workspace holds city-level metadata (name, default provider).
	Workspace Workspace `toml:"workspace"`
	// Providers defines named provider presets for agent startup.
	Providers map[string]ProviderSpec `toml:"providers,omitempty"`
	// Packs defines named remote pack sources fetched via git (V1 mechanism).
	Packs map[string]PackSource `toml:"packs,omitempty"`
	// Imports defines named pack imports (V2 mechanism). Each key is a
	// binding name; the value specifies the source and optional version,
	// export, and transitive controls. Processed during ExpandCityPacks.
	Imports map[string]Import `toml:"imports,omitempty"`
	// Agents lists all configured agents in this city.
	Agents []Agent `toml:"agent"`
	// NamedSessions lists canonical alias-backed sessions built from
	// reusable agent templates.
	NamedSessions []NamedSession `toml:"named_session,omitempty"`
	// Rigs lists external projects registered in the city.
	Rigs []Rig `toml:"rigs,omitempty"`
	// Patches holds targeted modifications applied after fragment merge.
	Patches Patches `toml:"patches,omitempty"`
	// Beads configures the bead store backend.
	cityBackends
	cityDefaults
	cityPackDirs
	cityPackCatalog
}

func cityFieldAnchor(c *City) {
	if c == nil {
		return
	}
	_ = c.cityBackends
	_ = c.cityDefaults
	_ = c.cityPackDirs
	_ = c.cityPackCatalog
}
