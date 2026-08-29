package extmsg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

// OutboundRequest specifies what to publish to an external conversation.
type OutboundRequest struct {
	SessionID        string
	Conversation     ConversationRef
	Text             string
	ReplyToMessageID string
	IdempotencyKey   string
	Metadata         map[string]string
}

// OutboundResult captures the outcome of a publish operation.
type OutboundResult struct {
	Receipt         PublishReceipt
	DeliveryContext *DeliveryContextRecord
	TranscriptEntry *ConversationTranscriptRecord
}

// OutboundDeps bundles the dependencies for outbound processing.
type OutboundDeps struct {
	Services  Services
	Registry  *AdapterRegistry
	EmitEvent func(eventType, subject string, payload events.Payload)
}

// HandleOutbound publishes a message from a session to an external conversation.
//
// Pipeline:
//  1. Resolve active binding for the conversation.
//  2. Verify the binding session matches the caller.
//  3. Look up adapter by conversation ref.
//  4. Call adapter.Publish.
//  5. Record delivery context.
//  6. Append outbound entry to transcript.
//  7. Emit event for the caller to fan out peer notifications.
func HandleOutbound(ctx context.Context, deps OutboundDeps, caller Caller, req OutboundRequest) (*OutboundResult, error) {
	binding, adapter, err := resolveOutboundTarget(ctx, deps, req)
	if err != nil {
		return nil, err
	}
	receipt, err := publishOutbound(ctx, adapter, req)
	if err != nil {
		return nil, err
	}
	result := &OutboundResult{Receipt: *receipt}
	if !receipt.Delivered {
		return result, nil
	}
	finalizeOutbound(ctx, deps, caller, req, binding, receipt, result)
	return result, nil
}

func resolveOutboundTarget(ctx context.Context, deps OutboundDeps, req OutboundRequest) (*SessionBindingRecord, TransportAdapter, error) {
	if deps.Registry == nil {
		return nil, nil, errors.New("adapter registry is nil")
	}
	binding, err := deps.Services.Bindings.ResolveByConversation(ctx, req.Conversation)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving binding: %w", err)
	}
	if binding == nil {
		return nil, nil, fmt.Errorf("no active binding for conversation %s/%s",
			req.Conversation.Provider, req.Conversation.ConversationID)
	}
	if req.SessionID != "" && binding.SessionID != req.SessionID {
		return nil, nil, fmt.Errorf("session %q does not own binding for conversation %s/%s (bound to %s)",
			req.SessionID, req.Conversation.Provider, req.Conversation.ConversationID, binding.SessionID)
	}
	adapter := deps.Registry.LookupByConversation(req.Conversation)
	if adapter == nil {
		return nil, nil, fmt.Errorf("no adapter for %s/%s", req.Conversation.Provider, req.Conversation.AccountID)
	}
	return binding, adapter, nil
}

func publishOutbound(ctx context.Context, adapter TransportAdapter, req OutboundRequest) (*PublishReceipt, error) {
	receipt, err := adapter.Publish(ctx, PublishRequest{
		Conversation:     req.Conversation,
		Text:             req.Text,
		ReplyToMessageID: req.ReplyToMessageID,
		IdempotencyKey:   req.IdempotencyKey,
		Metadata:         req.Metadata,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter publish: %w", err)
	}
	return receipt, nil
}

func finalizeOutbound(ctx context.Context, deps OutboundDeps, caller Caller, req OutboundRequest, binding *SessionBindingRecord, receipt *PublishReceipt, result *OutboundResult) {
	now := time.Now()
	dc := DeliveryContextRecord{
		SessionID:         binding.SessionID,
		Conversation:      req.Conversation,
		BindingGeneration: binding.BindingGeneration,
		LastPublishedAt:   now,
		LastMessageID:     receipt.MessageID,
		SourceSessionID:   req.SessionID,
		Metadata:          req.Metadata,
	}
	if err := deps.Services.Delivery.Record(ctx, caller, dc); err != nil {
		// Delivery context recording is important but not fatal.
		// The message was already published.
		result.DeliveryContext = nil
	} else {
		result.DeliveryContext = &dc
	}

	// Step 6: Append outbound transcript entry.
	entry, err := deps.Services.Transcript.Append(ctx, AppendTranscriptInput{
		Caller:            caller,
		Conversation:      req.Conversation,
		Kind:              TranscriptMessageOutbound,
		Provenance:        TranscriptProvenanceLive,
		ProviderMessageID: receipt.MessageID,
		Text:              req.Text,
		SourceSessionID:   req.SessionID,
		CreatedAt:         now,
		Metadata:          req.Metadata,
	})
	// Transcript append is non-fatal (whether hydration-pending or otherwise);
	// the message was already published. If it failed, the entry was not written.
	if err == nil {
		result.TranscriptEntry = &entry
	}

	// Step 7: Emit event.
	// Wake and peer fanout are handled by the caller.
	if deps.EmitEvent != nil {
		deps.EmitEvent(events.ExtMsgOutbound, binding.SessionID, OutboundEventPayload{
			Provider:       req.Conversation.Provider,
			ConversationID: req.Conversation.ConversationID,
			Session:        req.SessionID,
			MessageID:      receipt.MessageID,
		})
	}
}
