package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2/sse"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/worker"
)

// SessionStreamMessageEvent carries normalized conversation turns on the
// session SSE stream.
type SessionStreamMessageEvent struct {
	ID         string                     `json:"id"`
	Template   string                     `json:"template"`
	Provider   string                     `json:"provider" doc:"Producing provider identifier (claude, codex, gemini, open-code, etc.)."`
	Format     string                     `json:"format"`
	Turns      []outputTurn               `json:"turns"`
	Pagination *sessionlog.PaginationInfo `json:"pagination,omitempty"`
}

// SessionStreamRawMessageEvent carries provider-native transcript frames on
// the session SSE stream.
type SessionStreamRawMessageEvent struct {
	ID         string                     `json:"id"`
	Template   string                     `json:"template"`
	Provider   string                     `json:"provider" doc:"Producing provider identifier (claude, codex, gemini, open-code, etc.). Consumers use this to dispatch per-provider frame parsing."`
	Format     string                     `json:"format"`
	Messages   []SessionRawMessageFrame   `json:"messages" doc:"Provider-native transcript frames, emitted verbatim as the provider wrote them."`
	Pagination *sessionlog.PaginationInfo `json:"pagination,omitempty"`
}

var sessionStreamPendingStallTimeout = newHook(5 * time.Second)

func runtimePendingInteraction(pending *worker.PendingInteraction) runtime.PendingInteraction {
	return runtime.PendingInteraction{
		RequestID: pending.RequestID,
		Kind:      pending.Kind,
		Prompt:    pending.Prompt,
		Options:   append([]string(nil), pending.Options...),
		Metadata:  cloneStringMap(pending.Metadata),
	}
}

type sessionStreamHistoryHandle interface {
	worker.HistoryHandle
	worker.InteractionHandle
}

type sessionStreamPeekHandle interface {
	worker.PeekHandle
	worker.InteractionHandle
}

type sessionStreamSink interface {
	SendRaw(uint64, session.Info, []json.RawMessage) bool
	SendTurns(uint64, session.Info, []outputTurn) bool
	SendActivity(uint64, string) bool
	SendPending(uint64, *worker.PendingInteraction) bool
	Heartbeat()
}

type httpSessionStreamSink struct {
	w http.ResponseWriter
}

func (sink httpSessionStreamSink) SendRaw(seq uint64, info session.Info, messages []json.RawMessage) bool {
	data, err := json.Marshal(SessionStreamRawMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "raw",
		Messages: wrapRawFrameBytes(messages),
	})
	if err != nil {
		return false
	}
	writeSSE(sink.w, "message", seq, data)
	return true
}

func (sink httpSessionStreamSink) SendTurns(seq uint64, info session.Info, turns []outputTurn) bool {
	data, err := json.Marshal(SessionStreamMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "conversation",
		Turns:    turns,
	})
	if err != nil {
		return false
	}
	writeSSE(sink.w, "turn", seq, data)
	return true
}

func (sink httpSessionStreamSink) SendActivity(seq uint64, activity string) bool {
	data, err := json.Marshal(map[string]string{"activity": activity})
	if err != nil {
		return false
	}
	writeSSE(sink.w, "activity", seq, data)
	return true
}

func (sink httpSessionStreamSink) SendPending(seq uint64, pending *worker.PendingInteraction) bool {
	data, err := json.Marshal(pending)
	if err != nil {
		return false
	}
	writeSSE(sink.w, "pending", seq, data)
	return true
}

func (sink httpSessionStreamSink) Heartbeat() {
	writeSSEComment(sink.w)
}

type humaSessionStreamSink struct {
	send sse.Sender
}

func (sink humaSessionStreamSink) SendRaw(seq uint64, info session.Info, messages []json.RawMessage) bool {
	return sink.send(sse.Message{ID: int(seq), Data: SessionStreamRawMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "raw",
		Messages: wrapRawFrameBytes(messages),
	}}) == nil
}

