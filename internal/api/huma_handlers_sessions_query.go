package api

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/worker"
)

// Query-side session handlers (list, get, transcript, pending, agent-list,
// agent-get). Split out of huma_handlers_sessions.go to isolate read-side
// logic from mutations and streaming.

func (s *Server) humaHandleSessionList(_ context.Context, input *SessionListInput) (*ListOutput[sessionResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}
	all, err := listSessionBeadsForReadModel(store)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	items := s.sessionListItems(store, all, input)
	return s.sessionListPage(items, input), nil
}

func (s *Server) sessionListItems(store beads.Store, all []beads.Bead, input *SessionListInput) []sessionResponse {
	listResult := s.sessionManager(store).ListFullFromBeads(all, input.State, input.Template)
	beadIndex := make(map[string]*beads.Bead, len(listResult.Beads))
	for i := range listResult.Beads {
		beadIndex[listResult.Beads[i].ID] = &listResult.Beads[i]
	}
	cfg := s.state.Config()
	hasDeferredQueue := strings.TrimSpace(s.state.CityPath()) != ""
	items := make([]sessionResponse, len(listResult.Sessions))
	for i, sess := range listResult.Sessions {
		items[i] = sessionResponseWithReason(sess, beadIndex[sess.ID], cfg, hasDeferredQueue)
		s.enrichSessionResponse(&items[i], sess, cfg, s.runtimeSessionResponseHandle(sess), input.Peek, false, false)
	}
	return items
}

func sessionListLimit(input *SessionListInput) int {
	if input.Limit <= 0 || input.Limit > maxPaginationLimit {
		return maxPaginationLimit
	}
	return input.Limit
}

func (s *Server) sessionListPage(items []sessionResponse, input *SessionListInput) *ListOutput[sessionResponse] {
	pp := pageParams{Offset: decodeCursor(input.Cursor), Limit: sessionListLimit(input), IsPaging: input.cursorPresent}
	if !pp.IsPaging {
		total := len(items)
		if pp.Limit < len(items) {
			items = items[:pp.Limit]
		}
		return &ListOutput[sessionResponse]{Index: s.latestIndex(), Body: ListBody[sessionResponse]{Items: items, Total: total}}
	}
	page, total, nextCursor := paginate(items, pp)
	if page == nil {
		page = []sessionResponse{}
	}
	return &ListOutput[sessionResponse]{Index: s.latestIndex(), Body: ListBody[sessionResponse]{Items: page, Total: total, NextCursor: nextCursor}}
}

// --- Session Get ---

// humaHandleSessionGet is the Huma-typed handler for GET /v0/session/{id}.

func (s *Server) humaHandleSessionGet(_ context.Context, input *SessionGetInput) (*IndexOutput[sessionResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}
	mgr := s.sessionManager(store)
	cfg := s.state.Config()
	sp := s.state.SessionProvider()

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}
	info, err := mgr.Get(id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	b, _ := store.Get(id)
	wantPeek := input.Peek
	resp := sessionResponseWithReason(info, &b, cfg, strings.TrimSpace(s.state.CityPath()) != "")
	s.enrichSessionResponse(&resp, info, cfg, sp, wantPeek, true, true)
	return &IndexOutput[sessionResponse]{
		Index: s.latestIndex(),
		Body:  resp,
	}, nil
}

// --- Session Create ---

// humaHandleSessionCreate is the Huma-typed handler for POST /v0/sessions.

