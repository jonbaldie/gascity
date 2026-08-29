package convergence

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// ReconcileDetail records the outcome of reconciling a single bead.
type ReconcileDetail struct {
	BeadID string
	Action string // "completed_terminal", "adopted_wisp", "poured_wisp", "repaired_state", "no_action"
	Error  error  // nil if successful
}

// ReconcileReport summarizes a full reconciliation pass.
type ReconcileReport struct {
	Scanned   int
	Recovered int
	Errors    int
	Details   []ReconcileDetail
}

type reconcileDispatchOps struct{ *Reconciler }
type reconcileTerminalOps struct{ *Reconciler }
type reconcileWaitingOps struct{ *Reconciler }
type reconcileActiveOps struct{ *Reconciler }
type reconcileStateOps struct{ *Reconciler }

// Reconciler performs startup reconciliation for convergence beads that
// were in-progress when the controller crashed.  It inspects each bead's
// metadata, determines which step of the convergence algorithm was
// interrupted, and completes or repairs the state so normal processing
// can resume.
type Reconciler struct {
	Handler *Handler // reuse the handler's Store and Emitter
	reconcileDispatchOps
	reconcileTerminalOps
	reconcileWaitingOps
	reconcileActiveOps
	reconcileStateOps
}

func (r *Reconciler) ensureOps() {
	if r.reconcileDispatchOps.Reconciler != nil {
		return
	}
	r.reconcileDispatchOps.Reconciler = r
	r.reconcileTerminalOps.Reconciler = r
	r.reconcileWaitingOps.Reconciler = r
	r.reconcileActiveOps.Reconciler = r
	r.reconcileStateOps.Reconciler = r
}

// ReconcileBeads reconciles a set of convergence beads identified by ID.
// The caller (controller startup) is responsible for finding the bead IDs
// — typically all beads whose status is "in_progress" and that carry
// convergence metadata.
//
// Errors on individual beads are captured in the report; the scan
// continues through the full list.
func (r *Reconciler) ReconcileBeads(ctx context.Context, beadIDs []string) (ReconcileReport, error) {
	r.ensureOps()
	report := ReconcileReport{
		Scanned: len(beadIDs),
	}

	for _, id := range beadIDs {
		detail := r.reconcileBead(ctx, id)
		report.Details = append(report.Details, detail)
		if detail.Error != nil {
			report.Errors++
		} else if detail.Action != "no_action" {
			report.Recovered++
		}
	}

	return report, nil
}

// reconcileBead inspects a single convergence bead and performs whatever
// recovery action is needed.  It never returns an error directly —
// errors are captured in the returned ReconcileDetail.
func (r *reconcileDispatchOps) reconcileBead(ctx context.Context, beadID string) ReconcileDetail {
	meta, err := r.Handler.Store.GetMetadata(beadID)
	if err != nil {
		return ReconcileDetail{BeadID: beadID, Action: "no_action", Error: fmt.Errorf("reading metadata: %w", err)}
	}

	state := meta[FieldState]

	switch state {
	case "":
		// Path 1a: Missing/empty state — the bead was created but the
		// convergence loop never started (or the state write was lost).
		return r.reconcileMissingState(ctx, beadID, meta)

	case StateCreating:
		// Path 1b: Creation was interrupted. Terminate the partial bead.
		return r.reconcileCreating(beadID)

	case StateTerminated:
		// Path 2: state=terminated but bead still in_progress — the
		// terminal transition started but CloseBead was not reached.
		return r.reconcileTerminatedNotClosed(beadID, meta)

	case StateWaitingManual:
		// Path 3: state=waiting_manual.
		return r.reconcileWaitingManual(beadID, meta)

	case StateActive:
		// Path 4: state=active.
		return r.reconcileActive(ctx, beadID, meta)

	default:
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("unknown convergence state %q", state),
		}
	}
}

// --- Path 1: Missing/empty state ---

