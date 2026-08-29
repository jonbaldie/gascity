package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

type sessionTranscriptResponse struct {
	ID         string                       `json:"id"`
	Template   string                       `json:"template"`
	Format     string                       `json:"format"`
	Turns      []outputTurn                 `json:"turns"`
	Pagination *worker.TranscriptPagination `json:"pagination,omitempty"`
}

type sessionRawTranscriptResponse struct {
	ID         string                       `json:"id"`
	Template   string                       `json:"template"`
	Format     string                       `json:"format"`
	Messages   []json.RawMessage            `json:"messages"`
	Pagination *worker.TranscriptPagination `json:"pagination,omitempty"`
}

func (s *Server) handleSessionTranscript(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	id, err := s.resolveSessionIDAllowClosedWithConfig(store, r.PathValue("id"))
	if err != nil {
		writeResolveError(w, err)
		return
	}

	catalog, err := s.workerSessionCatalog(store)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	info, err := catalog.Get(id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		writeSessionManagerError(w, err)
		return
	}
	path, err := handle.TranscriptPath(r.Context())
	if err != nil && !errors.Is(err, worker.ErrHistoryUnavailable) {
		writeSessionManagerError(w, err)
		return
	}

	wantRaw := r.URL.Query().Get("format") == "raw"
	if path != "" {
		s.writeSessionTranscriptHistory(w, r, info, handle, wantRaw)
		return
	}

	s.writeSessionTranscriptFallback(w, r, info, handle, wantRaw)
}

func (s *Server) writeSessionTranscriptHistory(w http.ResponseWriter, r *http.Request, info session.Info, handle worker.Handle, wantRaw bool) {
	tail := sessionTranscriptTail(r)
	request := worker.TranscriptRequest{
		TailCompactions: tail,
		BeforeEntryID:   r.URL.Query().Get("before"),
		Raw:             wantRaw,
	}
	transcript, err := handle.Transcript(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "reading session log: "+err.Error())
		return
	}
	if wantRaw {
		writeJSON(w, http.StatusOK, sessionRawTranscriptResponse{
			ID:         info.ID,
			Template:   info.Template,
			Format:     "raw",
			Messages:   transcript.RawMessages,
			Pagination: transcript.Session.Pagination,
		})
		return
	}

	sess := transcript.Session
	turns := make([]outputTurn, 0, len(sess.Messages))
	for _, entry := range sess.Messages {
		turn := entryToTurn(entry)
		if turn.Text != "" {
			turns = append(turns, turn)
		}
	}
	writeJSON(w, http.StatusOK, sessionTranscriptResponse{
		ID:         info.ID,
		Template:   info.Template,
		Format:     "conversation",
		Turns:      turns,
		Pagination: sess.Pagination,
	})
}

func sessionTranscriptTail(r *http.Request) int {
	tail := 0
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			tail = n
		}
	}
	return tail
}

func (s *Server) writeSessionTranscriptFallback(w http.ResponseWriter, r *http.Request, info session.Info, handle worker.Handle, wantRaw bool) {
	if wantRaw {
		writeJSON(w, http.StatusOK, sessionRawTranscriptResponse{
			ID:       info.ID,
			Template: info.Template,
			Format:   "raw",
			Messages: []json.RawMessage{},
		})
		return
	}

	output, peekErr := handle.Peek(r.Context(), 100)
	if peekErr != nil && !errors.Is(peekErr, session.ErrSessionInactive) {
		writeError(w, http.StatusInternalServerError, "internal", peekErr.Error())
		return
	}
	if peekErr == nil {
		turns := []outputTurn{}
		if output != "" {
			turns = append(turns, outputTurn{Role: "output", Text: output})
		}
		writeJSON(w, http.StatusOK, sessionTranscriptResponse{
			ID:       info.ID,
			Template: info.Template,
			Format:   "text",
			Turns:    turns,
		})
		return
	}

	writeJSON(w, http.StatusOK, sessionTranscriptResponse{
		ID:       info.ID,
		Template: info.Template,
		Format:   "conversation",
		Turns:    []outputTurn{},
	})
}
