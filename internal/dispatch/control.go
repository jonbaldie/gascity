package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/session"
)

// processRetryControl handles a retry control bead when it becomes ready
// (its blocking dep on the latest attempt has resolved).
func processRetryControl(store beads.Store, bead beads.Bead, opts ProcessOptions) (ControlResult, error) {
	maxAttempts, onExhausted, err := retryControlConfig(bead)
	if err != nil {
		return ControlResult{}, err
	}
	attempt, err := findLatestAttempt(store, bead)
	if err != nil {
		return ControlResult{}, fmt.Errorf("%s: finding latest attempt: %w", bead.ID, err)
	}
	if attempt.ID == "" {
		return ControlResult{}, fmt.Errorf("%s: no attempt found", bead.ID)
	}
	if attempt.Status != "closed" {
		return ControlResult{}, ErrControlPending
	}

	attemptNum, _ := strconv.Atoi(attempt.Metadata["gc.attempt"])
	result := classifyRetryAttempt(attempt)
	attemptLog, err := appendAttemptLogValue(bead.Metadata["gc.attempt_log"], attemptNum, result.Outcome, result.Reason)
	if err != nil {
		return ControlResult{}, fmt.Errorf("%s: recording attempt log: %w", bead.ID, err)
	}
	return handleRetryControlOutcome(store, bead, attempt, attemptNum, maxAttempts, onExhausted, attemptLog, result, opts)
}

func retryControlConfig(bead beads.Bead) (int, string, error) {
	maxAttempts, err := strconv.Atoi(bead.Metadata["gc.max_attempts"])
	if err != nil || maxAttempts < 1 {
		return 0, "", fmt.Errorf("%s: invalid gc.max_attempts %q", bead.ID, bead.Metadata["gc.max_attempts"])
	}
	onExhausted := bead.Metadata["gc.on_exhausted"]
	if onExhausted == "" {
		onExhausted = "hard_fail"
	}
	return maxAttempts, onExhausted, nil
}

func handleRetryControlOutcome(store beads.Store, bead, attempt beads.Bead, attemptNum, maxAttempts int, onExhausted, attemptLog string, result retryEvalResult, opts ProcessOptions) (ControlResult, error) {
	switch result.Outcome {
	case "pass":
		return completeRetryControlPass(store, bead, attempt, attemptLog)
	case "hard":
		return completeRetryControlHardFailure(store, bead, attemptNum, attemptLog, result.Reason)
	case "transient":
		return continueRetryControl(store, bead, attemptNum, maxAttempts, onExhausted, attemptLog, result.Reason, opts)
	default:
		return ControlResult{}, fmt.Errorf("%s: unsupported outcome %q", bead.ID, result.Outcome)
	}
}

func completeRetryControlPass(store beads.Store, bead, attempt beads.Bead, attemptLog string) (ControlResult, error) {
	closeMetadata := map[string]string{
		"gc.attempt_log": attemptLog,
		"gc.outcome":     "pass",
	}
	if outputJSON := attempt.Metadata["gc.output_json"]; outputJSON != "" {
		closeMetadata["gc.output_json"] = outputJSON
	}
	copyNonGCMetadata(closeMetadata, attempt.Metadata)
	if err := updateMetadataAndClose(store, bead.ID, closeMetadata); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing passed: %w", bead.ID, err)
	}
	return reconcileRetryControlResult(store, bead.ID, "pass")
}

func completeRetryControlHardFailure(store beads.Store, bead beads.Bead, attemptNum int, attemptLog, reason string) (ControlResult, error) {
	if err := updateMetadataAndClose(store, bead.ID, map[string]string{
		"gc.attempt_log":       attemptLog,
		"gc.outcome":           "fail",
		"gc.failed_attempt":    strconv.Itoa(attemptNum),
		"gc.failure_class":     "hard",
		"gc.failure_reason":    reason,
		"gc.final_disposition": "hard_fail",
	}); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing hard-failed: %w", bead.ID, err)
	}
	return reconcileRetryControlResult(store, bead.ID, "hard-fail")
}

func continueRetryControl(store beads.Store, bead beads.Bead, attemptNum, maxAttempts int, onExhausted, attemptLog, reason string, opts ProcessOptions) (ControlResult, error) {
	if attemptNum >= maxAttempts {
		result, err := handleRetryExhaustion(store, bead.ID, attemptNum, reason, onExhausted, attemptLog)
		if err != nil {
			return ControlResult{}, err
		}
		scopeResult, err := reconcileClosedScopeMember(store, bead.ID)
		if err != nil {
			return ControlResult{}, fmt.Errorf("%s: reconciling enclosing scope: %w", bead.ID, err)
		}
		result.Skipped += scopeResult.Skipped
		return result, nil
	}
	if err := store.SetMetadata(bead.ID, "gc.attempt_log", attemptLog); err != nil {
		return ControlResult{}, fmt.Errorf("%s: recording attempt log: %w", bead.ID, err)
	}
	nextAttempt := attemptNum + 1
	if err := spawnNextAttempt(context.Background(), store, bead, nextAttempt, opts); err != nil {
		return retryControllerError(store, bead.ID, nextAttempt, err)
	}
	return ControlResult{Processed: true, Action: "retry", Created: 1}, nil
}

func reconcileRetryControlResult(store beads.Store, beadID, action string) (ControlResult, error) {
	scopeResult, err := reconcileClosedScopeMember(store, beadID)
	if err != nil {
		return ControlResult{}, fmt.Errorf("%s: reconciling enclosing scope: %w", beadID, err)
	}
	return ControlResult{Processed: true, Action: action, Skipped: scopeResult.Skipped}, nil
}

