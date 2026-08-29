package api

import (
	"errors"
	"net/http"

	"github.com/gastownhall/gascity/internal/session"
)

func writeSessionManagerError(w http.ResponseWriter, err error) {
	status, code, ok := sessionManagerErrorResponse(err)
	if !ok {
		writeStoreError(w, err)
		return
	}
	writeError(w, status, code, err.Error())
}

func sessionManagerErrorResponse(err error) (int, string, bool) {
	switch {
	case isInvalidSessionError(err):
		return http.StatusBadRequest, "invalid", true
	case isSessionConflictError(err):
		return http.StatusConflict, "conflict", true
	case errors.Is(err, session.ErrInteractionUnsupported):
		return http.StatusNotImplemented, "unsupported", true
	case errors.Is(err, session.ErrPendingInteraction):
		return http.StatusConflict, "pending_interaction", true
	case errors.Is(err, session.ErrNoPendingInteraction):
		return http.StatusConflict, "no_pending", true
	case errors.Is(err, session.ErrInteractionMismatch):
		return http.StatusConflict, "invalid_interaction", true
	}
	return 0, "", false
}

func isInvalidSessionError(err error) bool {
	return errors.Is(err, session.ErrInvalidSessionName) ||
		errors.Is(err, session.ErrInvalidSessionAlias) ||
		errors.Is(err, session.ErrNotSession)
}

func isSessionConflictError(err error) bool {
	return errors.Is(err, session.ErrSessionNameExists) ||
		errors.Is(err, session.ErrSessionAliasExists) ||
		errors.Is(err, session.ErrSessionClosed) ||
		errors.Is(err, session.ErrResumeRequired)
}
