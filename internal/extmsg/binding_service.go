package extmsg

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

const defaultTouchDebounce = 30 * time.Second

type bindingLockEntry struct {
	mu   sync.Mutex
	refs int
}

type bindingLockPool struct {
	mu    sync.Mutex
	locks map[string]*bindingLockEntry
}

var sharedBindingLockPools sync.Map

type bindingCleaner interface {
	ClearForConversation(_ context.Context, _ string, _ ConversationRef) error
}

type bindingMembershipEnsurer interface {
	EnsureMembership(_ context.Context, _ EnsureMembershipInput) (ConversationMembershipRecord, error)
	RemoveMembership(_ context.Context, _ RemoveMembershipInput) error
	ensureMembershipLocked(_ EnsureMembershipInput) (ConversationMembershipRecord, error)
	removeMembershipLocked(_ RemoveMembershipInput) error
}

type bindingBindOps struct{ *bindingService }
type bindingLookupOps struct{ *bindingService }
type bindingTouchOps struct{ *bindingService }
type bindingUnbindOps struct{ *bindingService }

type bindingService struct {
	store         beads.Store
	delivery      bindingCleaner
	transcript    bindingMembershipEnsurer
	touchDebounce time.Duration
	locks         *bindingLockPool
	bindingBindOps
	bindingLookupOps
	bindingTouchOps
	bindingUnbindOps
}

// BindingServiceOption configures a binding service instance.
type BindingServiceOption func(*bindingService)

// WithBindingTouchDebounce sets the minimum interval between touch updates.
func WithBindingTouchDebounce(d time.Duration) BindingServiceOption {
	return func(s *bindingService) {
		if d > 0 {
			s.touchDebounce = d
		}
	}
}

func newBindingService(store beads.Store, delivery bindingCleaner, transcript bindingMembershipEnsurer, locks *bindingLockPool, opts ...BindingServiceOption) BindingService {
	svc := &bindingService{
		store:         store,
		touchDebounce: defaultTouchDebounce,
		locks:         locks,
	}
	if delivery != nil {
		svc.delivery = delivery
	}
	if transcript != nil {
		svc.transcript = transcript
	}
	svc.bindingBindOps.bindingService = svc
	svc.bindingLookupOps.bindingService = svc
	svc.bindingTouchOps.bindingService = svc
	svc.bindingUnbindOps.bindingService = svc
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

func (s *bindingBindOps) Bind(ctx context.Context, caller Caller, input BindInput) (SessionBindingRecord, error) {
	request, err := validateBindInput(ctx, caller, input)
	if err != nil {
		return SessionBindingRecord{}, err
	}
	var out SessionBindingRecord
	err = withBindingLock(s.locks, request.ref, func() error {
		var bindErr error
		out, bindErr = bindLocked(ctx, s.bindingService, caller, input, request)
		return bindErr
	})
	if err != nil {
		return SessionBindingRecord{}, err
	}
	return out, nil
}

type bindRequest struct {
	ref       ConversationRef
	sessionID string
	now       time.Time
}

func validateBindInput(ctx context.Context, caller Caller, input BindInput) (bindRequest, error) {
	if err := checkContext(ctx); err != nil {
		return bindRequest{}, err
	}
	ref, err := validateConversationRef(input.Conversation)
	if err != nil {
		return bindRequest{}, err
	}
	if err := authorizeMutation(caller, ref); err != nil {
		return bindRequest{}, err
	}
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID == "" {
		return bindRequest{}, fmt.Errorf("%w: session_id required", ErrInvalidInput)
	}
	return bindRequest{ref: ref, sessionID: sessionID, now: zeroNow(input.Now)}, nil
}

func bindLocked(ctx context.Context, s *bindingService, caller Caller, input BindInput, request bindRequest) (SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return SessionBindingRecord{}, err
	}
	history, err := s.listBindingsForConversation(request.ref)
	if err != nil {
		return SessionBindingRecord{}, err
	}
	active, err := s.activeBinding(ctx, history, request.now)
	if err != nil {
		return SessionBindingRecord{}, err
	}
	record, err := bindRecord(s, active, history, caller, input, request)
	if err != nil {
		return SessionBindingRecord{}, err
	}
	if err := ensureBindingMembership(s, caller, request); err != nil {
		return SessionBindingRecord{}, err
	}
	return record, nil
}

func bindRecord(s *bindingService, active *SessionBindingRecord, history []SessionBindingRecord, caller Caller, input BindInput, request bindRequest) (SessionBindingRecord, error) {
	if active != nil {
		return updateActiveBinding(s, active, input, request)
	}
	return createBinding(s, history, caller, input, request)
}