func (sink humaSessionStreamSink) SendTurns(seq uint64, info session.Info, turns []outputTurn) bool {
	return sink.send(sse.Message{ID: int(seq), Data: SessionStreamMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "conversation",
		Turns:    turns,
	}}) == nil
}

func (sink humaSessionStreamSink) SendActivity(seq uint64, activity string) bool {
	return sink.send(sse.Message{ID: int(seq), Data: SessionActivityEvent{Activity: activity}}) == nil
}

func (sink humaSessionStreamSink) SendPending(seq uint64, pending *worker.PendingInteraction) bool {
	return sink.send(sse.Message{ID: int(seq), Data: runtimePendingInteraction(pending)}) == nil
}

func (sink humaSessionStreamSink) Heartbeat() {
	_ = sink.send.Data(HeartbeatEvent{Timestamp: time.Now().UTC().Format(time.RFC3339)})
}

func selectSessionStreamEntries[T any](entries []T, ids []string, lastID string, sentIDs map[string]struct{}, label string) []T {
	if len(entries) == 0 || lastID == "" {
		return entries
	}
	for i, id := range ids {
		if id == lastID {
			return entries[i+1:]
		}
	}
	log.Printf("session stream%s: cursor %s lost, emitting only new entries", label, lastID)
	var toSend []T
	for i, id := range ids {
		if _, seen := sentIDs[id]; !seen {
			toSend = append(toSend, entries[i])
		}
	}
	return toSend
}

func recordSessionStreamCursor(ids []string, lastID *string, sentIDs map[string]struct{}) {
	if len(ids) == 0 {
		return
	}
	*lastID = ids[len(ids)-1]
	for _, id := range ids {
		sentIDs[id] = struct{}{}
	}
}

func runSessionStreamPolling(ctx context.Context, wake <-chan struct{}, onPoll, onHeartbeat func()) {
	poll := time.NewTicker(outputStreamPollInterval)
	defer poll.Stop()
	keepalive := time.NewTicker(sseKeepalive)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			onPoll()
		case _, ok := <-wake:
			if !ok {
				wake = nil
				continue
			}
			onPoll()
		case <-keepalive.C:
			onHeartbeat()
		}
	}
}

func sessionStreamRawPeekMessage(output string) []json.RawMessage {
	if output == "" {
		return nil
	}
	fakeMessage, err := json.Marshal(map[string]any{
		"role": "assistant",
		"content": []map[string]string{
			{"type": "text", "text": output},
		},
	})
	if err != nil {
		return nil
	}
	return []json.RawMessage{fakeMessage}
}

type httpSessionStreamState struct {
	info       session.Info
	handle     worker.Handle
	history    *worker.HistorySnapshot
	historyReq worker.HistoryRequest
	hasHistory bool
	running    bool
	format     string
}

func (s *Server) resolveHTTPStreamStoreID(w http.ResponseWriter, r *http.Request) (beads.Store, string, bool) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return nil, "", false
	}
	id, err := s.resolveSessionIDAllowClosedWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return nil, "", false
	}
	return store, id, true
}

func (s *Server) resolveHTTPStreamSession(w http.ResponseWriter, store beads.Store, id string) (session.Info, worker.Handle, bool) {
	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return session.Info{}, nil, false
	}
	info, err := catalog.Get(id)
	if err != nil {
		writeSessionManagerError(w, err)
		return session.Info{}, nil, false
	}
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		writeSessionManagerError(w, err)
		return session.Info{}, nil, false
	}
	return info, handle, true
}

func resolveHTTPStreamHistory(w http.ResponseWriter, r *http.Request, info session.Info, handle worker.HistoryHandle) (worker.HistoryRequest, *worker.HistorySnapshot, bool, bool) {
	request := worker.HistoryRequest{}
	format := r.URL.Query().Get("format")
	if format == "raw" && !info.Closed {
		request.TailCompactions = 1
	}
	history, err := handle.History(worker.WithoutOperationEvents(r.Context()), request)
	if err != nil && !errors.Is(err, worker.ErrHistoryUnavailable) {
		writeError(w, http.StatusInternalServerError, "internal", "reading session history: "+err.Error())
		return request, nil, false, false
	}
	return request, history, err == nil && history != nil, true
}

