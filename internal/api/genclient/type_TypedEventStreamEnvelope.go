package genclient

import "encoding/json"

// TypedEventStreamEnvelope Discriminated union of city event stream envelopes. Each variant constrains the envelope type and payload schema together.
type TypedEventStreamEnvelope struct {
	union json.RawMessage
}

func init() {
	var p TypedEventStreamEnvelope
	_ = p.union
}