func retryControllerError(store beads.Store, beadID string, attemptNum int, cause error) (ControlResult, error) {
	_ = store.SetMetadataBatch(beadID, map[string]string{
		"gc.controller_error":  cause.Error(),
		"gc.final_disposition": "controller_error",
	})
	_ = setOutcomeAndClose(store, beadID, "fail")
	_, _ = reconcileClosedScopeMember(store, beadID)
	return ControlResult{}, fmt.Errorf("%s: spawning attempt %d: %w", beadID, attemptNum, cause)
}

// processRalphControl handles a ralph control bead when it becomes ready.
func processRalphControl(store beads.Store, bead beads.Bead, opts ProcessOptions) (ControlResult, error) {
	maxAttempts, err := ralphControlMaxAttempts(bead)
	if err != nil {
		return ControlResult{}, err
	}
	check, err := prepareRalphControlCheck(store, bead, opts)
	if err != nil {
		return ControlResult{}, err
	}
	return handleRalphControlOutcome(store, check.bead, check.iteration, check.iterationNum, maxAttempts, check.attemptLog, check.result, opts)
}

type ralphControlCheck struct {
	bead         beads.Bead
	iteration    beads.Bead
	iterationNum int
	attemptLog   string
	result       convergence.GateResult
}

func prepareRalphControlCheck(store beads.Store, bead beads.Bead, opts ProcessOptions) (ralphControlCheck, error) {
	iteration, err := findLatestAttempt(store, bead)
	if err != nil {
		return ralphControlCheck{}, fmt.Errorf("%s: finding latest iteration: %w", bead.ID, err)
	}
	if iteration.ID == "" {
		return ralphControlCheck{}, fmt.Errorf("%s: no iteration found", bead.ID)
	}
	if iteration.Status != "closed" {
		return ralphControlCheck{}, ErrControlPending
	}
	iterationNum, _ := strconv.Atoi(iteration.Metadata["gc.attempt"])
	if err := propagateRetrySubjectMetadata(store, bead.ID, iteration); err != nil {
		return ralphControlCheck{}, fmt.Errorf("%s: propagating iteration metadata: %w", bead.ID, err)
	}
	bead, err = store.Get(bead.ID)
	if err != nil {
		return ralphControlCheck{}, fmt.Errorf("%s: reloading after propagation: %w", bead.ID, err)
	}
	result, err := runRalphCheck(store, bead, iteration, iterationNum, opts)
	if err != nil {
		return ralphControlCheck{}, fmt.Errorf("%s: running check: %w", bead.ID, err)
	}
	attemptLog, err := appendAttemptLogValue(bead.Metadata["gc.attempt_log"], iterationNum, result.Outcome, result.Stderr)
	if err != nil {
		return ralphControlCheck{}, fmt.Errorf("%s: recording attempt log: %w", bead.ID, err)
	}
	return ralphControlCheck{bead: bead, iteration: iteration, iterationNum: iterationNum, attemptLog: attemptLog, result: result}, nil
}

func ralphControlMaxAttempts(bead beads.Bead) (int, error) {
	maxAttempts, err := strconv.Atoi(bead.Metadata["gc.max_attempts"])
	if err != nil || maxAttempts < 1 {
		return 0, fmt.Errorf("%s: invalid gc.max_attempts %q", bead.ID, bead.Metadata["gc.max_attempts"])
	}
	return maxAttempts, nil
}

func handleRalphControlOutcome(store beads.Store, bead, iteration beads.Bead, iterationNum, maxAttempts int, attemptLog string, checkResult convergence.GateResult, opts ProcessOptions) (ControlResult, error) {
	if checkResult.Outcome == convergence.GatePass {
		return completeRalphControlPass(store, bead, iteration, attemptLog)
	}
	if iterationNum >= maxAttempts {
		return completeRalphControlFailure(store, bead, iterationNum, attemptLog)
	}
	return retryRalphControl(store, bead, iterationNum, attemptLog, opts)
}

func completeRalphControlPass(store beads.Store, bead, iteration beads.Bead, attemptLog string) (ControlResult, error) {
	closeMetadata := map[string]string{
		"gc.attempt_log": attemptLog,
		"gc.outcome":     "pass",
	}
	if outputJSON := iteration.Metadata["gc.output_json"]; outputJSON != "" {
		closeMetadata["gc.output_json"] = outputJSON
	}
	if err := updateMetadataAndClose(store, bead.ID, closeMetadata); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing passed: %w", bead.ID, err)
	}
	return reconcileRetryControlResult(store, bead.ID, "pass")
}

func completeRalphControlFailure(store beads.Store, bead beads.Bead, iterationNum int, attemptLog string) (ControlResult, error) {
	if err := updateMetadataAndClose(store, bead.ID, map[string]string{
		"gc.attempt_log":    attemptLog,
		"gc.outcome":        "fail",
		"gc.failed_attempt": strconv.Itoa(iterationNum),
	}); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing exhausted: %w", bead.ID, err)
	}
	return reconcileRetryControlResult(store, bead.ID, "fail")
}

func retryRalphControl(store beads.Store, bead beads.Bead, iterationNum int, attemptLog string, opts ProcessOptions) (ControlResult, error) {
	if err := store.SetMetadata(bead.ID, "gc.attempt_log", attemptLog); err != nil {
		return ControlResult{}, fmt.Errorf("%s: recording attempt log: %w", bead.ID, err)
	}
	nextIteration := iterationNum + 1
	if err := spawnNextAttempt(context.Background(), store, bead, nextIteration, opts); err != nil {
		return ralphControllerError(store, bead.ID, nextIteration, err)
	}
	return ControlResult{Processed: true, Action: "retry", Created: 1}, nil
}

