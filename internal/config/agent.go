package config

// AgentPrompt contains command and prompt settings for an agent.
type AgentPrompt struct {
	// Description is a human-readable description shown in the session creation UI.
	Description string `toml:"description,omitempty"`
	// PromptTemplate is the path to this agent's prompt template file.
	// Relative paths resolve against the city directory.
	PromptTemplate string `toml:"prompt_template,omitempty"`
	// PreStart is a list of shell commands run before session creation.
	// Commands run on the target filesystem: locally for tmux, inside the
	// pod/container for exec providers. Template variables are the same as
	// session_setup.
	PreStart []string `toml:"pre_start,omitempty"`
	// Nudge is text typed into the agent's tmux session after startup.
	// It is used for CLI agents that do not accept command-line prompts.
	Nudge string `toml:"nudge,omitempty"`
	// Session overrides the session transport for this agent.
	// "" (default) uses the city-level session provider (typically tmux).
	// "acp" uses the Agent Client Protocol (JSON-RPC over stdio).
	// The agent's resolved provider must have supports_acp = true.
	Session string `toml:"session,omitempty" jsonschema:"enum=acp"`
	// Args overrides the provider's default arguments.
	Args []string `toml:"args,omitempty"`
	// PromptMode controls how prompts are delivered: "arg", "flag", or "none".
	PromptMode string `toml:"prompt_mode,omitempty" jsonschema:"enum=arg,enum=flag,enum=none,default=arg"`
	// PromptFlag is the CLI flag used to pass prompts when prompt_mode is "flag".
	PromptFlag string `toml:"prompt_flag,omitempty"`
	// ReadyDelayMs is milliseconds to wait after launch before considering the agent ready.
	ReadyDelayMs *int `toml:"ready_delay_ms,omitempty" jsonschema:"minimum=0"`
	// ReadyPromptPrefix is the string prefix that indicates the agent is ready for input.
	ReadyPromptPrefix string `toml:"ready_prompt_prefix,omitempty"`
	// ProcessNames lists process names to look for when checking if the agent is running.
	ProcessNames []string `toml:"process_names,omitempty"`
	// EmitsPermissionWarning indicates whether the agent emits permission prompts that should be suppressed.
	EmitsPermissionWarning *bool `toml:"emits_permission_warning,omitempty"`
	// Env sets additional environment variables for the agent process.
	Env map[string]string `toml:"env,omitempty"`
	// OptionDefaults overrides the provider's effective schema defaults
	// for this agent. Keys are option keys, values are choice values.
	// Applied on top of the provider's OptionDefaults (agent keys win).
	// Example: option_defaults = { permission_mode = "plan", model = "sonnet" }
	OptionDefaults map[string]string `toml:"option_defaults,omitempty"`
	// MaxActiveSessions is the agent-level cap on concurrent sessions.
	// Nil means inherit from rig, then workspace, then unlimited.
	// Replaces pool.max.
}

