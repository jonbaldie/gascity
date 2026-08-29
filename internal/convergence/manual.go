package convergence

import (
	"context"
	"fmt"
)

// ApproveHandler processes an operator's approval of a convergence loop
// that is in the waiting_manual state. It terminates the loop with
// terminal_reason=approved.
//
// Idempotent: if the bead is already terminated with reason=approved,
// returns a no-op result without error.
//
// Write ordering contract: last_processed_wisp is written LAST (dedup marker).
func (h *Handler) ApproveHandler(_ context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, err := h.Store.GetMetadata(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}
	if meta[FieldState] == StateTerminated && meta[FieldTerminalReason] == TerminalApproved {
		return HandlerResult{Action: ActionApproved}, nil
	}
	if err := requireManualState(beadID, meta[FieldState], StateWaitingManual, "approve"); err != nil {
		return HandlerResult{}, err
	}
	iterationCount, err := h.deriveIterationCount(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}
	eventWispID := manualEventWispID(meta)
	_, cumulativeDuration := h.computeDurations(beadID, eventWispID)
	actor := "operator:" + username
	if err := h.writeApprovalState(beadID, actor); err != nil {
		return HandlerResult{}, err
	}
	emitEvent(h, EventTerminated, EventIDTerminated(beadID), beadID, TerminatedPayload{
		TerminalReason:       TerminalApproved,
		TotalIterations:      iterationCount,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumulativeDuration.Milliseconds(),
	})
	if err := h.Store.CloseBead(beadID); err != nil {
		return HandlerResult{}, fmt.Errorf("closing bead %q: %w", beadID, err)
	}
	emitEvent(h, EventManualApprove, EventIDManualApprove(beadID), beadID, ManualActionPayload{
		Actor:      actor,
		PriorState: StateWaitingManual,
		NewState:   StateTerminated,
		Iteration:  iterationCount,
		WispID:     NullableString(eventWispID),
	})
	if err := h.writeManualLastProcessedWisp(beadID, meta[FieldLastProcessedWisp]); err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{Action: ActionApproved, Iteration: iterationCount}, nil
}

// IterateHandler processes an operator's request to continue iterating a
// convergence loop that is in the waiting_manual state. It pours a new
// wisp and transitions the loop back to active state.
//
// Write ordering contract: last_processed_wisp is NOT written here because
// the new wisp hasn't been processed yet — it will be written when the
// new wisp closes.
func (h *Handler) IterateHandler(_ context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, err := h.Store.GetMetadata(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}
	if err := requireManualState(beadID, meta[FieldState], StateWaitingManual, "iterate"); err != nil {
		return HandlerResult{}, err
	}
	iterationCount, err := h.deriveIterationCount(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}
	maxIterations, _ := DecodeInt(meta[FieldMaxIterations])
	if iterationCount >= maxIterations {
		return HandlerResult{}, fmt.Errorf("cannot iterate bead %q: at max iterations (%d/%d)", beadID, iterationCount, maxIterations)
	}
	nextIteration := iterationCount + 1
	nextWispID, err := h.pourManualIteration(beadID, meta[FieldFormula], IdempotencyKey(beadID, nextIteration), ExtractVars(meta), meta[FieldEvaluatePrompt])
	if err != nil {
		return HandlerResult{}, err
	}
	lastProcessedWisp := meta[FieldLastProcessedWisp]
	if err := h.clearScopedVerdict(beadID, lastProcessedWisp, meta); err != nil {
		return HandlerResult{}, err
	}
	if err := h.activateManualIteration(beadID, nextWispID); err != nil {
		return HandlerResult{}, err
	}
	actor := "operator:" + username
	emitEvent(h, EventManualIterate, EventIDManualIterate(beadID, nextIteration), beadID, ManualActionPayload{
		Actor:      actor,
		PriorState: StateWaitingManual,
		NewState:   StateActive,
		Iteration:  nextIteration,
		WispID:     NullableString(lastProcessedWisp),
		NextWispID: NullableString(nextWispID),
	})
	return HandlerResult{Action: ActionIterate, Iteration: nextIteration, NextWispID: nextWispID}, nil
}

// StopHandler processes an operator's request to stop a convergence loop.
// The loop can be in active or waiting_manual state. It terminates the loop
// with terminal_reason=stopped.
//
// Enhanced stop sequence:
//  1. Validate state (active or waiting_manual)
//  2. Drain completed iteration — if active wisp is already closed, process it
//     through HandleWispClosed first to avoid discarding a legitimate iteration
//  3. Force-close active wisp — if still open after drain, force-close it
//  4. Derive iteration count (after force-close so count is accurate)
//  5. Clear stale verdicts — prevent interrupted wisp's verdict from leaking
//  6. Write terminal state metadata
//     7a. Emit synthetic ConvergenceIteration for force-closed wisp BEFORE CloseBead (TierCritical)
//     7b. Emit EventTerminated BEFORE CloseBead (TierCritical)
//  8. CloseBead
//  9. Emit ManualStop AFTER CloseBead (TierBestEffort)
//  10. Write last_processed_wisp LAST (dedup marker)
//
// Idempotent: if the bead is already terminated with reason=stopped,
// returns a no-op result without error.
//
// Write ordering contract: last_processed_wisp is written LAST (dedup marker).
func (h *Handler) StopHandler(ctx context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, err := h.Store.GetMetadata(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}
	if isStoppedMetadata(meta) {
		return HandlerResult{Action: ActionStopped}, nil
	}
	if err := requireStopState(beadID, meta[FieldState]); err != nil {
		return HandlerResult{}, err
	}
	prepared, terminated, err := h.prepareStop(ctx, beadID, meta)
	if err != nil {
		return HandlerResult{}, err
	}
	if terminated {
		return HandlerResult{Action: ActionStopped}, nil
	}
	return h.finalizeStop(beadID, username, prepared)
}

func (h *Handler) recoverCurrentActiveWisp(beadID, lastProcessedWisp string) (BeadInfo, bool, error) {
	nextIteration, haveNextIteration, err := h.nextIteration(lastProcessedWisp)
	if err != nil {
		return BeadInfo{}, false, err
	}
	if haveNextIteration {
		return h.lookupRecoveryWisp(beadID, nextIteration)
	}
	children, err := h.Store.Children(beadID)
	if err != nil {
		return BeadInfo{}, false, fmt.Errorf("listing children for stale active wisp recovery: %w", err)
	}
	recovered, found := recoverBestWisp(children, IdempotencyKeyPrefix(beadID))
	return recovered, found, nil
}