func (r *reconcileDispatchOps) reconcileMissingState(ctx context.Context, beadID string, meta map[string]string) ReconcileDetail {
	// Check if there is already a wisp for iteration 1 (idempotency key
	// lookup).
	key1 := IdempotencyKey(beadID, 1)
	existingID, found, err := r.Handler.Store.FindByIdempotencyKey(key1)
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("looking up iter-1 wisp: %w", err),
		}
	}

	if found {
		return r.adoptMissingStateWisp(ctx, beadID, existingID)
	}

	return r.pourMissingStateWisp(beadID, meta, key1)
}

func (r *reconcileDispatchOps) adoptMissingStateWisp(ctx context.Context, beadID, wispID string) ReconcileDetail {
	wispInfo, err := r.Handler.Store.GetBead(wispID)
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "adopted_wisp",
			Error: fmt.Errorf("reading wisp %q info: %w", wispID, err),
		}
	}

	if detail, ok := r.writeAdoptedWispState(beadID, wispID, wispInfo.Status == "closed"); !ok {
		return detail
	}
	if wispInfo.Status == "closed" {
		if _, err := r.Handler.HandleWispClosed(ctx, beadID, wispID); err != nil {
			return ReconcileDetail{
				BeadID: beadID, Action: "adopted_wisp",
				Error: fmt.Errorf("replaying wisp_closed for adopted wisp %q: %w", wispID, err),
			}
		}
	}
	return ReconcileDetail{BeadID: beadID, Action: "adopted_wisp"}
}

func (r *reconcileDispatchOps) writeAdoptedWispState(beadID, wispID string, closed bool) (ReconcileDetail, bool) {
	if err := r.Handler.Store.SetMetadata(beadID, FieldActiveWisp, wispID); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "adopted_wisp",
			Error: fmt.Errorf("setting active_wisp: %w", err),
		}, false
	}
	iteration := 0
	if closed {
		iteration = 1
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldIteration, EncodeInt(iteration)); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "adopted_wisp",
			Error: fmt.Errorf("setting iteration: %w", err),
		}, false
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldState, StateActive); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "adopted_wisp",
			Error: fmt.Errorf("setting state: %w", err),
		}, false
	}
	return ReconcileDetail{}, true
}

func (r *reconcileDispatchOps) pourMissingStateWisp(beadID string, meta map[string]string, key string) ReconcileDetail {
	wispID, err := r.Handler.Store.PourWisp(beadID, meta[FieldFormula], key, ExtractVars(meta), meta[FieldEvaluatePrompt])
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "poured_wisp",
			Error: fmt.Errorf("pouring first wisp: %w", err),
		}
	}

	if err := r.writePouredWispState(beadID, wispID); err != nil {
		return ReconcileDetail{BeadID: beadID, Action: "poured_wisp", Error: err}
	}

	return ReconcileDetail{BeadID: beadID, Action: "poured_wisp"}
}

func (r *reconcileDispatchOps) writePouredWispState(beadID, wispID string) error {
	if err := r.Handler.Store.SetMetadata(beadID, FieldActiveWisp, wispID); err != nil {
		return fmt.Errorf("setting active_wisp: %w", err)
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldIteration, EncodeInt(0)); err != nil {
		return fmt.Errorf("setting iteration: %w", err)
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldState, StateActive); err != nil {
		return fmt.Errorf("setting state: %w", err)
	}
	return nil
}

// --- Path 1b: state=creating (partial creation) ---

func (r *reconcileTerminalOps) reconcileCreating(beadID string) ReconcileDetail {
	if err := r.Handler.Store.SetMetadata(beadID, FieldTerminalReason, TerminalPartialCreation); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("setting terminal_reason: %w", err),
		}
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldTerminalActor, "recovery"); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("setting terminal_actor: %w", err),
		}
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldState, StateTerminated); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("setting state to terminated: %w", err),
		}
	}
	if err := r.Handler.Store.CloseBead(beadID); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("closing bead: %w", err),
		}
	}
	return ReconcileDetail{BeadID: beadID, Action: "completed_terminal"}
}

// --- Path 2: state=terminated but bead not closed ---