// AgentScale contains scaling and lifecycle settings for an agent.
type AgentScale struct {
	// DrainTimeout is the maximum time to wait for a session to finish its
	// current work before force-killing it during scale-down. Duration string
	// (e.g., "5m", "30m", "1h"). Defaults to "5m".
	DrainTimeout string `toml:"drain_timeout,omitempty" jsonschema:"default=5m"`
	// OnBoot is a shell command template run once at controller startup for
	// this agent. If it contains Go template placeholders, gc expands them
	// using the same PathContext fields as work_dir and session_setup
	// (Agent, AgentBase, Rig, RigRoot, CityRoot, CityName) before running
	// the command.
	OnBoot string `toml:"on_boot,omitempty"`
	// OnDeath is a shell command template run when a session dies unexpectedly.
	// If it contains Go template placeholders, gc expands them using the same
	// PathContext fields as work_dir and session_setup (Agent, AgentBase,
	// Rig, RigRoot, CityRoot, CityName) before running the command.
	OnDeath string `toml:"on_death,omitempty"`
	// Namepool is the path to a plain text file with one name per line.
	// When set, sessions use names from the file as display aliases.
	Namepool string `toml:"namepool,omitempty"`
	// NamepoolNames holds names loaded from the Namepool file at config load
	// time. Not serialized to TOML.
	NamepoolNames []string `toml:"-"`
	// SlingQuery is the command template to route a bead to this session config.
	// If it contains Go template placeholders, gc expands them using the same
	// PathContext fields as work_dir and session_setup (Agent, AgentBase,
	// Rig, RigRoot, CityRoot, CityName) before replacing {} with the bead
	// ID. Used by gc sling to make a bead visible to the target's work_query.
	// The placeholder {} is replaced with the bead ID at runtime.
	// Default for all agents:
	// "bd update {} --set-metadata gc.routed_to=<qualified-name>".
	// Routing is metadata-based; sling stamps the target template and the
	// reconciler/scale_check paths decide when sessions are created.
	// Custom sling_query and work_query can be overridden independently.
	SlingQuery string `toml:"sling_query,omitempty"`
	// IdleTimeout is the maximum time an agent session can be inactive before
	// the controller kills and restarts it. Duration string (e.g., "15m", "1h").
	// Empty (default) disables idle checking.
	IdleTimeout string `toml:"idle_timeout,omitempty"`
	// SleepAfterIdle overrides idle sleep policy for this agent. Accepts a
	// duration string (e.g., "30s") or "off".
	SleepAfterIdle string `toml:"sleep_after_idle,omitempty"`
	// InstallAgentHooks overrides workspace-level install_agent_hooks for this agent.
	// When set, replaces (not adds to) the workspace default.
	SleepAfterIdleSource string `toml:"-" json:"-"`
	// PoolName is the template agent's qualified name, set during pool
	// expansion. Pool instances use this for gc.routed_to-based work
	// discovery (e.g., dog) rather than their concrete instance name (e.g., dog-1).
	PoolName string `toml:"-"`
	// BindingName is the name of the [imports.X] block that brought this
	// agent into scope. Empty for the city pack's own agents. Set during
	// V2 import expansion. Used to construct qualified names like
	// "gastown.mayor" or "proj/gastown.polecat".
	// Runtime-only — not persisted to TOML or JSON.
	BindingName string `toml:"-" json:"-"`
	// PackName is the pack.name of the pack that defined this agent.
	// Set during V2 import expansion.
	// Runtime-only — not persisted to TOML or JSON.
}

// AgentHooks contains startup hooks and compatibility attachment fields.
type AgentHooks struct {
	InstallAgentHooks []string `toml:"install_agent_hooks,omitempty"`
	// Skills is a tombstone field retained for v0.15.1 backwards
	// compatibility. Accepted during parse for migration visibility, but
	// attachment-list fields are accepted but ignored by the active
	// materializer.
	Skills []string `toml:"skills,omitempty"`
	// MCP is a tombstone field retained for v0.15.1 backwards compatibility.
	// Accepted during parse for migration visibility, but attachment-list
	// fields are accepted but ignored by the active materializer.
	MCP []string `toml:"mcp,omitempty"`
	// HooksInstalled overrides automatic hook detection. Set to true when hooks
	// are manually installed (e.g., merged into the project's own hook config)
	// and auto-installation via install_agent_hooks is not desired. When true,
	// the agent is treated as hook-enabled for startup behavior: no prime
	// instruction in beacon and no delayed nudge. Interacts with
	// install_agent_hooks — set this instead when hooks are pre-installed.
	HooksInstalled *bool `toml:"hooks_installed,omitempty"`
	// SessionSetup is a list of shell commands run after session creation.
	// Each command is a template string supporting placeholders:
	// {{.Session}}, {{.Agent}}, {{.AgentBase}}, {{.Rig}}, {{.RigRoot}},
	// {{.CityRoot}}, {{.CityName}}, {{.WorkDir}}.
	// Commands run in gc's process (not inside the agent session) via sh -c.
	SessionSetup []string `toml:"session_setup,omitempty"`
	// SessionSetupScript is the path to a script run after session_setup commands.
	// Relative paths resolve against the declaring config file's directory
	// (pack-safe). Paths prefixed with "//" resolve against the city root.
	// The script receives context via environment variables (GC_SESSION plus
	// existing GC_* vars).
	SessionSetupScript string `toml:"session_setup_script,omitempty"`
	// SessionLive is a list of shell commands that are safe to re-apply
	// without restarting the agent. Run at startup (after session_setup)
	// and re-applied on config change without triggering a restart.
	// Must be idempotent. Typical use: tmux theming, keybindings, status bars.
	// Same template placeholders as session_setup.
	SessionLive []string `toml:"session_live,omitempty"`
	// OverlayDir is a directory whose contents are recursively copied (additive)
	// into the agent's working directory at startup. Existing files are not
	// overwritten. Relative paths resolve against the declaring config file's
	// directory (pack-safe).
	OverlayDir string `toml:"overlay_dir,omitempty"`
	// SourceDir is the directory where this agent's config was defined.
	// Set during pack/fragment loading; empty for inline agents.
	// Runtime-only — not persisted to TOML or JSON.
	SourceDir string `toml:"-" json:"-"`
	// SharedSkills holds legacy derived attachment-list state for this agent.
	// Runtime-only compatibility data — not persisted to TOML or JSON, and
	// not consumed by the active skill materializer.
	SharedSkills []string `toml:"-" json:"-"`
	// SharedMCP holds legacy derived attachment-list state for this agent.
	// Runtime-only compatibility data — not persisted to TOML or JSON, and
	// not consumed by the active MCP materializer.
	SharedMCP []string `toml:"-" json:"-"`
	// SkillsDir is the agent-local private skills catalog root.
	// Runtime-only — not persisted to TOML or JSON.
	SkillsDir string `toml:"-" json:"-"`
	// MCPDir is the agent-local private MCP catalog root.
	// Runtime-only — not persisted to TOML or JSON.
	MCPDir string `toml:"-" json:"-"`
	// Implicit marks agents auto-generated from built-in providers.
	// These have pool min=0, max=-1 and are available as sling targets
	// even without an explicit [[agent]] entry in city.toml.
	// Runtime-only — not persisted to TOML or JSON.
}

