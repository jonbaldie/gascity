package genclient

type sessionResponseStatus struct {
	ActiveBead             *string `json:"active_bead,omitempty"`
	Activity               *string `json:"activity,omitempty"`
	Alias                  *string `json:"alias,omitempty"`
	ConfiguredNamedSession *bool   `json:"configured_named_session,omitempty"`
	ContextPct             *int64  `json:"context_pct,omitempty"`
	ContextWindow          *int64  `json:"context_window,omitempty"`
	DisplayName            *string `json:"display_name,omitempty"`
}

type sessionResponseMeta struct {
	LastActive             *string                 `json:"last_active,omitempty"`
	LastOutput             *string                 `json:"last_output,omitempty"`
	Metadata               *map[string]string      `json:"metadata,omitempty"`
	Options                *map[string]string      `json:"options,omitempty"`
	Reason                 *string                 `json:"reason,omitempty"`
	SubmissionCapabilities *SubmissionCapabilities `json:"submission_capabilities,omitempty"`
	Kind                   *string                 `json:"kind,omitempty"`
}

// SessionResponse defines model for SessionResponse.
type SessionResponse struct {
	Id          string  `json:"id"`
	State       string  `json:"state"`
	Running     bool    `json:"running"`
	Attached    bool    `json:"attached"`
	Provider    string  `json:"provider"`
	SessionName string  `json:"session_name"`
	Template    string  `json:"template"`
	Title       string  `json:"title"`
	Pool        *string `json:"pool,omitempty"`
	Rig         *string `json:"rig,omitempty"`
	Model       *string `json:"model,omitempty"`
	CreatedAt   string  `json:"created_at"`
	sessionResponseStatus
	sessionResponseMeta
}

func init() {
	var p SessionResponse
	_ = p.sessionResponseStatus
	_ = p.sessionResponseMeta
}