func ralphControllerError(store beads.Store, beadID string, iterationNum int, cause error) (ControlResult, error) {
	_ = store.SetMetadataBatch(beadID, map[string]string{
		"gc.controller_error":  cause.Error(),
		"gc.final_disposition": "controller_error",
	})
	_ = setOutcomeAndClose(store, beadID, "fail")
	_, _ = reconcileClosedScopeMember(store, beadID)
	return ControlResult{}, fmt.Errorf("%s: spawning iteration %d: %w", beadID, iterationNum, cause)
}

func handleRetryExhaustion(store beads.Store, beadID string, attemptNum int, reason, onExhausted, attemptLog string) (ControlResult, error) {
	if onExhausted == "soft_fail" {
		if err := updateMetadataAndClose(store, beadID, map[string]string{
			"gc.attempt_log":       attemptLog,
			"gc.outcome":           "pass",
			"gc.failed_attempt":    strconv.Itoa(attemptNum),
			"gc.failure_class":     "transient",
			"gc.failure_reason":    reason,
			"gc.final_disposition": "soft_fail",
		}); err != nil {
			return ControlResult{}, fmt.Errorf("%s: closing soft-failed: %w", beadID, err)
		}
		return ControlResult{Processed: true, Action: "soft-fail"}, nil
	}

	if err := updateMetadataAndClose(store, beadID, map[string]string{
		"gc.attempt_log":       attemptLog,
		"gc.outcome":           "fail",
		"gc.failed_attempt":    strconv.Itoa(attemptNum),
		"gc.failure_class":     "transient",
		"gc.failure_reason":    reason,
		"gc.final_disposition": "hard_fail",
	}); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing exhausted: %w", beadID, err)
	}
	return ControlResult{Processed: true, Action: "fail"}, nil
}

// spawnNextAttempt deserializes the frozen step spec, builds an attempt recipe,
// and calls molecule.Attach to graft it onto the control bead.
func spawnNextAttempt(ctx context.Context, store beads.Store, control beads.Bead, attemptNum int, opts ProcessOptions) error {
	step, err := loadAttemptStep(store, control)
	if err != nil {
		return err
	}
	recipe := buildAttemptRecipe(&step, control, attemptNum)
	applyAttemptRecipeRoutes(recipe, control, opts, store)

	result, err := molecule.Attach(ctx, store, recipe, control.ID, molecule.AttachOptions{
		IdempotencyKey: fmt.Sprintf("%s:attempt:%d", control.ID, attemptNum),
		ExpectedEpoch:  attemptControlEpoch(control),
	})
	if err != nil {
		return err
	}
	if err := closeAttachedSpecBeads(store, recipe, result.IDMapping); err != nil {
		return err
	}
	return nil
}

func loadAttemptStep(store beads.Store, control beads.Bead) (formula.Step, error) {
	specJSON := control.Metadata["gc.source_step_spec"]
	if specJSON == "" {
		spec, err := findSpecBead(store, control)
		if err != nil {
			return formula.Step{}, fmt.Errorf("control bead %s: finding spec bead: %w", control.ID, err)
		}
		specJSON = spec.Description
	}
	var step formula.Step
	if err := json.Unmarshal([]byte(specJSON), &step); err != nil {
		return formula.Step{}, fmt.Errorf("deserializing step spec: %w", err)
	}
	return step, nil
}

func applyAttemptRecipeRoutes(recipe *formula.Recipe, control beads.Bead, opts ProcessOptions, store beads.Store) {
	executionRoute := strings.TrimSpace(control.Metadata["gc.execution_routed_to"])
	routeCfg := loadAttemptRouteConfig(opts.CityPath)
	for i := range recipe.Steps {
		applyAttemptRecipeStepRoute(&recipe.Steps[i], executionRoute, routeCfg, store)
	}
}

func applyAttemptRecipeStepRoute(step *formula.RecipeStep, executionRoute string, routeCfg *config.City, store beads.Store) {
	if step.Metadata["gc.kind"] == "spec" {
		return
	}
	target := attemptRecipeStepTarget(*step, executionRoute, routeCfg)
	if isAttemptControlKind(step.Metadata["gc.kind"]) {
		applyAttemptControlStepRoute(step, target, routeCfg, store)
		return
	}
	if target != "" {
		applyAttemptStepRoute(step, target, routeCfg, store)
	}
}

func attemptRecipeStepTarget(step formula.RecipeStep, executionRoute string, routeCfg *config.City) string {
	for _, key := range []string{"gc.run_target", "gc.routed_to"} {
		if target := strings.TrimSpace(step.Metadata[key]); target != "" {
			return qualifyAttemptTargetWithSourceRoute(target, executionRoute, routeCfg)
		}
	}
	if target := strings.TrimSpace(step.Assignee); target != "" {
		return qualifyAttemptTargetWithSourceRoute(target, executionRoute, routeCfg)
	}
	return executionRoute
}

func attemptControlEpoch(control beads.Bead) int {
	if raw := control.Metadata["gc.control_epoch"]; raw != "" {
		epoch, _ := strconv.Atoi(raw)
		return epoch
	}
	return 0
}

func qualifyAttemptTargetWithSourceRoute(target, sourceRoute string, cfg *config.City) string {
	target = strings.TrimSpace(target)
	if target == "" || strings.Contains(target, "/") || cfg == nil {
		return target
	}
	sourceRoute = strings.TrimSpace(sourceRoute)
	slash := strings.IndexByte(sourceRoute, '/')
	if slash <= 0 {
		return target
	}
	candidate := sourceRoute[:slash] + "/" + target
	if config.FindAgent(cfg, candidate) != nil || config.FindNamedSession(cfg, candidate) != nil {
		return candidate
	}
	return target
}

