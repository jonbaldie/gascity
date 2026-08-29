package genclient

import "encoding/json"

// EventPayload defines model for EventPayload.
type EventPayload struct {
	union json.RawMessage
}

func init() {
	var p EventPayload
	_ = p.union
}
