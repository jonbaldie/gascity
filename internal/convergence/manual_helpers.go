package convergence

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

type manualMetadataUpdate struct {
	field string
	value string
	label string
}

func (h *Handler) setManualMetadata(beadID string, updates ...manualMetadataUpdate) error {
	for _, update := range updates {
		if err := h.Store.SetMetadata(beadID, update.field, update.value); err != nil {
			return fmt.Errorf("%s: %w", update.label, err)
		}
	}
	return nil
}

func requireManualState(beadID, state, expected, action string) error {
	if state == expected {
		return nil
	}
	return fmt.Errorf("cannot %s bead %q: state is %q, expected %q", action, beadID, state, expected)
}

func manualEventWispID(meta map[string]string) string {
	if active := meta[FieldActiveWisp]; active != "" {
		return active
	}
	return meta[FieldLastProcessedWisp]
}

func (h *Handler) writeApprovalState(beadID, actor string) error {
	return h.setManualMetadata(beadID,
		manualMetadataUpdate{field: FieldTerminalReason, value: TerminalApproved, label: "setting terminal reason"},
		manualMetadataUpdate{field: FieldTerminalActor, value: actor, label: "setting terminal actor"},
		manualMetadataUpdate{field: FieldWaitingReason, label: "clearing waiting reason"},
		manualMetadataUpdate{field: FieldState, value: StateTerminated, label: "setting state to terminated"},
	)
}

func (h *Handler) writeManualLastProcessedWisp(beadID, wispID string) error {
	if wispID == "" {
		return nil
	}
	if err := h.Store.SetMetadata(beadID, FieldLastProcessedWisp, wispID); err != nil {
		return fmt.Errorf("setting last processed wisp: %w", err)
	}
	return nil
}

func requireStopState(beadID, state string) error {
	if state == StateActive || state == StateWaitingManual {
		return nil
	}
	return fmt.Errorf("cannot stop bead %q: state is %q, expected %q or %q", beadID, state, StateActive, StateWaitingManual)
}

func isStoppedMetadata(meta map[string]string) bool {
	return meta[FieldState] == StateTerminated && meta[FieldTerminalReason] == TerminalStopped
}

func (h *Handler) clearScopedVerdict(beadID, lastProcessedWisp string, meta map[string]string) error {
	if lastProcessedWisp == "" || meta[FieldAgentVerdictWisp] != lastProcessedWisp {
		return nil
	}
	return h.setManualMetadata(beadID,
		manualMetadataUpdate{field: FieldAgentVerdict, label: "clearing agent verdict"},
		manualMetadataUpdate{field: FieldAgentVerdictWisp, label: "clearing agent verdict wisp"},
	)
}

func (h *Handler) pourManualIteration(beadID, formula, key string, vars map[string]string, prompt string) (string, error) {
	wispID, err := h.Store.PourWisp(beadID, formula, key, vars, prompt)
	if err == nil {
		return wispID, nil
	}
	existingID, found, lookupErr := h.Store.FindByIdempotencyKey(key)
	if lookupErr == nil && found {
		return existingID, nil
	}
	return "", fmt.Errorf("pouring next wisp for bead %q: %w", beadID, err)
}

func (h *Handler) activateManualIteration(beadID, wispID string) error {
	return h.setManualMetadata(beadID,
		manualMetadataUpdate{field: FieldWaitingReason, label: "clearing waiting reason"},
		manualMetadataUpdate{field: FieldState, value: StateActive, label: "setting state to active"},
		manualMetadataUpdate{field: FieldActiveWisp, value: wispID, label: "setting active wisp"},
	)
}

func (h *Handler) writeStopState(beadID, actor string) error {
	return h.setManualMetadata(beadID,
		manualMetadataUpdate{field: FieldTerminalReason, value: TerminalStopped, label: "setting terminal reason"},
		manualMetadataUpdate{field: FieldTerminalActor, value: actor, label: "setting terminal actor"},
		manualMetadataUpdate{field: FieldWaitingReason, label: "clearing waiting reason"},
		manualMetadataUpdate{field: FieldState, value: StateTerminated, label: "setting state to terminated"},
	)
}

func stopEventWispID(prepared stopPreparation) string {
	if prepared.activeWisp != "" {
		return prepared.activeWisp
	}
	return prepared.lastProcessedWisp
}

