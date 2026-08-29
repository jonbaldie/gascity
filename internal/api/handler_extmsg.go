package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/session"
)

// extmsgEmitEvent builds an event emitter closure for extmsg handlers.
// The payload parameter is the events.Payload sealed interface so only
// types registered in the central event-payload registry are accepted
// — ad-hoc map[string]any emissions are a compile-time error
// (Principle 7). The json.Marshal below is the internal bus
// serialization permitted by the Principle 4 edge case; the SSE
// projection decodes these bytes back into the typed Go variant via
// events.DecodePayload before emitting on the wire.
func (s *Server) extmsgEmitEvent() func(string, string, events.Payload) {
	ep := s.state.EventProvider()
	if ep == nil {
		return func(string, string, events.Payload) {}
	}
	return func(eventType, subject string, payload events.Payload) {
		b, err := json.Marshal(payload)
		if err != nil {
			fmt.Fprintf(os.Stderr, "extmsg: marshal event payload: %v\n", err)
			return
		}
		ep.Record(events.Event{
			Type:    eventType,
			Subject: subject,
			Payload: b,
		})
	}
}

func extmsgHandleLabel(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	if idx := strings.LastIndex(value, "/"); idx >= 0 && idx+1 < len(value) {
		return value[idx+1:]
	}
	return value
}

func (s *Server) extmsgSessionHandleForSelector(selector string) string {
	store := s.state.CityBeadStore()
	if store == nil {
		return extmsgHandleLabel(selector)
	}
	resolvedID, err := session.ResolveSessionIDAllowClosed(store, selector)
	if err != nil {
		return extmsgHandleLabel(selector)
	}
	return s.extmsgSessionHandleForResolvedID(resolvedID, selector)
}

func (s *Server) extmsgSessionHandleForResolvedID(resolvedID, fallback string) string {
	store := s.state.CityBeadStore()
	if store == nil {
		return extmsgHandleLabel(fallback)
	}
	b, err := store.Get(resolvedID)
	if err != nil {
		return extmsgHandleLabel(fallback)
	}
	if alias := strings.TrimSpace(b.Metadata["alias"]); alias != "" {
		return extmsgHandleLabel(alias)
	}
	if sessionName := strings.TrimSpace(b.Metadata["session_name"]); sessionName != "" {
		return extmsgHandleLabel(sessionName)
	}
	return extmsgHandleLabel(fallback)
}

// extmsgNotifyMembers sends a peer-publication reminder to transcript members
// via the session message API. This treats membership as the routing truth and
// lets session resolution materialize or wake named sessions on first receive.
func (s *Server) extmsgNotifyMembers(
	ctx context.Context,
	conv extmsg.ConversationRef,
	actorDisplayName string,
	actorKind string,
	text string,
	excludeSelector string,
) {
	svc := s.state.ExtMsgServices()
	store := s.state.CityBeadStore()
	if svc == nil || store == nil {
		return
	}
	members, ok := s.extmsgMemberList(ctx, svc.Transcript, conv)
	if !ok {
		return
	}
	excludedResolvedID, excludedSelector := s.extmsgExcludedMember(ctx, store, excludeSelector)
	notification := extmsgMemberNotification{
		ctx:                ctx,
		store:              store,
		conv:               conv,
		actorDisplayName:   actorDisplayName,
		actorKind:          actorKind,
		text:               text,
		excludedSelector:   excludedSelector,
		excludedResolvedID: excludedResolvedID,
	}

	var wg sync.WaitGroup
	for _, m := range members {
		wg.Add(1)
		go func(sessionSelector string) {
			defer wg.Done()
			s.notifyExtMsgMember(notification, sessionSelector)
		}(m.SessionID)
	}
	wg.Wait()
}

type extmsgMemberNotification struct {
	ctx                context.Context
	store              beads.Store
	conv               extmsg.ConversationRef
	actorDisplayName   string
	actorKind          string
	text               string
	excludedSelector   string
	excludedResolvedID string
}