func resolveHTTPStreamRunning(w http.ResponseWriter, handle worker.StateHandle, ctx context.Context) (bool, bool) {
	state, err := handle.State(ctx)
	if err != nil {
		writeSessionManagerError(w, err)
		return false, false
	}
	return workerPhaseHasLiveOutput(state.Phase), true
}

func (s *Server) resolveHTTPStreamState(w http.ResponseWriter, r *http.Request) (*httpSessionStreamState, bool) {
	store, id, ok := s.resolveHTTPStreamStoreID(w, r)
	if !ok {
		return nil, false
	}
	info, handle, ok := s.resolveHTTPStreamSession(w, store, id)
	if !ok {
		return nil, false
	}
	historyReq, history, hasHistory, ok := resolveHTTPStreamHistory(w, r, info, handle)
	if !ok {
		return nil, false
	}
	running, ok := resolveHTTPStreamRunning(w, handle, r.Context())
	if !ok {
		return nil, false
	}
	if !hasHistory && !running {
		writeError(w, http.StatusNotFound, "not_found", "session "+id+" has no live output")
		return nil, false
	}
	return &httpSessionStreamState{
		info:       info,
		handle:     handle,
		history:    history,
		historyReq: historyReq,
		hasHistory: hasHistory,
		running:    running,
		format:     r.URL.Query().Get("format"),
	}, true
}

func writeHTTPStreamHeaders(w http.ResponseWriter, state *httpSessionStreamState) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if state.info.State != "" {
		w.Header().Set("GC-Session-State", string(state.info.State))
	}
	if !state.running {
		w.Header().Set("GC-Session-Status", "stopped")
	}
	w.WriteHeader(http.StatusOK)
	if err := http.NewResponseController(w).Flush(); err != nil {
		_ = err
	}
}

func (s *Server) streamHTTPSessionBody(r *http.Request, w http.ResponseWriter, state *httpSessionStreamState) {
	if state.info.Closed {
		if state.format == "raw" {
			s.emitClosedSessionSnapshotRaw(w, state.info, state.history)
			return
		}
		s.emitClosedSessionSnapshot(w, state.info, state.history)
		return
	}
	if state.hasHistory {
		if state.format == "raw" {
			s.streamSessionTranscriptHistoryRaw(r.Context(), w, state.info, state.handle, state.history, state.historyReq)
			return
		}
		s.streamSessionTranscriptHistory(r.Context(), w, state.info, state.handle, state.history)
		return
	}
	if state.format == "raw" {
		if state.running {
			s.streamSessionPeekRaw(r.Context(), w, state.info, state.handle)
			return
		}
		data, _ := json.Marshal(SessionStreamRawMessageEvent{
			ID:       state.info.ID,
			Template: state.info.Template,
			Provider: state.info.Provider,
			Format:   "raw",
			Messages: []SessionRawMessageFrame{},
		})
		writeSSE(w, "message", 1, data)
		return
	}
	s.streamSessionPeek(r.Context(), w, state.info, state.handle)
}

func (s *Server) handleSessionStream(w http.ResponseWriter, r *http.Request) {
	state, ok := s.resolveHTTPStreamState(w, r)
	if !ok {
		return
	}
	writeHTTPStreamHeaders(w, state)
	s.streamHTTPSessionBody(r, w, state)
	return
}

func workerPhaseHasLiveOutput(phase worker.Phase) bool {
	switch phase {
	case worker.PhaseStarting, worker.PhaseReady, worker.PhaseBusy, worker.PhaseBlocked, worker.PhaseStopping:
		return true
	default:
		return false
	}
}