// buildAttemptRecipe constructs a minimal formula.Recipe for one attempt
// from the frozen step spec.
func buildAttemptRecipe(step *formula.Step, control beads.Bead, attemptNum int) *formula.Recipe {
	stepID := attemptStepID(control)
	stepRef := attemptStepRef(control, stepID)
	attemptPrefix := attemptStepPrefix(step, stepRef, attemptNum)
	rootStep := buildAttemptRootStep(step, stepID, attemptPrefix, attemptNum)
	recipe := &formula.Recipe{
		Name:  attemptPrefix,
		Steps: []formula.RecipeStep{rootStep},
	}
	appendAttemptChildren(recipe, step, stepID, attemptPrefix, attemptNum)
	applyAttemptRecipeScopeChecks(recipe)
	return recipe
}

func attemptStepID(control beads.Bead) string {
	if stepID := strings.TrimSpace(control.Metadata["gc.step_id"]); stepID != "" {
		return stepID
	}
	return control.ID
}

func attemptStepRef(control beads.Bead, stepID string) string {
	if stepRef := strings.TrimSpace(control.Metadata["gc.step_ref"]); stepRef != "" {
		return stepRef
	}
	return stepID
}

func attemptStepPrefix(step *formula.Step, stepRef string, attemptNum int) string {
	if step.Ralph != nil {
		return fmt.Sprintf("%s.iteration.%d", stepRef, attemptNum)
	}
	return fmt.Sprintf("%s.attempt.%d", stepRef, attemptNum)
}

func buildAttemptRootStep(step *formula.Step, stepID, attemptPrefix string, attemptNum int) formula.RecipeStep {
	rootKind := "task"
	if step.Ralph != nil && len(step.Children) > 0 {
		rootKind = "scope"
	}
	rootMeta := map[string]string{
		"gc.kind":     rootKind,
		"gc.attempt":  strconv.Itoa(attemptNum),
		"gc.step_id":  stepID,
		"gc.step_ref": attemptPrefix,
	}
	if rootKind == "scope" {
		rootMeta["gc.scope_role"] = "body"
		rootMeta["gc.scope_name"] = stepID
		rootMeta["gc.ralph_step_id"] = stepID
	}
	rootType := step.Type
	if rootType == "" {
		rootType = "task"
	}
	return formula.RecipeStep{
		ID:       attemptPrefix,
		Title:    step.Title,
		Type:     rootType,
		IsRoot:   true,
		Labels:   append([]string{}, step.Labels...),
		Assignee: step.Assignee,
		Metadata: rootMeta,
	}
}

func appendAttemptChildren(recipe *formula.Recipe, step *formula.Step, stepID, attemptPrefix string, attemptNum int) {
	if len(step.Children) == 0 {
		return
	}
	appendAttemptScopeDependencies(recipe, step.Children, attemptPrefix)
	for _, child := range step.Children {
		childID := attemptPrefix + "." + child.ID
		recipe.Steps = append(recipe.Steps, buildAttemptChildStep(child, stepID, attemptPrefix, childID, attemptNum))
		appendAttemptChildSpecs(recipe, childID, child)
		appendAttemptChildDependencies(recipe, childID, attemptPrefix, child.Needs)
	}
}

func appendAttemptScopeDependencies(recipe *formula.Recipe, children []*formula.Step, attemptPrefix string) {
	for _, child := range children {
		recipe.Deps = append(recipe.Deps, formula.RecipeDep{
			StepID:      attemptPrefix,
			DependsOnID: attemptPrefix + "." + child.ID,
			Type:        "blocks",
		})
	}
}

func buildAttemptChildStep(child *formula.Step, stepID, attemptPrefix, childID string, attemptNum int) formula.RecipeStep {
	childMeta := attemptChildMetadata(child, stepID, attemptPrefix, childID, attemptNum)
	childType := child.Type
	if childType == "" {
		childType = "task"
	}
	return formula.RecipeStep{
		ID:          childID,
		Title:       child.Title,
		Description: child.Description,
		Type:        childType,
		Labels:      append([]string{}, child.Labels...),
		Assignee:    child.Assignee,
		Metadata:    childMeta,
	}
}

func attemptChildMetadata(child *formula.Step, stepID, attemptPrefix, childID string, attemptNum int) map[string]string {
	meta := map[string]string{
		"gc.attempt":       strconv.Itoa(attemptNum),
		"gc.step_ref":      childID,
		"gc.step_id":       child.ID,
		"gc.scope_ref":     attemptPrefix,
		"gc.ralph_step_id": stepID,
		"gc.scope_role":    "member",
		"gc.on_fail":       "abort_scope",
	}
	for key, value := range child.Metadata {
		if _, exists := meta[key]; !exists {
			meta[key] = value
		}
	}
	applyAttemptRetryMetadata(meta, child)
	applyAttemptRalphMetadata(meta, child)
	return meta
}

func applyAttemptRetryMetadata(meta map[string]string, child *formula.Step) {
	if child.Retry == nil {
		return
	}
	meta["gc.kind"] = "retry"
	meta["gc.max_attempts"] = strconv.Itoa(child.Retry.MaxAttempts)
	meta["gc.control_epoch"] = "1"
	if child.Retry.OnExhausted != "" {
		meta["gc.on_exhausted"] = child.Retry.OnExhausted
	} else {
		meta["gc.on_exhausted"] = "hard_fail"
	}
}

func applyAttemptRalphMetadata(meta map[string]string, child *formula.Step) {
	if child.Ralph == nil {
		return
	}
	meta["gc.kind"] = "ralph"
	meta["gc.max_attempts"] = strconv.Itoa(child.Ralph.MaxAttempts)
	meta["gc.control_epoch"] = "1"
	if child.Ralph.Check == nil {
		return
	}
	meta["gc.check_mode"] = child.Ralph.Check.Mode
	meta["gc.check_path"] = child.Ralph.Check.Path
	meta["gc.check_timeout"] = child.Ralph.Check.Timeout
	if child.Timeout != "" {
		meta["gc.step_timeout"] = child.Timeout
	}
}

