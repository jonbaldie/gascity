package genclient

import "encoding/json"

// SessionStreamCommonEvent Non-message events emitted on the session SSE stream: activity transitions, pending interactions, and keepalive heartbeats. The concrete variant is identified by the SSE event name.
type SessionStreamCommonEvent struct {
	union json.RawMessage
}

func init() {
	var p SessionStreamCommonEvent
	_ = p.union
}
