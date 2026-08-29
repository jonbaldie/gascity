package convergence

import (
	"context"
	"fmt"
)

// RetryResult holds the outcome of RetryHandler.
type RetryResult struct {
	NewBeadID   string
	FirstWispID string
	Iteration   int // always 1
}

// RetryHandler creates a new convergence loop from a terminated one.
// It copies configuration (formula, gate settings, template variables)
// from the source bead and pours the first wisp of the new loop.
//
// The source bead must be in terminated state with a terminal_reason
// other than "approved" (approved loops cannot be retried).
func (h *Handler) RetryHandler(_ context.Context, sourceBeadID, _ string, maxIterations int) (RetryResult, error) {
	cfg, err := h.loadRetryConfig(sourceBeadID, maxIterations)
	if err != nil {
		return RetryResult{}, err
	}

	newBeadID, err := h.Store.CreateConvergenceBead(cfg.title)
	if err != nil {
		return RetryResult{}, fmt.Errorf("creating convergence bead: %w", err)
	}

	if err := h.initializeRetryBead(newBeadID, cfg); err != nil {
		return RetryResult{}, h.closeRetryBead(newBeadID, err)
	}

	firstWispID, err := h.pourRetryWisp(newBeadID, cfg)
	if err != nil {
		return RetryResult{}, h.closeRetryBead(newBeadID, err)
	}

	if err := h.activateRetryBead(newBeadID, firstWispID); err != nil {
		return RetryResult{}, h.closeRetryBead(newBeadID, err)
	}

	h.emitRetryCreated(newBeadID, firstWispID, cfg)

	return RetryResult{
		NewBeadID:   newBeadID,
		FirstWispID: firstWispID,
		Iteration:   1,
	}, nil
}

type retryConfig struct {
	sourceBeadID      string
	formula           string
	target            string
	gateMode          string
	cityPath          string
	evaluatePrompt    string
	vars              map[string]string
	maxIterations     int
	title             string
	gateCondition     string
	gateTimeout       string
	gateTimeoutAction string
}

func (h *Handler) loadRetryConfig(sourceBeadID string, maxIterations int) (retryConfig, error) {
	meta, err := h.Store.GetMetadata(sourceBeadID)
	if err != nil {
		return retryConfig{}, fmt.Errorf("reading source bead %q metadata: %w", sourceBeadID, err)
	}
	if meta[FieldState] != StateTerminated {
		return retryConfig{}, fmt.Errorf(
			"cannot retry bead %q: state is %q, expected %q",
			sourceBeadID, meta[FieldState], StateTerminated,
		)
	}
	if meta[FieldTerminalReason] == TerminalApproved {
		return retryConfig{}, fmt.Errorf(
			"cannot retry bead %q: terminal_reason is %q (approved loops cannot be retried)",
			sourceBeadID, TerminalApproved,
		)
	}
	gateMeta := map[string]string{
		FieldGateMode:          meta[FieldGateMode],
		FieldGateCondition:     meta[FieldGateCondition],
		FieldGateTimeout:       meta[FieldGateTimeout],
		FieldGateTimeoutAction: meta[FieldGateTimeoutAction],
	}
	if _, err := ParseGateConfig(gateMeta); err != nil {
		return retryConfig{}, fmt.Errorf("source bead %q has invalid gate config: %w", sourceBeadID, err)
	}
	return retryConfig{
		sourceBeadID:      sourceBeadID,
		formula:           meta[FieldFormula],
		target:            meta[FieldTarget],
		gateMode:          meta[FieldGateMode],
		gateCondition:     meta[FieldGateCondition],
		gateTimeout:       meta[FieldGateTimeout],
		gateTimeoutAction: meta[FieldGateTimeoutAction],
		cityPath:          meta[FieldCityPath],
		evaluatePrompt:    meta[FieldEvaluatePrompt],
		vars:              ExtractVars(meta),
		maxIterations:     maxIterations,
		title:             "Retry of " + sourceBeadID,
	}, nil
}

func (h *Handler) initializeRetryBead(newBeadID string, cfg retryConfig) error {
	if err := h.Store.SetMetadata(newBeadID, FieldState, StateCreating); err != nil {
		return fmt.Errorf("setting creating state: %w", err)
	}
	if err := h.setRetryMetadata(newBeadID, cfg); err != nil {
		return err
	}
	for key, value := range cfg.vars {
		if err := h.Store.SetMetadata(newBeadID, VarPrefix+key, value); err != nil {
			return fmt.Errorf("copying var %q to new bead: %w", key, err)
		}
	}
	return nil
}

func (h *Handler) setRetryMetadata(newBeadID string, cfg retryConfig) error {
	writes := []struct{ key, value string }{
		{FieldFormula, cfg.formula},
		{FieldTarget, cfg.target},
		{FieldGateMode, cfg.gateMode},
		{FieldGateCondition, cfg.gateCondition},
		{FieldGateTimeout, cfg.gateTimeout},
		{FieldGateTimeoutAction, cfg.gateTimeoutAction},
		{FieldMaxIterations, EncodeInt(cfg.maxIterations)},
		{FieldCityPath, cfg.cityPath},
		{FieldEvaluatePrompt, cfg.evaluatePrompt},
		{FieldRetrySource, cfg.sourceBeadID},
		{FieldState, StateActive},
	}
	for _, write := range writes {
		if err := h.Store.SetMetadata(newBeadID, write.key, write.value); err != nil {
			return fmt.Errorf("setting %s on new bead: %w", write.key, err)
		}
	}
	return nil
}

func (h *Handler) pourRetryWisp(newBeadID string, cfg retryConfig) (string, error) {
	firstKey := IdempotencyKey(newBeadID, 1)
	firstWispID, err := h.Store.PourWisp(newBeadID, cfg.formula, firstKey, cfg.vars, cfg.evaluatePrompt)
	if err != nil {
		return "", fmt.Errorf("pouring first wisp for retry bead %q: %w", newBeadID, err)
	}
	return firstWispID, nil
}

func (h *Handler) activateRetryBead(newBeadID, firstWispID string) error {
	if err := h.Store.SetMetadata(newBeadID, FieldActiveWisp, firstWispID); err != nil {
		return fmt.Errorf("setting active wisp on new bead: %w", err)
	}
	if err := h.Store.SetMetadata(newBeadID, FieldIteration, EncodeInt(1)); err != nil {
		return fmt.Errorf("setting iteration on new bead: %w", err)
	}
	return nil
}

func (h *Handler) closeRetryBead(newBeadID string, cause error) error {
	_ = h.Store.SetMetadata(newBeadID, FieldState, StateTerminated)
	_ = h.Store.CloseBead(newBeadID)
	return cause
}

func (h *Handler) emitRetryCreated(newBeadID, firstWispID string, cfg retryConfig) {
	createdPayload := CreatedPayload{
		Formula:       cfg.formula,
		Target:        cfg.target,
		GateMode:      cfg.gateMode,
		MaxIterations: cfg.maxIterations,
		Title:         cfg.title,
		FirstWispID:   firstWispID,
		RetrySource:   &cfg.sourceBeadID,
	}
	emitEvent(h, EventCreated, EventIDCreated(newBeadID), newBeadID, createdPayload)
}
