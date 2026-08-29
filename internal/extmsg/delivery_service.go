package extmsg

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

type deliveryContextService struct {
	store      beads.Store
	locks      *bindingLockPool
	transcript bindingMembershipEnsurer
}

type deliveryCleaner struct {
	store beads.Store
	locks *bindingLockPool
}

func newDeliveryContextService(store beads.Store, locks *bindingLockPool, transcript bindingMembershipEnsurer) DeliveryContextService {
	return &deliveryContextService{store: store, locks: locks, transcript: transcript}
}

func (s *deliveryContextService) Record(ctx context.Context, caller Caller, input DeliveryContextRecord) error {
	return recordDeliveryContext(s, ctx, caller, input)
}

func recordDeliveryContext(s *deliveryContextService, ctx context.Context, caller Caller, input DeliveryContextRecord) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	ref, err := validateConversationRef(input.Conversation)
	if err != nil {
		return err
	}
	if err := authorizeMutation(caller, ref); err != nil {
		return err
	}
	if err := validateDeliveryRecordInput(input); err != nil {
		return err
	}
	data, err := buildDeliveryRecordData(ref, input)
	if err != nil {
		return err
	}
	sessionID := data.sessionID
	label := data.label
	title := data.title
	fields := data.fields
	return withBindingLock(s.locks, ref, func() error {
		return recordDeliveryLocked(s, ctx, ref, sessionID, input.BindingGeneration, label, title, fields)
	})
}

func recordDeliveryLocked(
	s *deliveryContextService,
	ctx context.Context,
	ref ConversationRef,
	sessionID string,
	bindingGeneration int64,
	label, title string,
	fields map[string]string,
) error {
	activeBinding, err := resolveActiveBindingLocked(ctx, s.store, deliveryCleaner{s.store, s.locks}, s.transcript, ref, timeNow.v())
	if err != nil {
		return err
	}
	if activeBinding == nil || activeBinding.SessionID != sessionID || activeBinding.BindingGeneration != bindingGeneration {
		return ErrBindingMismatch
	}
	return withLockKey(s.locks, label, func() error {
		return upsertDeliveryContext(ctx, s.store, ref, sessionID, label, title, fields)
	})
}

func upsertDeliveryContext(
	ctx context.Context,
	store beads.Store,
	ref ConversationRef,
	sessionID, label, title string,
	fields map[string]string,
) error {
	items, err := store.List(beads.ListQuery{Label: label})
	if err != nil {
		return fmt.Errorf("list delivery contexts: %w", err)
	}
	itemID, found, err := findExistingDeliveryContext(ctx, ref, sessionID, items)
	if err != nil {
		return err
	}
	if found {
		return updateDeliveryContext(store, itemID, title, fields)
	}
	_, err = store.Create(beads.Bead{
		Title:    title,
		Type:     "task",
		Labels:   []string{"gc:extmsg-delivery", labelDeliveryBase, label, deliverySessionLabel(sessionID)},
		Metadata: fields,
	})
	if err != nil {
		return fmt.Errorf("create delivery context: %w", err)
	}
	return nil
}

func findExistingDeliveryContext(
	ctx context.Context,
	ref ConversationRef,
	sessionID string,
	items []beads.Bead,
) (string, bool, error) {
	for _, item := range items {
		if err := checkContext(ctx); err != nil {
			return "", false, err
		}
		matches, err := deliveryContextItemMatches(ref, sessionID, item)
		if err != nil {
			return "", false, err
		}
		if matches {
			return item.ID, true, nil
		}
	}
	return "", false, nil
}

func deliveryContextItemMatches(ref ConversationRef, sessionID string, item beads.Bead) (bool, error) {
	if !hasLabel(item, "gc:extmsg-delivery") || item.Status == "closed" {
		return false, nil
	}
	record, err := decodeDeliveryBead(item)
	if err != nil {
		return false, err
	}
	return sameConversationRef(record.Conversation, ref) && record.SessionID == sessionID, nil
}