func appendAttemptChildSpecs(recipe *formula.Recipe, childID string, child *formula.Step) {
	if child.Retry != nil {
		if spec := newSpecRecipeStep(childID, child); spec != nil {
			recipe.Steps = append(recipe.Steps, *spec)
		}
	}
	if child.Ralph != nil {
		if spec := newSpecRecipeStep(childID, child); spec != nil {
			recipe.Steps = append(recipe.Steps, *spec)
		}
	}
}

func appendAttemptChildDependencies(recipe *formula.Recipe, childID, attemptPrefix string, needs []string) {
	for _, need := range needs {
		recipe.Deps = append(recipe.Deps, formula.RecipeDep{
			StepID:      childID,
			DependsOnID: attemptPrefix + "." + need,
			Type:        "blocks",
		})
	}
}

func applyAttemptRecipeScopeChecks(recipe *formula.Recipe) {
	if recipe == nil || len(recipe.Steps) == 0 {
		return
	}
	replacements, controls, controlDeps := collectAttemptScopeChecks(recipe.Steps)
	if len(controls) == 0 {
		return
	}
	rewriteAttemptScopeDependencies(recipe.Deps, replacements)
	recipe.Steps = append(recipe.Steps, controls...)
	recipe.Deps = append(recipe.Deps, controlDeps...)
}

func collectAttemptScopeChecks(steps []formula.RecipeStep) (map[string]string, []formula.RecipeStep, []formula.RecipeDep) {
	existingStepIDs := make(map[string]struct{}, len(steps))
	for _, step := range steps {
		existingStepIDs[step.ID] = struct{}{}
	}
	replacements := make(map[string]string)
	controls := make([]formula.RecipeStep, 0)
	controlDeps := make([]formula.RecipeDep, 0)
	for _, step := range steps {
		control, dep, ok := buildAttemptScopeCheck(step, existingStepIDs)
		if !ok {
			continue
		}
		replacements[step.ID] = control.ID
		controls = append(controls, control)
		controlDeps = append(controlDeps, dep)
	}
	return replacements, controls, controlDeps
}

func buildAttemptScopeCheck(step formula.RecipeStep, existingStepIDs map[string]struct{}) (formula.RecipeStep, formula.RecipeDep, bool) {
	if !attemptRecipeStepNeedsScopeCheck(step) {
		return formula.RecipeStep{}, formula.RecipeDep{}, false
	}
	controlID := step.ID + "-scope-check"
	if _, exists := existingStepIDs[controlID]; exists {
		return formula.RecipeStep{}, formula.RecipeDep{}, false
	}
	meta := map[string]string{
		"gc.kind":        "scope-check",
		"gc.scope_ref":   step.Metadata["gc.scope_ref"],
		"gc.scope_role":  "control",
		"gc.control_for": step.ID,
	}
	for _, key := range []string{"gc.step_id", "gc.ralph_step_id", "gc.attempt", "gc.on_fail"} {
		if value := step.Metadata[key]; value != "" {
			meta[key] = value
		}
	}
	control := formula.RecipeStep{
		ID:       controlID,
		Title:    "Finalize scope for " + step.Title,
		Type:     "task",
		Metadata: meta,
	}
	dep := formula.RecipeDep{StepID: controlID, DependsOnID: step.ID, Type: "blocks"}
	return control, dep, true
}

func rewriteAttemptScopeDependencies(deps []formula.RecipeDep, replacements map[string]string) {
	for i := range deps {
		if replacement, ok := replacements[deps[i].DependsOnID]; ok {
			deps[i].DependsOnID = replacement
		}
	}
}

func attemptRecipeStepNeedsScopeCheck(step formula.RecipeStep) bool {
	if step.Metadata["gc.scope_ref"] == "" {
		return false
	}
	if step.Metadata["gc.scope_role"] == "teardown" {
		return false
	}
	switch step.Metadata["gc.kind"] {
	case "scope", "scope-check", "workflow-finalize", "fanout", "check", "spec":
		return false
	default:
		return true
	}
}

func loadAttemptRouteConfig(cityPath string) *config.City {
	if strings.TrimSpace(cityPath) == "" {
		return nil
	}
	cfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return nil
	}
	return cfg
}

func applyAttemptStepRoute(step *formula.RecipeStep, target string, cfg *config.City, store beads.Store) {
	if step.Metadata == nil {
		step.Metadata = make(map[string]string)
	}
	if binding, ok := resolveAttemptRouteBinding(target, cfg, store); ok {
		if binding.directSessionID != "" {
			delete(step.Metadata, "gc.routed_to")
			delete(step.Metadata, "gc.execution_routed_to")
			step.Labels = removeAttemptPoolLabels(step.Labels)
			step.Assignee = binding.directSessionID
			return
		}
		if binding.qualifiedName != "" {
			step.Metadata["gc.routed_to"] = binding.qualifiedName
			step.Metadata["gc.execution_routed_to"] = binding.qualifiedName
		} else {
			delete(step.Metadata, "gc.routed_to")
			delete(step.Metadata, "gc.execution_routed_to")
		}
		step.Labels = removeAttemptPoolLabels(step.Labels)
		if binding.metadataOnly {
			step.Assignee = ""
			return
		}
		step.Assignee = binding.sessionName
		return
	}

	// Target not found in config — route via metadata only and clear assignee
	// to avoid stale routing. Work discovery relies on gc.routed_to (tier 3).
	step.Metadata["gc.routed_to"] = target
	step.Metadata["gc.execution_routed_to"] = target
	step.Labels = removeAttemptPoolLabels(step.Labels)
	step.Assignee = ""
}

