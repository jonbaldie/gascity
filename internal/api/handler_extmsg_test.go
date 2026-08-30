package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/session"
)

type testExtMsgAdapter struct {
	publishCalls        []extmsg.PublishRequest
	receiptConversation extmsg.ConversationRef
}

func (a *testExtMsgAdapter) Name() string { return "test-extmsg-adapter" }

func (a *testExtMsgAdapter) Capabilities() extmsg.AdapterCapabilities {
	return extmsg.AdapterCapabilities{}
}

func (a *testExtMsgAdapter) VerifyAndNormalizeInbound(context.Context, extmsg.InboundPayload) (*extmsg.ExternalInboundMessage, error) {
	panic("unexpected VerifyAndNormalizeInbound call")
}

func (a *testExtMsgAdapter) Publish(_ context.Context, req extmsg.PublishRequest) (*extmsg.PublishReceipt, error) {
	a.publishCalls = append(a.publishCalls, req)
	conversation := req.Conversation
	if a.receiptConversation != (extmsg.ConversationRef{}) {
		conversation = a.receiptConversation
	}
	return &extmsg.PublishReceipt{
		MessageID:    "discord-msg-1",
		Conversation: conversation,
		Delivered:    true,
	}, nil
}

func (a *testExtMsgAdapter) EnsureChildConversation(context.Context, extmsg.ConversationRef, string) (*extmsg.ConversationRef, error) {
	panic("unexpected EnsureChildConversation call")
}

func setupExtMsgOutboundPeer(t *testing.T, bindRef, memberRef extmsg.ConversationRef, adapter *testExtMsgAdapter) (*fakeState, *Server, session.Info) {
	t.Helper()
	fs := newSessionFakeState(t)
	srv := New(fs)
	services := extmsg.NewServices(fs.cityBeadStore)
	fs.extmsgSvc = &services
	registry := extmsg.NewAdapterRegistry()
	registry.Register(extmsg.AdapterKey{Provider: "discord", AccountID: "acct-1"}, adapter)
	fs.adapterReg = registry
	source := createTestSession(t, fs.cityBeadStore, fs.sp, "Publisher")
	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}
	now := time.Now().UTC()
	if _, err := services.Bindings.Bind(context.Background(), caller, extmsg.BindInput{
		Conversation: bindRef,
		SessionID:    source.ID,
		Now:          now,
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := services.Transcript.EnsureMembership(context.Background(), extmsg.EnsureMembershipInput{
		Caller:         caller,
		Conversation:   memberRef,
		SessionID:      "myrig/worker",
		BackfillPolicy: extmsg.MembershipBackfillSinceJoin,
		Owner:          extmsg.MembershipOwnerManual,
		Now:            now,
	}); err != nil {
		t.Fatalf("EnsureMembership(peer): %v", err)
	}
	return fs, srv, source
}

func postExtMsgOutbound(t *testing.T, fs *fakeState, srv *Server, sessionID string, ref extmsg.ConversationRef, text string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"session_id": sessionID,
		"conversation": map[string]any{
			"scope_id":        ref.ScopeID,
			"provider":        ref.Provider,
			"account_id":      ref.AccountID,
			"conversation_id": ref.ConversationID,
			"kind":            ref.Kind,
		},
		"text": text,
	})
	if err != nil {
		t.Fatalf("Marshal(body): %v", err)
	}
	req := newPostRequest(cityURL(fs, "/extmsg/outbound"), strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	return rec
}

func waitNamedPeerSession(t *testing.T, store beads.Store, name string) string {
	t.Helper()
	var peerID string
	var err error
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		peerID, err = session.ResolveSessionID(store, name)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("ResolveSessionID(%s): %v", name, err)
	}
	peerBead, err := store.Get(peerID)
	if err != nil {
		t.Fatalf("Get(peer): %v", err)
	}
	peerSessionName := peerBead.Metadata["session_name"]
	if peerSessionName == "" {
		t.Fatal("materialized peer session missing session_name")
	}
	return peerSessionName
}