func updateActiveBinding(s *bindingService, active *SessionBindingRecord, input BindInput, request bindRequest) (SessionBindingRecord, error) {
	if active.SessionID != request.sessionID {
		return SessionBindingRecord{}, fmt.Errorf("%w: conversation already bound to %s", ErrBindingConflict, active.SessionID)
	}
	if err := s.updateBindingMetadata(*active, input.Metadata, input.ExpiresAt, request.now); err != nil {
		return SessionBindingRecord{}, err
	}
	return s.getBinding(active.ID)
}

func createBinding(s *bindingService, history []SessionBindingRecord, caller Caller, input BindInput, request bindRequest) (SessionBindingRecord, error) {
	created, err := s.store.Create(beads.Bead{
		Title:    conversationTitle(request.ref),
		Type:     "task",
		Labels:   []string{"gc:extmsg-binding", labelBindingBase, bindingConversationLabel(request.ref), bindingSessionLabel(request.sessionID)},
		Metadata: newBindingMetadata(history, caller, input, request),
	})
	if err != nil {
		return SessionBindingRecord{}, fmt.Errorf("create external binding: %w", err)
	}
	return decodeBindingBead(created)
}

func newBindingMetadata(history []SessionBindingRecord, caller Caller, input BindInput, request bindRequest) map[string]string {
	normalizedCaller := normalizeCaller(caller)
	return encodeMetadataFields(input.Metadata, map[string]string{
		"schema_version":         strconv.Itoa(schemaVersion),
		"scope_id":               request.ref.ScopeID,
		"provider":               request.ref.Provider,
		"account_id":             request.ref.AccountID,
		"conversation_id":        request.ref.ConversationID,
		"parent_conversation_id": request.ref.ParentConversationID,
		"conversation_kind":      string(request.ref.Kind),
		"session_id":             request.sessionID,
		"binding_generation":     strconv.FormatInt(nextBindingGeneration(history), 10),
		"bound_at":               formatTime(request.now),
		"expires_at":             formatTimePtr(input.ExpiresAt),
		"last_touched_at":        formatTime(request.now),
		"created_by_kind":        string(normalizedCaller.Kind),
		"created_by_id":          normalizedCaller.ID,
	})
}

func ensureBindingMembership(s *bindingService, caller Caller, request bindRequest) error {
	if s.transcript == nil {
		return nil
	}
	_, err := s.transcript.ensureMembershipLocked(EnsureMembershipInput{
		Caller:         caller,
		Conversation:   request.ref,
		SessionID:      request.sessionID,
		BackfillPolicy: MembershipBackfillSinceJoin,
		Owner:          MembershipOwnerBinding,
		Now:            request.now,
	})
	if err != nil {
		return wrapTranscriptSyncError("ensure transcript membership after bind", err)
	}
	return nil
}

func (s *bindingLookupOps) ResolveByConversation(ctx context.Context, ref ConversationRef) (*SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	ref, err := validateConversationRef(ref)
	if err != nil {
		return nil, err
	}
	return resolveActiveBinding(ctx, s.locks, s.store, s.delivery, s.transcript, ref, timeNow.v())
}

func (s *bindingLookupOps) ListBySession(ctx context.Context, sessionID string) ([]SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	items, err := s.store.List(beads.ListQuery{Label: bindingSessionLabel(sessionID)})
	if err != nil {
		return nil, fmt.Errorf("list bindings by session label: %w", err)
	}
	return sessionBindingsFromItems(ctx, s.bindingService, items, sessionID)
}

func sessionBindingsFromItems(ctx context.Context, service *bindingService, items []beads.Bead, sessionID string) ([]SessionBindingRecord, error) {
	seen := make(map[string]bool, len(items))
	out := make([]SessionBindingRecord, 0, len(items))
	for _, item := range items {
		record, include, err := sessionBindingRecord(ctx, item, sessionID)
		if err != nil {
			return nil, err
		}
		if !include || seen[conversationLockKey(record.Conversation)] {
			continue
		}
		seen[conversationLockKey(record.Conversation)] = true
		active, err := resolveActiveBinding(ctx, service.locks, service.store, service.delivery, service.transcript, record.Conversation, timeNow.v())
		if err != nil {
			return nil, err
		}
		if active != nil && active.SessionID == sessionID {
			out = append(out, *active)
		}
	}
	return out, nil
}

func sessionBindingRecord(ctx context.Context, item beads.Bead, sessionID string) (SessionBindingRecord, bool, error) {
	if err := checkContext(ctx); err != nil {
		return SessionBindingRecord{}, false, err
	}
	if !hasLabel(item, "gc:extmsg-binding") {
		return SessionBindingRecord{}, false, nil
	}
	record, err := decodeBindingBead(item)
	if err != nil {
		return SessionBindingRecord{}, false, err
	}
	return record, record.SessionID == sessionID, nil
}