func applyAttemptControlStepRoute(step *formula.RecipeStep, executionTarget string, cfg *config.City, store beads.Store) {
	if step.Metadata == nil {
		step.Metadata = make(map[string]string)
	}
	resolvedExecutionTarget := strings.TrimSpace(executionTarget)
	if binding, ok := resolveAttemptRouteBinding(executionTarget, cfg, store); ok {
		switch {
		case binding.qualifiedName != "":
			resolvedExecutionTarget = binding.qualifiedName
			step.Metadata["gc.execution_routed_to"] = binding.qualifiedName
		case executionTarget != "":
			// Direct session delivery still executes via the named/session target,
			// but control beads themselves must remain on control-dispatcher.
			step.Metadata["gc.execution_routed_to"] = executionTarget
		default:
			delete(step.Metadata, "gc.execution_routed_to")
		}
	} else if executionTarget != "" {
		step.Metadata["gc.execution_routed_to"] = executionTarget
	} else {
		delete(step.Metadata, "gc.execution_routed_to")
	}
	step.Labels = removeAttemptPoolLabels(step.Labels)

	controlTarget := controlDispatcherTargetForExecutionTarget(resolvedExecutionTarget)
	if assignee, ok := resolveAttemptControlAssignee(controlTarget, cfg, store); ok {
		delete(step.Metadata, "gc.routed_to")
		step.Assignee = assignee
		return
	}

	step.Metadata["gc.routed_to"] = controlTarget
	step.Assignee = ""
}

func controlDispatcherTargetForExecutionTarget(executionTarget string) string {
	executionTarget = strings.TrimSpace(executionTarget)
	if slash := strings.IndexByte(executionTarget, '/'); slash > 0 {
		return executionTarget[:slash] + "/" + config.ControlDispatcherAgentName
	}
	return config.ControlDispatcherAgentName
}

func resolveAttemptControlAssignee(target string, cfg *config.City, store beads.Store) (string, bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}
	if binding, ok := resolveAttemptRouteBinding(target, cfg, store); ok {
		if assignee := attemptBindingAssignee(binding); assignee != "" {
			return assignee, true
		}
	}
	return resolveConfiguredAttemptControlAssignee(target, cfg)
}

func attemptBindingAssignee(binding attemptRouteBinding) string {
	if binding.directSessionID != "" {
		return binding.directSessionID
	}
	return binding.sessionName
}

func resolveConfiguredAttemptControlAssignee(target string, cfg *config.City) (string, bool) {
	if cfg != nil {
		if named := config.FindNamedSession(cfg, target); named != nil {
			if assignee := configuredNamedSessionAssignee(cfg, named.QualifiedName()); assignee != "" {
				return assignee, true
			}
		}
		if assignee := configuredAgentAssignee(cfg, target); assignee != "" {
			return assignee, true
		}
	}
	return "", false
}

func configuredNamedSessionAssignee(cfg *config.City, qualifiedName string) string {
	spec, ok := session.FindNamedSessionSpec(cfg, cfg.EffectiveCityName(), qualifiedName)
	if !ok {
		return ""
	}
	return spec.SessionName
}

func configuredAgentAssignee(cfg *config.City, target string) string {
	agentCfg := config.FindAgent(cfg, target)
	if agentCfg == nil {
		return ""
	}
	return config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, agentCfg.QualifiedName())
}

func isAttemptControlKind(kind string) bool {
	switch kind {
	case "check", "fanout", "retry-eval", "scope-check", "workflow-finalize", "retry", "ralph":
		return true
	default:
		return false
	}
}

type attemptRouteBinding struct {
	qualifiedName   string
	metadataOnly    bool
	sessionName     string
	directSessionID string
}

func resolveAttemptRouteBinding(target string, cfg *config.City, store beads.Store) (attemptRouteBinding, bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return attemptRouteBinding{}, false
	}
	if binding, ok := resolveConfiguredNamedSessionBinding(target, cfg, store); ok {
		return binding, true
	}
	if binding, ok := resolveConfiguredAgentBinding(target, cfg); ok {
		return binding, true
	}
	if binding, ok := resolveStoredAttemptRouteBinding(target, store); ok {
		return binding, true
	}
	return attemptRouteBinding{}, false
}

func resolveConfiguredNamedSessionBinding(target string, cfg *config.City, store beads.Store) (attemptRouteBinding, bool) {
	if cfg == nil {
		return attemptRouteBinding{}, false
	}
	named := config.FindNamedSession(cfg, target)
	if named == nil {
		return attemptRouteBinding{}, false
	}
	qualifiedName := named.QualifiedName()
	spec, ok := session.FindNamedSessionSpec(cfg, cfg.EffectiveCityName(), qualifiedName)
	if !ok {
		return attemptRouteBinding{qualifiedName: qualifiedName, metadataOnly: true}, true
	}
	if binding, ok := resolveCanonicalNamedSessionBinding(store, spec); ok {
		return binding, true
	}
	if spec.SessionName != "" {
		return attemptRouteBinding{sessionName: spec.SessionName}, true
	}
	return attemptRouteBinding{qualifiedName: qualifiedName, metadataOnly: true}, true
}

func resolveCanonicalNamedSessionBinding(store beads.Store, spec session.NamedSessionSpec) (attemptRouteBinding, bool) {
	if store == nil {
		return attemptRouteBinding{}, false
	}
	candidates, err := session.NamedSessionResolutionCandidates(store, spec)
	if err != nil {
		return attemptRouteBinding{}, false
	}
	bead, found := session.FindCanonicalNamedSessionBead(candidates, spec)
	if !found {
		return attemptRouteBinding{}, false
	}
	return attemptRouteBinding{directSessionID: bead.ID}, true
}

