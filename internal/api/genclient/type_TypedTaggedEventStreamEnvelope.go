package genclient

import "encoding/json"

// TypedTaggedEventStreamEnvelope Discriminated union of supervisor event stream envelopes. Each variant constrains the envelope type and payload schema together and includes the source city.
type TypedTaggedEventStreamEnvelope struct {
	union json.RawMessage
}

func init() {
	var p TypedTaggedEventStreamEnvelope
	_ = p.union
}
