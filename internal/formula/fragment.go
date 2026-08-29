package formula

import (
	"context"
	"fmt"
)

// FragmentRecipe is a compiled rootless subgraph that can be instantiated into
// an existing workflow root at runtime.
type FragmentRecipe struct {
	Name    string
	Steps   []RecipeStep
	Deps    []RecipeDep
	Vars    map[string]*VarDef
	Entries []string
	Sinks   []string
}

// CompileExpansionFragment compiles an expansion formula into a rootless graph
// fragment using the provided synthetic target step for {target.*}
// substitutions. This is used by runtime fan-out to materialize item-specific
// subgraphs into an existing workflow.
func CompileExpansionFragment(_ context.Context, name string, searchPaths []string, target *Step, vars map[string]string) (*FragmentRecipe, error) {
	parser, resolved, expansionVars, err := prepareExpansionFragment(name, searchPaths, vars)
	if err != nil {
		return nil, err
	}
	if err := applyExpansionFragmentStages(name, resolved, parser, target, expansionVars); err != nil {
		return nil, err
	}
	return finalizeExpansionFragment(name, resolved)
}

func prepareExpansionFragment(name string, searchPaths []string, vars map[string]string) (*Parser, *Formula, map[string]string, error) {
	parser := NewParser(searchPaths...)
	f, err := parser.LoadByName(name)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading expansion %q: %w", name, err)
	}
	resolved, err := parser.Resolve(f)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolving expansion %q: %w", name, err)
	}
	if resolved.Type != TypeExpansion {
		return nil, nil, nil, fmt.Errorf("%q is not an expansion formula (type=%s)", name, resolved.Type)
	}
	if len(vars) > 0 {
		if err := ValidateVars(resolved, vars); err != nil {
			return nil, nil, nil, fmt.Errorf("expansion %q: %w", name, err)
		}
	}
	expansionVars := ApplyDefaults(resolved, vars)
	if err := validateCompileTimeVars(resolved, vars); err != nil {
		return nil, nil, nil, fmt.Errorf("expansion %q: %w", name, err)
	}
	return parser, resolved, expansionVars, nil
}

func applyExpansionFragmentStages(name string, resolved *Formula, parser *Parser, target *Step, expansionVars map[string]string) error {
	if err := MaterializeExpansionForTarget(resolved, target, expansionVars); err != nil {
		return err
	}
	filteredSteps, err := FilterStepsByCondition(resolved.Steps, expansionVars)
	if err != nil {
		return fmt.Errorf("filtering conditioned steps in expansion %q: %w", name, err)
	}
	resolved.Steps = filteredSteps
	controlFlowSteps, err := ApplyControlFlowWithVars(resolved.Steps, resolved.Compose, expansionVars)
	if err != nil {
		return fmt.Errorf("applying control flow to expansion %q: %w", name, err)
	}
	resolved.Steps = controlFlowSteps
	return applyExpansionFragmentTransforms(name, resolved, parser, expansionVars)
}

func applyExpansionFragmentTransforms(name string, resolved *Formula, parser *Parser, expansionVars map[string]string) error {
	if len(resolved.Advice) > 0 {
		resolved.Steps = ApplyAdvice(resolved.Steps, resolved.Advice)
	}
	inlineExpandedSteps, err := ApplyInlineExpansionsWithVars(resolved.Steps, parser, expansionVars)
	if err != nil {
		return fmt.Errorf("applying inline expansions to expansion %q: %w", name, err)
	}
	resolved.Steps = inlineExpandedSteps
	if hasFormulaExpansions(resolved) {
		expandedSteps, err := ApplyExpansionsWithVars(resolved.Steps, resolved.Compose, parser, expansionVars)
		if err != nil {
			return fmt.Errorf("applying expansions to expansion %q: %w", name, err)
		}
		resolved.Steps = expandedSteps
	}
	if err := applyFormulaAspects(resolved, parser); err != nil {
		return err
	}
	filteredSteps, err := FilterStepsByCondition(resolved.Steps, expansionVars)
	if err != nil {
		return fmt.Errorf("filtering conditioned steps in expansion %q: %w", name, err)
	}
	resolved.Steps = filteredSteps
	return nil
}

func finalizeExpansionFragment(name string, resolved *Formula) (*FragmentRecipe, error) {
	retrySteps, err := ApplyRetries(resolved.Steps)
	if err != nil {
		return nil, fmt.Errorf("applying retry transforms to expansion %q: %w", name, err)
	}
	resolved.Steps = retrySteps
	ralphSteps, err := ApplyRalph(resolved.Steps)
	if err != nil {
		return nil, fmt.Errorf("applying ralph transforms to expansion %q: %w", name, err)
	}
	resolved.Steps = ralphSteps
	graphWorkflow, err := isGraphWorkflow(resolved, IsFormulaV2Enabled())
	if err != nil {
		return nil, err
	}
	if graphWorkflow {
		ApplyFragmentGraphControls(resolved)
	}
	recipe, err := toRecipeWithGraph(resolved, graphWorkflow)
	if err != nil {
		return nil, fmt.Errorf("flattening expansion %q: %w", name, err)
	}
	fragment := stripFragmentRecipe(recipe)
	fragment.Entries = fragmentEntryStepIDs(fragment)
	fragment.Sinks = fragmentSinkStepIDs(fragment)
	return fragment, nil
}

