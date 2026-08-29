package extmsg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

type groupService struct {
	groupServiceDeps
}

type groupServiceDeps struct {
	store      beads.Store
	locks      *bindingLockPool
	transcript groupTranscriptSync
}

type groupTranscriptSync interface {
	EnsureMembership(_ context.Context, _ EnsureMembershipInput) (ConversationMembershipRecord, error)
	RemoveMembership(_ context.Context, _ RemoveMembershipInput) error
}

type ensureGroupRequest struct {
	ref    ConversationRef
	title  string
	fields map[string]string
}

type upsertParticipantRequest struct {
	groupID   string
	handle    string
	sessionID string
	title     string
	fields    map[string]string
}

// NewGroupService creates a GroupService backed by the given bead store.
func NewGroupService(store beads.Store) GroupService {
	locks := sharedBindingLockPool(store)
	return newGroupService(store, locks, newTranscriptService(store, locks))
}

func newGroupService(store beads.Store, locks *bindingLockPool, transcript groupTranscriptSync) GroupService {
	return &groupService{groupServiceDeps: groupServiceDeps{store: store, locks: locks, transcript: transcript}}
}

func groupTranscriptCaller() Caller {
	return Caller{Kind: CallerController, ID: "group-service"}
}

func (s *groupService) EnsureGroup(ctx context.Context, caller Caller, input EnsureGroupInput) (ConversationGroupRecord, error) {
	return ensureGroup(ctx, s, caller, input)
}

func ensureGroup(ctx context.Context, s *groupService, caller Caller, input EnsureGroupInput) (ConversationGroupRecord, error) {
	request, err := prepareEnsureGroup(ctx, caller, input)
	if err != nil {
		return ConversationGroupRecord{}, err
	}
	var out ConversationGroupRecord
	err = withLockKey(s.locks, groupRootLabel(request.ref), func() error {
		out, err = ensureGroupLocked(ctx, s, request)
		return err
	})
	return out, err
}

func prepareEnsureGroup(ctx context.Context, caller Caller, input EnsureGroupInput) (ensureGroupRequest, error) {
	if err := checkContext(ctx); err != nil {
		return ensureGroupRequest{}, err
	}
	ref, err := validateConversationRef(input.RootConversation)
	if err != nil {
		return ensureGroupRequest{}, err
	}
	if err := authorizeMutation(caller, ref); err != nil {
		return ensureGroupRequest{}, err
	}
	mode := GroupMode(strings.ToLower(strings.TrimSpace(string(input.Mode))))
	if mode != GroupModeLauncher {
		return ensureGroupRequest{}, fmt.Errorf("%w: invalid group mode %q", ErrInvalidInput, input.Mode)
	}
	defaultHandle := normalizeHandle(input.DefaultHandle)
	lastHandle := normalizeHandle(input.LastAddressedHandle)
	title := conversationTitle(ref)
	fields := encodeMetadataFields(input.Metadata, map[string]string{
		"schema_version":                      strconv.Itoa(schemaVersion),
		"scope_id":                            ref.ScopeID,
		"provider":                            ref.Provider,
		"account_id":                          ref.AccountID,
		"conversation_id":                     ref.ConversationID,
		"parent_conversation_id":              ref.ParentConversationID,
		"conversation_kind":                   string(ref.Kind),
		"mode":                                string(mode),
		"default_handle":                      defaultHandle,
		"last_addressed_handle":               lastHandle,
		"fanout_enabled":                      strconv.FormatBool(input.FanoutPolicy.Enabled),
		"fanout_allow_untargeted":             strconv.FormatBool(input.FanoutPolicy.AllowUntargetedPublication),
		"fanout_max_peer_triggered_publishes": strconv.Itoa(input.FanoutPolicy.MaxPeerTriggeredPublishes),
		"fanout_max_total_peer_deliveries":    strconv.Itoa(input.FanoutPolicy.MaxTotalPeerDeliveries),
	})
	if lastHandle == "" {
		delete(fields, "last_addressed_handle")
	}
	return ensureGroupRequest{ref: ref, title: title, fields: fields}, nil
}

