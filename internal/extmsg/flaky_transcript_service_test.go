package extmsg

import (
	"context"
)

func (f *flakyTranscriptService) Append(context.Context, AppendTranscriptInput) (ConversationTranscriptRecord, error) {
	panic("unexpected Append call")
}

func (f *flakyTranscriptService) List(context.Context, ListTranscriptInput) ([]ConversationTranscriptRecord, error) {
	panic("unexpected List call")
}

func (f *flakyTranscriptService) EnsureMembership(_ context.Context, input EnsureMembershipInput) (ConversationMembershipRecord, error) {
	f.ensureCalls++
	if f.ensureCalls <= f.failEnsureCount {
		return ConversationMembershipRecord{}, f.err
	}
	return ConversationMembershipRecord{Conversation: input.Conversation, SessionID: input.SessionID, Owners: []MembershipOwner{input.Owner}}, nil
}

func (f *flakyTranscriptService) UpdateMembership(context.Context, UpdateMembershipInput) (ConversationMembershipRecord, error) {
	panic("unexpected UpdateMembership call")
}

func (f *flakyTranscriptService) ensureMembershipLocked(input EnsureMembershipInput) (ConversationMembershipRecord, error) {
	return f.EnsureMembership(context.Background(), input)
}

func (f *flakyTranscriptService) RemoveMembership(context.Context, RemoveMembershipInput) error {
	f.removeCalls++
	if f.removeCalls <= f.failRemoveCount {
		return f.err
	}
	return nil
}

func (f *flakyTranscriptService) removeMembershipLocked(input RemoveMembershipInput) error {
	return f.RemoveMembership(context.Background(), input)
}

func (f *flakyTranscriptService) ListMemberships(context.Context, Caller, ConversationRef) ([]ConversationMembershipRecord, error) {
	panic("unexpected ListMemberships call")
}

func (f *flakyTranscriptService) ListConversationsBySession(context.Context, Caller, string) ([]ConversationMembershipRecord, error) {
	panic("unexpected ListConversationsBySession call")
}

func (f *flakyTranscriptService) ListBackfill(context.Context, ListBackfillInput) ([]ConversationTranscriptRecord, error) {
	panic("unexpected ListBackfill call")
}

func (f *flakyTranscriptService) Ack(context.Context, AckMembershipInput) error {
	panic("unexpected Ack call")
}

func (f *flakyTranscriptService) BeginHydration(context.Context, Caller, ConversationRef, map[string]string) (ConversationTranscriptStateRecord, error) {
	panic("unexpected BeginHydration call")
}

func (f *flakyTranscriptService) CompleteHydration(context.Context, Caller, ConversationRef) (ConversationTranscriptStateRecord, error) {
	panic("unexpected CompleteHydration call")
}

func (f *flakyTranscriptService) MarkHydrationFailed(context.Context, Caller, ConversationRef, map[string]string) (ConversationTranscriptStateRecord, error) {
	panic("unexpected MarkHydrationFailed call")
}

func (f *flakyTranscriptService) State(context.Context, Caller, ConversationRef) (*ConversationTranscriptStateRecord, error) {
	panic("unexpected State call")
}
