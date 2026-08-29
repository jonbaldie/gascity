package extmsg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

// InboundResult captures the outcome of processing an inbound message.
type InboundResult struct {
	Message         ExternalInboundMessage
	Binding         *SessionBindingRecord
	GroupRoute      *GroupRouteDecision
	TranscriptEntry *ConversationTranscriptRecord
	TargetSessionID string
}

// InboundDeps bundles the dependencies for inbound processing.
// The caller (HTTP handler) assembles deps from api.State, keeping
// the orchestrator independent of the State interface.
type InboundDeps struct {
	Services  Services
	Registry  *AdapterRegistry
	EmitEvent func(eventType, subject string, payload events.Payload)
}

// HandleInbound processes a raw inbound payload through the full pipeline:
//  1. Look up adapter.
//  2. Verify and normalize the payload.
//  3. Resolve binding for the conversation.
//  4. If no binding, try group routing.
//  5. Append to transcript.
//  6. Nudge all conversation members (not just the target).
//  7. Emit event.
func HandleInbound(ctx context.Context, deps InboundDeps, key AdapterKey, payload InboundPayload) (*InboundResult, error) {
	adapter, msg, err := normalizeInboundPayload(ctx, deps, key, payload)
	if err != nil {
		return nil, err
	}
	result := &InboundResult{Message: *msg}
	binding, route, target, err := resolveInboundTarget(ctx, deps, *msg)
	if err != nil {
		return nil, err
	}
	result.Binding = binding
	result.GroupRoute = route
	result.TargetSessionID = target
	if target != "" {
		result.TranscriptEntry, err = appendInboundTranscript(ctx, deps, Caller{
			Kind:      CallerAdapter,
			ID:        adapter.Name(),
			Provider:  key.Provider,
			AccountID: key.AccountID,
		}, *msg, msg.ReceivedAt)
		if err != nil {
			return nil, err
		}
	}
	emitInboundEvent(deps, *msg, target)
	return result, nil
}

// HandleInboundNormalized processes a pre-normalized inbound message (used by
// out-of-process adapters that verify and normalize on their side before
// posting to the API).
func HandleInboundNormalized(ctx context.Context, deps InboundDeps, msg ExternalInboundMessage) (*InboundResult, error) {
	result := &InboundResult{Message: msg}
	now := msg.ReceivedAt
	if now.IsZero() {
		now = time.Now()
	}
	binding, route, target, err := resolveInboundTarget(ctx, deps, msg)
	if err != nil {
		return nil, err
	}
	result.Binding = binding
	result.GroupRoute = route
	result.TargetSessionID = target
	if target != "" {
		result.TranscriptEntry, err = appendInboundTranscript(ctx, deps, Caller{Kind: CallerController, ID: "inbound-normalized"}, msg, now)
		if err != nil {
			return nil, err
		}
	}
	emitInboundEvent(deps, msg, target)
	return result, nil
}

func normalizeInboundPayload(ctx context.Context, deps InboundDeps, key AdapterKey, payload InboundPayload) (TransportAdapter, *ExternalInboundMessage, error) {
	if deps.Registry == nil {
		return nil, nil, errors.New("adapter registry is nil")
	}
	adapter := deps.Registry.Lookup(key)
	if adapter == nil {
		return nil, nil, fmt.Errorf("no adapter registered for %s/%s", key.Provider, key.AccountID)
	}
	msg, err := adapter.VerifyAndNormalizeInbound(ctx, payload)
	if err != nil {
		return nil, nil, fmt.Errorf("adapter verification failed: %w", err)
	}
	if msg == nil {
		return nil, nil, errors.New("adapter returned nil message without error")
	}
	return adapter, msg, nil
}

func resolveInboundTarget(ctx context.Context, deps InboundDeps, msg ExternalInboundMessage) (*SessionBindingRecord, *GroupRouteDecision, string, error) {
	binding, err := deps.Services.Bindings.ResolveByConversation(ctx, msg.Conversation)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolving binding: %w", err)
	}
	if binding != nil {
		return binding, nil, binding.SessionID, nil
	}
	route, err := deps.Services.Groups.ResolveInbound(ctx, msg)
	if err != nil {
		if errors.Is(err, ErrGroupNotFound) || errors.Is(err, ErrGroupRouteNotFound) {
			return nil, nil, "", nil
		}
		return nil, nil, "", fmt.Errorf("resolving group route: %w", err)
	}
	return nil, route, route.TargetSessionID, nil
}

func appendInboundTranscript(ctx context.Context, deps InboundDeps, caller Caller, msg ExternalInboundMessage, createdAt time.Time) (*ConversationTranscriptRecord, error) {
	entry, err := deps.Services.Transcript.Append(ctx, AppendTranscriptInput{
		Caller:            caller,
		Conversation:      msg.Conversation,
		Kind:              TranscriptMessageInbound,
		Provenance:        TranscriptProvenanceLive,
		ProviderMessageID: msg.ProviderMessageID,
		Actor:             msg.Actor,
		Text:              msg.Text,
		ExplicitTarget:    msg.ExplicitTarget,
		ReplyToMessageID:  msg.ReplyToMessageID,
		Attachments:       msg.Attachments,
		CreatedAt:         createdAt,
	})
	if err != nil {
		if errors.Is(err, ErrHydrationPending) {
			return nil, nil
		}
		return nil, fmt.Errorf("appending transcript: %w", err)
	}
	return &entry, nil
}

func emitInboundEvent(deps InboundDeps, msg ExternalInboundMessage, target string) {
	if deps.EmitEvent == nil {
		return
	}
	deps.EmitEvent(events.ExtMsgInbound, target, InboundEventPayload{
		Provider:       msg.Conversation.Provider,
		ConversationID: msg.Conversation.ConversationID,
		Actor:          msg.Actor.DisplayName,
		TargetSession:  target,
	})
}