func ensureGroupLocked(ctx context.Context, s *groupService, request ensureGroupRequest) (ConversationGroupRecord, error) {
	items, err := s.store.List(beads.ListQuery{Label: groupRootLabel(request.ref)})
	if err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("list groups by root label: %w", err)
	}
	for _, item := range items {
		if err := checkContext(ctx); err != nil {
			return ConversationGroupRecord{}, err
		}
		if !hasLabel(item, "gc:extmsg-group") || item.Status == "closed" {
			continue
		}
		record, err := decodeGroupBead(item)
		if err != nil {
			return ConversationGroupRecord{}, err
		}
		if !sameConversationRef(record.RootConversation, request.ref) {
			continue
		}
		return updateGroup(s, item.ID, request)
	}
	return createGroup(s, request)
}

func updateGroup(s *groupService, groupID string, request ensureGroupRequest) (ConversationGroupRecord, error) {
	if err := s.store.Update(groupID, beads.UpdateOpts{Title: &request.title}); err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("update group title: %w", err)
	}
	if err := s.store.SetMetadataBatch(groupID, request.fields); err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("update group metadata: %w", err)
	}
	updated, err := s.store.Get(groupID)
	if err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("get group %s: %w", groupID, err)
	}
	return decodeGroupBead(updated)
}

func createGroup(s *groupService, request ensureGroupRequest) (ConversationGroupRecord, error) {
	created, err := s.store.Create(beads.Bead{
		Title:    request.title,
		Type:     "task",
		Labels:   []string{"gc:extmsg-group", labelGroupBase, groupRootLabel(request.ref)},
		Metadata: request.fields,
	})
	if err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("create group: %w", err)
	}
	return decodeGroupBead(created)
}

func (s *groupService) UpsertParticipant(ctx context.Context, caller Caller, input UpsertParticipantInput) (ConversationGroupParticipant, error) {
	return upsertParticipant(ctx, s, caller, input)
}

func upsertParticipant(ctx context.Context, s *groupService, caller Caller, input UpsertParticipantInput) (ConversationGroupParticipant, error) {
	request, group, err := prepareUpsertParticipant(ctx, s, caller, input)
	if err != nil {
		return ConversationGroupParticipant{}, err
	}
	var out ConversationGroupParticipant
	err = withLockKey(s.locks, groupParticipantsMutationLock(request.groupID), func() error {
		out, err = upsertParticipantLocked(ctx, s, group, request)
		return err
	})
	if err != nil {
		return ConversationGroupParticipant{}, err
	}
	return out, nil
}

func prepareUpsertParticipant(ctx context.Context, s *groupService, caller Caller, input UpsertParticipantInput) (upsertParticipantRequest, ConversationGroupRecord, error) {
	if err := checkContext(ctx); err != nil {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, err
	}
	groupID := strings.TrimSpace(input.GroupID)
	if groupID == "" {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, fmt.Errorf("%w: group_id required", ErrInvalidInput)
	}
	handle, err := validateHandle(input.Handle)
	if err != nil {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, err
	}
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID == "" {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, fmt.Errorf("%w: session_id required", ErrInvalidInput)
	}
	group, err := s.getGroupByID(groupID)
	if err != nil {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, err
	}
	if err := authorizeMutation(caller, group.RootConversation); err != nil {
		return upsertParticipantRequest{}, ConversationGroupRecord{}, err
	}
	return upsertParticipantRequest{
		groupID:   groupID,
		handle:    handle,
		sessionID: sessionID,
		title:     groupID + "/" + handle,
		fields: encodeMetadataFields(input.Metadata, map[string]string{
			"schema_version": strconv.Itoa(schemaVersion),
			"group_id":       groupID,
			"handle":         handle,
			"session_id":     sessionID,
			"public":         strconv.FormatBool(input.Public),
		}),
	}, group, nil
}

