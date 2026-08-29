package genclient

type agentResponseExtra struct {
	ActiveBead        *string `json:"active_bead,omitempty"`
	Activity          *string `json:"activity,omitempty"`
	ContextPct        *int64  `json:"context_pct,omitempty"`
	ContextWindow     *int64  `json:"context_window,omitempty"`
	LastOutput        *string `json:"last_output,omitempty"`
	UnavailableReason *string `json:"unavailable_reason,omitempty"`
}

// AgentResponse defines model for AgentResponse.
type AgentResponse struct {
	Name        string       `json:"name"`
	State       string       `json:"state"`
	Running     bool         `json:"running"`
	Available   bool         `json:"available"`
	Suspended   bool         `json:"suspended"`
	Provider    *string      `json:"provider,omitempty"`
	Pool        *string      `json:"pool,omitempty"`
	Rig         *string      `json:"rig,omitempty"`
	Session     *SessionInfo `json:"session,omitempty"`
	Model       *string      `json:"model,omitempty"`
	Description *string      `json:"description,omitempty"`
	DisplayName *string      `json:"display_name,omitempty"`
	agentResponseExtra
}

func init() {
	var p AgentResponse
	_ = p.agentResponseExtra
}
