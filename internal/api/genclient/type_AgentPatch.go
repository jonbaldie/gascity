package genclient

type agentPatchHooks struct {
	HooksInstalled          *bool     `json:"HooksInstalled"`
	InjectAssignedSkills    *bool     `json:"InjectAssignedSkills"`
	InjectFragments         *[]string `json:"InjectFragments"`
	InjectFragmentsAppend   *[]string `json:"InjectFragmentsAppend"`
	InstallAgentHooks       *[]string `json:"InstallAgentHooks"`
	InstallAgentHooksAppend *[]string `json:"InstallAgentHooksAppend"`
	MCP                     *[]string `json:"MCP"`
	MCPAppend               *[]string `json:"MCPAppend"`
	Skills                  *[]string `json:"Skills"`
	SkillsAppend            *[]string `json:"SkillsAppend"`
	OverlayDir              *string   `json:"OverlayDir"`
}

type agentPatchSession struct {
	Attach             *bool     `json:"Attach"`
	IdleTimeout        *string   `json:"IdleTimeout"`
	Nudge              *string   `json:"Nudge"`
	Session            *string   `json:"Session"`
	SessionLive        *[]string `json:"SessionLive"`
	SessionLiveAppend  *[]string `json:"SessionLiveAppend"`
	SessionSetup       *[]string `json:"SessionSetup"`
	SessionSetupAppend *[]string `json:"SessionSetupAppend"`
	SessionSetupScript *string   `json:"SessionSetupScript"`
	SleepAfterIdle     *string   `json:"SleepAfterIdle"`
	WakeMode           *string   `json:"WakeMode"`
}

type agentPatchMeta struct {
	AppendFragments     *[]string         `json:"AppendFragments"`
	DefaultSlingFormula *string           `json:"DefaultSlingFormula"`
	DependsOn           *[]string         `json:"DependsOn"`
	EnvRemove           *[]string         `json:"EnvRemove"`
	MinActiveSessions   *int64            `json:"MinActiveSessions"`
	OptionDefaults      map[string]string `json:"OptionDefaults"`
	Pool                PoolOverride      `json:"Pool"`
	PreStart            *[]string         `json:"PreStart"`
	PreStartAppend      *[]string         `json:"PreStartAppend"`
	ResumeCommand       *string           `json:"ResumeCommand"`
	ScaleCheck          *string           `json:"ScaleCheck"`
}

// AgentPatch defines model for AgentPatch.
type AgentPatch struct {
	Dir               string            `json:"Dir"`
	Name              string            `json:"Name"`
	Env               map[string]string `json:"Env"`
	Scope             *string           `json:"Scope"`
	Suspended         *bool             `json:"Suspended"`
	WorkDir           *string           `json:"WorkDir"`
	Provider          *string           `json:"Provider"`
	StartCommand      *string           `json:"StartCommand"`
	PromptTemplate    *string           `json:"PromptTemplate"`
	MaxActiveSessions *int64            `json:"MaxActiveSessions"`
	agentPatchHooks
	agentPatchSession
	agentPatchMeta
}

func init() {
	var p AgentPatch
	_ = p.agentPatchHooks
	_ = p.agentPatchSession
	_ = p.agentPatchMeta
}