func upsertParticipantLocked(ctx context.Context, s *groupService, group ConversationGroupRecord, request upsertParticipantRequest) (ConversationGroupParticipant, error) {
	items, err := s.store.List(beads.ListQuery{
		Label:         groupParticipantLabel(request.groupID),
		IncludeClosed: true,
	})
	if err != nil {
		return ConversationGroupParticipant{}, fmt.Errorf("list group participants: %w", err)
	}
	for _, item := range items {
		if err := checkContext(ctx); err != nil {
			return ConversationGroupParticipant{}, err
		}
		if !hasLabel(item, "gc:extmsg-participant") || item.Status == "closed" {
			continue
		}
		record, err := decodeParticipantBead(item)
		if err != nil {
			return ConversationGroupParticipant{}, err
		}
		if record.Handle != request.handle {
			continue
		}
		return updateParticipant(ctx, s, group, request, item, record)
	}
	return createParticipant(ctx, s, group, request)
}

func updateParticipant(ctx context.Context, s *groupService, group ConversationGroupRecord, request upsertParticipantRequest, item beads.Bead, record ConversationGroupParticipant) (ConversationGroupParticipant, error) {
	pendingCleanup := participantPendingCleanup(item, record, request.sessionID)
	out, err := writeParticipant(s, request, item, record, pendingCleanup)
	if err != nil {
		return ConversationGroupParticipant{}, err
	}
	if err := ensureParticipantMembership(ctx, s, group, request.sessionID); err != nil {
		return ConversationGroupParticipant{}, err
	}
	if len(pendingCleanup) == 0 {
		return out, nil
	}
	if err := cleanupParticipantMembership(ctx, s, group, request.groupID, item.ID, pendingCleanup); err != nil {
		return ConversationGroupParticipant{}, err
	}
	return out, nil
}

func participantPendingCleanup(item beads.Bead, record ConversationGroupParticipant, sessionID string) []string {
	pendingCleanup := pendingCleanupSessionIDsFromMetadata(item.Metadata)
	if record.SessionID != "" && record.SessionID != sessionID {
		pendingCleanup = append(pendingCleanup, record.SessionID)
	}
	return removeSessionID(pendingCleanup, sessionID)
}

func writeParticipant(s *groupService, request upsertParticipantRequest, item beads.Bead, record ConversationGroupParticipant, pendingCleanup []string) (ConversationGroupParticipant, error) {
	updateFields := mapsClone(request.fields)
	updateFields["previous_session_id_pending_cleanup"] = encodePendingCleanupSessionIDs(pendingCleanup)
	labelsToAdd, labelsToRemove := recordLabels(item.Labels, []string{groupParticipantSessionLabel(record.SessionID)}, []string{groupParticipantSessionLabel(request.sessionID)})
	if err := s.store.Update(item.ID, beads.UpdateOpts{
		Title:        &request.title,
		Labels:       labelsToAdd,
		RemoveLabels: labelsToRemove,
	}); err != nil {
		return ConversationGroupParticipant{}, fmt.Errorf("update group participant: %w", err)
	}
	if err := s.store.SetMetadataBatch(item.ID, updateFields); err != nil {
		return ConversationGroupParticipant{}, fmt.Errorf("update participant metadata: %w", err)
	}
	updated, err := s.store.Get(item.ID)
	if err != nil {
		return ConversationGroupParticipant{}, fmt.Errorf("get participant %s: %w", item.ID, err)
	}
	return decodeParticipantBead(updated)
}

func createParticipant(ctx context.Context, s *groupService, group ConversationGroupRecord, request upsertParticipantRequest) (ConversationGroupParticipant, error) {
	created, err := s.store.Create(beads.Bead{
		Title:    request.title,
		Type:     "task",
		Labels:   []string{"gc:extmsg-participant", labelGroupParticipantBase, groupParticipantLabel(request.groupID), groupParticipantSessionLabel(request.sessionID)},
		Metadata: request.fields,
	})
	if err != nil {
		return ConversationGroupParticipant{}, fmt.Errorf("create group participant: %w", err)
	}
	out, err := decodeParticipantBead(created)
	if err != nil {
		return ConversationGroupParticipant{}, err
	}
	if err := ensureParticipantMembership(ctx, s, group, request.sessionID); err != nil {
		return ConversationGroupParticipant{}, err
	}
	return out, nil
}