func updateDeliveryContext(store beads.Store, itemID, title string, fields map[string]string) error {
	if err := store.Update(itemID, beads.UpdateOpts{Title: &title}); err != nil {
		return fmt.Errorf("update delivery title: %w", err)
	}
	if err := store.SetMetadataBatch(itemID, fields); err != nil {
		return fmt.Errorf("update delivery metadata: %w", err)
	}
	return nil
}

type deliveryRecordData struct {
	ref       ConversationRef
	sessionID string
	label     string
	title     string
	fields    map[string]string
}

func validateDeliveryRecordInput(input DeliveryContextRecord) error {
	if strings.TrimSpace(input.SessionID) == "" {
		return fmt.Errorf("%w: session_id required", ErrInvalidInput)
	}
	if input.BindingGeneration <= 0 {
		return fmt.Errorf("%w: binding_generation required", ErrInvalidInput)
	}
	return nil
}

func buildDeliveryRecordData(ref ConversationRef, input DeliveryContextRecord) (deliveryRecordData, error) {
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID == "" {
		return deliveryRecordData{}, fmt.Errorf("%w: session_id required", ErrInvalidInput)
	}
	if input.BindingGeneration <= 0 {
		return deliveryRecordData{}, fmt.Errorf("%w: binding_generation required", ErrInvalidInput)
	}
	return deliveryRecordData{
		ref:       ref,
		sessionID: sessionID,
		label:     deliveryRouteLabel(ref, sessionID),
		title:     sessionID + " -> " + conversationTitle(ref),
		fields: encodeMetadataFields(input.Metadata, map[string]string{
			"schema_version":         strconv.Itoa(schemaVersion),
			"session_id":             sessionID,
			"scope_id":               ref.ScopeID,
			"provider":               ref.Provider,
			"account_id":             ref.AccountID,
			"conversation_id":        ref.ConversationID,
			"parent_conversation_id": ref.ParentConversationID,
			"conversation_kind":      string(ref.Kind),
			"binding_generation":     strconv.FormatInt(input.BindingGeneration, 10),
			"last_published_at":      formatTime(input.LastPublishedAt),
			"last_message_id":        strings.TrimSpace(input.LastMessageID),
			"source_session_id":      strings.TrimSpace(input.SourceSessionID),
		}),
	}, nil
}

func (s *deliveryContextService) Resolve(ctx context.Context, sessionID string, ref ConversationRef) (*DeliveryContextRecord, error) {
	return resolveDeliveryContext(s, ctx, sessionID, ref)
}

