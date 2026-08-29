package genclient

type orderResponseExtra struct {
	CaptureOutput bool    `json:"capture_output"`
	Check         *string `json:"check,omitempty"`
	Description   *string `json:"description,omitempty"`
	Exec          *string `json:"exec,omitempty"`
	// Deprecated: this property has been marked as deprecated upstream, but no `x-deprecated-reason` was set
	Gate *string `json:"gate,omitempty"`
	On   *string `json:"on,omitempty"`
}

// OrderResponse defines model for OrderResponse.
type OrderResponse struct {
	Name       string  `json:"name"`
	Type       string  `json:"type"`
	ScopedName string  `json:"scoped_name"`
	Enabled    bool    `json:"enabled"`
	Formula    *string `json:"formula,omitempty"`
	Pool       *string `json:"pool,omitempty"`
	Rig        *string `json:"rig,omitempty"`
	Trigger    *string `json:"trigger,omitempty"`
	Schedule   *string `json:"schedule,omitempty"`
	Interval   *string `json:"interval,omitempty"`
	Timeout    *string `json:"timeout,omitempty"`
	TimeoutMs  int64   `json:"timeout_ms"`
	orderResponseExtra
}

func init() {
	var p OrderResponse
	_ = p.orderResponseExtra
}