func ensureParticipantMembership(ctx context.Context, s *groupService, group ConversationGroupRecord, sessionID string) error {
	if s.transcript == nil {
		return nil
	}
	_, err := s.transcript.EnsureMembership(ctx, EnsureMembershipInput{
		Caller:         groupTranscriptCaller(),
		Conversation:   group.RootConversation,
		SessionID:      sessionID,
		BackfillPolicy: MembershipBackfillAll,
		Owner:          MembershipOwnerGroup,
		Now:            timeNow.v(),
	})
	if err != nil {
		return wrapTranscriptSyncError("ensure transcript membership after participant upsert", err)
	}
	return nil
}

func cleanupParticipantMembership(ctx context.Context, s *groupService, group ConversationGroupRecord, groupID, participantID string, pendingCleanup []string) error {
	activeSessions, err := s.activeParticipantSessionCounts(ctx, groupID)
	if err != nil {
		return err
	}
	remainingCleanup := make([]string, 0, len(pendingCleanup))
	var cleanupErr error
	for _, cleanupSessionID := range pendingCleanup {
		if activeSessions[cleanupSessionID] > 0 {
			continue
		}
		removeErr := s.transcript.RemoveMembership(ctx, RemoveMembershipInput{
			Caller:       groupTranscriptCaller(),
			Conversation: group.RootConversation,
			SessionID:    cleanupSessionID,
			Owner:        MembershipOwnerGroup,
			Now:          timeNow.v(),
		})
		if removeErr == nil || errors.Is(removeErr, ErrMembershipNotFound) {
			continue
		}
		cleanupErr = removeErr
		remainingCleanup = append(remainingCleanup, cleanupSessionID)
	}
	if err := s.setParticipantPendingCleanup(participantID, remainingCleanup); err != nil {
		return err
	}
	if len(remainingCleanup) > 0 {
		return wrapTranscriptSyncError("remove transcript membership after participant reassignment", cleanupErr)
	}
	return nil
}

func (s *groupService) RemoveParticipant(ctx context.Context, caller Caller, input RemoveParticipantInput) error {
	return removeParticipant(ctx, s, caller, input)
}

func removeParticipant(ctx context.Context, s *groupService, caller Caller, input RemoveParticipantInput) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	groupID := strings.TrimSpace(input.GroupID)
	if groupID == "" {
		return fmt.Errorf("%w: group_id required", ErrInvalidInput)
	}
	handle, err := validateHandle(input.Handle)
	if err != nil {
		return err
	}
	group, err := s.getGroupByID(groupID)
	if err != nil {
		return err
	}
	if err := authorizeMutation(caller, group.RootConversation); err != nil {
		return err
	}
	var found bool
	err = withLockKey(s.locks, groupParticipantsMutationLock(groupID), func() error {
		var err error
		found, err = removeParticipantLocked(ctx, s, group, groupID, handle)
		return err
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrGroupRouteNotFound
	}
	return nil
}

func removeParticipantLocked(ctx context.Context, s *groupService, group ConversationGroupRecord, groupID, handle string) (bool, error) {
	items, err := s.store.List(beads.ListQuery{
		Label:         groupParticipantLabel(groupID),
		IncludeClosed: true,
	})
	if err != nil {
		return false, fmt.Errorf("list group participants: %w", err)
	}
	seenSessionIDs := make(map[string]struct{})
	sessionIDs := make([]string, 0)
	found := false
	for _, item := range items {
		matched, itemSessionIDs, err := removeParticipantItem(s, item, handle, seenSessionIDs)
		if err != nil {
			return false, err
		}
		if !matched {
			continue
		}
		found = true
		sessionIDs = append(sessionIDs, itemSessionIDs...)
	}
	if err := removeParticipantMembership(ctx, s, group, groupID, sessionIDs); err != nil {
		return false, err
	}
	return found, nil
}