func resolveDeliveryContext(s *deliveryContextService, ctx context.Context, sessionID string, ref ConversationRef) (*DeliveryContextRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	ref, err := validateConversationRef(ref)
	if err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	label := deliveryRouteLabel(ref, sessionID)
	var out *DeliveryContextRecord
	err = withBindingLock(s.locks, ref, func() error {
		activeBinding, err := resolveActiveBindingLocked(ctx, s.store, deliveryCleaner{s.store, s.locks}, s.transcript, ref, timeNow.v())
		if err != nil {
			return err
		}
		return withLockKey(s.locks, label, func() error {
			return resolveDeliveryItems(ctx, s.store, ref, sessionID, label, activeBinding, &out)
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func resolveDeliveryItems(
	ctx context.Context,
	store beads.Store,
	ref ConversationRef,
	sessionID, label string,
	activeBinding *SessionBindingRecord,
	out **DeliveryContextRecord,
) error {
	items, err := store.List(beads.ListQuery{Label: label})
	if err != nil {
		return fmt.Errorf("list delivery contexts: %w", err)
	}
	for _, item := range items {
		if err := resolveDeliveryItem(ctx, store, ref, sessionID, activeBinding, item, out); err != nil {
			return err
		}
	}
	return nil
}

func resolveDeliveryItem(
	ctx context.Context,
	store beads.Store,
	ref ConversationRef,
	sessionID string,
	activeBinding *SessionBindingRecord,
	item beads.Bead,
	out **DeliveryContextRecord,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if deliveryItemIsClosedOrUnrelated(item) {
		return nil
	}
	record, err := decodeDeliveryBead(item)
	if err != nil {
		return err
	}
	if !deliveryRecordMatches(record, ref, sessionID) {
		return nil
	}
	if currentDeliveryRecord(activeBinding, sessionID, record) {
		return retainDeliveryRecord(store, item.ID, record, out)
	}
	return closeDeliveryRecord(store, item.ID, "stale")
}

func deliveryItemIsClosedOrUnrelated(item beads.Bead) bool {
	return !hasLabel(item, "gc:extmsg-delivery") || item.Status == "closed"
}

func deliveryRecordMatches(record DeliveryContextRecord, ref ConversationRef, sessionID string) bool {
	return sameConversationRef(record.Conversation, ref) && record.SessionID == sessionID
}

func currentDeliveryRecord(activeBinding *SessionBindingRecord, sessionID string, record DeliveryContextRecord) bool {
	return activeBinding != nil && activeBinding.SessionID == sessionID && activeBinding.BindingGeneration == record.BindingGeneration
}

func retainDeliveryRecord(store beads.Store, itemID string, record DeliveryContextRecord, out **DeliveryContextRecord) error {
	if *out == nil {
		copy := record
		*out = &copy
		return nil
	}
	return closeDeliveryRecord(store, itemID, "duplicate")
}

func closeDeliveryRecord(store beads.Store, itemID, reason string) error {
	if err := store.Close(itemID); err != nil {
		return fmt.Errorf("close %s delivery context %s: %w", reason, itemID, err)
	}
	return nil
}

func (s *deliveryContextService) ClearForConversation(ctx context.Context, sessionID string, ref ConversationRef) error {
	return deliveryCleaner{s.store, s.locks}.ClearForConversation(ctx, sessionID, ref)
}

func decodeDeliveryBead(b beads.Bead) (DeliveryContextRecord, error) {
	ref, err := conversationRefFromMetadata(b.Metadata)
	if err != nil {
		return DeliveryContextRecord{}, err
	}
	lastPublishedAt, err := parseTime(b.Metadata, "last_published_at")
	if err != nil {
		return DeliveryContextRecord{}, err
	}
	return DeliveryContextRecord{
		ID:                b.ID,
		SchemaVersion:     parseInt(b.Metadata, "schema_version"),
		SessionID:         strings.TrimSpace(b.Metadata["session_id"]),
		Conversation:      ref,
		BindingGeneration: parseInt64(b.Metadata, "binding_generation"),
		LastPublishedAt:   lastPublishedAt,
		LastMessageID:     strings.TrimSpace(b.Metadata["last_message_id"]),
		SourceSessionID:   strings.TrimSpace(b.Metadata["source_session_id"]),
		Metadata:          decodePrefixedMetadata(b.Metadata),
	}, nil
}

func (c deliveryCleaner) ClearForConversation(ctx context.Context, sessionID string, ref ConversationRef) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return clearDeliveryConversation(c, ctx, sessionID, ref)
}

func clearDeliveryConversation(c deliveryCleaner, ctx context.Context, sessionID string, ref ConversationRef) error {
	ref, err := validateConversationRef(ref)
	if err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	label := deliveryRouteLabel(ref, sessionID)
	return withLockKey(c.locks, label, func() error {
		return clearDeliveryItems(ctx, c.store, ref, sessionID, label)
	})
}

func clearDeliveryItems(ctx context.Context, store beads.Store, ref ConversationRef, sessionID, label string) error {
	items, err := store.List(beads.ListQuery{Label: label})
	if err != nil {
		return fmt.Errorf("list delivery contexts: %w", err)
	}
	for _, item := range items {
		if err := clearDeliveryItem(ctx, store, ref, sessionID, item); err != nil {
			return err
		}
	}
	return nil
}

func clearDeliveryItem(ctx context.Context, store beads.Store, ref ConversationRef, sessionID string, item beads.Bead) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !hasLabel(item, "gc:extmsg-delivery") || item.Status == "closed" {
		return nil
	}
	record, err := decodeDeliveryBead(item)
	if err != nil {
		return err
	}
	if !sameConversationRef(record.Conversation, ref) || record.SessionID != sessionID {
		return nil
	}
	if err := store.Close(item.ID); err != nil {
		return fmt.Errorf("close delivery context %s: %w", item.ID, err)
	}
	return nil
}