func (s *bindingTouchOps) Touch(ctx context.Context, caller Caller, bindingID string, now time.Time) error {
	bindingID = strings.TrimSpace(bindingID)
	item, active, err := s.activeBindingForTouch(ctx, caller, bindingID)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	now = zeroNow(now)
	lastTouched, err := parseTime(item.Metadata, "last_touched_at")
	if err != nil {
		return err
	}
	if !lastTouched.IsZero() && now.Sub(lastTouched) < s.touchDebounce {
		return nil
	}
	return s.store.SetMetadata(bindingID, "last_touched_at", formatTime(now))
}

func (s *bindingTouchOps) activeBindingForTouch(ctx context.Context, caller Caller, bindingID string) (beads.Bead, bool, error) {
	if err := checkContext(ctx); err != nil {
		return beads.Bead{}, false, err
	}
	bindingID = strings.TrimSpace(bindingID)
	if bindingID == "" {
		return beads.Bead{}, false, nil
	}
	item, err := s.store.Get(bindingID)
	if err != nil {
		return beads.Bead{}, false, fmt.Errorf("get binding %s: %w", bindingID, err)
	}
	record, err := decodeBindingBead(item)
	if err != nil {
		return beads.Bead{}, false, err
	}
	if err := authorizeMutation(caller, record.Conversation); err != nil {
		return beads.Bead{}, false, err
	}
	return item, record.Status == BindingActive, nil
}

func (s *bindingUnbindOps) Unbind(ctx context.Context, caller Caller, input UnbindInput) ([]SessionBindingRecord, error) {
	now, sessionID, err := validateUnbindInput(ctx, input)
	if err != nil {
		return nil, err
	}
	seeds, err := s.unbindSeeds(caller, input.Conversation, sessionID)
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return nil, nil
	}
	sortConversationRefs(seeds)

	closed := make([]SessionBindingRecord, 0, len(seeds))
	for _, seed := range seeds {
		binding, err := s.unbindSeed(ctx, caller, seed, sessionID, now)
		if binding != nil {
			closed = append(closed, *binding)
		}
		if err != nil {
			return closed, err
		}
	}
	return closed, nil
}

func validateUnbindInput(ctx context.Context, input UnbindInput) (time.Time, string, error) {
	if err := checkContext(ctx); err != nil {
		return time.Time{}, "", err
	}
	sessionID := strings.TrimSpace(input.SessionID)
	if input.Conversation == nil && sessionID == "" {
		return time.Time{}, "", fmt.Errorf("%w: conversation or session_id required", ErrInvalidInput)
	}
	return zeroNow(input.Now), sessionID, nil
}

func (s *bindingUnbindOps) unbindSeeds(caller Caller, conversation *ConversationRef, sessionID string) ([]SessionBindingRecord, error) {
	if conversation != nil {
		return s.conversationUnbindSeeds(caller, *conversation, sessionID)
	}
	return s.sessionUnbindSeeds(caller, sessionID)
}

func (s *bindingUnbindOps) conversationUnbindSeeds(caller Caller, ref ConversationRef, sessionID string) ([]SessionBindingRecord, error) {
	ref, err := validateConversationRef(ref)
	if err != nil {
		return nil, err
	}
	if err := authorizeMutation(caller, ref); err != nil {
		return nil, err
	}
	history, err := s.listBindingsForConversation(ref)
	if err != nil {
		return nil, err
	}
	return activeBindingsForSession(history, sessionID), nil
}

func (s *bindingUnbindOps) sessionUnbindSeeds(caller Caller, sessionID string) ([]SessionBindingRecord, error) {
	items, err := s.store.List(beads.ListQuery{Label: bindingSessionLabel(sessionID)})
	if err != nil {
		return nil, fmt.Errorf("list bindings by session label: %w", err)
	}
	return activeBindingsForCaller(items, caller, sessionID)
}

func activeBindingsForSession(records []SessionBindingRecord, sessionID string) []SessionBindingRecord {
	seeds := make([]SessionBindingRecord, 0, len(records))
	for _, record := range records {
		if record.Status == BindingActive && (sessionID == "" || record.SessionID == sessionID) {
			seeds = append(seeds, record)
		}
	}
	return seeds
}

func activeBindingsForCaller(items []beads.Bead, caller Caller, sessionID string) ([]SessionBindingRecord, error) {
	seeds := make([]SessionBindingRecord, 0, len(items))
	for _, item := range items {
		record, include, err := activeBindingItem(item, sessionID)
		if err != nil {
			return nil, err
		}
		if !include {
			continue
		}
		if err := authorizeMutation(caller, record.Conversation); err != nil {
			return nil, err
		}
		seeds = append(seeds, record)
	}
	return seeds, nil
}