func removeParticipantItem(s *groupService, item beads.Bead, handle string, seenSessionIDs map[string]struct{}) (bool, []string, error) {
	if !hasLabel(item, "gc:extmsg-participant") {
		return false, nil, nil
	}
	record, err := decodeParticipantBead(item)
	if err != nil {
		return false, nil, err
	}
	if record.Handle != handle {
		return false, nil, nil
	}
	sessionIDs := make([]string, 0, 1)
	sessionIDs = appendUniqueSessionID(sessionIDs, seenSessionIDs, record.SessionID)
	for _, pendingSessionID := range pendingCleanupSessionIDsFromMetadata(item.Metadata) {
		sessionIDs = appendUniqueSessionID(sessionIDs, seenSessionIDs, pendingSessionID)
	}
	if item.Status != "closed" {
		if err := s.store.Close(item.ID); err != nil {
			return false, nil, fmt.Errorf("close participant %s: %w", item.ID, err)
		}
	}
	return true, sessionIDs, nil
}

func removeParticipantMembership(ctx context.Context, s *groupService, group ConversationGroupRecord, groupID string, sessionIDs []string) error {
	if s.transcript == nil {
		return nil
	}
	activeSessions, err := s.activeParticipantSessionCounts(ctx, groupID)
	if err != nil {
		return err
	}
	for _, sessionID := range sessionIDs {
		if activeSessions[sessionID] > 0 {
			continue
		}
		if err := s.transcript.RemoveMembership(ctx, RemoveMembershipInput{
			Caller:       groupTranscriptCaller(),
			Conversation: group.RootConversation,
			SessionID:    sessionID,
			Owner:        MembershipOwnerGroup,
			Now:          timeNow.v(),
		}); err != nil && !errors.Is(err, ErrMembershipNotFound) {
			return wrapTranscriptSyncError("remove transcript membership after participant removal", err)
		}
	}
	return nil
}

func appendUniqueSessionID(sessionIDs []string, seen map[string]struct{}, sessionID string) []string {
	if sessionID == "" {
		return sessionIDs
	}
	if _, ok := seen[sessionID]; ok {
		return sessionIDs
	}
	seen[sessionID] = struct{}{}
	return append(sessionIDs, sessionID)
}

func (s *groupService) ResolveInbound(ctx context.Context, event ExternalInboundMessage) (*GroupRouteDecision, error) {
	return resolveInbound(ctx, s, event)
}

func resolveInbound(ctx context.Context, s *groupService, event ExternalInboundMessage) (*GroupRouteDecision, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	ref, err := validateConversationRef(event.Conversation)
	if err != nil {
		return nil, err
	}
	group, err := s.findGroupByRoot(ref)
	if err != nil {
		return nil, err
	}
	if group == nil {
		return &GroupRouteDecision{Match: GroupRouteNoMatch}, nil
	}
	participants, err := s.listParticipants(group.ID)
	if err != nil {
		return nil, err
	}
	return routeInbound(group, participants, event), nil
}

func routeInbound(group *ConversationGroupRecord, participants []ConversationGroupParticipant, event ExternalInboundMessage) *GroupRouteDecision {
	byHandle := make(map[string]ConversationGroupParticipant, len(participants))
	for _, participant := range participants {
		byHandle[participant.Handle] = participant
	}
	if explicit := normalizeHandle(event.ExplicitTarget); explicit != "" {
		target, ok := byHandle[explicit]
		if !ok {
			return &GroupRouteDecision{Match: GroupRouteNoMatch}
		}
		return &GroupRouteDecision{
			Match:           GroupRouteExplicitTarget,
			TargetSessionID: target.SessionID,
			UpdateCursor:    true,
		}
	}
	if target, ok := byHandle[group.LastAddressedHandle]; ok {
		return &GroupRouteDecision{
			Match:           GroupRouteLastAddressed,
			TargetSessionID: target.SessionID,
		}
	}
	if target, ok := byHandle[group.DefaultHandle]; ok {
		return &GroupRouteDecision{
			Match:           GroupRouteDefault,
			TargetSessionID: target.SessionID,
		}
	}
	return &GroupRouteDecision{Match: GroupRouteNoMatch}
}

func (s *groupService) UpdateCursor(ctx context.Context, caller Caller, input UpdateCursorInput) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	ref, err := validateConversationRef(input.RootConversation)
	if err != nil {
		return err
	}
	if err := authorizeMutation(caller, ref); err != nil {
		return err
	}
	handle := normalizeHandle(input.Handle)
	group, err := s.findGroupByRoot(ref)
	if err != nil {
		return err
	}
	if group == nil {
		return ErrGroupNotFound
	}
	return s.updateGroupCursor(group, handle)
}