// AgentMeta contains composition and runtime metadata for an agent.
type AgentMeta struct {
	Implicit bool `toml:"-" json:"-"`
	// Suspended prevents the reconciler from spawning this agent.
	Suspended bool `toml:"suspended,omitempty"`
	// Scope defines whether an agent is created once per city or once per rig.
	Scope string `toml:"scope,omitempty" jsonschema:"enum=city,enum=rig"`
	// DefaultSlingFormula is the formula name automatically applied via --on
	// when beads are slung to this agent, unless --no-formula is set.
	// Example: "mol-polecat-work"
	DefaultSlingFormula *string `toml:"default_sling_formula,omitempty"`
	// InheritedDefaultSlingFormula records the pack-scoped default formula for
	// agents loaded from imported packs. Runtime-only.
	InheritedDefaultSlingFormula *string `toml:"-" json:"-"`
	// InjectFragments lists named template fragments to append to this agent's
	// rendered prompt. Fragments come from shared template directories across
	// all loaded packs. Each name must match a {{ define "name" }} block.
	InjectFragments []string `toml:"inject_fragments,omitempty"`
	// AppendFragments is the V2 per-agent alias for prompt fragment injection.
	// It layers after InjectFragments and before inherited/default fragments.
	AppendFragments []string `toml:"append_fragments,omitempty"`
	// InheritedAppendFragments records pack-scoped append_fragments inherited
	// from an imported pack's [agent_defaults]. Runtime-only.
	InheritedAppendFragments []string `toml:"-" json:"-"`
	// InjectAssignedSkills controls whether gc appends an
	// "assigned skills" appendix to the agent's rendered prompt. The
	// appendix lists every skill visible to this agent, partitioned
	// into (assigned-to-you, shared-with-every-agent), so agents
	// sharing a scope-root sink can tell which skills are their
	// specialization vs which are the city-wide set.
	//
	// Pointer tri-state:
	//   nil   -> inherit: inject when the agent has a vendor sink
	//   *true -> explicitly inject (equivalent to the default)
	//   *false -> disable; the template is responsible for rendering
	//             any skill guidance itself
	InjectAssignedSkills *bool `toml:"inject_assigned_skills,omitempty"`
	// Attach controls whether the agent's session supports interactive
	// attachment (e.g., tmux attach). When false, the agent can use a
	// lighter runtime (subprocess instead of tmux). Defaults to true.
	Attach *bool `toml:"attach,omitempty"`
	// Fallback marks this agent as a fallback definition. During pack
	// composition, a non-fallback agent with the same name wins silently.
	// When two fallbacks collide, the first loaded (depth-first) wins.
	Fallback bool `toml:"fallback,omitempty"`
	// DependsOn lists agent names that must be awake before this agent wakes.
	// Used for dependency-ordered startup and shutdown. Validated for cycles
	// at config load time.
	DependsOn []string `toml:"depends_on,omitempty"`
	// ResumeCommand is the full shell command to run when resuming this agent.
	// Supports {{.SessionKey}} template variable. When set, takes precedence
	// over the provider's ResumeFlag/ResumeStyle. Example:
	//   "claude --resume {{.SessionKey}} --dangerously-skip-permissions"
	ResumeCommand string `toml:"resume_command,omitempty"`
	// WakeMode controls context freshness across sleep/wake cycles.
	// "resume" (default): reuse provider session key for conversation continuity.
	// "fresh": start a new provider session on every wake (polecat pattern).
	WakeMode string `toml:"wake_mode,omitempty" jsonschema:"enum=resume,enum=fresh"`
	// SleepAfterIdleSource records which config layer supplied SleepAfterIdle.
	// Runtime-only — not persisted to TOML or JSON.
	PackName string `toml:"-" json:"-"`
}