func activeBindingItem(item beads.Bead, sessionID string) (SessionBindingRecord, bool, error) {
	if !hasLabel(item, "gc:extmsg-binding") {
		return SessionBindingRecord{}, false, nil
	}
	record, err := decodeBindingBead(item)
	if err != nil {
		return SessionBindingRecord{}, false, err
	}
	return record, record.Status == BindingActive && record.SessionID == sessionID, nil
}

func (s *bindingUnbindOps) unbindSeed(ctx context.Context, caller Caller, seed SessionBindingRecord, sessionID string, now time.Time) (*SessionBindingRecord, error) {
	var closed *SessionBindingRecord
	err := withBindingLock(s.locks, seed.Conversation, func() error {
		active, err := s.activeBindingForUnbind(ctx, seed.Conversation, sessionID, now)
		if err != nil || active == nil {
			return err
		}
		if err := s.prepareBindingUnbind(caller, active, now); err != nil {
			return err
		}
		if err := s.store.Close(active.ID); err != nil {
			s.restoreBindingMembership(caller, active, now)
			return fmt.Errorf("close binding %s: %w", active.ID, err)
		}
		closed = endedBindingRecord(active, now)
		return s.clearBindingDelivery(ctx, active)
	})
	return closed, err
}

func (s *bindingUnbindOps) activeBindingForUnbind(ctx context.Context, ref ConversationRef, sessionID string, now time.Time) (*SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	history, err := s.listBindingsForConversation(ref)
	if err != nil {
		return nil, err
	}
	active, err := s.activeBinding(ctx, history, now)
	if err != nil || active == nil || (sessionID != "" && active.SessionID != sessionID) {
		return nil, err
	}
	return active, nil
}

func (s *bindingUnbindOps) prepareBindingUnbind(caller Caller, active *SessionBindingRecord, now time.Time) error {
	if err := s.store.SetMetadata(active.ID, "last_touched_at", formatTime(now)); err != nil {
		return fmt.Errorf("update binding %s metadata: %w", active.ID, err)
	}
	if s.transcript == nil {
		return nil
	}
	err := s.transcript.removeMembershipLocked(RemoveMembershipInput{
		Caller:       caller,
		Conversation: active.Conversation,
		SessionID:    active.SessionID,
		Owner:        MembershipOwnerBinding,
		Now:          now,
	})
	if err != nil {
		return wrapTranscriptSyncError("remove transcript membership after unbind", err)
	}
	return nil
}

func (s *bindingUnbindOps) restoreBindingMembership(caller Caller, active *SessionBindingRecord, now time.Time) {
	if s.transcript == nil {
		return
	}
	_, _ = s.transcript.ensureMembershipLocked(EnsureMembershipInput{
		Caller:         caller,
		Conversation:   active.Conversation,
		SessionID:      active.SessionID,
		BackfillPolicy: MembershipBackfillSinceJoin,
		Owner:          MembershipOwnerBinding,
		Now:            now,
	})
}

func endedBindingRecord(active *SessionBindingRecord, now time.Time) *SessionBindingRecord {
	active.Status = BindingEnded
	if active.Metadata == nil {
		active.Metadata = make(map[string]string)
	}
	active.Metadata["last_touched_at"] = formatTime(now)
	return active
}

func (s *bindingUnbindOps) clearBindingDelivery(ctx context.Context, active *SessionBindingRecord) error {
	if s.delivery == nil {
		return nil
	}
	return s.delivery.ClearForConversation(ctx, active.SessionID, active.Conversation)
}

// ReassignSessionBindings moves active bindings from one session bead ID to
// another during canonical session repair.
func ReassignSessionBindings(ctx context.Context, store beads.Store, oldSessionID, newSessionID string, now time.Time) error {
	reassignment, err := newSessionBindingReassignment(ctx, store, oldSessionID, newSessionID, now)
	if err != nil || reassignment == nil {
		return err
	}
	items, err := store.List(beads.ListQuery{Label: bindingSessionLabel(reassignment.oldSessionID)})
	if err != nil {
		return fmt.Errorf("list bindings by retired session label: %w", err)
	}
	for _, item := range items {
		seed, include, err := reassignment.seed(ctx, item)
		if err != nil {
			return err
		}
		if !include {
			continue
		}
		if err := reassignment.apply(ctx, seed); err != nil {
			return err
		}
	}
	return nil
}

type sessionBindingReassignment struct {
	store        beads.Store
	locks        *bindingLockPool
	transcript   *transcriptService
	delivery     deliveryCleaner
	caller       Caller
	oldSessionID string
	newSessionID string
	now          time.Time
}