func (r *reconcileTerminalOps) reconcileTerminatedNotClosed(beadID string, meta map[string]string) ReconcileDetail {
	// Check if the bead is actually already closed.
	beadInfo, err := r.Handler.Store.GetBead(beadID)
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("reading bead info: %w", err),
		}
	}
	if beadInfo.Status == "closed" {
		// Already fully terminated.
		return ReconcileDetail{BeadID: beadID, Action: "no_action"}
	}

	// Backfill terminal_actor if missing.
	if err := r.backfillTerminalActor(beadID, meta); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("backfilling terminal_actor: %w", err),
		}
	}

	// Derive total iterations for the terminated event.
	totalIterations, _ := r.deriveIterationFromChildrenViaStore(beadID)

	// Emit ConvergenceTerminated (recovery).
	reason := meta[FieldTerminalReason]
	if reason == "" {
		reason = TerminalNoConvergence // safe default
	}
	actor := meta[FieldTerminalActor]
	if actor == "" {
		actor = "recovery"
	}

	// Compute cumulative duration (best-effort).
	cumDur := r.cumulativeDuration(beadID)

	termPayload := TerminatedPayload{
		TerminalReason:       reason,
		TotalIterations:      totalIterations,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumDur,
	}
	r.emitRecoveryEvent(EventTerminated, EventIDTerminated(beadID), beadID, termPayload)

	// Close the bead.
	if err := r.Handler.Store.CloseBead(beadID); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("closing bead: %w", err),
		}
	}

	return ReconcileDetail{BeadID: beadID, Action: "completed_terminal"}
}

// --- Path 3: state=waiting_manual ---

func (r *reconcileWaitingOps) reconcileWaitingManual(beadID string, meta map[string]string) ReconcileDetail {
	terminalReason := meta[FieldTerminalReason]
	waitingReason := meta[FieldWaitingReason]

	// Sub-path A: terminal_reason set — a stop was requested but the
	// terminal transition didn't complete.
	if terminalReason != "" {
		return r.completeTerminalTransition(beadID, meta)
	}

	// Sub-path B: waiting_reason set, no terminal_reason — genuine hold.
	if waitingReason != "" {
		return r.reconcileWaitingManualHold(beadID, meta, waitingReason)
	}

	// Sub-path C: no waiting_reason, no terminal_reason — orphaned state.
	return r.reconcileOrphanedWaitingManual(beadID)
}

func (r *reconcileWaitingOps) reconcileWaitingManualHold(beadID string, meta map[string]string, waitingReason string) ReconcileDetail {
	// Re-emit ConvergenceWaitingManual (TierRecoverable) so that event
	// consumers learn the bead is waiting even if the original event was lost.
	iteration, _ := DecodeInt(meta[FieldIteration])
	wmPayload := WaitingManualPayload{
		Iteration:            iteration,
		WispID:               meta[FieldLastProcessedWisp],
		GateMode:             meta[FieldGateMode],
		Reason:               waitingReason,
		CumulativeDurationMs: r.cumulativeDuration(beadID),
	}
	r.emitRecoveryEvent(EventWaitingManual, EventIDWaitingManual(beadID, iteration), beadID, wmPayload)

	children, err := r.Handler.Store.Children(beadID)
	if err != nil {
		return ReconcileDetail{BeadID: beadID, Action: "no_action", Error: fmt.Errorf("listing children: %w", err)}
	}
	highestWisp, _, found := highestClosedWisp(children, beadID)
	if !found || meta[FieldLastProcessedWisp] == highestWisp.ID {
		return ReconcileDetail{BeadID: beadID, Action: "no_action"}
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldLastProcessedWisp, highestWisp.ID); err != nil {
		return ReconcileDetail{BeadID: beadID, Action: "repaired_state", Error: fmt.Errorf("repairing last_processed_wisp: %w", err)}
	}
	return ReconcileDetail{BeadID: beadID, Action: "repaired_state"}
}