func (s *groupService) updateGroupCursor(group *ConversationGroupRecord, handle string) error {
	if handle == "" {
		return s.store.SetMetadata(group.ID, "last_addressed_handle", "")
	}
	participants, err := s.listParticipants(group.ID)
	if err != nil {
		return err
	}
	if !containsGroupParticipantHandle(participants, handle) {
		return ErrGroupRouteNotFound
	}
	return s.store.SetMetadata(group.ID, "last_addressed_handle", handle)
}

func containsGroupParticipantHandle(participants []ConversationGroupParticipant, handle string) bool {
	for _, participant := range participants {
		if participant.Handle == handle {
			return true
		}
	}
	return false
}

// FindByConversation looks up an existing group by its root conversation.
func (s *groupService) FindByConversation(_ context.Context, _ Caller, ref ConversationRef) (*ConversationGroupRecord, error) {
	group, err := s.findGroupByRoot(ref)
	if err != nil {
		return nil, err
	}
	if group == nil {
		return nil, ErrGroupNotFound
	}
	return group, nil
}

func (s *groupService) findGroupByRoot(ref ConversationRef) (*ConversationGroupRecord, error) {
	items, err := s.store.List(beads.ListQuery{Label: groupRootLabel(ref)})
	if err != nil {
		return nil, fmt.Errorf("list groups by root label: %w", err)
	}
	var out *ConversationGroupRecord
	for _, item := range items {
		if !hasLabel(item, "gc:extmsg-group") || item.Status == "closed" {
			continue
		}
		record, err := decodeGroupBead(item)
		if err != nil {
			return nil, err
		}
		if !sameConversationRef(record.RootConversation, ref) {
			continue
		}
		if out != nil {
			return nil, fmt.Errorf("%w: multiple groups for %s", ErrInvariantViolation, conversationLockKey(ref))
		}
		rec := record
		out = &rec
	}
	return out, nil
}

func (s *groupService) getGroupByID(groupID string) (ConversationGroupRecord, error) {
	item, err := s.store.Get(groupID)
	if err != nil {
		return ConversationGroupRecord{}, fmt.Errorf("get group %s: %w", groupID, err)
	}
	if !hasLabel(item, "gc:extmsg-group") || item.Status == "closed" {
		return ConversationGroupRecord{}, ErrGroupNotFound
	}
	return decodeGroupBead(item)
}

func (s *groupService) listParticipants(groupID string) ([]ConversationGroupParticipant, error) {
	items, err := s.store.List(beads.ListQuery{Label: groupParticipantLabel(groupID)})
	if err != nil {
		return nil, fmt.Errorf("list group participants: %w", err)
	}
	out := make([]ConversationGroupParticipant, 0, len(items))
	seen := make(map[string]ConversationGroupParticipant)
	for _, item := range items {
		if !hasLabel(item, "gc:extmsg-participant") || item.Status == "closed" {
			continue
		}
		record, err := decodeParticipantBead(item)
		if err != nil {
			return nil, err
		}
		if existing, ok := seen[record.Handle]; ok {
			return nil, fmt.Errorf("%w: duplicate participants for handle %s (%s, %s)", ErrInvariantViolation, record.Handle, existing.ID, record.ID)
		}
		seen[record.Handle] = record
		out = append(out, record)
	}
	return out, nil
}

func (s *groupService) activeParticipantSessionCounts(ctx context.Context, groupID string) (map[string]int, error) {
	items, err := s.store.List(beads.ListQuery{Label: groupParticipantLabel(groupID)})
	if err != nil {
		return nil, fmt.Errorf("list group participants: %w", err)
	}
	counts := make(map[string]int)
	for _, item := range items {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if !hasLabel(item, "gc:extmsg-participant") || item.Status == "closed" {
			continue
		}
		record, err := decodeParticipantBead(item)
		if err != nil {
			return nil, err
		}
		if record.SessionID == "" {
			continue
		}
		counts[record.SessionID]++
	}
	return counts, nil
}