func resolveConfiguredAgentBinding(target string, cfg *config.City) (attemptRouteBinding, bool) {
	if cfg == nil {
		return attemptRouteBinding{}, false
	}
	agentCfg := config.FindAgent(cfg, target)
	if agentCfg == nil {
		return attemptRouteBinding{}, false
	}
	binding := attemptRouteBinding{qualifiedName: agentCfg.QualifiedName()}
	if isAttemptMultiSessionTarget(agentCfg.QualifiedName(), cfg) {
		binding.metadataOnly = true
		return binding, true
	}
	binding.sessionName = config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, agentCfg.QualifiedName())
	return binding, true
}

func resolveStoredAttemptRouteBinding(target string, store beads.Store) (attemptRouteBinding, bool) {
	if store == nil {
		return attemptRouteBinding{}, false
	}
	id, err := session.ResolveSessionID(store, target)
	if err != nil {
		return attemptRouteBinding{}, false
	}
	return attemptRouteBinding{directSessionID: id}, true
}

func routedAttemptTarget(bead beads.Bead) string {
	if bead.Metadata == nil {
		return ""
	}
	if target := strings.TrimSpace(bead.Metadata["gc.execution_routed_to"]); target != "" {
		return target
	}
	return strings.TrimSpace(bead.Metadata["gc.routed_to"])
}

func isAttemptMultiSessionTarget(target string, cfg *config.City) bool {
	if cfg == nil || strings.TrimSpace(target) == "" {
		return false
	}
	agentCfg := config.FindAgent(cfg, target)
	return agentCfg != nil && agentCfg.SupportsInstanceExpansion()
}

func beadUsesMetadataPoolRoute(bead beads.Bead, cityPath string) bool {
	return beadUsesMetadataPoolRouteWithConfig(bead, loadAttemptRouteConfig(cityPath))
}

func beadUsesMetadataPoolRouteWithConfig(bead beads.Bead, cfg *config.City) bool {
	if isAttemptMultiSessionTarget(routedAttemptTarget(bead), cfg) {
		return true
	}
	// Legacy fallback: check pool labels on the bead. This function is always
	// called on the previous attempt's bead (which retains its original labels),
	// not on the newly cloned bead (which has pool labels stripped).
	for _, label := range bead.Labels {
		if strings.HasPrefix(label, "pool:") {
			return true
		}
	}
	return false
}

func removeAttemptPoolLabels(labels []string) []string {
	if len(labels) == 0 {
		return labels
	}
	out := make([]string, 0, len(labels))
	for _, label := range labels {
		if strings.HasPrefix(label, "pool:") {
			continue
		}
		out = append(out, label)
	}
	return out
}

// findSpecBead locates the spec bead for a control (retry/ralph) bead.
// The spec bead has gc.kind=spec and gc.spec_for matching the control's
// step ID, under the same workflow root.
func findSpecBead(store beads.Store, control beads.Bead) (beads.Bead, error) {
	rootID, stepID, stepRef, err := specLookupContext(control)
	if err != nil {
		return beads.Bead{}, err
	}
	all, err := listByWorkflowRoot(store, rootID)
	if err != nil {
		return beads.Bead{}, err
	}
	if spec, ok := findSpecByRef(all, stepRef); ok {
		return spec, nil
	}
	if spec, ok := findSpecByStepID(all, stepID); ok {
		return spec, nil
	}
	return beads.Bead{}, fmt.Errorf("no spec bead found for step %q under root %s", stepID, rootID)
}

func specLookupContext(control beads.Bead) (string, string, string, error) {
	rootID := control.Metadata["gc.root_bead_id"]
	if rootID == "" {
		return "", "", "", fmt.Errorf("missing gc.root_bead_id")
	}
	stepID := control.Metadata["gc.step_id"]
	if stepID == "" {
		stepID = control.Metadata["gc.step_ref"]
	}
	if stepID == "" {
		return "", "", "", fmt.Errorf("missing gc.step_id")
	}
	return rootID, stepID, control.Metadata["gc.step_ref"], nil
}

func findSpecByRef(all []beads.Bead, stepRef string) (beads.Bead, bool) {
	if stepRef == "" {
		return beads.Bead{}, false
	}
	for _, bead := range all {
		if bead.Metadata["gc.kind"] == "spec" && bead.Metadata["gc.spec_for_ref"] == stepRef {
			return bead, true
		}
	}
	return beads.Bead{}, false
}

func findSpecByStepID(all []beads.Bead, stepID string) (beads.Bead, bool) {
	for _, bead := range all {
		if bead.Metadata["gc.kind"] == "spec" && bead.Metadata["gc.spec_for"] == stepID {
			return bead, true
		}
	}
	return beads.Bead{}, false
}

// newSpecRecipeStep builds a spec recipe step for a nested retry/ralph child.
// Returns nil if marshaling fails.
func newSpecRecipeStep(childID string, child *formula.Step) *formula.RecipeStep {
	specJSON, err := json.Marshal(child)
	if err != nil {
		return nil
	}
	return &formula.RecipeStep{
		ID:          childID + ".spec",
		Title:       "Step spec for " + child.Title,
		Type:        "spec",
		Description: string(specJSON),
		Metadata: map[string]string{
			"gc.kind":         "spec",
			"gc.spec_for":     child.ID,
			"gc.spec_for_ref": childID,
		},
	}
}

func closeAttachedSpecBeads(store beads.Store, recipe *formula.Recipe, idMapping map[string]string) error {
	if recipe == nil || len(recipe.Steps) == 0 || len(idMapping) == 0 {
		return nil
	}
	for _, step := range recipe.Steps {
		if step.Metadata["gc.kind"] != "spec" {
			continue
		}
		beadID := idMapping[step.ID]
		if beadID == "" {
			continue
		}
		if err := setOutcomeAndClose(store, beadID, "pass"); err != nil {
			return fmt.Errorf("closing spec bead %s: %w", beadID, err)
		}
	}
	return nil
}