func newSessionBindingReassignment(ctx context.Context, store beads.Store, oldSessionID, newSessionID string, now time.Time) (*sessionBindingReassignment, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, nil
	}
	oldSessionID = strings.TrimSpace(oldSessionID)
	newSessionID = strings.TrimSpace(newSessionID)
	if oldSessionID == "" || newSessionID == "" || oldSessionID == newSessionID {
		return nil, nil
	}
	locks := sharedBindingLockPool(store)
	return &sessionBindingReassignment{
		store: store, locks: locks, transcript: newTranscriptService(store, locks), delivery: deliveryCleaner{store: store, locks: locks},
		caller: Caller{Kind: CallerController, ID: "session-retirement"}, oldSessionID: oldSessionID, newSessionID: newSessionID, now: zeroNow(now),
	}, nil
}

func (r *sessionBindingReassignment) seed(ctx context.Context, item beads.Bead) (SessionBindingRecord, bool, error) {
	if err := checkContext(ctx); err != nil {
		return SessionBindingRecord{}, false, err
	}
	if !hasLabel(item, labelBindingBase) || item.Status == "closed" {
		return SessionBindingRecord{}, false, nil
	}
	seed, err := decodeBindingBead(item)
	if err != nil {
		return SessionBindingRecord{}, false, fmt.Errorf("decode binding %s: %w", item.ID, err)
	}
	return seed, seed.Status == BindingActive && seed.SessionID == r.oldSessionID, nil
}

func (r *sessionBindingReassignment) apply(ctx context.Context, seed SessionBindingRecord) error {
	return withBindingLock(r.locks, seed.Conversation, func() error {
		latest, record, ok, err := r.latestActiveBinding(seed.ID)
		if err != nil || !ok {
			return err
		}
		hasTargetBinding, err := activeBindingExistsForSession(r.store, record.Conversation, record.ID, r.newSessionID)
		if err != nil {
			return err
		}
		if hasTargetBinding {
			return r.closeDuplicate(ctx, record)
		}
		return r.move(ctx, latest, record)
	})
}

func (r *sessionBindingReassignment) latestActiveBinding(id string) (beads.Bead, SessionBindingRecord, bool, error) {
	latest, err := r.store.Get(id)
	if err != nil {
		return beads.Bead{}, SessionBindingRecord{}, false, fmt.Errorf("get binding %s: %w", id, err)
	}
	if !hasLabel(latest, labelBindingBase) || latest.Status == "closed" {
		return beads.Bead{}, SessionBindingRecord{}, false, nil
	}
	record, err := decodeBindingBead(latest)
	if err != nil {
		return beads.Bead{}, SessionBindingRecord{}, false, fmt.Errorf("decode binding %s: %w", latest.ID, err)
	}
	return latest, record, record.Status == BindingActive && record.SessionID == r.oldSessionID, nil
}

func (r *sessionBindingReassignment) closeDuplicate(ctx context.Context, record SessionBindingRecord) error {
	if err := r.removeMembership(record, r.oldSessionID, "remove transcript membership after duplicate binding repair"); err != nil {
		return err
	}
	if err := r.delivery.ClearForConversation(ctx, r.oldSessionID, record.Conversation); err != nil {
		return err
	}
	if err := r.store.Close(record.ID); err != nil {
		return fmt.Errorf("close duplicate binding %s during session reassignment: %w", record.ID, err)
	}
	return nil
}

func (r *sessionBindingReassignment) move(ctx context.Context, latest beads.Bead, record SessionBindingRecord) error {
	if err := r.ensureMembership(record); err != nil {
		return err
	}
	if err := r.updateRecord(latest, record); err != nil {
		return err
	}
	if err := r.removeMembership(record, r.oldSessionID, "remove transcript membership after binding reassignment"); err != nil {
		return err
	}
	return r.delivery.ClearForConversation(ctx, r.oldSessionID, record.Conversation)
}

func (r *sessionBindingReassignment) ensureMembership(record SessionBindingRecord) error {
	_, err := r.transcript.ensureMembershipLocked(EnsureMembershipInput{
		Caller: r.caller, Conversation: record.Conversation, SessionID: r.newSessionID,
		BackfillPolicy: MembershipBackfillSinceJoin, Owner: MembershipOwnerBinding, Now: r.now,
	})
	if err != nil {
		return wrapTranscriptSyncError("ensure transcript membership after binding reassignment", err)
	}
	return nil
}

func (r *sessionBindingReassignment) updateRecord(latest beads.Bead, record SessionBindingRecord) error {
	labelsToAdd, labelsToRemove := recordLabels(latest.Labels, []string{bindingSessionLabel(r.oldSessionID)}, []string{bindingSessionLabel(r.newSessionID)})
	err := r.store.Update(record.ID, beads.UpdateOpts{
		Labels: labelsToAdd, RemoveLabels: labelsToRemove,
		Metadata: map[string]string{"session_id": r.newSessionID, "last_touched_at": formatTime(r.now)},
	})
	if err != nil {
		return fmt.Errorf("reassign binding %s from session %s to %s: %w", record.ID, r.oldSessionID, r.newSessionID, err)
	}
	return nil
}