// Agent defines a configured agent in the city.
type Agent struct {
	// Name is the unique identifier for this agent.
	Name string `toml:"name" jsonschema:"required"`
	// Dir is the identity prefix for rig-scoped agents and the default
	// working directory when WorkDir is not set.
	Dir string `toml:"dir,omitempty"`
	// WorkDir overrides the session working directory without changing the
	// agent's qualified identity. Relative paths resolve against city root
	// and may use the same template placeholders as session_setup.
	WorkDir string `toml:"work_dir,omitempty"`
	// Provider names the provider preset to use for this agent.
	Provider string `toml:"provider,omitempty"`
	// StartCommand overrides the provider's command for this agent.
	StartCommand string `toml:"start_command,omitempty"`
	// MaxActiveSessions is the agent-level cap on concurrent sessions.
	// Nil means inherit from rig, then workspace, then unlimited.
	MaxActiveSessions *int `toml:"max_active_sessions,omitempty"`
	// MinActiveSessions is the minimum number of sessions to keep alive.
	// Agent-level only. Counts against rig/workspace caps. Replaces pool.min.
	MinActiveSessions *int `toml:"min_active_sessions,omitempty"`
	// ScaleCheck is a shell command template whose output reports new
	// unassigned session demand. In bead-backed reconciliation this is
	// additive: assigned work is resumed separately, and ScaleCheck reports
	// only how many new generic sessions to start, still bounded by all cap
	// levels. Legacy no-store evaluation continues to treat the output as
	// the desired session count. If it contains Go template placeholders, gc
	// expands them using the same PathContext fields as work_dir and
	// session_setup (Agent, AgentBase, Rig, RigRoot, CityRoot, CityName)
	// before running the command.
	ScaleCheck string `toml:"scale_check,omitempty"`
	// WorkQuery is the shell command template to find available work for this
	// agent. If it contains Go template placeholders, gc expands them using
	// the same PathContext fields as work_dir and session_setup (Agent,
	// AgentBase, Rig, RigRoot, CityRoot, CityName) before probe, hook, and
	// prompt-context execution. Used by gc hook and available in prompt
	// templates as {{.WorkQuery}}.
	// If unset, Gas City uses a three-tier default query:
	//   1. in_progress work assigned to this session/alias (crash recovery)
	//   2. ready work assigned to this session/alias (pre-assigned work)
	//   3. ready unassigned work with gc.routed_to=<qualified-name>
	// When the controller probes for demand without session context, only the
	// routed_to tier applies. Override to integrate with external task systems.
	WorkQuery string `toml:"work_query,omitempty"`
	AgentPrompt
	AgentScale
	AgentHooks
	AgentMeta
}

func agentFieldAnchor(a *Agent) {
	if a == nil {
		return
	}
	_ = a.AgentPrompt
	_ = a.AgentScale
	_ = a.AgentHooks
	_ = a.AgentMeta
}