func (r *reconcileWaitingOps) reconcileOrphanedWaitingManual(beadID string) ReconcileDetail {
	// Check for any orphaned closed wisps that need processing. For now
	// just repair the waiting_reason so the loop is in a known state.
	children, err := r.Handler.Store.Children(beadID)
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("listing children: %w", err),
		}
	}
	_, _, found := highestClosedWisp(children, beadID)
	if found {
		// There are closed wisps but no waiting_reason — set a default.
		if err := r.Handler.Store.SetMetadata(beadID, FieldWaitingReason, WaitManual); err != nil {
			return ReconcileDetail{
				BeadID: beadID, Action: "repaired_state",
				Error: fmt.Errorf("setting default waiting_reason: %w", err),
			}
		}
		return ReconcileDetail{BeadID: beadID, Action: "repaired_state"}
	}

	return ReconcileDetail{BeadID: beadID, Action: "no_action"}
}

// --- Path 4: state=active ---

func (r *reconcileActiveOps) reconcileActive(ctx context.Context, beadID string, meta map[string]string) ReconcileDetail {
	if meta[FieldTerminalReason] != "" {
		return r.completeTerminalTransition(beadID, meta)
	}
	if detail, handled := reconcileActiveWisp(r.Reconciler, ctx, beadID, meta); handled {
		return detail
	}
	return reconcileNextWisp(r.Reconciler, beadID, meta)
}

type activeWispResolution struct {
	id        string
	info      BeadInfo
	recovered bool
}

func reconcileActiveWisp(r *Reconciler, ctx context.Context, beadID string, meta map[string]string) (ReconcileDetail, bool) {
	activeWispID := meta[FieldActiveWisp]
	if activeWispID == "" {
		return ReconcileDetail{}, false
	}

	resolution, detail, err := loadActiveWisp(r, beadID, activeWispID, meta[FieldLastProcessedWisp])
	if err != nil {
		return detail, true
	}
	if resolution.id == "" {
		return ReconcileDetail{}, false
	}
	if resolution.recovered {
		if err := r.Handler.Store.SetMetadata(beadID, FieldActiveWisp, resolution.id); err != nil {
			return ReconcileDetail{
				BeadID: beadID, Action: "repaired_state",
				Error: fmt.Errorf("setting recovered active wisp %q: %w", resolution.id, err),
			}, true
		}
	}
	return reconcileKnownActiveWisp(r, ctx, beadID, meta, resolution), true
}

func loadActiveWisp(r *Reconciler, beadID, activeWispID, lastProcessed string) (activeWispResolution, ReconcileDetail, error) {
	wispInfo, err := r.Handler.Store.GetBead(activeWispID)
	if err == nil {
		return activeWispResolution{id: activeWispID, info: wispInfo}, ReconcileDetail{}, nil
	}
	if !errors.Is(err, beads.ErrNotFound) {
		return activeWispResolution{}, ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("reading active wisp %q: %w", activeWispID, err),
		}, err
	}
	recoveredWisp, found, recoverErr := r.Handler.recoverCurrentActiveWisp(beadID, lastProcessed)
	if recoverErr != nil {
		return activeWispResolution{}, ReconcileDetail{BeadID: beadID, Action: "no_action", Error: recoverErr}, recoverErr
	}
	if !found {
		return activeWispResolution{}, ReconcileDetail{}, nil
	}
	return activeWispResolution{id: recoveredWisp.ID, info: recoveredWisp, recovered: true}, ReconcileDetail{}, nil
}

func reconcileKnownActiveWisp(r *Reconciler, ctx context.Context, beadID string, meta map[string]string, resolution activeWispResolution) ReconcileDetail {
	switch resolution.info.Status {
	case "open", "in_progress":
		action := "no_action"
		if resolution.recovered {
			action = "repaired_state"
		}
		return ReconcileDetail{BeadID: beadID, Action: action}
	case "closed":
		return reconcileClosedActiveWisp(r, ctx, beadID, meta[FieldLastProcessedWisp], resolution.id)
	default:
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("active wisp %q has unexpected status %q", resolution.id, resolution.info.Status),
		}
	}
}

