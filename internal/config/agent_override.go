package config

// AgentOverridePrompt contains command and prompt overrides for a rig agent.
type AgentOverridePrompt struct {
	Pool *PoolOverride `toml:"pool,omitempty"`
	// Env adds or overrides environment variables.
	EnvRemove []string `toml:"env_remove,omitempty"`
	// PreStart overrides the agent's pre_start commands.
	PreStart []string `toml:"pre_start,omitempty"`
	// PromptTemplate overrides the prompt template path.
	// Relative paths resolve against the city directory.
	Session *string `toml:"session,omitempty"`
	// Provider overrides the provider name.
	Nudge *string `toml:"nudge,omitempty"`
	// IdleTimeout overrides the idle timeout duration string (e.g., "30s", "5m", "1h").
	IdleTimeout *string `toml:"idle_timeout,omitempty"`
	// SleepAfterIdle overrides idle sleep policy for this agent. Accepts a
	// duration string (e.g., "30s") or "off".
	SleepAfterIdle *string `toml:"sleep_after_idle,omitempty"`
	// InstallAgentHooks overrides the agent's install_agent_hooks list.
	InstallAgentHooks []string `toml:"install_agent_hooks,omitempty"`
	// Skills is a tombstone field retained for v0.15.1 backwards
	// compatibility. Parsed for migration visibility, but attachment-list
	// fields are accepted but ignored by the active materializer.
	Skills []string `toml:"skills,omitempty"`
	// MCP is a tombstone field retained for v0.15.1 backwards compatibility.
	// Parsed for migration visibility, but attachment-list fields are
	// accepted but ignored by the active materializer.
	MCP []string `toml:"mcp,omitempty"`
	// HooksInstalled overrides automatic hook detection.
	HooksInstalled *bool `toml:"hooks_installed,omitempty"`
	// InjectAssignedSkills overrides Agent.InjectAssignedSkills
	// (see that field for semantics).
}

// AgentOverrideHooks contains hook and lifecycle overrides for a rig agent.
type AgentOverrideHooks struct {
	InjectAssignedSkills *bool `toml:"inject_assigned_skills,omitempty"`
	// SessionSetup overrides the agent's session_setup commands.
	SessionSetup []string `toml:"session_setup,omitempty"`
	// SessionSetupScript overrides the agent's session_setup_script path.
	// Relative paths resolve against the declaring config file's directory
	// (pack-safe). Paths prefixed with "//" resolve against the city root.
	SessionSetupScript *string `toml:"session_setup_script,omitempty"`
	// SessionLive overrides the agent's session_live commands.
	SessionLive []string `toml:"session_live,omitempty"`
	// OverlayDir overrides the agent's overlay_dir path. Copies contents
	// additively into the agent's working directory at startup.
	// Relative paths resolve against the city directory.
	OverlayDir *string `toml:"overlay_dir,omitempty"`
	// DefaultSlingFormula overrides the default sling formula.
	DefaultSlingFormula *string `toml:"default_sling_formula,omitempty"`
	// InjectFragments overrides the agent's inject_fragments list.
	InjectFragments []string `toml:"inject_fragments,omitempty"`
	// AppendFragments appends named template fragments to this agent's rendered
	// prompt. It is the V2 spelling for per-agent fragment selection.
	AppendFragments []string `toml:"append_fragments,omitempty"`
	// PreStartAppend appends commands to the agent's pre_start list
	// (instead of replacing). Applied after PreStart if both are set.
	PreStartAppend []string `toml:"pre_start_append,omitempty"`
	// SessionSetupAppend appends commands to the agent's session_setup list.
	SessionSetupAppend []string `toml:"session_setup_append,omitempty"`
	// SessionLiveAppend appends commands to the agent's session_live list.
	SessionLiveAppend []string `toml:"session_live_append,omitempty"`
	// InstallAgentHooksAppend appends to the agent's install_agent_hooks list.
}

// AgentOverrideMeta contains composition and scaling overrides for a rig agent.
type AgentOverrideMeta struct {
	InstallAgentHooksAppend []string `toml:"install_agent_hooks_append,omitempty"`
	// SkillsAppend is a tombstone field retained for v0.15.1 backwards
	// compatibility. Parsed for migration visibility, but attachment-list
	// fields are accepted but ignored by the active materializer.
	SkillsAppend []string `toml:"skills_append,omitempty"`
	// MCPAppend is a tombstone field retained for v0.15.1 backwards
	// compatibility. Parsed for migration visibility, but attachment-list
	// fields are accepted but ignored by the active materializer.
	MCPAppend []string `toml:"mcp_append,omitempty"`
	// Attach overrides the agent's attach setting.
	Attach *bool `toml:"attach,omitempty"`
	// DependsOn overrides the agent's dependency list.
	DependsOn []string `toml:"depends_on,omitempty"`
	// ResumeCommand overrides the agent's resume_command template.
	ResumeCommand *string `toml:"resume_command,omitempty"`
	// WakeMode overrides the agent's wake mode ("resume" or "fresh").
	WakeMode *string `toml:"wake_mode,omitempty" jsonschema:"enum=resume,enum=fresh"`
	// InjectFragmentsAppend appends to the agent's inject_fragments list.
	InjectFragmentsAppend []string `toml:"inject_fragments_append,omitempty"`
	// MaxActiveSessions overrides the agent-level cap on concurrent sessions.
	MinActiveSessions *int `toml:"min_active_sessions,omitempty"`
	// ScaleCheck overrides the shell command whose output reports new
	// unassigned session demand for bead-backed reconciliation.
	ScaleCheck *string `toml:"scale_check,omitempty"`
	// OptionDefaults adds or overrides provider option defaults for this agent.
	// Keys are option keys, values are choice values. Merges additively
	// (override keys win over existing agent keys).
	// Example: option_defaults = { model = "sonnet" }
	OptionDefaults map[string]string `toml:"option_defaults,omitempty"`
}

// AgentOverride modifies a pack-stamped agent for a specific rig.
// Uses pointer fields to distinguish "not set" from "set to zero value."
type AgentOverride struct {
	// Agent is the name of the pack agent to override (required).
	Agent string `toml:"agent" jsonschema:"required"`
	// Dir overrides the stamped dir (default: rig name).
	Dir *string `toml:"dir,omitempty"`
	// WorkDir overrides the agent's working directory without changing
	// its qualified identity or rig association.
	WorkDir *string `toml:"work_dir,omitempty"`
	// Scope overrides the agent's scope ("city" or "rig").
	Scope *string `toml:"scope,omitempty"`
	// Suspended sets the agent's suspended state.
	Suspended *bool `toml:"suspended,omitempty"`
	// Pool overrides legacy [pool] fields that map to session scaling.
	Env map[string]string `toml:"env,omitempty"`
	// EnvRemove lists env var keys to remove.
	Provider *string `toml:"provider,omitempty"`
	// StartCommand overrides the start command.
	StartCommand *string `toml:"start_command,omitempty"`
	// Nudge overrides the nudge text.
	PromptTemplate *string `toml:"prompt_template,omitempty"`
	// Session overrides the session transport ("acp").
	MaxActiveSessions *int `toml:"max_active_sessions,omitempty"`
	// MinActiveSessions overrides the minimum number of sessions to keep alive.
	AgentOverridePrompt
	AgentOverrideHooks
	AgentOverrideMeta
}

func agentOverrideFieldAnchor(o *AgentOverride) {
	if o == nil {
		return
	}
	_ = o.AgentOverridePrompt
	_ = o.AgentOverrideHooks
	_ = o.AgentOverrideMeta
}