func (h *Handler) completeStop(beadID, actor string, prepared stopPreparation, iterationCount int) error {
	eventWispID := stopEventWispID(prepared)
	_, cumulativeDuration := h.computeDurations(beadID, eventWispID)
	h.emitStoppedIteration(beadID, prepared, iterationCount)
	emitEvent(h, EventTerminated, EventIDTerminated(beadID), beadID, TerminatedPayload{
		TerminalReason:       TerminalStopped,
		TotalIterations:      iterationCount,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumulativeDuration.Milliseconds(),
	})
	if err := h.Store.CloseBead(beadID); err != nil {
		return fmt.Errorf("closing bead %q: %w", beadID, err)
	}
	emitEvent(h, EventManualStop, EventIDManualStop(beadID), beadID, ManualActionPayload{
		Actor:      actor,
		PriorState: prepared.state,
		NewState:   StateTerminated,
		Iteration:  iterationCount,
		WispID:     NullableString(eventWispID),
	})
	return h.writeStopMarker(beadID, prepared)
}

func (h *Handler) finalizeStop(beadID, username string, prepared stopPreparation) (HandlerResult, error) {
	iterationCount, err := h.deriveIterationCount(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}
	if err := h.clearStopVerdict(beadID); err != nil {
		return HandlerResult{}, err
	}
	actor := "operator:" + username
	if err := h.writeStopState(beadID, actor); err != nil {
		return HandlerResult{}, err
	}
	if err := h.completeStop(beadID, actor, prepared, iterationCount); err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{Action: ActionStopped, Iteration: iterationCount}, nil
}

func (h *Handler) clearStopVerdict(beadID string) error {
	return h.setManualMetadata(beadID,
		manualMetadataUpdate{field: FieldAgentVerdict, label: "clearing stale agent verdict"},
		manualMetadataUpdate{field: FieldAgentVerdictWisp, label: "clearing stale agent verdict wisp"},
	)
}

type stopPreparation struct {
	meta              map[string]string
	state             string
	activeWisp        string
	lastProcessedWisp string
	forceClosedWisp   bool
}

func (h *Handler) prepareStop(ctx context.Context, beadID string, meta map[string]string) (stopPreparation, bool, error) {
	prepared := stopPreparation{
		meta:              meta,
		state:             meta[FieldState],
		activeWisp:        meta[FieldActiveWisp],
		lastProcessedWisp: meta[FieldLastProcessedWisp],
	}
	if prepared.activeWisp == "" {
		return prepared, false, nil
	}

	active, found, err := h.readActiveWisp(beadID, prepared.activeWisp, prepared.lastProcessedWisp, false)
	if err != nil {
		return stopPreparation{}, false, err
	}
	if !found {
		prepared.activeWisp = ""
	} else {
		prepared.activeWisp = active.ID
	}
	if prepared.activeWisp == "" || active.Status != "closed" {
		return h.finishStopPreparation(prepared, beadID)
	}

	refreshed, terminated, err := h.drainClosedWisp(ctx, beadID, prepared.activeWisp)
	if err != nil {
		return stopPreparation{}, false, err
	}
	if terminated {
		return prepared, true, nil
	}
	prepared.meta = refreshed
	prepared.state = refreshed[FieldState]
	prepared.activeWisp = refreshed[FieldActiveWisp]
	prepared.lastProcessedWisp = refreshed[FieldLastProcessedWisp]
	return h.finishStopPreparation(prepared, beadID)
}

func (h *Handler) finishStopPreparation(prepared stopPreparation, beadID string) (stopPreparation, bool, error) {
	if prepared.activeWisp == "" {
		return prepared, false, nil
	}
	active, found, err := h.readActiveWisp(beadID, prepared.activeWisp, prepared.lastProcessedWisp, true)
	if err != nil {
		return stopPreparation{}, false, err
	}
	if !found {
		prepared.activeWisp = ""
		return prepared, false, nil
	}
	prepared.activeWisp = active.ID
	if active.Status == "closed" {
		return prepared, false, nil
	}
	if err := h.Store.CloseBead(prepared.activeWisp); err != nil {
		return stopPreparation{}, false, fmt.Errorf("force-closing active wisp %q: %w", prepared.activeWisp, err)
	}
	prepared.forceClosedWisp = true
	return prepared, false, nil
}

func (h *Handler) readActiveWisp(beadID, activeWisp, lastProcessedWisp string, forceClose bool) (BeadInfo, bool, error) {
	info, err := h.Store.GetBead(activeWisp)
	if err == nil {
		return info, true, nil
	}
	if !errors.Is(err, beads.ErrNotFound) {
		if forceClose {
			return BeadInfo{}, false, fmt.Errorf("reading active wisp %q for force-close: %w", activeWisp, err)
		}
		return BeadInfo{}, false, fmt.Errorf("reading active wisp %q: %w", activeWisp, err)
	}
	recovered, found, recoverErr := h.recoverCurrentActiveWisp(beadID, lastProcessedWisp)
	if recoverErr != nil {
		return BeadInfo{}, false, recoverErr
	}
	return recovered, found, nil
}