func reconcileClosedActiveWisp(r *Reconciler, ctx context.Context, beadID, lastProcessed, activeWispID string) ReconcileDetail {
	if lastProcessed == activeWispID {
		return ReconcileDetail{BeadID: beadID, Action: "no_action"}
	}
	if _, err := r.Handler.HandleWispClosed(ctx, beadID, activeWispID); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "repaired_state",
			Error: fmt.Errorf("replaying wisp_closed for %q: %w", activeWispID, err),
		}
	}
	return ReconcileDetail{BeadID: beadID, Action: "repaired_state"}
}

type nextWispResolution struct {
	id     string
	action string
}

func reconcileNextWisp(r *Reconciler, beadID string, meta map[string]string) ReconcileDetail {
	children, err := r.Handler.Store.Children(beadID)
	if err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "no_action",
			Error: fmt.Errorf("listing children: %w", err),
		}
	}
	nextIter := deriveIterationFromChildren(children, beadID) + 1
	nextKey := IdempotencyKey(beadID, nextIter)
	resolution, err := resolveNextWisp(r, beadID, meta, nextIter, nextKey)
	if err != nil {
		return ReconcileDetail{BeadID: beadID, Action: resolution.action, Error: err}
	}
	if err := r.Handler.Store.ActivateWisp(resolution.id); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: resolution.action,
			Error: fmt.Errorf("activating wisp %q: %w", resolution.id, err),
		}
	}
	if err := r.Handler.Store.SetMetadata(beadID, FieldActiveWisp, resolution.id); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: resolution.action,
			Error: fmt.Errorf("setting active_wisp: %w", err),
		}
	}
	_ = r.Handler.Store.SetMetadata(beadID, FieldPendingNextWisp, "")
	return ReconcileDetail{BeadID: beadID, Action: resolution.action}
}

func resolveNextWisp(r *Reconciler, beadID string, meta map[string]string, nextIter int, nextKey string) (nextWispResolution, error) {
	if pendingID := r.Handler.validPendingNextWisp(beadID, nextKey, meta[FieldPendingNextWisp]); pendingID != "" {
		return nextWispResolution{id: pendingID, action: "adopted_wisp"}, nil
	}
	existingID, found, err := r.Handler.Store.FindByIdempotencyKey(nextKey)
	if err != nil {
		return nextWispResolution{action: "no_action"}, fmt.Errorf("looking up next wisp: %w", err)
	}
	if found {
		return nextWispResolution{id: existingID, action: "adopted_wisp"}, nil
	}
	wispID, err := r.Handler.Store.PourWisp(beadID, meta[FieldFormula], nextKey, ExtractVars(meta), meta[FieldEvaluatePrompt])
	if err != nil {
		return nextWispResolution{action: "poured_wisp"}, fmt.Errorf("pouring wisp for iter %d: %w", nextIter, err)
	}
	return nextWispResolution{id: wispID, action: "poured_wisp"}, nil
}

// --- Shared helpers ---

// completeTerminalTransition finishes a terminal transition that was
// interrupted.  Used by both Path 3A and Path 4A.
func (r *reconcileTerminalOps) completeTerminalTransition(beadID string, meta map[string]string) ReconcileDetail {
	// Backfill terminal_actor if missing.
	if err := r.backfillTerminalActor(beadID, meta); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("backfilling terminal_actor: %w", err),
		}
	}

	reason := meta[FieldTerminalReason]
	actor := meta[FieldTerminalActor]
	if actor == "" {
		actor = "recovery"
	}

	totalIterations, _ := r.deriveIterationFromChildrenViaStore(beadID)
	cumDur := r.cumulativeDuration(beadID)

	termPayload := TerminatedPayload{
		TerminalReason:       reason,
		TotalIterations:      totalIterations,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumDur,
	}
	r.emitRecoveryEvent(EventTerminated, EventIDTerminated(beadID), beadID, termPayload)

	// Write state=terminated if not already set.
	if meta[FieldState] != StateTerminated {
		if err := r.Handler.Store.SetMetadata(beadID, FieldState, StateTerminated); err != nil {
			return ReconcileDetail{
				BeadID: beadID, Action: "completed_terminal",
				Error: fmt.Errorf("setting state to terminated: %w", err),
			}
		}
	}

	// Close the bead.
	if err := r.Handler.Store.CloseBead(beadID); err != nil {
		return ReconcileDetail{
			BeadID: beadID, Action: "completed_terminal",
			Error: fmt.Errorf("closing bead: %w", err),
		}
	}

	// Write last_processed_wisp if there is a highest closed wisp
	// (write ordering: always last).
	children, err := r.Handler.Store.Children(beadID)
	if err == nil {
		if hw, _, found := highestClosedWisp(children, beadID); found {
			_ = r.Handler.Store.SetMetadata(beadID, FieldLastProcessedWisp, hw.ID)
		}
	}

	return ReconcileDetail{BeadID: beadID, Action: "completed_terminal"}
}

