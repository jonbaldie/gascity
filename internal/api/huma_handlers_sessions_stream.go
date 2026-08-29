package api

import (
	"context"
	"errors"
	"log"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/sse"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// SSE stream handlers for the session endpoint. resolveSessionStream picks
// the right transcript format and source; streamSession drives the actual
// per-request streaming loop.

func (s *Server) resolveSessionStream(ctx context.Context, input *SessionStreamInput) (*sessionStreamState, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}
	return s.resolveSessionStreamForStore(ctx, input, store)
}

func (s *Server) resolveSessionStreamForStore(ctx context.Context, input *SessionStreamInput, store beads.Store) (*sessionStreamState, error) {
	id, err := s.resolveSessionIDAllowClosedWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	info, handle, err := s.resolveSessionStreamSession(store, id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	historyReq := sessionStreamHistoryRequest(input, info)
	history, hasHistory, err := resolveSessionStreamHistory(ctx, handle, historyReq)
	if err != nil {
		return nil, err
	}

	state, stateErr := handle.State(ctx)
	if stateErr != nil {
		return nil, humaSessionManagerError(stateErr)
	}
	running := workerPhaseHasLiveOutput(state.Phase)
	if !hasHistory && !running {
		return nil, huma.Error404NotFound("session " + id + " has no live output")
	}

	return &sessionStreamState{
		Info:       info,
		Handle:     handle,
		History:    history,
		HistoryReq: historyReq,
		HasHistory: hasHistory,
		Running:    running,
	}, nil
}

func (s *Server) resolveSessionStreamSession(store beads.Store, id string) (session.Info, worker.Handle, error) {
	info, err := s.sessionManager(store).Get(id)
	if err != nil {
		return session.Info{}, nil, err
	}
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		return session.Info{}, nil, err
	}
	return info, handle, nil
}

func sessionStreamHistoryRequest(input *SessionStreamInput, info session.Info) worker.HistoryRequest {
	request := worker.HistoryRequest{}
	if input.Format == "raw" && !info.Closed {
		request.TailCompactions = 1
	}
	return request
}

func resolveSessionStreamHistory(ctx context.Context, handle worker.HistoryHandle, request worker.HistoryRequest) (*worker.HistorySnapshot, bool, error) {
	history, err := handle.History(worker.WithoutOperationEvents(ctx), request)
	if err != nil && !errors.Is(err, worker.ErrHistoryUnavailable) {
		return nil, false, huma.Error500InternalServerError("reading session history: " + err.Error())
	}
	return history, err == nil && history != nil, nil
}

// checkSessionStream is the precheck for GET /v0/session/{id}/stream.

func (s *Server) checkSessionStream(ctx context.Context, input *SessionStreamInput) error {
	state, err := s.resolveSessionStream(ctx, input)
	if err != nil {
		return err
	}
	input.resolved = state
	return nil
}

// streamSession is the SSE streaming callback for GET /v0/session/{id}/stream.

func (s *Server) streamSession(hctx huma.Context, input *SessionStreamInput, send sse.Sender) {
	reqCtx := hctx.Context()
	state := input.resolved
	if state == nil {
		if !s.resolveSessionStreamBody(reqCtx, input) {
			return
		}
		state = input.resolved
	}
	s.setSessionStreamHeaders(hctx, state)
	s.streamSessionBody(reqCtx, input.Format, send, state)
}

func (s *Server) resolveSessionStreamBody(ctx context.Context, input *SessionStreamInput) bool {
	state, err := s.resolveSessionStream(ctx, input)
	if err != nil {
		// Invariant violation: precheck passed, body resolve failed.
		// Session vanished between precheck and streaming start, or a
		// race we didn't anticipate. Headers are already committed so
		// we can't return an HTTP error — log so the next debugger has
		// a starting point instead of a mute disconnect.
		log.Printf("api: session-stream: resolve failed after precheck city=%s id=%s: %v",
			input.CityName, input.ID, err)
		return false
	}
	input.resolved = state
	return true
}

func (s *Server) setSessionStreamHeaders(hctx huma.Context, state *sessionStreamState) {
	if state.Info.State != "" {
		hctx.SetHeader("GC-Session-State", string(state.Info.State))
	}
	if !state.Running {
		hctx.SetHeader("GC-Session-Status", "stopped")
	}
}

func (s *Server) streamSessionBody(ctx context.Context, format string, send sse.Sender, state *sessionStreamState) {
	if state.Info.Closed {
		s.streamClosedSessionSnapshot(format, send, state.Info, state.History)
		return
	}
	if state.HasHistory {
		s.streamSessionHistory(ctx, format, send, state)
		return
	}
	if format == "raw" {
		s.streamSessionRawWithoutHistory(ctx, send, state)
		return
	}
	s.streamSessionPeekHuma(ctx, send, state.Info)
}

func (s *Server) streamClosedSessionSnapshot(format string, send sse.Sender, info session.Info, history *worker.HistorySnapshot) {
	if format == "raw" {
		s.emitClosedSessionSnapshotRawHuma(send, info, history)
		return
	}
	s.emitClosedSessionSnapshotHuma(send, info, history)
}

func (s *Server) streamSessionHistory(ctx context.Context, format string, send sse.Sender, state *sessionStreamState) {
	if format == "raw" {
		s.streamSessionTranscriptLogRawHuma(ctx, send, state.Info, state.Handle, state.History, state.HistoryReq)
		return
	}
	s.streamSessionTranscriptLogHuma(ctx, send, state.Info, state.Handle, state.History)
}

func (s *Server) streamSessionRawWithoutHistory(ctx context.Context, send sse.Sender, state *sessionStreamState) {
	if state.Running {
		s.streamSessionPeekRawHuma(ctx, send, state.Info)
		return
	}
	_ = send(sse.Message{ID: 1, Data: SessionStreamRawMessageEvent{
		ID:       state.Info.ID,
		Template: state.Info.Template,
		Provider: state.Info.Provider,
		Format:   "raw",
		Messages: []SessionRawMessageFrame{},
	}})
}

func (s *Server) emitClosedSessionSnapshotHuma(send sse.Sender, info session.Info, history *worker.HistorySnapshot) {
	if history == nil {
		return
	}
	turns, _ := historySnapshotTurns(history)
	if len(turns) == 0 {
		return
	}

	_ = send(sse.Message{ID: 1, Data: SessionStreamMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "conversation",
		Turns:    turns,
	}})
	_ = send(sse.Message{ID: 2, Data: SessionActivityEvent{Activity: "idle"}})
}

func (s *Server) emitClosedSessionSnapshotRawHuma(send sse.Sender, info session.Info, history *worker.HistorySnapshot) {
	if history == nil {
		return
	}
	rawMessages, _ := historySnapshotRawMessages(history)
	if len(rawMessages) == 0 {
		return
	}

	_ = send(sse.Message{ID: 1, Data: SessionStreamRawMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "raw",
		Messages: wrapRawFrameBytes(rawMessages),
	}})
	_ = send(sse.Message{ID: 2, Data: SessionActivityEvent{Activity: "idle"}})
}