func (s *Server) emitClosedSessionSnapshot(w http.ResponseWriter, info session.Info, history *worker.HistorySnapshot) {
	if history == nil {
		return
	}
	turns, _ := historySnapshotTurns(history)
	if len(turns) == 0 {
		return
	}

	data, err := json.Marshal(SessionStreamMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "conversation",
		Turns:    turns,
	})
	if err != nil {
		return
	}
	writeSSE(w, "turn", 1, data)
	actData, _ := json.Marshal(map[string]string{"activity": "idle"})
	writeSSE(w, "activity", 2, actData)
}

func (s *Server) emitClosedSessionSnapshotRaw(w http.ResponseWriter, info session.Info, history *worker.HistorySnapshot) {
	if history == nil {
		return
	}
	rawMessages, _ := historySnapshotRawMessages(history)
	if len(rawMessages) == 0 {
		return
	}

	data, err := json.Marshal(SessionStreamRawMessageEvent{
		ID:       info.ID,
		Template: info.Template,
		Provider: info.Provider,
		Format:   "raw",
		Messages: wrapRawFrameBytes(rawMessages),
	})
	if err != nil {
		return
	}
	writeSSE(w, "message", 1, data)
	actData, _ := json.Marshal(map[string]string{"activity": "idle"})
	writeSSE(w, "activity", 2, actData)
}

func (s *Server) streamSessionTranscriptHistoryRaw(ctx context.Context, w http.ResponseWriter, info session.Info, handle interface {
	worker.HistoryHandle
	worker.InteractionHandle
}, initial *worker.HistorySnapshot, req worker.HistoryRequest,
) {
	s.streamSessionTranscriptHistoryRawCore(ctx, w, info, handle, initial, req)
	return
}

func (s *Server) streamSessionTranscriptHistory(ctx context.Context, w http.ResponseWriter, info session.Info, handle worker.HistoryHandle, initial *worker.HistorySnapshot) {
	s.streamSessionTranscriptHistoryCore(ctx, w, info, handle, initial)
	return
}

// streamSessionPeekRaw polls tmux pane content and wraps it as format=raw
// messages so MC's JSONL rendering pipeline can display terminal output
// (e.g. OAuth prompts, startup screens) when no transcript log exists yet.
func (s *Server) streamSessionPeekRaw(ctx context.Context, w http.ResponseWriter, info session.Info, handle interface {
	worker.PeekHandle
	worker.InteractionHandle
},
) {
	s.streamSessionPeekRawCore(ctx, w, info, handle)
	return
}

func (s *Server) streamSessionPeek(ctx context.Context, w http.ResponseWriter, info session.Info, handle worker.PeekHandle) {
	s.streamSessionPeekCore(ctx, w, info, handle)
	return
}

func (s *Server) streamSessionTranscriptLogRawHuma(ctx context.Context, send sse.Sender, info session.Info, handle interface {
	worker.HistoryHandle
	worker.InteractionHandle
}, initial *worker.HistorySnapshot, req worker.HistoryRequest,
) {
	s.streamSessionTranscriptLogRawHumaCore(ctx, send, info, handle, initial, req)
	return
}

func (s *Server) streamSessionTranscriptLogHuma(ctx context.Context, send sse.Sender, info session.Info, handle worker.HistoryHandle, initial *worker.HistorySnapshot) {
	s.streamSessionTranscriptLogHumaCore(ctx, send, info, handle, initial)
	return
}

func (s *Server) streamSessionPeekRawHuma(ctx context.Context, send sse.Sender, info session.Info) {
	s.streamSessionPeekRawHumaCore(ctx, send, info)
	return
}

func (s *Server) streamSessionPeekHuma(ctx context.Context, send sse.Sender, info session.Info) {
	s.streamSessionPeekHumaCore(ctx, send, info)
	return
}

func sessionStreamTranscriptPath(ctx context.Context, handle any) string {
	pathHandle, ok := handle.(interface {
		TranscriptPath(context.Context) (string, error)
	})
	if !ok {
		return ""
	}
	path, err := pathHandle.TranscriptPath(worker.WithoutOperationEvents(ctx))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(path)
}
