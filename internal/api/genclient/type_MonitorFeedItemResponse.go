package genclient

type monitorFeedItemExtra struct {
	AttachedBeadId     *string `json:"attached_bead_id,omitempty"`
	DetailAvailable    *bool   `json:"detail_available,omitempty"`
	LogicalBeadId      *string `json:"logical_bead_id,omitempty"`
	RootBeadId         *string `json:"root_bead_id,omitempty"`
	RootStoreRef       *string `json:"root_store_ref,omitempty"`
	RunDetailAvailable *bool   `json:"run_detail_available,omitempty"`
}

// MonitorFeedItemResponse defines model for MonitorFeedItemResponse.
type MonitorFeedItemResponse struct {
	Id         string  `json:"id"`
	Type       string  `json:"type"`
	Title      string  `json:"title"`
	Status     string  `json:"status"`
	Target     string  `json:"target"`
	ScopeKind  string  `json:"scope_kind"`
	ScopeRef   string  `json:"scope_ref"`
	StartedAt  string  `json:"started_at"`
	UpdatedAt  string  `json:"updated_at"`
	BeadId     *string `json:"bead_id,omitempty"`
	WorkflowId *string `json:"workflow_id,omitempty"`
	StoreRef   *string `json:"store_ref,omitempty"`
	monitorFeedItemExtra
}

func init() {
	var p MonitorFeedItemResponse
	_ = p.monitorFeedItemExtra
}