func (r *sessionBindingReassignment) removeMembership(record SessionBindingRecord, sessionID, operation string) error {
	err := r.transcript.removeMembershipLocked(RemoveMembershipInput{
		Caller: r.caller, Conversation: record.Conversation, SessionID: sessionID, Owner: MembershipOwnerBinding, Now: r.now,
	})
	if err != nil {
		return wrapTranscriptSyncError(operation, err)
	}
	return nil
}

// CloseSessionBindings terminates active bindings for a retired session bead ID.
func CloseSessionBindings(ctx context.Context, store beads.Store, sessionID string, now time.Time) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	_, err := NewServices(store).Bindings.Unbind(ctx, Caller{Kind: CallerController, ID: "session-retirement"}, UnbindInput{
		SessionID: sessionID,
		Now:       now,
	})
	return err
}

func activeBindingExistsForSession(store beads.Store, ref ConversationRef, currentID, sessionID string) (bool, error) {
	items, err := store.List(beads.ListQuery{
		Label:         bindingConversationLabel(ref),
		IncludeClosed: true,
	})
	if err != nil {
		return false, fmt.Errorf("list bindings by conversation label: %w", err)
	}
	for _, item := range items {
		if item.ID == currentID || !hasLabel(item, labelBindingBase) || item.Status == "closed" {
			continue
		}
		matches, err := matchesActiveBindingSession(item, ref, sessionID)
		if err != nil {
			return false, err
		}
		if matches {
			return true, nil
		}
	}
	return false, nil
}

func matchesActiveBindingSession(item beads.Bead, ref ConversationRef, sessionID string) (bool, error) {
	record, err := decodeBindingBead(item)
	if err != nil {
		return false, err
	}
	return record.Status == BindingActive && sameConversationRef(record.Conversation, ref) && record.SessionID == sessionID, nil
}

func (s *bindingLookupOps) listBindingsForConversation(ref ConversationRef) ([]SessionBindingRecord, error) {
	items, err := s.store.List(beads.ListQuery{
		Label:         bindingConversationLabel(ref),
		IncludeClosed: true,
	})
	if err != nil {
		return nil, fmt.Errorf("list bindings by conversation label: %w", err)
	}
	out := make([]SessionBindingRecord, 0, len(items))
	for _, item := range items {
		if !hasLabel(item, "gc:extmsg-binding") {
			continue
		}
		record, err := decodeBindingBead(item)
		if err != nil {
			return nil, err
		}
		if !sameConversationRef(record.Conversation, ref) {
			continue
		}
		out = append(out, record)
	}
	return out, nil
}

func (s *bindingLookupOps) activeBinding(ctx context.Context, history []SessionBindingRecord, now time.Time) (*SessionBindingRecord, error) {
	return selectActiveBinding(ctx, history, now, func(record SessionBindingRecord) error {
		if s.transcript != nil {
			if err := s.transcript.removeMembershipLocked(RemoveMembershipInput{
				Caller:       Caller{Kind: CallerController, ID: "binding-expiry"},
				Conversation: record.Conversation,
				SessionID:    record.SessionID,
				Owner:        MembershipOwnerBinding,
				Now:          now,
			}); err != nil {
				return wrapTranscriptSyncError("remove transcript membership after binding expiry", err)
			}
		}
		if s.delivery != nil {
			if err := s.delivery.ClearForConversation(ctx, record.SessionID, record.Conversation); err != nil {
				return err
			}
		}
		if err := s.store.Close(record.ID); err != nil {
			if s.transcript != nil {
				_, _ = s.transcript.ensureMembershipLocked(EnsureMembershipInput{
					Caller:         Caller{Kind: CallerController, ID: "binding-expiry"},
					Conversation:   record.Conversation,
					SessionID:      record.SessionID,
					BackfillPolicy: MembershipBackfillSinceJoin,
					Owner:          MembershipOwnerBinding,
					Now:            now,
				})
			}
			return fmt.Errorf("close expired binding %s: %w", record.ID, err)
		}
		return nil
	})
}

func (s *bindingLookupOps) updateBindingMetadata(record SessionBindingRecord, meta map[string]string, expiresAt *time.Time, now time.Time) error {
	fields := map[string]string{
		"expires_at":      formatTimePtr(expiresAt),
		"last_touched_at": formatTime(now),
	}
	if record.ExpiresAt != nil && expiresAt == nil {
		fields["expires_at"] = ""
	}
	kvs := encodeMetadataFields(meta, fields)
	if len(kvs) == 0 {
		return nil
	}
	return s.store.SetMetadataBatch(record.ID, kvs)
}