// backfillTerminalActor sets terminal_actor to "recovery" if it is
// missing from the metadata.
func (r *reconcileStateOps) backfillTerminalActor(beadID string, meta map[string]string) error {
	if meta[FieldTerminalActor] != "" {
		return nil
	}
	return r.Handler.Store.SetMetadata(beadID, FieldTerminalActor, "recovery")
}

// deriveIterationFromChildren counts closed convergence wisps among the
// children of beadID. This is the same logic as Handler.deriveIterationCount
// but operates on a pre-fetched child list.
func deriveIterationFromChildren(children []BeadInfo, beadID string) int {
	prefix := IdempotencyKeyPrefix(beadID)
	count := 0
	for _, child := range children {
		if strings.HasPrefix(child.IdempotencyKey, prefix) && child.Status == "closed" {
			count++
		}
	}
	return count
}

// highestClosedWisp finds the closed convergence wisp with the highest
// iteration number among the children of beadID.
func highestClosedWisp(children []BeadInfo, beadID string) (BeadInfo, int, bool) {
	prefix := IdempotencyKeyPrefix(beadID)
	var best BeadInfo
	bestIter := -1
	found := false

	for _, child := range children {
		if !strings.HasPrefix(child.IdempotencyKey, prefix) {
			continue
		}
		if child.Status != "closed" {
			continue
		}
		iter, ok := ParseIterationFromKey(child.IdempotencyKey)
		if !ok {
			continue
		}
		if iter > bestIter {
			best = child
			bestIter = iter
			found = true
		}
	}

	return best, bestIter, found
}

// deriveIterationFromChildrenViaStore fetches children from the store
// and delegates to deriveIterationFromChildren.
func (r *reconcileStateOps) deriveIterationFromChildrenViaStore(beadID string) (int, error) {
	children, err := r.Handler.Store.Children(beadID)
	if err != nil {
		return 0, err
	}
	return deriveIterationFromChildren(children, beadID), nil
}

// cumulativeDuration computes the cumulative duration across all closed
// convergence wisps (best-effort, returns 0 on error).
func (r *reconcileStateOps) cumulativeDuration(beadID string) int64 {
	children, err := r.Handler.Store.Children(beadID)
	if err != nil {
		return 0
	}
	prefix := IdempotencyKeyPrefix(beadID)
	var total int64
	for _, child := range children {
		if strings.HasPrefix(child.IdempotencyKey, prefix) && child.Status == "closed" &&
			!child.ClosedAt.IsZero() && !child.CreatedAt.IsZero() {
			total += child.ClosedAt.Sub(child.CreatedAt).Milliseconds()
		}
	}
	return total
}

// emitRecoveryEvent emits a convergence event with the recovery flag
// set to true, signaling to downstream consumers that this event was
// generated during startup reconciliation rather than normal operation.
func (r *reconcileStateOps) emitRecoveryEvent(eventType, eventID, beadID string, payload any) {
	if r.Handler.Emitter == nil {
		return
	}
	r.Handler.Emitter.Emit(eventType, eventID, beadID, MarshalPayload(payload), true)
}
