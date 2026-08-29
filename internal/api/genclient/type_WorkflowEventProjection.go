package genclient

type workflowEventProjectionExtra struct {
	AttemptSummary  *WorkflowAttemptSummary `json:"attempt_summary,omitempty"`
	ChangedFields   *[]string               `json:"changed_fields"`
	RequiresResync  *bool                   `json:"requires_resync,omitempty"`
	WatchGeneration string                  `json:"watch_generation"`
}

// WorkflowEventProjection defines model for WorkflowEventProjection.
type WorkflowEventProjection struct {
	Type          string               `json:"type"`
	WorkflowId    string               `json:"workflow_id"`
	WorkflowSeq   int64                `json:"workflow_seq"`
	EventType     string               `json:"event_type"`
	EventSeq      int64                `json:"event_seq"`
	EventTs       string               `json:"event_ts"`
	ScopeKind     string               `json:"scope_kind"`
	ScopeRef      string               `json:"scope_ref"`
	RootBeadId    string               `json:"root_bead_id"`
	RootStoreRef  string               `json:"root_store_ref"`
	LogicalNodeId string               `json:"logical_node_id"`
	Bead          WorkflowBeadResponse `json:"bead"`
	workflowEventProjectionExtra
}

func init() {
	var p WorkflowEventProjection
	_ = p.workflowEventProjectionExtra
}