// findLatestAttempt finds the most recent attempt/iteration child of a control bead.
// Matches by gc.step_ref pattern: the attempt's step_ref ends with
// .attempt.N or .iteration.N where the prefix matches the control's step_ref.
func findLatestAttempt(store beads.Store, control beads.Bead) (beads.Bead, error) {
	rootID := control.Metadata["gc.root_bead_id"]
	if rootID == "" {
		rootID = control.ID
	}

	all, err := listByWorkflowRoot(store, rootID)
	if err != nil {
		return beads.Bead{}, err
	}

	latest := latestAttemptFromCandidates(control, all)
	if latest.ID != "" {
		return latest, nil
	}

	deps, err := store.DepList(control.ID, "down")
	if err != nil {
		return beads.Bead{}, err
	}
	candidates := make([]beads.Bead, 0, len(deps))
	for _, dep := range deps {
		candidate, err := store.Get(dep.DependsOnID)
		if err != nil {
			return beads.Bead{}, err
		}
		candidates = append(candidates, candidate)
	}
	return latestAttemptFromCandidates(control, candidates), nil
}

func latestAttemptFromCandidates(control beads.Bead, candidates []beads.Bead) beads.Bead {
	controlRef := attemptControlRef(control)
	controlKind := control.Metadata["gc.kind"]
	stepID := control.Metadata["gc.step_id"]
	var latest beads.Bead
	latestAttempt := 0
	for _, candidate := range candidates {
		if !isLatestAttemptCandidate(candidate, controlKind) {
			continue
		}
		attemptNum, ok := latestAttemptNumber(candidate, controlRef, stepID)
		if !ok {
			continue
		}
		if attemptNum > latestAttempt {
			latestAttempt = attemptNum
			latest = candidate
		}
	}
	return latest
}

func attemptControlRef(control beads.Bead) string {
	if controlRef := control.Metadata["gc.step_ref"]; controlRef != "" {
		return controlRef
	}
	return control.ID
}

func isLatestAttemptCandidate(candidate beads.Bead, controlKind string) bool {
	switch candidate.Metadata["gc.kind"] {
	case "scope-check", "workflow-finalize", "fanout", "check", "retry-eval", "retry", "ralph", "workflow":
		return false
	case "scope":
		return controlKind == "ralph"
	default:
		return true
	}
}

func latestAttemptNumber(candidate beads.Bead, controlRef, stepID string) (int, bool) {
	ref := candidate.Metadata["gc.step_ref"]
	if ref == "" || !matchesLatestAttemptRef(ref, controlRef, stepID) {
		return 0, false
	}
	attemptNum, _ := strconv.Atoi(candidate.Metadata["gc.attempt"])
	return attemptNum, true
}

func matchesLatestAttemptRef(ref, controlRef, stepID string) bool {
	if hasAttemptRefPrefix(ref, controlRef) {
		return true
	}
	if stepID != "" && hasAttemptRefPrefix(ref, stepID) {
		return true
	}
	if shortRef := nestedAttemptChildRef(controlRef); shortRef != "" && hasAttemptRefPrefix(ref, shortRef) {
		return true
	}
	if lastDot := strings.LastIndex(controlRef, "."); lastDot >= 0 {
		return hasAttemptRefPrefix(ref, controlRef[lastDot+1:])
	}
	return false
}

func hasAttemptRefPrefix(ref, prefix string) bool {
	return strings.HasPrefix(ref, prefix+".attempt.") || strings.HasPrefix(ref, prefix+".iteration.")
}

func nestedAttemptChildRef(controlRef string) string {
	for _, marker := range []string{".iteration.", ".attempt."} {
		idx := strings.LastIndex(controlRef, marker)
		if idx < 0 {
			continue
		}
		rest := controlRef[idx+len(marker):]
		dotIdx := strings.IndexByte(rest, '.')
		if dotIdx >= 0 && dotIdx+1 < len(rest) {
			return rest[dotIdx+1:]
		}
	}
	return ""
}

// appendAttemptLog records a retry/ralph decision to the control bead's
// gc.attempt_log metadata.
func appendAttemptLog(store beads.Store, controlID string, attempt int, outcome, reason string) error {
	control, err := store.Get(controlID)
	if err != nil {
		return err
	}
	logJSON, err := appendAttemptLogValue(control.Metadata["gc.attempt_log"], attempt, outcome, reason)
	if err != nil {
		return err
	}
	return store.SetMetadata(controlID, "gc.attempt_log", logJSON)
}

func appendAttemptLogValue(existing string, attempt int, outcome, reason string) (string, error) {
	var log []map[string]string
	if existing != "" {
		_ = json.Unmarshal([]byte(existing), &log)
	}

	entry := map[string]string{
		"attempt": strconv.Itoa(attempt),
		"outcome": outcome,
	}
	if reason != "" {
		entry["reason"] = reason
	}

	var action string
	switch outcome {
	case "pass":
		action = "close"
	case "hard":
		action = "hard-fail"
	case "transient":
		action = "retry"
	default:
		action = outcome
	}
	entry["action"] = action

	log = append(log, entry)
	logJSON, err := json.Marshal(log)
	if err != nil {
		return "", err
	}

	return string(logJSON), nil
}

func copyNonGCMetadata(dst, src map[string]string) {
	for key, value := range src {
		if key == "" || strings.HasPrefix(key, "gc.") {
			continue
		}
		dst[key] = value
	}
}

func updateMetadataAndClose(store beads.Store, beadID string, metadata map[string]string) error {
	status := "closed"
	return store.Update(beadID, beads.UpdateOpts{
		Status:   &status,
		Metadata: metadata,
	})
}

// Note: listByWorkflowRoot, setOutcomeAndClose, propagateRetrySubjectMetadata,
// classifyRetryAttempt, retryPreservedAssignee, and runRalphCheck are defined
// in runtime.go, retry.go, and ralph.go respectively.