func (s *Server) humaHandleSessionTranscript(_ context.Context, input *SessionTranscriptInput) (*IndexOutput[sessionTranscriptGetResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	mgr := s.sessionManager(store)
	info, err := mgr.Get(id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	path, err := mgr.TranscriptPath(id, s.sessionLogPaths())
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	if path != "" {
		return s.sessionTranscriptFromPath(info, path, input)
	}

	if input.Format == "raw" {
		return s.emptyRawTranscriptResponse(info), nil
	}

	return s.liveOrEmptyTranscriptResponse(info)
}

func (s *Server) sessionTranscriptFromPath(info session.Info, path string, input *SessionTranscriptInput) (*IndexOutput[sessionTranscriptGetResponse], error) {
	tail, _ := input.Compactions()
	if input.Format == "raw" {
		transcript, err := readRawSessionTranscript(info.Provider, path, tail, input.Before)
		if err != nil {
			return nil, huma.Error500InternalServerError("reading session log: " + err.Error())
		}
		return &IndexOutput[sessionTranscriptGetResponse]{Index: s.latestIndex(), Body: sessionTranscriptGetResponse{
			ID: info.ID, Template: info.Template, Provider: info.Provider, Format: "raw",
			Messages: wrapRawFrameBytes(transcript.RawPayloadBytes()), Pagination: transcript.Pagination,
		}}, nil
	}
	transcript, err := readSessionTranscript(info.Provider, path, tail, input.Before)
	if err != nil {
		return nil, huma.Error500InternalServerError("reading session log: " + err.Error())
	}
	turns := make([]outputTurn, 0, len(transcript.Messages))
	for _, entry := range transcript.Messages {
		turn := entryToTurn(entry)
		if turn.Text != "" {
			turns = append(turns, turn)
		}
	}
	return &IndexOutput[sessionTranscriptGetResponse]{Index: s.latestIndex(), Body: sessionTranscriptGetResponse{
		ID: info.ID, Template: info.Template, Provider: info.Provider, Format: "conversation",
		Turns: turns, Pagination: transcript.Pagination,
	}}, nil
}

func readRawSessionTranscript(provider, path string, tail int, before string) (*sessionlog.Session, error) {
	if before != "" {
		return sessionlog.ReadProviderFileRawOlder(provider, path, tail, before)
	}
	return sessionlog.ReadProviderFileRaw(provider, path, tail)
}

func readSessionTranscript(provider, path string, tail int, before string) (*sessionlog.Session, error) {
	if before != "" {
		return sessionlog.ReadProviderFileOlder(provider, path, tail, before)
	}
	return sessionlog.ReadProviderFile(provider, path, tail)
}

func (s *Server) emptyRawTranscriptResponse(info session.Info) *IndexOutput[sessionTranscriptGetResponse] {
	return &IndexOutput[sessionTranscriptGetResponse]{Index: s.latestIndex(), Body: sessionTranscriptGetResponse{
		ID: info.ID, Template: info.Template, Provider: info.Provider, Format: "raw", Messages: []SessionRawMessageFrame{},
	}}
}

func (s *Server) liveOrEmptyTranscriptResponse(info session.Info) (*IndexOutput[sessionTranscriptGetResponse], error) {
	if info.State != session.StateActive || !s.state.SessionProvider().IsRunning(info.SessionName) {
		return &IndexOutput[sessionTranscriptGetResponse]{Index: s.latestIndex(), Body: sessionTranscriptGetResponse{
			ID: info.ID, Template: info.Template, Provider: info.Provider, Format: "conversation", Turns: []outputTurn{},
		}}, nil
	}
	output, err := s.state.SessionProvider().Peek(info.SessionName, 100)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	turns := []outputTurn{}
	if output != "" {
		turns = append(turns, outputTurn{Role: "output", Text: output})
	}
	return &IndexOutput[sessionTranscriptGetResponse]{Index: s.latestIndex(), Body: sessionTranscriptGetResponse{
		ID: info.ID, Template: info.Template, Provider: info.Provider, Format: "text", Turns: turns,
	}}, nil
}

// --- Session Pending ---

// humaHandleSessionPending is the Huma-typed handler for GET /v0/session/{id}/pending.

func (s *Server) humaHandleSessionPending(_ context.Context, input *SessionIDInput) (*IndexOutput[sessionPendingResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	mgr := s.sessionManager(store)
	pending, supported, err := mgr.Pending(id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	return &IndexOutput[sessionPendingResponse]{
		Index: s.latestIndex(),
		Body: sessionPendingResponse{
			Supported: supported,
			Pending:   pending,
		},
	}, nil
}

// --- Session Patch ---

// humaHandleSessionPatch is the Huma-typed handler for PATCH /v0/session/{id}.

func (s *Server) humaHandleSessionAgentList(_ context.Context, input *SessionIDInput) (*IndexOutput[sessionAgentListResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	mgr := s.sessionManager(store)
	logPath, err := mgr.TranscriptPath(id, s.sessionLogPaths())
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	if logPath == "" {
		return &IndexOutput[sessionAgentListResponse]{
			Index: s.latestIndex(),
			Body:  sessionAgentListResponse{Agents: []sessionlog.AgentMapping{}},
		}, nil
	}

	mappings, err := sessionlog.FindAgentMappings(logPath)
	if err != nil {
		log.Printf("gc api: session %s agent mapping failed for %s: %v", id, logPath, err)
		return nil, huma.Error500InternalServerError("failed to list agents")
	}
	if mappings == nil {
		mappings = []sessionlog.AgentMapping{}
	}
	return &IndexOutput[sessionAgentListResponse]{
		Index: s.latestIndex(),
		Body:  sessionAgentListResponse{Agents: mappings},
	}, nil
}

// --- Session Agent Get ---

// humaHandleSessionAgentGet is the Huma-typed handler for GET /v0/session/{id}/agents/{agentId}.

func (s *Server) humaHandleSessionAgentGet(_ context.Context, input *SessionAgentGetInput) (*IndexOutput[sessionAgentGetResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	if input.AgentID == "" {
		return nil, huma.Error400BadRequest("agentId is required")
	}
	if err := sessionlog.ValidateAgentID(input.AgentID); err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}

	mgr := s.sessionManager(store)
	logPath, err := mgr.TranscriptPath(id, s.sessionLogPaths())
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	if logPath == "" {
		return nil, huma.Error404NotFound("no transcript found for session " + id)
	}

	agentSession, err := sessionlog.ReadAgentSession(logPath, input.AgentID)
	if err != nil {
		if errors.Is(err, sessionlog.ErrAgentNotFound) {
			return nil, huma.Error404NotFound("agent not found")
		}
		return nil, huma.Error500InternalServerError("failed to read agent transcript")
	}

	return &IndexOutput[sessionAgentGetResponse]{
		Index: s.latestIndex(),
		Body: sessionAgentGetResponse{
			Messages: agentSession.RawPayloads(),
			Status:   agentSession.Status,
		},
	}, nil
}

// --- Session Stream (SSE) ---

// sessionStreamState holds the state resolved by checkSessionStream that
// streamSession needs. The Huma input caches it per request so the stream
// body can reuse the initial History/State resolution instead of reloading
// the transcript before the first byte is written.
type sessionStreamState struct {
	Info       session.Info
	Handle     worker.Handle
	History    *worker.HistorySnapshot
	HistoryReq worker.HistoryRequest
	HasHistory bool
	Running    bool
}

// resolveSessionStream is the shared resolution logic used by both the
// precheck and the stream callback. It returns the resolved state or an
// error suitable for HTTP response.