func stripFragmentRecipe(recipe *Recipe) *FragmentRecipe {
	if recipe == nil {
		return &FragmentRecipe{}
	}

	stepSet := make(map[string]struct{}, len(recipe.Steps))
	steps := make([]RecipeStep, 0, len(recipe.Steps))
	for _, step := range recipe.Steps {
		if step.IsRoot {
			continue
		}
		if step.Metadata["gc.kind"] == "workflow-finalize" {
			continue
		}
		steps = append(steps, step)
		stepSet[step.ID] = struct{}{}
	}

	deps := make([]RecipeDep, 0, len(recipe.Deps))
	for _, dep := range recipe.Deps {
		if _, ok := stepSet[dep.StepID]; !ok {
			continue
		}
		if _, ok := stepSet[dep.DependsOnID]; !ok {
			continue
		}
		deps = append(deps, dep)
	}

	return &FragmentRecipe{
		Name:  recipe.Name,
		Steps: steps,
		Deps:  deps,
		Vars:  recipe.Vars,
	}
}

// ApplyFragmentRecipeGraphControls synthesizes scope-check control nodes for a
// compiled fragment after runtime metadata propagation.
func ApplyFragmentRecipeGraphControls(fragment *FragmentRecipe) {
	if fragment == nil || len(fragment.Steps) == 0 {
		return
	}
	replacements, controls, controlDeps := buildFragmentScopeControls(fragment.Steps)
	if len(controls) == 0 {
		return
	}
	for i := range fragment.Deps {
		if replacement, ok := replacements[fragment.Deps[i].DependsOnID]; ok {
			fragment.Deps[i].DependsOnID = replacement
		}
	}
	fragment.Steps = append(fragment.Steps, controls...)
	fragment.Deps = append(fragment.Deps, controlDeps...)
	fragment.Entries = fragmentEntryStepIDs(fragment)
	fragment.Sinks = fragmentSinkStepIDs(fragment)
}

func buildFragmentScopeControls(steps []RecipeStep) (map[string]string, []RecipeStep, []RecipeDep) {
	existingStepIDs := make(map[string]struct{}, len(steps))
	replacements := make(map[string]string)
	controls := make([]RecipeStep, 0)
	controlDeps := make([]RecipeDep, 0)
	for _, step := range steps {
		existingStepIDs[step.ID] = struct{}{}
	}
	for _, step := range steps {
		control, dep, ok := fragmentScopeControl(step, existingStepIDs)
		if !ok {
			continue
		}
		replacements[step.ID] = control.ID
		controls = append(controls, control)
		controlDeps = append(controlDeps, dep)
	}
	return replacements, controls, controlDeps
}

func fragmentScopeControl(step RecipeStep, existingStepIDs map[string]struct{}) (RecipeStep, RecipeDep, bool) {
	if !recipeStepNeedsScopeCheck(step) {
		return RecipeStep{}, RecipeDep{}, false
	}
	controlID := step.ID + "-scope-check"
	if _, exists := existingStepIDs[controlID]; exists {
		return RecipeStep{}, RecipeDep{}, false
	}
	control := RecipeStep{
		ID:       controlID,
		Title:    "Finalize scope for " + step.Title,
		Type:     "task",
		Metadata: fragmentScopeControlMetadata(step),
	}
	return control, RecipeDep{
		StepID:      controlID,
		DependsOnID: step.ID,
		Type:        "blocks",
	}, true
}

func fragmentScopeControlMetadata(step RecipeStep) map[string]string {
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
	return meta
}

func recipeStepNeedsScopeCheck(step RecipeStep) bool {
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

func fragmentEntryStepIDs(fragment *FragmentRecipe) []string {
	if fragment == nil || len(fragment.Steps) == 0 {
		return nil
	}

	inDegree := make(map[string]int, len(fragment.Steps))
	for _, step := range fragment.Steps {
		inDegree[step.ID] = 0
	}
	for _, dep := range fragment.Deps {
		if dep.Type == "parent-child" {
			continue
		}
		if _, ok := inDegree[dep.StepID]; ok {
			inDegree[dep.StepID]++
		}
	}

	entries := make([]string, 0)
	for _, step := range fragment.Steps {
		if inDegree[step.ID] == 0 {
			entries = append(entries, step.ID)
		}
	}
	return entries
}

func fragmentSinkStepIDs(fragment *FragmentRecipe) []string {
	if fragment == nil || len(fragment.Steps) == 0 {
		return nil
	}

	referenced := make(map[string]struct{}, len(fragment.Steps))
	for _, dep := range fragment.Deps {
		if dep.Type == "parent-child" {
			continue
		}
		referenced[dep.DependsOnID] = struct{}{}
	}

	sinks := make([]string, 0)
	for _, step := range fragment.Steps {
		if _, ok := referenced[step.ID]; ok {
			continue
		}
		switch step.Metadata["gc.kind"] {
		case "workflow-finalize", "spec":
			continue
		}
		sinks = append(sinks, step.ID)
	}
	return sinks
}