func (s *groupService) setParticipantPendingCleanup(participantID string, sessionIDs []string) error {
	if err := s.store.SetMetadata(participantID, "previous_session_id_pending_cleanup", encodePendingCleanupSessionIDs(sessionIDs)); err != nil {
		return fmt.Errorf("set participant pending cleanup: %w", err)
	}
	return nil
}

func groupParticipantsMutationLock(groupID string) string {
	return groupParticipantLabel(groupID) + ":mutation"
}

func mapsClone(src map[string]string) map[string]string {
	if len(src) == 0 {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func pendingCleanupSessionIDsFromMetadata(metadata map[string]string) []string {
	raw := strings.TrimSpace(metadata["previous_session_id_pending_cleanup"])
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		sessionID := strings.TrimSpace(part)
		if sessionID == "" {
			continue
		}
		if _, ok := seen[sessionID]; ok {
			continue
		}
		seen[sessionID] = struct{}{}
		out = append(out, sessionID)
	}
	slices.Sort(out)
	return out
}

func encodePendingCleanupSessionIDs(sessionIDs []string) string {
	if len(sessionIDs) == 0 {
		return ""
	}
	normalized := make([]string, 0, len(sessionIDs))
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		sessionID = strings.TrimSpace(sessionID)
		if sessionID == "" {
			continue
		}
		if _, ok := seen[sessionID]; ok {
			continue
		}
		seen[sessionID] = struct{}{}
		normalized = append(normalized, sessionID)
	}
	slices.Sort(normalized)
	return strings.Join(normalized, ",")
}

func removeSessionID(sessionIDs []string, target string) []string {
	target = strings.TrimSpace(target)
	if target == "" {
		return pendingCleanupSessionIDsFromMetadata(map[string]string{"previous_session_id_pending_cleanup": encodePendingCleanupSessionIDs(sessionIDs)})
	}
	out := make([]string, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		sessionID = strings.TrimSpace(sessionID)
		if sessionID == "" || sessionID == target {
			continue
		}
		out = append(out, sessionID)
	}
	return pendingCleanupSessionIDsFromMetadata(map[string]string{"previous_session_id_pending_cleanup": encodePendingCleanupSessionIDs(out)})
}

func decodeGroupBead(b beads.Bead) (ConversationGroupRecord, error) {
	ref, err := conversationRefFromMetadata(b.Metadata)
	if err != nil {
		return ConversationGroupRecord{}, err
	}
	return ConversationGroupRecord{
		ID:                  b.ID,
		SchemaVersion:       parseInt(b.Metadata, "schema_version"),
		RootConversation:    ref,
		Mode:                GroupMode(strings.TrimSpace(b.Metadata["mode"])),
		DefaultHandle:       normalizeHandle(b.Metadata["default_handle"]),
		LastAddressedHandle: normalizeHandle(b.Metadata["last_addressed_handle"]),
		FanoutPolicy: FanoutPolicy{
			Enabled:                    parseBool(b.Metadata, "fanout_enabled"),
			AllowUntargetedPublication: parseBool(b.Metadata, "fanout_allow_untargeted"),
			MaxPeerTriggeredPublishes:  parseInt(b.Metadata, "fanout_max_peer_triggered_publishes"),
			MaxTotalPeerDeliveries:     parseInt(b.Metadata, "fanout_max_total_peer_deliveries"),
		},
		Metadata: decodePrefixedMetadata(b.Metadata),
	}, nil
}

//nolint:unparam // error return reserved for future decoding failures
func decodeParticipantBead(b beads.Bead) (ConversationGroupParticipant, error) {
	return ConversationGroupParticipant{
		ID:        b.ID,
		GroupID:   strings.TrimSpace(b.Metadata["group_id"]),
		Handle:    normalizeHandle(b.Metadata["handle"]),
		SessionID: strings.TrimSpace(b.Metadata["session_id"]),
		Public:    parseBool(b.Metadata, "public"),
		Metadata:  decodePrefixedMetadata(b.Metadata),
	}, nil
}