func (h *Handler) drainClosedWisp(ctx context.Context, beadID, wispID string) (map[string]string, bool, error) {
	if _, err := h.HandleWispClosed(ctx, beadID, wispID); err != nil {
		return nil, false, fmt.Errorf("draining completed wisp %q: %w", wispID, err)
	}
	meta, err := h.Store.GetMetadata(beadID)
	if err != nil {
		return nil, false, fmt.Errorf("re-reading metadata after drain: %w", err)
	}
	return meta, meta[FieldState] == StateTerminated, nil
}

func (h *Handler) emitStoppedIteration(beadID string, prepared stopPreparation, iterationCount int) {
	if !prepared.forceClosedWisp || prepared.activeWisp == "" {
		return
	}
	iterDur, cumulativeDur := h.computeDurations(beadID, prepared.activeWisp)
	gateMode := prepared.meta[FieldGateMode]
	if gateMode == "" {
		gateMode = GateModeManual
	}
	emitEvent(h, EventIteration, EventIDIteration(beadID, iterationCount), beadID, IterationPayload{
		Iteration:            iterationCount,
		WispID:               prepared.activeWisp,
		Action:               string(ActionStopped),
		GateMode:             gateMode,
		IterationDurationMs:  iterDur.Milliseconds(),
		CumulativeDurationMs: cumulativeDur.Milliseconds(),
	})
}

func (h *Handler) writeStopMarker(beadID string, prepared stopPreparation) error {
	finalWisp := prepared.lastProcessedWisp
	if prepared.forceClosedWisp && prepared.activeWisp != "" {
		finalWisp = prepared.activeWisp
	}
	if finalWisp == "" {
		return nil
	}
	if err := h.Store.SetMetadata(beadID, FieldLastProcessedWisp, finalWisp); err != nil {
		return fmt.Errorf("setting last processed wisp: %w", err)
	}
	return nil
}

func (h *Handler) lookupRecoveryWisp(beadID string, nextIteration int) (BeadInfo, bool, error) {
	nextKey := IdempotencyKey(beadID, nextIteration)
	candidateID, found, err := h.Store.FindByIdempotencyKey(nextKey)
	if err != nil {
		return BeadInfo{}, false, fmt.Errorf("looking up replacement active wisp %q: %w", nextKey, err)
	}
	if !found {
		return BeadInfo{}, false, nil
	}
	wispInfo, err := h.Store.GetBead(candidateID)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			return BeadInfo{}, false, nil
		}
		return BeadInfo{}, false, fmt.Errorf("reading replacement active wisp %q: %w", candidateID, err)
	}
	return wispInfo, true, nil
}

func (h *Handler) nextIteration(lastProcessedWisp string) (int, bool, error) {
	if lastProcessedWisp == "" {
		return 0, false, nil
	}
	lastProcessedInfo, err := h.Store.GetBead(lastProcessedWisp)
	if err != nil {
		if !errors.Is(err, beads.ErrNotFound) {
			return 0, false, fmt.Errorf("reading last processed wisp %q: %w", lastProcessedWisp, err)
		}
		return 0, false, nil
	}
	iteration, ok := ParseIterationFromKey(lastProcessedInfo.IdempotencyKey)
	if !ok {
		return 0, false, nil
	}
	return iteration + 1, true, nil
}

func recoverBestWisp(children []BeadInfo, prefix string) (BeadInfo, bool) {
	var bestOpen BeadInfo
	bestOpenIteration := -1
	var bestClosed BeadInfo
	bestClosedIteration := -1
	for _, child := range children {
		if !strings.HasPrefix(child.IdempotencyKey, prefix) {
			continue
		}
		updateBestWisp(child, &bestOpen, &bestOpenIteration, &bestClosed, &bestClosedIteration)
	}
	if bestOpenIteration >= 0 {
		return bestOpen, true
	}
	if bestClosedIteration >= 0 {
		return bestClosed, true
	}
	return BeadInfo{}, false
}

func updateBestWisp(child BeadInfo, bestOpen *BeadInfo, bestOpenIteration *int, bestClosed *BeadInfo, bestClosedIteration *int) {
	iteration, ok := ParseIterationFromKey(child.IdempotencyKey)
	if !ok {
		return
	}
	switch child.Status {
	case "open", "in_progress":
		if iteration > *bestOpenIteration {
			*bestOpen = child
			*bestOpenIteration = iteration
		}
	case "closed":
		if iteration > *bestClosedIteration {
			*bestClosed = child
			*bestClosedIteration = iteration
		}
	}
}
