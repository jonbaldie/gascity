package api

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/sse"
	"github.com/gastownhall/gascity/internal/events"
)

// humaHandleEventList is the Huma-typed handler for GET /v0/events.
func (s *Server) humaHandleEventList(ctx context.Context, input *EventListInput) (*ListOutput[WireEvent], error) {
	bp := input.toBlockingParams()
	if isBlocking(bp) {
		waitForChange(ctx, s.state.EventProvider(), bp)
	}

	ep := s.state.EventProvider()
	if ep == nil {
		return &ListOutput[WireEvent]{
			Index: 0,
			Body:  ListBody[WireEvent]{Items: []WireEvent{}, Total: 0},
		}, nil
	}

	filter, err := eventListFilter(input)
	if err != nil {
		return nil, err
	}

	evts, err := ep.List(filter)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}

	wires := wireEventList(evts)
	index := s.latestIndex()
	limit := eventListLimit(input)
	if input.Cursor != "" {
		return eventCursorListOutput(wires, input.Cursor, limit, index), nil
	}

	return eventFullListOutput(wires, limit, index), nil
}

func eventListFilter(input *EventListInput) (events.Filter, error) {
	filter := events.Filter{
		Type:  input.Type,
		Actor: input.Actor,
	}
	duration, ok, err := parseEventSince(input.Since)
	if err != nil {
		return events.Filter{}, err
	}
	if ok {
		filter.Since = time.Now().Add(-duration)
	}
	return filter, nil
}

func wireEventList(evts []events.Event) []WireEvent {
	wires := make([]WireEvent, 0, len(evts))
	for _, event := range evts {
		wire, ok := toWireEvent(event)
		if ok {
			wires = append(wires, wire)
		}
	}
	return wires
}

func eventListLimit(input *EventListInput) int {
	// Apply the same ceiling used across other list endpoints so
	// `limit=1_000_000` cannot force a million-item serialization.
	limit := 100
	if input.Limit > 0 {
		limit = input.Limit
	}
	if limit > maxPaginationLimit {
		limit = maxPaginationLimit
	}
	return limit
}

func eventCursorListOutput(wires []WireEvent, cursor string, limit int, index uint64) *ListOutput[WireEvent] {
	page, total, nextCursor := paginate(wires, pageParams{
		Offset: decodeCursor(cursor),
		Limit:  limit,
	})
	if page == nil {
		page = []WireEvent{}
	}
	return &ListOutput[WireEvent]{
		Index: index,
		Body:  ListBody[WireEvent]{Items: page, Total: total, NextCursor: nextCursor},
	}
}

func eventFullListOutput(wires []WireEvent, limit int, index uint64) *ListOutput[WireEvent] {
	// Capture the full match count before truncating so clients can tell
	// how many items match versus fit the page.
	total := len(wires)
	if limit < len(wires) {
		wires = wires[:limit]
	}
	return &ListOutput[WireEvent]{
		Index: index,
		Body:  ListBody[WireEvent]{Items: wires, Total: total},
	}
}

func parseEventSince(value string) (time.Duration, bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, false, huma.Error400BadRequest("invalid since duration: " + err.Error())
	}
	return d, true, nil
}

// humaHandleEventEmit is the Huma-typed handler for POST /v0/events.
// Body validation (Type and Actor required) is enforced by struct tags
// on EventEmitInput.
func (s *Server) humaHandleEventEmit(_ context.Context, input *EventEmitInput) (*EventEmitOutput, error) {
	ep := s.state.EventProvider()
	if ep == nil {
		return nil, huma.Error503ServiceUnavailable("events not enabled")
	}

	ep.Record(events.Event{
		Type:    input.Body.Type,
		Actor:   input.Body.Actor,
		Subject: input.Body.Subject,
		Message: input.Body.Message,
	})

	resp := &EventEmitOutput{}
	resp.Body.Status = "recorded"
	return resp, nil
}

// checkEventStream is the precheck for GET /v0/events/stream. It runs before
// the response is committed so it can return proper HTTP errors.
func (s *Server) checkEventStream(_ context.Context, _ *EventStreamInput) error {
	if s.state.EventProvider() == nil {
		return huma.Error503ServiceUnavailable("events not enabled")
	}
	return nil
}

// streamEvents is the SSE streaming callback for GET /v0/events/stream. The
// precheck has already verified the event provider exists. This function
// creates a watcher and streams events until the context is canceled.
// Heartbeat events are sent every 15s to keep the connection alive.
func (s *Server) streamEvents(hctx huma.Context, input *EventStreamInput, send sse.Sender) {
	ctx := hctx.Context()
	ep := s.state.EventProvider()
	afterSeq := input.resolveAfterSeq()
	watcher, err := ep.Watch(ctx, afterSeq)
	if err != nil {
		log.Printf("api: events-stream: Watch failed after_seq=%d: %v", afterSeq, err)
		return
	}
	defer watcher.Close() //nolint:errcheck

	keepalive := time.NewTicker(sseKeepalive)
	defer keepalive.Stop()

	ch := make(chan eventStreamResult, 1)
	queueNextEvent(ctx, watcher, ch)

	for {
		select {
		case <-ctx.Done():
			return
		case result := <-ch:
			if !s.sendEventStreamResult(send, result) {
				return
			}
			queueNextEvent(ctx, watcher, ch)
		case t := <-keepalive.C:
			if !sendEventStreamHeartbeat(send, t) {
				return
			}
		}
	}
}

type eventStreamResult struct {
	event events.Event
	err   error
}

func queueNextEvent(ctx context.Context, watcher events.Watcher, ch chan<- eventStreamResult) {
	go func() {
		event, err := watcher.Next()
		select {
		case ch <- eventStreamResult{event: event, err: err}:
		case <-ctx.Done():
		}
	}()
}

func (s *Server) sendEventStreamResult(send sse.Sender, result eventStreamResult) bool {
	if result.err != nil {
		log.Printf("api: events-stream: watcher Next failed: %v", result.err)
		return false
	}
	envelope, decodeErr := wireEventFrom(result.event, projectWorkflowEvent(s.state, result.event))
	if decodeErr != nil {
		// Strict registry policy (Principle 7): any event type without a
		// registered payload is a programming error. Skip the emission so
		// the client's connection is not poisoned with an invalid variant.
		log.Printf("api: events-stream skip %s seq=%d: %v", result.event.Type, result.event.Seq, decodeErr)
		return true
	}
	return send(sse.Message{ID: int(result.event.Seq), Data: envelope}) == nil
}

func sendEventStreamHeartbeat(send sse.Sender, timestamp time.Time) bool {
	return send.Data(HeartbeatEvent{Timestamp: timestamp.UTC().Format(time.RFC3339)}) == nil
}