func (s *bindingLookupOps) getBinding(id string) (SessionBindingRecord, error) {
	item, err := s.store.Get(id)
	if err != nil {
		return SessionBindingRecord{}, fmt.Errorf("get binding %s: %w", id, err)
	}
	return decodeBindingBead(item)
}

func decodeBindingBead(b beads.Bead) (SessionBindingRecord, error) {
	ref, err := conversationRefFromMetadata(b.Metadata)
	if err != nil {
		return SessionBindingRecord{}, err
	}
	boundAt, err := parseTime(b.Metadata, "bound_at")
	if err != nil {
		return SessionBindingRecord{}, err
	}
	expiresAtRaw, err := parseTime(b.Metadata, "expires_at")
	if err != nil {
		return SessionBindingRecord{}, err
	}
	var expiresAt *time.Time
	if !expiresAtRaw.IsZero() {
		expiresAt = &expiresAtRaw
	}
	return SessionBindingRecord{
		ID:                b.ID,
		SchemaVersion:     parseInt(b.Metadata, "schema_version"),
		Conversation:      ref,
		SessionID:         strings.TrimSpace(b.Metadata["session_id"]),
		Status:            recordStatus(b),
		BoundAt:           boundAt,
		ExpiresAt:         expiresAt,
		BindingGeneration: parseInt64(b.Metadata, "binding_generation"),
		Metadata:          decodePrefixedMetadata(b.Metadata),
	}, nil
}

func nextBindingGeneration(records []SessionBindingRecord) int64 {
	var maxGeneration int64
	for _, record := range records {
		if record.BindingGeneration > maxGeneration {
			maxGeneration = record.BindingGeneration
		}
	}
	return maxGeneration + 1
}

func bindingExpired(record SessionBindingRecord, now time.Time) bool {
	return record.ExpiresAt != nil && !record.ExpiresAt.After(now)
}

func resolveActiveBinding(ctx context.Context, locks *bindingLockPool, store beads.Store, delivery bindingCleaner, transcript bindingMembershipEnsurer, ref ConversationRef, now time.Time) (*SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var out *SessionBindingRecord
	err := withBindingLock(locks, ref, func() error {
		var err error
		out, err = resolveActiveBindingLocked(ctx, store, delivery, transcript, ref, now)
		return err
	})
	return out, err
}

func resolveActiveBindingLocked(ctx context.Context, store beads.Store, delivery bindingCleaner, transcript bindingMembershipEnsurer, ref ConversationRef, now time.Time) (*SessionBindingRecord, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	history, err := bindingHistory(ctx, store, ref)
	if err != nil {
		return nil, err
	}
	return selectActiveBinding(ctx, history, now, func(record SessionBindingRecord) error {
		return expireBinding(ctx, store, delivery, transcript, record, now)
	})
}

func bindingHistory(ctx context.Context, store beads.Store, ref ConversationRef) ([]SessionBindingRecord, error) {
	items, err := store.List(beads.ListQuery{
		Label:         bindingConversationLabel(ref),
		IncludeClosed: true,
	})
	if err != nil {
		return nil, fmt.Errorf("list bindings by conversation label: %w", err)
	}
	history := make([]SessionBindingRecord, 0, len(items))
	for _, item := range items {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if !hasLabel(item, "gc:extmsg-binding") {
			continue
		}
		record, err := decodeBindingBead(item)
		if err != nil {
			return nil, err
		}
		if !sameConversationRef(record.Conversation, ref) {
			continue
		}
		history = append(history, record)
	}
	return history, nil
}

func expireBinding(ctx context.Context, store beads.Store, delivery bindingCleaner, transcript bindingMembershipEnsurer, record SessionBindingRecord, now time.Time) error {
	caller := Caller{Kind: CallerController, ID: "binding-expiry"}
	if err := removeExpiredBindingMembership(transcript, caller, record, now); err != nil {
		return err
	}
	if delivery != nil {
		if err := delivery.ClearForConversation(ctx, record.SessionID, record.Conversation); err != nil {
			return err
		}
	}
	if err := store.Close(record.ID); err != nil {
		restoreExpiredBindingMembership(transcript, caller, record, now)
		return fmt.Errorf("close expired binding %s: %w", record.ID, err)
	}
	return nil
}

func removeExpiredBindingMembership(transcript bindingMembershipEnsurer, caller Caller, record SessionBindingRecord, now time.Time) error {
	if transcript == nil {
		return nil
	}
	err := transcript.removeMembershipLocked(RemoveMembershipInput{
		Caller:       caller,
		Conversation: record.Conversation,
		SessionID:    record.SessionID,
		Owner:        MembershipOwnerBinding,
		Now:          now,
	})
	if err != nil {
		return wrapTranscriptSyncError("remove transcript membership after binding expiry", err)
	}
	return nil
}

