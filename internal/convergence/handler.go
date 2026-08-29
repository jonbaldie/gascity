package convergence

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// IdempotencyKeyPrefix returns the prefix for all convergence wisp keys
// belonging to a root bead.
func IdempotencyKeyPrefix(beadID string) string {
	return "converge:" + beadID + ":iter:"
}

// IdempotencyKey returns the idempotency key for a specific iteration.
// Iteration is 1-based.
func IdempotencyKey(beadID string, iteration int) string {
	return fmt.Sprintf("converge:%s:iter:%d", beadID, iteration)
}

// ParseIterationFromKey extracts the iteration number from an idempotency
// key of the form "converge:<bead-id>:iter:<N>". Returns 0, false if the
// key doesn't match the expected format.
func ParseIterationFromKey(key string) (int, bool) {
	// Find last ":iter:" and parse the number after it.
	const marker = ":iter:"
	idx := strings.LastIndex(key, marker)
	if idx < 0 {
		return 0, false
	}
	numStr := key[idx+len(marker):]
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// BeadInfo holds the minimal bead information needed by the handler.
type BeadInfo struct {
	ID             string
	Status         string // "open", "in_progress", "closed"
	ParentID       string
	IdempotencyKey string
	CreatedAt      time.Time
	ClosedAt       time.Time // zero if not closed
}

// Store abstracts bead operations needed by the convergence handler.
// The bead store adapter implements this interface.
type Store interface {
	// GetBead returns basic info about a bead. Missing beads must be
	// reported with an error that wraps beads.ErrNotFound so recovery code
	// can distinguish stale references from transient store failures.
	GetBead(_ string) (BeadInfo, error)

	// GetMetadata returns all metadata for a bead.
	GetMetadata(_ string) (map[string]string, error)

	// SetMetadata writes a single metadata key-value pair.
	SetMetadata(_ string, _ string, _ string) error

	// CloseBead sets a bead's status to "closed".
	CloseBead(_ string) error

	// DeleteBead permanently removes a bead. Used to burn discarded
	// speculative wisps so they are not counted as completed iterations.
	DeleteBead(_ string) error

	// Children returns child beads of a parent.
	Children(_ string) ([]BeadInfo, error)

	// PourWisp creates a new convergence wisp with an idempotency key.
	// If a wisp with this key already exists, returns the existing wisp's ID.
	PourWisp(_ string, _ string, _ string, _ map[string]string, _ string) (string, error)

	// PourSpeculativeWisp creates a hidden/unassigned convergence wisp that can
	// be activated after a nonterminal gate outcome adopts it.
	PourSpeculativeWisp(_ string, _ string, _ string, _ map[string]string, _ string) (string, error)

	// ActivateWisp publishes a previously speculative wisp for agent work.
	ActivateWisp(_ string) error

	// FindByIdempotencyKey looks up a wisp by its idempotency key.
	FindByIdempotencyKey(_ string) (string, bool, error)

	// CountActiveConvergenceLoops counts active convergence loops targeting
	// the given agent. Used for nested convergence prevention.
	CountActiveConvergenceLoops(_ string) (int, error)

	// CreateConvergenceBead creates a new convergence root bead and returns its ID.
	CreateConvergenceBead(_ string) (string, error)
}

// HandlerAction describes the outcome of processing a wisp_closed event.
type HandlerAction string

// HandlerAction values describing the outcome of wisp_closed processing.
const (
	ActionIterate       HandlerAction = "iterate"
	ActionApproved      HandlerAction = "approved"
	ActionNoConvergence HandlerAction = "no_convergence"
	ActionWaitingManual HandlerAction = "waiting_manual"
	ActionStopped       HandlerAction = "stopped"
	ActionSkipped       HandlerAction = "skipped"
)

// HandlerResult holds the outcome of HandleWispClosed.
type HandlerResult struct {
	Action        HandlerAction
	Iteration     int    // this handler's iteration number (from wisp key)
	GateOutcome   string // gate evaluation result (pass/fail/timeout/error)
	NextWispID    string // populated if Action == ActionIterate
	WaitingReason string // populated if Action == ActionWaitingManual
}

// Handler processes convergence wisp_closed events. It implements the 9-step
// algorithm from the Controller Behavior spec section.
//
// IMPORTANT: Handler assumes single-writer-per-bead concurrency. Only one
// goroutine may call HandleWispClosed (or any manual handler) for a given
// root bead at a time. The controller event loop provides this guarantee.
// Violating this assumption can cause stale-read races on metadata snapshots.
type Handler struct {
	Store   Store
	Emitter EventEmitter
	Clock   func() time.Time // injectable for testing; defaults to time.Now
}

// HandleWispClosed processes a wisp_closed event for a convergence root bead.
// This is the core 9-step algorithm from the spec.
//
// Crash safety: the next wisp is speculatively poured BEFORE gate evaluation
// (step 3b). If the outcome is terminal or waiting_manual, the speculative
// wisp is burned. If the process crashes after the pour but before the burn,
// the reconciler finds the speculative wisp via pending_next_wisp or
// FindByIdempotencyKey and adopts it.
func (h *Handler) HandleWispClosed(ctx context.Context, rootBeadID, wispID string) (HandlerResult, error) {
	state, skipped, err := loadWispClosedContext(h, rootBeadID, wispID)
	if err != nil {
		return HandlerResult{}, err
	}
	if skipped {
		return HandlerResult{Action: ActionSkipped}, nil
	}
	speculativeWispID, speculativePourErr, err := prepareSpeculativeWisp(h, state)
	if err != nil {
		return HandlerResult{}, err
	}
	gateResult, earlyResult, err := resolveGateOutcome(h, ctx, state, speculativeWispID)
	if err != nil {
		return HandlerResult{}, err
	}
	if earlyResult != nil {
		return *earlyResult, nil
	}
	return finishWispClosed(h, ctx, state, speculativeWispID, speculativePourErr, gateResult)
}

type wispClosedContext struct {
	rootBeadID      string
	wispID          string
	meta            map[string]string
	now             time.Time
	wispIteration   int
	globalIteration int
	maxIterations   int
	nextKey         string
	gateConfig      GateConfig
	skipGateEval    bool
}

func loadWispClosedContext(h *Handler, rootBeadID, wispID string) (wispClosedContext, bool, error) {
	meta, err := h.Store.GetMetadata(rootBeadID)
	if err != nil {
		return wispClosedContext{}, false, fmt.Errorf("reading root bead metadata: %w", err)
	}
	if meta[FieldState] == StateTerminated {
		_ = h.Store.CloseBead(rootBeadID)
		return wispClosedContext{}, true, nil
	}
	wispIteration, lastProcessedIteration, err := readWispProgress(h, meta, wispID)
	if err != nil {
		return wispClosedContext{}, false, err
	}
	if wispIteration <= lastProcessedIteration {
		return wispClosedContext{}, true, nil
	}
	globalIteration, err := h.deriveIterationCount(rootBeadID)
	if err != nil {
		return wispClosedContext{}, false, fmt.Errorf("deriving iteration count: %w", err)
	}
	if err := repairStoredIteration(h, rootBeadID, meta, globalIteration); err != nil {
		return wispClosedContext{}, false, err
	}
	gateConfig, err := ParseGateConfig(meta)
	if err != nil {
		return wispClosedContext{}, false, fmt.Errorf("parsing gate config: %w", err)
	}
	nextKey := IdempotencyKey(rootBeadID, wispIteration+1)
	return wispClosedContext{
		rootBeadID:      rootBeadID,
		wispID:          wispID,
		meta:            meta,
		now:             handlerClock(h),
		wispIteration:   wispIteration,
		globalIteration: globalIteration,
		maxIterations:   decodeMetadataInt(meta, FieldMaxIterations),
		nextKey:         nextKey,
		gateConfig:      gateConfig,
		skipGateEval:    meta[FieldGateOutcomeWisp] == wispID,
	}, false, nil
}

func repairStoredIteration(h *Handler, rootBeadID string, meta map[string]string, globalIteration int) error {
	storedIteration, _ := DecodeInt(meta[FieldIteration])
	if globalIteration == storedIteration {
		return nil
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldIteration, EncodeInt(globalIteration)); err != nil {
		return fmt.Errorf("updating iteration count: %w", err)
	}
	return nil
}

func decodeMetadataInt(meta map[string]string, key string) int {
	value, _ := DecodeInt(meta[key])
	return value
}

func readWispProgress(h *Handler, meta map[string]string, wispID string) (int, int, error) {
	wispInfo, err := h.Store.GetBead(wispID)
	if err != nil {
		return 0, 0, fmt.Errorf("reading wisp info: %w", err)
	}
	wispIteration, ok := ParseIterationFromKey(wispInfo.IdempotencyKey)
	if !ok {
		return 0, 0, fmt.Errorf("parsing iteration from wisp key %q", wispInfo.IdempotencyKey)
	}
	lastProcessedIteration := 0
	if lastProcessed := meta[FieldLastProcessedWisp]; lastProcessed != "" {
		if lastInfo, err := h.Store.GetBead(lastProcessed); err == nil {
			if iteration, ok := ParseIterationFromKey(lastInfo.IdempotencyKey); ok {
				lastProcessedIteration = iteration
			}
		}
	}
	return wispIteration, lastProcessedIteration, nil
}

func prepareSpeculativeWisp(h *Handler, state wispClosedContext) (string, error, error) {
	if err := rejectMissingCondition(h, state); err != nil {
		return "", nil, err
	}
	speculativeWispID := h.validPendingNextWisp(state.rootBeadID, state.nextKey, state.meta[FieldPendingNextWisp])
	if shouldSkipSpeculativePour(state, speculativeWispID) {
		return speculativeWispID, nil, nil
	}
	return pourSpeculativeWisp(h, state.rootBeadID, state.meta, state.nextKey)
}

func rejectMissingCondition(h *Handler, state wispClosedContext) error {
	if state.skipGateEval || state.gateConfig.Mode != GateModeCondition || state.gateConfig.Condition != "" {
		return nil
	}
	pending := h.validPendingNextWisp(state.rootBeadID, state.nextKey, state.meta[FieldPendingNextWisp])
	if pending != "" {
		if burnErr := h.burnSpeculativeWisp(state.rootBeadID, pending); burnErr != nil {
			return fmt.Errorf("gate mode is %q but no condition path configured; additionally burning pending wisp: %w", GateModeCondition, burnErr)
		}
	}
	return fmt.Errorf("gate mode is %q but no condition path configured", GateModeCondition)
}

func shouldSkipSpeculativePour(state wispClosedContext, speculativeWispID string) bool {
	needsManual := state.gateConfig.Mode == GateModeManual ||
		(state.gateConfig.Mode == GateModeHybrid && HybridNeedsManual(state.gateConfig))
	return state.wispIteration >= state.maxIterations || needsManual || speculativeWispID != ""
}

func pourSpeculativeWisp(h *Handler, rootBeadID string, meta map[string]string, nextKey string) (string, error, error) {
	speculativeWispID, err := h.Store.PourSpeculativeWisp(rootBeadID, meta[FieldFormula], nextKey, ExtractVars(meta), meta[FieldEvaluatePrompt])
	if err != nil {
		existingID, found, lookupErr := h.Store.FindByIdempotencyKey(nextKey)
		if lookupErr == nil && found {
			speculativeWispID = existingID
		} else {
			return "", err, nil
		}
	}
	if speculativeWispID == "" {
		return "", nil, nil
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldPendingNextWisp, speculativeWispID); err != nil {
		if burnErr := h.burnSpeculativeWisp(rootBeadID, speculativeWispID); burnErr != nil {
			return "", nil, fmt.Errorf("setting pending next wisp: %w; additionally burning speculative wisp: %w", err, burnErr)
		}
		return "", nil, fmt.Errorf("setting pending next wisp: %w", err)
	}
	return speculativeWispID, nil, nil
}

func resolveGateOutcome(h *Handler, ctx context.Context, state wispClosedContext, speculativeWispID string) (GateResult, *HandlerResult, error) {
	if state.skipGateEval {
		return replayGateResult(state.meta), nil, nil
	}
	if result, handled, err := handleManualGate(h, state, speculativeWispID); handled {
		return GateResult{}, &result, err
	}
	verdict := VerdictBlock
	if state.meta[FieldAgentVerdictWisp] == state.wispID {
		verdict = NormalizeVerdict(state.meta[FieldAgentVerdict])
	}
	return h.evaluateGate(ctx, state.gateConfig, state.meta, state.wispID, state.wispIteration, verdict, state.rootBeadID), nil, nil
}

func handleManualGate(h *Handler, state wispClosedContext, speculativeWispID string) (HandlerResult, bool, error) {
	reason := ""
	switch {
	case state.gateConfig.Mode == GateModeManual:
		reason = WaitManual
	case state.gateConfig.Mode == GateModeHybrid && HybridNeedsManual(state.gateConfig):
		reason = WaitHybridNoCondition
	default:
		return HandlerResult{}, false, nil
	}
	if err := h.burnSpeculativeWisp(state.rootBeadID, speculativeWispID); err != nil {
		return HandlerResult{}, true, fmt.Errorf("burning speculative wisp before waiting_manual: %w", err)
	}
	result, err := h.transitionToWaitingManual(state.rootBeadID, state.wispID, state.wispIteration,
		state.gateConfig, GateResult{}, reason, "", state.meta, state.now)
	return result, true, err
}

func replayGateResult(meta map[string]string) GateResult {
	result := GateResult{
		Outcome:   meta[FieldGateOutcome],
		Stdout:    meta[FieldGateStdout],
		Stderr:    meta[FieldGateStderr],
		Truncated: meta[FieldGateTruncated] == "true",
	}
	if exitCode, ok := DecodeInt(meta[FieldGateExitCode]); ok {
		result.ExitCode = &exitCode
	}
	if retryCount, ok := DecodeInt(meta[FieldGateRetryCount]); ok {
		result.RetryCount = retryCount
	}
	if durationMs, ok := DecodeInt(meta[FieldGateDurationMs]); ok {
		result.Duration = time.Duration(durationMs) * time.Millisecond
	}
	return result
}

func persistGateOutcomeFailure(h *Handler, rootBeadID, speculativeWispID string, persistErr error) (HandlerResult, error) {
	if burnErr := h.burnSpeculativeWisp(rootBeadID, speculativeWispID); burnErr != nil {
		return HandlerResult{}, fmt.Errorf("persisting gate outcome: %w; additionally burning speculative wisp: %w", persistErr, burnErr)
	}
	return HandlerResult{}, fmt.Errorf("persisting gate outcome: %w", persistErr)
}

func terminalReasonFor(gateResult GateResult, gateConfig GateConfig, iteration, maxIterations int) (string, bool) {
	switch {
	case gateResult.Outcome == GatePass:
		return TerminalApproved, true
	case gateResult.Outcome == GateTimeout && gateConfig.TimeoutAction == TimeoutActionTerminate:
		return TerminalNoConvergence, true
	case iteration >= maxIterations:
		return TerminalNoConvergence, true
	default:
		return "", false
	}
}

func finishWispClosed(
	h *Handler,
	ctx context.Context,
	state wispClosedContext,
	speculativeWispID string,
	speculativePourErr error,
	gateResult GateResult,
) (HandlerResult, error) {
	if !state.skipGateEval {
		if err := h.persistGateOutcome(state.rootBeadID, state.wispID, gateResult); err != nil {
			return persistGateOutcomeFailure(h, state.rootBeadID, speculativeWispID, err)
		}
	}
	if gateResult.Outcome == GateTimeout && state.gateConfig.TimeoutAction == TimeoutActionManual {
		if err := h.burnSpeculativeWisp(state.rootBeadID, speculativeWispID); err != nil {
			return HandlerResult{}, fmt.Errorf("burning speculative wisp before waiting_manual: %w", err)
		}
		return h.transitionToWaitingManual(state.rootBeadID, state.wispID, state.wispIteration,
			state.gateConfig, gateResult, WaitTimeout, gateResult.Outcome, state.meta, state.now)
	}
	terminalReason, isTerminal := terminalReasonFor(gateResult, state.gateConfig, state.wispIteration, state.maxIterations)
	if !isTerminal {
		if speculativePourErr != nil {
			return handleSlingFailure(h, state.rootBeadID, state.wispID, state.wispIteration,
				state.gateConfig, gateResult, state.meta, state.now)
		}
		return h.iterate(ctx, state.rootBeadID, state.wispID, state.wispIteration,
			state.gateConfig, gateResult, state.meta, state.now, speculativeWispID)
	}
	if err := h.burnSpeculativeWisp(state.rootBeadID, speculativeWispID); err != nil {
		return HandlerResult{}, fmt.Errorf("burning speculative wisp before terminal transition: %w", err)
	}
	return h.terminate(terminalTransition{
		rootBeadID:      state.rootBeadID,
		wispID:          state.wispID,
		iteration:       state.wispIteration,
		gateConfig:      state.gateConfig,
		gateResult:      gateResult,
		reason:          terminalReason,
		actor:           "controller",
		globalIteration: state.globalIteration,
		meta:            state.meta,
	})
}

// transitionToWaitingManual handles the transition to waiting_manual state.
// This covers manual mode, hybrid-no-condition, and timeout-with-manual-action.
func (h *Handler) transitionToWaitingManual(
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	reason string,
	gateOutcome string,
	meta map[string]string,
	_ time.Time,
) (HandlerResult, error) {
	return transitionToWaitingManualImpl(h, rootBeadID, wispID, iteration,
		gateConfig, gateResult, reason, gateOutcome, meta)
}

func transitionToWaitingManualImpl(
	h *Handler,
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	reason string,
	gateOutcome string,
	meta map[string]string,
) (HandlerResult, error) {
	// Build action string for iteration event.
	action := string(ActionWaitingManual)

	// Compute durations.
	iterDur, cumDur := h.computeDurations(rootBeadID, wispID)

	// Build gate outcome pointer for events.
	var gateOutcomePtr *string
	if gateOutcome != "" {
		gateOutcomePtr = &gateOutcome
	}

	// Read verdict for event payload.
	verdict := ""
	if meta[FieldAgentVerdictWisp] == wispID {
		verdict = NormalizeVerdict(meta[FieldAgentVerdict])
	}

	// Step 8: Emit ConvergenceIteration event.
	iterPayload := IterationPayload{
		Iteration:            iteration,
		WispID:               wispID,
		AgentVerdict:         verdict,
		GateMode:             gateConfig.Mode,
		GateOutcome:          gateOutcomePtr,
		GateResult:           GateResultToPayload(gateResult),
		GateRetryCount:       gateResult.RetryCount,
		Action:               action,
		WaitingReason:        NullableString(reason),
		IterationDurationMs:  iterDur.Milliseconds(),
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	emitEvent(h, EventIteration, EventIDIteration(rootBeadID, iteration), rootBeadID, iterPayload)

	// Step 9: Commit point — write state changes.
	// Write last_processed_wisp LAST (write ordering contract):
	// it is the dedup/idempotency marker — if the process crashes before
	// this write, recovery re-processes this wisp rather than skipping it.
	if err := h.Store.SetMetadata(rootBeadID, FieldActiveWisp, ""); err != nil {
		return HandlerResult{}, fmt.Errorf("clearing active wisp: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldWaitingReason, reason); err != nil {
		return HandlerResult{}, fmt.Errorf("setting waiting reason: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldState, StateWaitingManual); err != nil {
		return HandlerResult{}, fmt.Errorf("setting state to waiting_manual: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldLastProcessedWisp, wispID); err != nil {
		return HandlerResult{}, fmt.Errorf("setting last processed wisp: %w", err)
	}

	// Emit ConvergenceWaitingManual event.
	wmPayload := WaitingManualPayload{
		Iteration:            iteration,
		WispID:               wispID,
		AgentVerdict:         verdict,
		GateMode:             gateConfig.Mode,
		GateOutcome:          gateOutcomePtr,
		GateResult:           GateResultToPayload(gateResult),
		Reason:               reason,
		IterationDurationMs:  iterDur.Milliseconds(),
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	emitEvent(h, EventWaitingManual, EventIDWaitingManual(rootBeadID, iteration), rootBeadID, wmPayload)

	return HandlerResult{
		Action:        ActionWaitingManual,
		Iteration:     iteration,
		GateOutcome:   gateOutcome,
		WaitingReason: reason,
	}, nil
}

// iterate clears verdict and adopts the speculatively poured wisp (or pours
// a new one as fallback). The speculative wisp was created in step 3b of
// HandleWispClosed before gate evaluation, ensuring crash safety.
func (h *Handler) iterate(
	_ context.Context,
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	meta map[string]string,
	now time.Time,
	speculativeWispID string,
) (HandlerResult, error) {
	return iterateImpl(h, rootBeadID, wispID, iteration, gateConfig, gateResult, meta, now, speculativeWispID)
}

func iterateImpl(
	h *Handler,
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	meta map[string]string,
	now time.Time,
	speculativeWispID string,
) (HandlerResult, error) {
	if err := clearIterationVerdict(h, rootBeadID, wispID, meta); err != nil {
		return HandlerResult{}, err
	}
	nextWispID, slingFailed := resolveNextIterationWisp(h, rootBeadID, iteration, meta, speculativeWispID)
	if slingFailed {
		return handleSlingFailure(h, rootBeadID, wispID, iteration,
			gateConfig, gateResult, meta, now)
	}
	if err := h.Store.ActivateWisp(nextWispID); err != nil {
		return HandlerResult{}, fmt.Errorf("activating next wisp %q: %w", nextWispID, err)
	}
	return finishIteration(h, rootBeadID, wispID, iteration, gateConfig, gateResult, meta, nextWispID)
}

func clearIterationVerdict(h *Handler, rootBeadID, wispID string, meta map[string]string) error {
	if meta[FieldAgentVerdictWisp] != wispID {
		return nil
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldAgentVerdict, ""); err != nil {
		return fmt.Errorf("clearing agent verdict: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldAgentVerdictWisp, ""); err != nil {
		return fmt.Errorf("clearing agent verdict wisp: %w", err)
	}
	return nil
}

func resolveNextIterationWisp(h *Handler, rootBeadID string, iteration int, meta map[string]string, speculativeWispID string) (string, bool) {
	if speculativeWispID != "" {
		return speculativeWispID, false
	}
	nextKey := IdempotencyKey(rootBeadID, iteration+1)
	nextWispID, err := h.Store.PourWisp(rootBeadID, meta[FieldFormula], nextKey,
		ExtractVars(meta), meta[FieldEvaluatePrompt])
	if err == nil {
		return nextWispID, false
	}
	existingID, found, lookupErr := h.Store.FindByIdempotencyKey(nextKey)
	if lookupErr == nil && found {
		return existingID, false
	}
	return "", true
}

func finishIteration(
	h *Handler,
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	meta map[string]string,
	nextWispID string,
) (HandlerResult, error) {
	iterDur, cumDur := h.computeDurations(rootBeadID, wispID)
	verdict := ""
	if meta[FieldAgentVerdictWisp] == wispID {
		verdict = NormalizeVerdict(meta[FieldAgentVerdict])
	}
	gateOutcome := gateResult.Outcome
	iterPayload := IterationPayload{
		Iteration:            iteration,
		WispID:               wispID,
		AgentVerdict:         verdict,
		GateMode:             gateConfig.Mode,
		GateOutcome:          NullableString(gateOutcome),
		GateResult:           GateResultToPayload(gateResult),
		GateRetryCount:       gateResult.RetryCount,
		Action:               string(ActionIterate),
		NextWispID:           NullableString(nextWispID),
		IterationDurationMs:  iterDur.Milliseconds(),
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	emitEvent(h, EventIteration, EventIDIteration(rootBeadID, iteration), rootBeadID, iterPayload)
	if err := h.Store.SetMetadata(rootBeadID, FieldActiveWisp, nextWispID); err != nil {
		return HandlerResult{}, fmt.Errorf("setting active wisp: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldLastProcessedWisp, wispID); err != nil {
		return HandlerResult{}, fmt.Errorf("setting last processed wisp: %w", err)
	}
	// Best-effort cleanup. validPendingNextWisp self-heals if this fails.
	_ = h.Store.SetMetadata(rootBeadID, FieldPendingNextWisp, "")
	return HandlerResult{
		Action:      ActionIterate,
		Iteration:   iteration,
		GateOutcome: gateOutcome,
		NextWispID:  nextWispID,
	}, nil
}

type terminalTransition struct {
	rootBeadID      string
	wispID          string
	iteration       int
	gateConfig      GateConfig
	gateResult      GateResult
	reason          string
	actor           string
	globalIteration int
	meta            map[string]string
}

// terminate handles the terminal transition (approved or no_convergence).
func (h *Handler) terminate(transition terminalTransition) (HandlerResult, error) {
	return terminateImpl(h, transition)
}

func terminateImpl(h *Handler, transition terminalTransition) (HandlerResult, error) {
	rootBeadID := transition.rootBeadID
	wispID := transition.wispID
	iteration := transition.iteration
	gateConfig := transition.gateConfig
	gateResult := transition.gateResult
	reason := transition.reason
	actor := transition.actor
	globalIteration := transition.globalIteration
	meta := transition.meta
	// Compute durations.
	iterDur, cumDur := h.computeDurations(rootBeadID, wispID)

	// Map terminal reason to action string.
	action := reason // "approved" or "no_convergence"

	// Read verdict for event payload.
	verdict := ""
	if meta[FieldAgentVerdictWisp] == wispID {
		verdict = NormalizeVerdict(meta[FieldAgentVerdict])
	}

	gateOutcome := gateResult.Outcome

	// Step 8: Emit ConvergenceIteration event.
	iterPayload := IterationPayload{
		Iteration:            iteration,
		WispID:               wispID,
		AgentVerdict:         verdict,
		GateMode:             gateConfig.Mode,
		GateOutcome:          NullableString(gateOutcome),
		GateResult:           GateResultToPayload(gateResult),
		GateRetryCount:       gateResult.RetryCount,
		Action:               action,
		IterationDurationMs:  iterDur.Milliseconds(),
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	emitEvent(h, EventIteration, EventIDIteration(rootBeadID, iteration), rootBeadID, iterPayload)

	// Emit ConvergenceTerminated event.
	termPayload := TerminatedPayload{
		TerminalReason:       reason,
		TotalIterations:      globalIteration,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	emitEvent(h, EventTerminated, EventIDTerminated(rootBeadID), rootBeadID, termPayload)

	// Step 9: Commit point.
	// Write terminal_reason and terminal_actor BEFORE state=terminated,
	// then last_processed_wisp LAST — it is the dedup marker.
	if err := h.Store.SetMetadata(rootBeadID, FieldTerminalReason, reason); err != nil {
		return HandlerResult{}, fmt.Errorf("setting terminal reason: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldTerminalActor, actor); err != nil {
		return HandlerResult{}, fmt.Errorf("setting terminal actor: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldState, StateTerminated); err != nil {
		return HandlerResult{}, fmt.Errorf("setting state to terminated: %w", err)
	}
	if err := h.Store.CloseBead(rootBeadID); err != nil {
		return HandlerResult{}, fmt.Errorf("closing root bead: %w", err)
	}
	if err := h.Store.SetMetadata(rootBeadID, FieldLastProcessedWisp, wispID); err != nil {
		return HandlerResult{}, fmt.Errorf("setting last processed wisp: %w", err)
	}

	return HandlerResult{
		Action:      HandlerAction(action),
		Iteration:   iteration,
		GateOutcome: gateOutcome,
	}, nil
}

// handleSlingFailure transitions to waiting_manual when PourWisp fails.
func handleSlingFailure(
	h *Handler,
	rootBeadID, wispID string,
	iteration int,
	gateConfig GateConfig,
	gateResult GateResult,
	meta map[string]string,
	now time.Time,
) (HandlerResult, error) {
	// Delegate to transitionToWaitingManual which handles all state writes
	// including FieldWaitingReason as part of its commit sequence.
	return h.transitionToWaitingManual(rootBeadID, wispID, iteration,
		gateConfig, gateResult, WaitSlingFailure, gateResult.Outcome, meta, now)
}

// evaluateGate runs the gate evaluation based on gate mode.
func (h *Handler) evaluateGate(
	ctx context.Context,
	gateConfig GateConfig,
	meta map[string]string,
	wispID string,
	iteration int,
	verdict string,
	rootBeadID string,
) GateResult {
	retryBudget := 0
	if gateConfig.TimeoutAction == TimeoutActionRetry {
		retryBudget = MaxGateRetries
	}

	cityPath := meta[FieldCityPath] // set during create
	env := ConditionEnv{
		BeadID:      rootBeadID,
		Iteration:   iteration,
		CityPath:    cityPath,
		WispID:      wispID,
		DocPath:     meta[VarPrefix+"doc_path"],
		ArtifactDir: ArtifactDirFor(cityPath, rootBeadID, iteration),
	}

	// Compute durations for environment.
	iterDur, cumDur := h.computeDurations(rootBeadID, wispID)
	env.IterationDurationMs = iterDur.Milliseconds()
	env.CumulativeDurationMs = cumDur.Milliseconds()

	maxIter, _ := DecodeInt(meta[FieldMaxIterations])
	env.MaxIterations = maxIter

	switch gateConfig.Mode {
	case GateModeCondition:
		return RunCondition(ctx, gateConfig.Condition, env, gateConfig.Timeout, retryBudget)
	case GateModeHybrid:
		return EvaluateHybrid(ctx, gateConfig, env, verdict)
	default:
		// Should not reach here (manual mode handled earlier).
		return GateResult{Outcome: GateError, Stderr: "unexpected gate mode: " + gateConfig.Mode}
	}
}

// persistGateOutcome writes gate results to bead metadata (step 5).
// Persists the full result for replay fidelity: stdout, stderr, duration,
// and truncated flag are needed to reconstruct event payloads after crash recovery.
func (h *Handler) persistGateOutcome(rootBeadID, wispID string, result GateResult) error {
	for _, entry := range gateOutcomeMetadata(result) {
		if err := h.Store.SetMetadata(rootBeadID, entry.key, entry.value); err != nil {
			return err
		}
	}
	// Write gate_outcome_wisp LAST — this is the idempotency marker.
	return h.Store.SetMetadata(rootBeadID, FieldGateOutcomeWisp, wispID)
}

type gateOutcomeMetadataEntry struct {
	key   string
	value string
}

func gateOutcomeMetadata(result GateResult) []gateOutcomeMetadataEntry {
	exitCode := ""
	if result.ExitCode != nil {
		exitCode = EncodeInt(*result.ExitCode)
	}
	truncated := ""
	if result.Truncated {
		truncated = "true"
	}
	return []gateOutcomeMetadataEntry{
		{key: FieldGateOutcome, value: result.Outcome},
		{key: FieldGateExitCode, value: exitCode},
		{key: FieldGateRetryCount, value: EncodeInt(result.RetryCount)},
		{key: FieldGateStdout, value: result.Stdout},
		{key: FieldGateStderr, value: result.Stderr},
		{key: FieldGateDurationMs, value: strconv.FormatInt(result.Duration.Milliseconds(), 10)},
		{key: FieldGateTruncated, value: truncated},
	}
}

// deriveIterationCount counts closed child wisps with convergence idempotency
// key prefix.
func (h *Handler) deriveIterationCount(rootBeadID string) (int, error) {
	children, err := h.Store.Children(rootBeadID)
	if err != nil {
		return 0, err
	}
	prefix := IdempotencyKeyPrefix(rootBeadID)
	count := 0
	for _, child := range children {
		if strings.HasPrefix(child.IdempotencyKey, prefix) && child.Status == "closed" {
			count++
		}
	}
	return count, nil
}

// computeDurations computes iteration and cumulative durations.
// Returns zero durations on error (best-effort).
func (h *Handler) computeDurations(rootBeadID, wispID string) (iterDur, cumDur time.Duration) {
	if wispID != "" {
		if wispInfo, err := h.Store.GetBead(wispID); err == nil {
			iterDur, _ = closedBeadDuration(wispInfo)
		}
	}

	children, err := h.Store.Children(rootBeadID)
	if err != nil {
		return iterDur, 0
	}
	prefix := IdempotencyKeyPrefix(rootBeadID)
	for _, child := range children {
		if !strings.HasPrefix(child.IdempotencyKey, prefix) {
			continue
		}
		if duration, closed := closedBeadDuration(child); closed {
			cumDur += duration
		}
	}
	return iterDur, cumDur
}

func closedBeadDuration(bead BeadInfo) (time.Duration, bool) {
	if bead.Status != "closed" || bead.ClosedAt.IsZero() || bead.CreatedAt.IsZero() {
		return 0, false
	}
	return bead.ClosedAt.Sub(bead.CreatedAt), true
}

// emitEvent emits a convergence event through the EventEmitter.
func emitEvent(h *Handler, eventType, eventID, beadID string, payload any) {
	if h.Emitter == nil {
		return
	}
	h.Emitter.Emit(eventType, eventID, beadID, MarshalPayload(payload), false)
}

// handlerClock returns the current time, using the injected Clock or time.Now.
func handlerClock(h *Handler) time.Time {
	if h.Clock != nil {
		return h.Clock()
	}
	return time.Now()
}

// burnSpeculativeWisp deletes a speculatively poured wisp and clears the
// pending_next_wisp metadata field. Called when the gate outcome is terminal
// or waiting_manual and the speculative wisp is not needed.
func (h *Handler) burnSpeculativeWisp(rootBeadID, speculativeWispID string) error {
	if speculativeWispID == "" {
		return nil
	}
	if err := h.deleteBeadSubtree(speculativeWispID); err != nil {
		return err
	}
	_ = h.Store.SetMetadata(rootBeadID, FieldPendingNextWisp, "")
	return nil
}

func (h *Handler) deleteBeadSubtree(id string) error {
	children, err := h.Store.Children(id)
	if err != nil {
		return fmt.Errorf("listing children for delete %q: %w", id, err)
	}
	for _, child := range children {
		if err := h.deleteBeadSubtree(child.ID); err != nil {
			return err
		}
	}
	if err := h.Store.DeleteBead(id); err != nil {
		return fmt.Errorf("deleting bead %q: %w", id, err)
	}
	return nil
}

func (h *Handler) validPendingNextWisp(rootBeadID, nextKey, pendingID string) string {
	if pendingID == "" {
		return ""
	}
	info, err := h.Store.GetBead(pendingID)
	if err != nil || info.ParentID != rootBeadID || info.IdempotencyKey != nextKey || info.Status == "closed" {
		_ = h.Store.SetMetadata(rootBeadID, FieldPendingNextWisp, "")
		return ""
	}
	return pendingID
}

// CheckNestedConvergence validates that creating a new convergence loop
// from callingAgent targeting targetAgent would not cause a self-deadlock.
// Returns an error only if callingAgent == targetAgent AND the agent already
// has an active convergence loop (self-targeting deadlock). Multiple
// concurrent loops targeting different agents are allowed — use
// CheckConcurrencyLimits for per-agent caps.
func CheckNestedConvergence(store Store, callingAgent, targetAgent string) error {
	if callingAgent != targetAgent {
		return nil // cross-agent convergence is always safe from deadlock
	}
	count, err := store.CountActiveConvergenceLoops(targetAgent)
	if err != nil {
		return fmt.Errorf("checking nested convergence: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("cannot create convergence loop targeting %q: "+
			"agent is currently executing a convergence wisp. "+
			"Self-targeting convergence would deadlock", targetAgent)
	}
	return nil
}

// CheckConcurrencyLimits validates that creating a new convergence loop
// would not exceed the per-agent limit.
//
// NOTE: City-wide max_total enforcement is deferred. The config exposes
// max_total for forward compatibility, but this function only checks
// per-agent limits. Total enforcement requires a store method that counts
// all active loops across all agents, which will be added in a later wave.
func CheckConcurrencyLimits(store Store, targetAgent string, maxPerAgent int) error {
	agentCount, err := store.CountActiveConvergenceLoops(targetAgent)
	if err != nil {
		return fmt.Errorf("checking concurrency limits: %w", err)
	}
	if agentCount >= maxPerAgent {
		return fmt.Errorf("cannot create convergence loop targeting %q: "+
			"per-agent limit reached (%d/%d active loops)", targetAgent, agentCount, maxPerAgent)
	}
	return nil
}