func (s *Server) extmsgMemberList(ctx context.Context, transcript extmsg.TranscriptService, conv extmsg.ConversationRef) ([]extmsg.ConversationMembershipRecord, bool) {
	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "extmsg-notify"}
	members, err := transcript.ListMemberships(ctx, caller, conv)
	if err != nil {
		log.Printf("extmsg: ListMemberships failed for %s/%s: %v", conv.Provider, conv.ConversationID, err)
		return nil, false
	}
	return members, true
}

func (s *Server) extmsgExcludedMember(ctx context.Context, store beads.Store, excludeSelector string) (string, string) {
	normalized := apiNormalizeSessionTarget(excludeSelector)
	selector := strings.TrimSpace(excludeSelector)
	if selector == "" {
		return "", normalized
	}
	resolvedID, err := s.resolveSessionTargetIDWithContext(ctx, store, selector, apiSessionResolveOptions{})
	if err != nil {
		log.Printf("extmsg: resolve sender %s failed: %v", selector, err)
		return "", normalized
	}
	return resolvedID, normalized
}

func (s *Server) notifyExtMsgMember(notification extmsgMemberNotification, sessionSelector string) {
	if notification.excludedSelector != "" && apiNormalizeSessionTarget(sessionSelector) == notification.excludedSelector {
		return
	}
	resolvedID, materialized, ok := s.resolveExtMsgMember(notification, sessionSelector)
	if !ok || isExtMsgExcludedMember(notification, sessionSelector, resolvedID) {
		return
	}
	if materialized {
		log.Printf("extmsg: materialized session %s as %s for conversation %s/%s", sessionSelector, resolvedID, notification.conv.Provider, notification.conv.ConversationID)
	}
	s.sendExtMsgMemberNotification(notification, sessionSelector, resolvedID)
}

func (s *Server) resolveExtMsgMember(notification extmsgMemberNotification, sessionSelector string) (string, bool, bool) {
	preexistingID, preErr := s.resolveSessionTargetIDWithContext(notification.ctx, notification.store, sessionSelector, apiSessionResolveOptions{})
	if preErr == nil && preexistingID != "" {
		return preexistingID, false, true
	}
	resolvedID, err := s.resolveSessionIDMaterializingNamedWithContext(notification.ctx, notification.store, sessionSelector)
	if err != nil {
		log.Printf("extmsg: resolve session %s failed: %v", sessionSelector, err)
		return "", false, false
	}
	return resolvedID, preErr != nil, true
}

func isExtMsgExcludedMember(notification extmsgMemberNotification, sessionSelector, resolvedID string) bool {
	if notification.excludedResolvedID != "" && resolvedID == notification.excludedResolvedID {
		return true
	}
	return notification.excludedSelector != "" && apiNormalizeSessionTarget(sessionSelector) == notification.excludedSelector
}

func (s *Server) sendExtMsgMemberNotification(notification extmsgMemberNotification, sessionSelector, resolvedID string) {
	handle := s.extmsgSessionHandleForResolvedID(resolvedID, sessionSelector)
	nudge := formatExtMsgMemberNudge(notification, handle)
	if err := s.sendBackgroundMessageToSession(notification.ctx, notification.store, resolvedID, nudge); err != nil {
		log.Printf("extmsg: notify %s failed: %v", sessionSelector, err)
	}
}

func formatExtMsgMemberNudge(notification extmsgMemberNotification, handle string) string {
	return fmt.Sprintf("<system-reminder>\nNew message in shared conversation %s/%s:\n\n"+
		"- %s (%s): %s\n\n"+
		"To reply in Discord, write your response to a file and run:\n"+
		"  gc discord reply-current --conversation-id %s --body-file <path>\n"+
		"Prefix your reply with your agent handle in bold (e.g., **%s:** your message).\n"+
		"Run 'gc transcript read --ack' after responding to mark as read.\n"+"</system-reminder>",
		notification.conv.Provider, notification.conv.ConversationID,
		notification.actorDisplayName, notification.actorKind, notification.text,
		notification.conv.ConversationID,
		handle,
	)
}

func (s *Server) extmsgNotifyInboundMembers(ctx context.Context, msg extmsg.ExternalInboundMessage) {
	actorKind := "agent"
	if !msg.Actor.IsBot {
		actorKind = "human"
	}
	s.extmsgNotifyMembers(ctx, msg.Conversation, msg.Actor.DisplayName, actorKind, msg.Text, "")
}