func restoreExpiredBindingMembership(transcript bindingMembershipEnsurer, caller Caller, record SessionBindingRecord, now time.Time) {
	if transcript == nil {
		return
	}
	_, _ = transcript.ensureMembershipLocked(EnsureMembershipInput{
		Caller:         caller,
		Conversation:   record.Conversation,
		SessionID:      record.SessionID,
		BackfillPolicy: MembershipBackfillSinceJoin,
		Owner:          MembershipOwnerBinding,
		Now:            now,
	})
}

func selectActiveBinding(ctx context.Context, history []SessionBindingRecord, now time.Time, expire func(SessionBindingRecord) error) (*SessionBindingRecord, error) {
	var active *SessionBindingRecord
	for _, record := range history {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if record.Status != BindingActive {
			continue
		}
		if bindingExpired(record, now) {
			if err := expire(record); err != nil {
				return nil, err
			}
			continue
		}
		if active != nil {
			return nil, fmt.Errorf("%w: multiple active bindings for %s", ErrInvariantViolation, conversationLockKey(record.Conversation))
		}
		rec := record
		active = &rec
	}
	return active, nil
}

func withBindingLock(pool *bindingLockPool, ref ConversationRef, fn func() error) error {
	return withLockKey(pool, conversationLockKey(ref), fn)
}

func withLockKey(pool *bindingLockPool, key string, fn func() error) error {
	lock := pool.acquire(key)
	defer pool.release(key, lock)
	return fn()
}

func newBindingLockPool() *bindingLockPool {
	return &bindingLockPool{locks: map[string]*bindingLockEntry{}}
}

func sharedBindingLockPool(store beads.Store) *bindingLockPool {
	key := bindingLockPoolKey(store)
	if existing, ok := sharedBindingLockPools.Load(key); ok {
		return existing.(*bindingLockPool)
	}
	created := newBindingLockPool()
	actual, _ := sharedBindingLockPools.LoadOrStore(key, created)
	return actual.(*bindingLockPool)
}

func bindingLockPoolKey(store beads.Store) string {
	if store == nil {
		return "<nil>"
	}
	value := reflect.ValueOf(store)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return fmt.Sprintf("%T:%x", store, value.Pointer())
	default:
		return fmt.Sprintf("%T:%v", store, store)
	}
}

func (p *bindingLockPool) acquire(key string) *bindingLockEntry {
	p.mu.Lock()
	lock := p.locks[key]
	if lock == nil {
		lock = &bindingLockEntry{}
		p.locks[key] = lock
	}
	lock.refs++
	p.mu.Unlock()

	lock.mu.Lock()
	return lock
}

func (p *bindingLockPool) release(key string, lock *bindingLockEntry) {
	lock.mu.Unlock()

	p.mu.Lock()
	lock.refs--
	if lock.refs == 0 {
		delete(p.locks, key)
	}
	p.mu.Unlock()
}

func conversationRefFromMetadata(meta map[string]string) (ConversationRef, error) {
	return validateConversationRef(ConversationRef{
		ScopeID:              meta["scope_id"],
		Provider:             meta["provider"],
		AccountID:            meta["account_id"],
		ConversationID:       meta["conversation_id"],
		ParentConversationID: meta["parent_conversation_id"],
		Kind:                 ConversationKind(meta["conversation_kind"]),
	})
}

func recordLabels(oldLabels []string, remove []string, add []string) ([]string, []string) {
	desired := desiredRecordLabels(add)
	return addedRecordLabels(oldLabels, add), removedRecordLabels(oldLabels, remove, desired)
}

func desiredRecordLabels(labels []string) map[string]bool {
	desired := make(map[string]bool, len(labels))
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if label != "" {
			desired[label] = true
		}
	}
	return desired
}

func addedRecordLabels(oldLabels, labels []string) []string {
	added := make([]string, 0, len(labels))
	for _, label := range labels {
		if label == "" || slices.Contains(oldLabels, label) {
			continue
		}
		added = append(added, label)
	}
	return added
}

func removedRecordLabels(oldLabels, labels []string, desired map[string]bool) []string {
	removed := make([]string, 0, len(labels))
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if label == "" || !slices.Contains(oldLabels, label) || desired[label] {
			continue
		}
		removed = append(removed, label)
	}
	return removed
}

func (s *transcriptService) ensureMembershipLocked(input EnsureMembershipInput) (ConversationMembershipRecord, error) {
	return ensureMembershipLocked(s.membershipMutationService, input)
}

func (s *transcriptService) removeMembershipLocked(input RemoveMembershipInput) error {
	return removeMembershipLocked(s.membershipMutationService, input)
}
