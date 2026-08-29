package convergence

import (
	"context"
	"fmt"
)

// CreateParams holds the parameters for creating a new convergence loop.
type CreateParams struct {
	Formula           string
	Target            string
	MaxIterations     int
	GateMode          string
	GateCondition     string
	GateTimeout       string
	GateTimeoutAction string
	Title             string
	Vars              map[string]string
	CityPath          string
	EvaluatePrompt    string
}

// CreateResult holds the outcome of creating a convergence loop.
type CreateResult struct {
	BeadID      string
	FirstWispID string
}

// CreateHandler creates a new convergence loop: root bead, metadata, first
// wisp, and ConvergenceCreated event.
//
// Callers are responsible for concurrency/deadlock checks
// (CheckConcurrencyLimits, CheckNestedConvergence) BEFORE calling this.
func (h *Handler) CreateHandler(_ context.Context, params CreateParams) (CreateResult, error) {
	title, err := validateCreateParams(&params)
	if err != nil {
		return CreateResult{}, err
	}

	beadID, closeBead, err := h.createConvergenceRoot(title)
	if err != nil {
		return CreateResult{}, err
	}
	if err := h.configureConvergence(beadID, params); err != nil {
		return CreateResult{}, closeBead(err)
	}
	firstWispID, err := h.createFirstWisp(beadID, params)
	if err != nil {
		return CreateResult{}, closeBead(err)
	}
	if err := h.activateFirstWisp(beadID, firstWispID); err != nil {
		return CreateResult{}, closeBead(err)
	}

	h.emitCreatedEvent(beadID, firstWispID, title, params)
	return CreateResult{
		BeadID:      beadID,
		FirstWispID: firstWispID,
	}, nil
}

func validateCreateParams(params *CreateParams) (string, error) {
	if params.Formula == "" {
		return "", fmt.Errorf("formula is required")
	}
	if params.Target == "" {
		return "", fmt.Errorf("target is required")
	}
	if params.MaxIterations <= 0 {
		return "", fmt.Errorf("max_iterations must be positive")
	}
	if params.GateMode == "" {
		params.GateMode = GateModeManual
	}
	if _, err := ParseGateConfig(gateMetadata(*params)); err != nil {
		return "", err
	}
	if params.Title == "" {
		return "Convergence: " + params.Formula, nil
	}
	return params.Title, nil
}

func gateMetadata(params CreateParams) map[string]string {
	return map[string]string{
		FieldGateMode:          params.GateMode,
		FieldGateCondition:     params.GateCondition,
		FieldGateTimeout:       params.GateTimeout,
		FieldGateTimeoutAction: params.GateTimeoutAction,
	}
}

func (h *Handler) createConvergenceRoot(title string) (string, func(error) error, error) {
	beadID, err := h.Store.CreateConvergenceBead(title)
	if err != nil {
		return "", nil, fmt.Errorf("creating convergence bead: %w", err)
	}
	closeBead := func(cause error) error {
		_ = h.Store.SetMetadata(beadID, FieldState, StateTerminated)
		_ = h.Store.CloseBead(beadID)
		return cause
	}
	if err := h.Store.SetMetadata(beadID, FieldState, StateCreating); err != nil {
		return "", nil, closeBead(fmt.Errorf("setting creating state: %w", err))
	}
	return beadID, closeBead, nil
}

func (h *Handler) configureConvergence(beadID string, params CreateParams) error {
	for _, write := range convergenceMetadata(params) {
		if err := h.Store.SetMetadata(beadID, write.key, write.value); err != nil {
			return fmt.Errorf("setting %s on convergence bead: %w", write.key, err)
		}
	}
	for key, value := range params.Vars {
		if err := h.Store.SetMetadata(beadID, VarPrefix+key, value); err != nil {
			return fmt.Errorf("setting var %q on convergence bead: %w", key, err)
		}
	}
	return nil
}

func convergenceMetadata(params CreateParams) []struct{ key, value string } {
	return []struct{ key, value string }{
		{FieldFormula, params.Formula},
		{FieldTarget, params.Target},
		{FieldMaxIterations, EncodeInt(params.MaxIterations)},
		{FieldGateMode, params.GateMode},
		{FieldGateCondition, params.GateCondition},
		{FieldGateTimeout, params.GateTimeout},
		{FieldGateTimeoutAction, params.GateTimeoutAction},
		{FieldCityPath, params.CityPath},
		{FieldEvaluatePrompt, params.EvaluatePrompt},
		{FieldState, StateActive},
	}
}

func (h *Handler) createFirstWisp(beadID string, params CreateParams) (string, error) {
	wispID, err := h.Store.PourWisp(beadID, params.Formula, IdempotencyKey(beadID, 1), params.Vars, params.EvaluatePrompt)
	if err != nil {
		return "", fmt.Errorf("pouring first wisp: %w", err)
	}
	return wispID, nil
}

func (h *Handler) activateFirstWisp(beadID, wispID string) error {
	if err := h.Store.SetMetadata(beadID, FieldActiveWisp, wispID); err != nil {
		return fmt.Errorf("setting active wisp: %w", err)
	}
	if err := h.Store.SetMetadata(beadID, FieldIteration, EncodeInt(1)); err != nil {
		return fmt.Errorf("setting iteration: %w", err)
	}
	return nil
}

func (h *Handler) emitCreatedEvent(beadID, firstWispID, title string, params CreateParams) {
	emitEvent(h, EventCreated, EventIDCreated(beadID), beadID, CreatedPayload{
		Formula: params.Formula, Target: params.Target, GateMode: params.GateMode, MaxIterations: params.MaxIterations,
		Title: title, FirstWispID: firstWispID,
	})
}
