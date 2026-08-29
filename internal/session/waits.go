package session

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

const (
	// WaitBeadType identifies durable wait beads associated with sessions.
	WaitBeadType = "gate"
	// LegacyWaitBeadType is the historical durable wait bead type kept for
	// backward-compatible reads against older stores.
	LegacyWaitBeadType = "wait"
	// WaitBeadLabel is the common label used to locate session wait beads.
	WaitBeadLabel = "gc:wait"

	waitStateClosed   = "closed"
	waitStateCanceled = "canceled"
	waitStateExpired  = "expired"
	waitStateFailed   = "failed"
)

// WakeConflictError reports a lifecycle state that cannot accept an explicit
// wake request.
type WakeConflictError struct {
	SessionID string
	State     string
}

func (e *WakeConflictError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("session %s is %s", e.SessionID, e.State)
}

// WakeConflictState extracts the conflicting lifecycle state from err.
func WakeConflictState(err error) (string, bool) {
	var conflict *WakeConflictError
	if errors.As(err, &conflict) && conflict != nil {
		return conflict.State, true
	}
	return "", false
}

// IsWaitTerminalState reports whether a durable wait has reached a terminal lifecycle state.
func IsWaitTerminalState(state string) bool {
	switch state {
	case waitStateClosed, waitStateCanceled, waitStateExpired, waitStateFailed:
		return true
	default:
		return false
	}
}

// IsWaitBeadType reports whether the bead type is recognized as a durable
// session wait.
func IsWaitBeadType(typ string) bool {
	switch typ {
	case WaitBeadType, LegacyWaitBeadType:
		return true
	default:
		return false
	}
}

// IsWaitBead reports whether a bead is a durable session wait. New waits are
// stored as gate beads, while legacy stores may still contain type "wait".
func IsWaitBead(b beads.Bead) bool {
	if !IsWaitBeadType(b.Type) {
		return false
	}
	if beadHasLabel(b, WaitBeadLabel) {
		return true
	}
	sessionID := b.Metadata["session_id"]
	return sessionID != "" && beadHasLabel(b, "session:"+sessionID)
}

// WaitNudgeIDs returns queued nudge IDs for the session's currently open waits.
func WaitNudgeIDs(store beads.Store, sessionID string) ([]string, error) {
	if store == nil || sessionID == "" {
		return nil, nil
	}
	waits, err := store.List(beads.ListQuery{
		Label: "session:" + sessionID,
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(waits))
	seen := make(map[string]bool, len(waits))
	for _, wait := range waits {
		nudgeID := waitNudgeID(wait, sessionID)
		if nudgeID == "" || seen[nudgeID] {
			continue
		}
		seen[nudgeID] = true
		ids = append(ids, nudgeID)
	}
	return ids, nil
}

func waitNudgeID(wait beads.Bead, sessionID string) string {
	if wait.Status == "closed" || !IsWaitBead(wait) || wait.Metadata["session_id"] != sessionID {
		return ""
	}
	return wait.Metadata["nudge_id"]
}

// ReassignWaits moves open non-terminal waits from one session bead ID to
// another during canonical session repair.
func ReassignWaits(store beads.Store, oldSessionID, newSessionID string) error {
	if store == nil {
		return nil
	}
	oldSessionID = strings.TrimSpace(oldSessionID)
	newSessionID = strings.TrimSpace(newSessionID)
	if oldSessionID == "" || newSessionID == "" || oldSessionID == newSessionID {
		return nil
	}
	waits, err := store.List(beads.ListQuery{Label: "session:" + oldSessionID})
	if err != nil {
		return err
	}
	for _, wait := range waits {
		if !reassignableSessionWait(wait, oldSessionID) {
			continue
		}
		if err := reassignSessionWait(store, wait, oldSessionID, newSessionID); err != nil {
			return fmt.Errorf("reassign wait %s from session %s to %s: %w", wait.ID, oldSessionID, newSessionID, err)
		}
	}
	return nil
}

func reassignableSessionWait(wait beads.Bead, sessionID string) bool {
	return wait.Status != "closed" &&
		IsWaitBead(wait) &&
		wait.Metadata["session_id"] == sessionID &&
		!IsWaitTerminalState(wait.Metadata["state"])
}

func reassignSessionWait(store beads.Store, wait beads.Bead, oldSessionID, newSessionID string) error {
	oldLabel := "session:" + oldSessionID
	newLabel := "session:" + newSessionID
	labels := []string(nil)
	if !beadHasLabel(wait, newLabel) {
		labels = []string{newLabel}
	}
	return store.Update(wait.ID, beads.UpdateOpts{
		Labels:       labels,
		RemoveLabels: []string{oldLabel},
		Metadata:     map[string]string{"session_id": newSessionID},
	})
}

// WakeSession clears hold/quarantine state and cancels open waits, returning
// any queued wait-nudge IDs that should be eagerly withdrawn.
func WakeSession(store beads.Store, sessionBead beads.Bead, now time.Time) ([]string, error) {
	if store == nil || sessionBead.ID == "" {
		return nil, nil
	}
	view := ProjectLifecycle(LifecycleInput{
		Status:   sessionBead.Status,
		Metadata: sessionBead.Metadata,
		Now:      now,
	})
	if state, conflict := lifecycleWakeConflictState(view); conflict {
		return nil, &WakeConflictError{SessionID: sessionBead.ID, State: state}
	}
	nudgeIDs, err := WaitNudgeIDs(store, sessionBead.ID)
	if err != nil {
		return nil, err
	}
	if err := CancelWaits(store, sessionBead.ID, now); err != nil {
		return nil, err
	}
	batch := ClearWakeBlockersPatch(State(strings.TrimSpace(sessionBead.Metadata["state"])), sessionBead.Metadata["sleep_reason"])
	if view.BaseState == BaseStateArchived && view.ContinuityEligible {
		// RequestWakePatch clears wake blockers before claiming the start.
		batch = RequestWakePatch(string(WakeCauseExplicit))
		batch["archived_at"] = ""
		batch["continuity_eligible"] = "true"
	}
	if err := store.SetMetadataBatch(sessionBead.ID, batch); err != nil {
		return nil, err
	}
	return nudgeIDs, nil
}

// CancelWaits marks all non-terminal waits for the session as canceled.
func CancelWaits(store beads.Store, sessionID string, now time.Time) error {
	if store == nil || sessionID == "" {
		return nil
	}
	waits, err := store.List(beads.ListQuery{
		Label: "session:" + sessionID,
	})
	if err != nil {
		return err
	}
	canceledAt := now.UTC().Format(time.RFC3339)
	for _, wait := range waits {
		if !cancellableSessionWait(wait, sessionID) {
			continue
		}
		if err := cancelSessionWait(store, wait, canceledAt); err != nil {
			return err
		}
	}
	return nil
}

func cancellableSessionWait(wait beads.Bead, sessionID string) bool {
	return wait.Status != "closed" &&
		IsWaitBead(wait) &&
		wait.Metadata["session_id"] == sessionID &&
		!IsWaitTerminalState(wait.Metadata["state"])
}

func cancelSessionWait(store beads.Store, wait beads.Bead, canceledAt string) error {
	if err := store.SetMetadataBatch(wait.ID, map[string]string{
		"state":       waitStateCanceled,
		"canceled_at": canceledAt,
	}); err != nil {
		return err
	}
	return store.Close(wait.ID)
}

func beadHasLabel(b beads.Bead, want string) bool {
	for _, label := range b.Labels {
		if label == want {
			return true
		}
	}
	return false
}