func TestHandleExtMsgOutboundNotifiesPeerMembersAndMaterializesNamedSessions(t *testing.T) {
	adapter := &testExtMsgAdapter{}
	ref := extmsg.ConversationRef{
		ScopeID:        "guild-1",
		Provider:       "discord",
		AccountID:      "acct-1",
		ConversationID: "thread-1",
		Kind:           extmsg.ConversationThread,
	}
	fs, srv, source := setupExtMsgOutboundPeer(t, ref, ref, adapter)
	if _, err := session.ResolveSessionID(fs.cityBeadStore, "myrig/worker"); err == nil {
		t.Fatal("named peer should not be materialized before outbound publish")
	}

	postExtMsgOutbound(t, fs, srv, source.ID, ref, "hello peers")
	if len(adapter.publishCalls) != 1 {
		t.Fatalf("publish calls = %d, want 1", len(adapter.publishCalls))
	}
	if adapter.publishCalls[0].Text != "hello peers" {
		t.Fatalf("publish text = %q, want hello peers", adapter.publishCalls[0].Text)
	}

	peerSessionName := waitNamedPeerSession(t, fs.cityBeadStore, "myrig/worker")
	if !fs.sp.IsRunning(peerSessionName) {
		t.Fatalf("peer session %q should be running after outbound publish", peerSessionName)
	}

	peerNudges := 0
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		peerNudges = 0
		for _, call := range fs.sp.Calls {
			if call.Method != "Nudge" {
				continue
			}
			if call.Name == source.SessionName {
				t.Fatalf("source session should not receive peer publish nudge; calls=%#v", fs.sp.Calls)
			}
			if call.Name == peerSessionName && strings.Contains(call.Message, "hello peers") {
				peerNudges++
			}
		}
		if peerNudges == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if peerNudges != 1 {
		t.Fatalf("peer nudge count = %d, want 1; calls=%#v", peerNudges, fs.sp.Calls)
	}
}

func TestExtmsgNotifyMembersDoesNotMaterializeExcludedNamedSender(t *testing.T) {
	fs := newSessionFakeState(t)
	srv := New(fs)

	services := extmsg.NewServices(fs.cityBeadStore)
	fs.extmsgSvc = &services

	ref := extmsg.ConversationRef{
		ScopeID:        "guild-1",
		Provider:       "discord",
		AccountID:      "acct-1",
		ConversationID: "thread-1",
		Kind:           extmsg.ConversationThread,
	}
	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}
	if _, err := services.Transcript.EnsureMembership(context.Background(), extmsg.EnsureMembershipInput{
		Caller:         caller,
		Conversation:   ref,
		SessionID:      "myrig/worker",
		BackfillPolicy: extmsg.MembershipBackfillSinceJoin,
		Owner:          extmsg.MembershipOwnerManual,
		Now:            time.Now().UTC(),
	}); err != nil {
		t.Fatalf("EnsureMembership(sender): %v", err)
	}
	if _, err := session.ResolveSessionID(fs.cityBeadStore, "myrig/worker"); err == nil {
		t.Fatal("named sender should not be materialized before notify")
	}

	srv.extmsgNotifyMembers(context.Background(), ref, "worker", "agent", "self update", "myrig/worker")

	if _, err := session.ResolveSessionID(fs.cityBeadStore, "myrig/worker"); err == nil {
		t.Fatal("excluded named sender was materialized")
	}
	for _, call := range fs.sp.Calls {
		if call.Method == "Nudge" {
			t.Fatalf("excluded sender should not receive nudge; calls=%#v", fs.sp.Calls)
		}
	}
}

func TestHandleExtMsgOutboundNotifiesDeliveredConversationMembers(t *testing.T) {
	requestRef := extmsg.ConversationRef{
		ScopeID:        "guild-1",
		Provider:       "discord",
		AccountID:      "acct-1",
		ConversationID: "thread-request",
		Kind:           extmsg.ConversationThread,
	}
	deliveredRef := requestRef
	deliveredRef.ConversationID = "thread-delivered"
	adapter := &testExtMsgAdapter{receiptConversation: deliveredRef}
	fs, srv, source := setupExtMsgOutboundPeer(t, requestRef, deliveredRef, adapter)

	postExtMsgOutbound(t, fs, srv, source.ID, requestRef, "hello delivered peers")
	peerSessionName := waitNamedPeerSession(t, fs.cityBeadStore, "myrig/worker")

	found := false
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, call := range fs.sp.Calls {
			if call.Method == "Nudge" && call.Name == peerSessionName && strings.Contains(call.Message, "thread-delivered") {
				found = true
				break
			}
		}
		if found {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !found {
		t.Fatalf("delivered conversation peer nudge not found; calls=%#v", fs.sp.Calls)
	}
}
