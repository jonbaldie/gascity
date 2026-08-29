// Package formula provides expansion operators for macro-style step transformation.
//
// Expansion operators replace target steps with template-expanded steps.
// Unlike advice operators which insert steps around targets, expansion
// operators completely replace the target with the expansion template.
//
// Two operators are supported:
//   - expand: Apply template to a single target step
//   - map: Apply template to all steps matching a pattern
//
// Templates use {target} and {target.description} placeholders that are
// substituted with the target step's values during expansion.
//
// A maximum expansion depth (default 5) prevents runaway nested expansions.
// This allows massive work generation while providing a safety bound.
package formula

import (
	"fmt"
	"strings"
)

// DefaultMaxExpansionDepth is the maximum depth for recursive template expansion.
// This prevents runaway nested expansions while still allowing substantial work
// generation. The limit applies to template children, not to expansion rules.
const DefaultMaxExpansionDepth = 5

// ApplyExpansions applies all expand and map rules to a formula's steps.
// Returns a new steps slice with expansions applied.
// The original steps slice is not modified.
//
// The parser is used to load referenced expansion formulas by name.
// If parser is nil, no expansions are applied.
func ApplyExpansions(steps []*Step, compose *ComposeRules, parser *Parser) ([]*Step, error) {
	return ApplyExpansionsWithVars(steps, compose, parser, nil)
}

// ApplyExpansionsWithVars applies all expand and map rules to a formula's
// steps, resolving any override values against the provided parent vars before
// merging them into the expansion formula's own defaults.
func ApplyExpansionsWithVars(steps []*Step, compose *ComposeRules, parser *Parser, parentVars map[string]string) ([]*Step, error) {
	if compose == nil || parser == nil {
		return steps, nil
	}

	if len(compose.Expand) == 0 && len(compose.Map) == 0 {
		return steps, nil
	}

	result := steps
	expanded := make(map[string]bool)
	stepMap := buildStepMap(result)
	var err error
	for _, rule := range compose.Expand {
		result, stepMap, err = applyExpandRule(result, stepMap, expanded, rule, parser, parentVars)
		if err != nil {
			return nil, err
		}
	}
	for _, rule := range compose.Map {
		result, err = applyMapRule(result, expanded, rule, parser, parentVars)
		if err != nil {
			return nil, err
		}
	}
	return validateExpansionResult(result, parentVars)
}

func applyExpandRule(result []*Step, stepMap map[string]*Step, expanded map[string]bool, rule *ExpandRule, parser *Parser, parentVars map[string]string) ([]*Step, map[string]*Step, error) {
	targetStep, ok := stepMap[rule.Target]
	if !ok {
		return nil, nil, fmt.Errorf("expand: target step %q not found", rule.Target)
	}
	if expanded[rule.Target] {
		return result, stepMap, nil
	}

	expFormula, err := loadResolvedExpansionFormula(parser, rule.With, "expand")
	if err != nil {
		return nil, nil, err
	}
	vars := mergeVars(expFormula, resolveOverrideVars(rule.Vars, parentVars))
	context := fmt.Sprintf("expand %q", rule.Target)
	expandedSteps, err := expandConfiguredStep(targetStep, expFormula.Template, vars, mergeConditionVars(parentVars, vars), context)
	if err != nil {
		return nil, nil, err
	}
	propagateTargetDeps(targetStep, expandedSteps)
	result = replaceExpandedStep(result, rule.Target, expandedSteps)
	expanded[rule.Target] = true
	return result, buildStepMap(result), nil
}

func applyMapRule(result []*Step, expanded map[string]bool, rule *MapRule, parser *Parser, parentVars map[string]string) ([]*Step, error) {
	expFormula, err := loadResolvedExpansionFormula(parser, rule.With, "map")
	if err != nil {
		return nil, err
	}
	vars := mergeVars(expFormula, resolveOverrideVars(rule.Vars, parentVars))
	stepMap := buildStepMap(result)
	for id, targetStep := range stepMap {
		if !MatchGlob(rule.Select, id) || expanded[id] {
			continue
		}
		context := fmt.Sprintf("map %q -> %q", rule.Select, targetStep.ID)
		expandedSteps, err := expandConfiguredStep(targetStep, expFormula.Template, vars, mergeConditionVars(parentVars, vars), context)
		if err != nil {
			return nil, err
		}
		propagateTargetDeps(targetStep, expandedSteps)
		result = replaceExpandedStep(result, targetStep.ID, expandedSteps)
		expanded[targetStep.ID] = true
	}
	return result, nil
}

func expandConfiguredStep(target *Step, template []*Step, vars, conditionVars map[string]string, context string) ([]*Step, error) {
	expandedSteps, err := expandStep(target, template, 0, vars)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", context, err)
	}
	expandedSteps, err = materializeExpandedStepConditions(expandedSteps, conditionVars)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", context, err)
	}
	if err := validateExpandedStepTimeouts(expandedSteps, context); err != nil {
		return nil, err
	}
	return expandedSteps, nil
}

func replaceExpandedStep(steps []*Step, targetID string, expandedSteps []*Step) []*Step {
	result := replaceStep(steps, targetID, expandedSteps)
	if len(expandedSteps) == 0 {
		return result
	}
	lastStepID := expandedSteps[len(expandedSteps)-1].ID
	return UpdateDependenciesForExpansion(result, targetID, lastStepID)
}

func validateExpansionResult(result []*Step, parentVars map[string]string) ([]*Step, error) {
	validationSteps := result
	if parentVars != nil {
		filteredSteps, err := FilterStepsByCondition(result, parentVars)
		if err != nil {
			return nil, fmt.Errorf("filtering conditioned steps after expansion: %w", err)
		}
		validationSteps = filteredSteps
	}
	if dups := findDuplicateStepIDs(validationSteps); len(dups) > 0 {
		return nil, fmt.Errorf("duplicate step IDs after expansion: %v", dups)
	}
	return result, nil
}

func loadResolvedExpansionFormula(parser *Parser, name, context string) (*Formula, error) {
	expFormula, err := parser.LoadByName(name)
	if err != nil {
		return nil, fmt.Errorf("%s: loading %q: %w", context, name, err)
	}

	resolved, err := parser.Resolve(expFormula)
	if err != nil {
		return nil, fmt.Errorf("%s: resolving %q: %w", context, name, err)
	}

	if resolved.Type != TypeExpansion {
		return nil, fmt.Errorf("%s: %q is not an expansion formula (type=%s)", context, name, resolved.Type)
	}

	if len(resolved.Template) == 0 {
		return nil, fmt.Errorf("%s: %q has no template steps", context, name)
	}

	return resolved, nil
}

func resolveOverrideVars(overrides map[string]string, parentVars map[string]string) map[string]string {
	if len(overrides) == 0 {
		return nil
	}
	resolved := make(map[string]string, len(overrides))
	for name, value := range overrides {
		if len(parentVars) == 0 {
			resolved[name] = value
			continue
		}
		resolved[name] = substituteVars(value, parentVars)
	}
	return resolved
}

// findDuplicateStepIDs returns any duplicate step IDs found in the steps slice.
// It recursively checks all children.
func findDuplicateStepIDs(steps []*Step) []string {
	seen := make(map[string]int)
	countStepIDs(steps, seen)

	var dups []string
	for id, count := range seen {
		if count > 1 {
			dups = append(dups, id)
		}
	}
	return dups
}

// countStepIDs counts occurrences of each step ID recursively.
func countStepIDs(steps []*Step, counts map[string]int) {
	for _, step := range steps {
		counts[step.ID]++
		if len(step.Children) > 0 {
			countStepIDs(step.Children, counts)
		}
	}
}

// expandStep expands a target step using the given template.
// Returns the expanded steps with placeholders substituted.
// The depth parameter tracks recursion depth for children; if it exceeds
// DefaultMaxExpansionDepth, an error is returned.
// The vars parameter provides variable values for {varname} substitution.
func expandStep(target *Step, template []*Step, depth int, vars map[string]string) ([]*Step, error) {
	if depth > DefaultMaxExpansionDepth {
		return nil, fmt.Errorf("expansion depth limit exceeded: max %d levels (currently at %d) - step %q",
			DefaultMaxExpansionDepth, depth, target.ID)
	}

	result := make([]*Step, 0, len(template))
	for _, tmpl := range template {
		expanded, err := expandTemplateStep(target, tmpl, depth, vars)
		if err != nil {
			return nil, err
		}
		result = append(result, expanded)
	}
	return result, nil
}

func expandTemplateStep(target, tmpl *Step, depth int, vars map[string]string) (*Step, error) {
	expanded := cloneStep(tmpl)
	substituteExpandedStepText(expanded, tmpl, target, vars)
	substituteExpandedStepCollections(expanded, target, vars)
	if err := substituteExpandedStepControls(expanded, target, depth, vars); err != nil {
		return nil, err
	}
	return expanded, nil
}

func substituteExpandedStepText(expanded, tmpl, target *Step, vars map[string]string) {
	expanded.ID = substituteVars(substituteTargetPlaceholders(tmpl.ID, target), vars)
	expanded.Title = substituteVars(substituteTargetPlaceholders(tmpl.Title, target), vars)
	expanded.Description = substituteVars(substituteTargetPlaceholders(tmpl.Description, target), vars)
	expanded.Notes = substituteVars(substituteTargetPlaceholders(tmpl.Notes, target), vars)
	expanded.Assignee = substituteVars(tmpl.Assignee, vars)
	// Keep condition expressions intact for the normal condition-filtering
	// pass, which understands the {{var}} syntax. Eager single-brace var
	// substitution here can corrupt "!{{flag}}" into "!{value}".
	expanded.Condition = substituteTargetPlaceholders(tmpl.Condition, target)
	expanded.Expand = substituteVars(substituteTargetPlaceholders(tmpl.Expand, target), vars)
	expanded.WaitsFor = substituteVars(substituteTargetPlaceholders(tmpl.WaitsFor, target), vars)
	expanded.Timeout = substituteVars(substituteTargetPlaceholders(tmpl.Timeout, target), vars)
}

func substituteExpandedStepCollections(expanded, target *Step, vars map[string]string) {
	expanded.Labels = substituteExpandedStepStrings(expanded.Labels, target, vars)
	expanded.DependsOn = substituteExpandedStepStrings(expanded.DependsOn, target, vars)
	expanded.Needs = substituteExpandedStepStrings(expanded.Needs, target, vars)
	expanded.Metadata = substituteExpandedStepStringMap(expanded.Metadata, target, vars)
	expanded.ExpandVars = substituteExpandedStepStringMap(expanded.ExpandVars, target, vars)
}

func substituteExpandedStepStrings(values []string, target *Step, vars map[string]string) []string {
	if len(values) == 0 {
		return values
	}
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = substituteVars(substituteTargetPlaceholders(value, target), vars)
	}
	return result
}

func substituteExpandedStepStringMap(values map[string]string, target *Step, vars map[string]string) map[string]string {
	if len(values) == 0 {
		return values
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = substituteVars(substituteTargetPlaceholders(value, target), vars)
	}
	return result
}

func substituteExpandedStepControls(expanded, target *Step, depth int, vars map[string]string) error {
	substituteExpandedStepGate(expanded.Gate, target, vars)
	if err := substituteExpandedStepLoop(expanded.Loop, target, depth, vars); err != nil {
		return err
	}
	substituteExpandedStepOnComplete(expanded.OnComplete, target, vars)
	substituteExpandedStepRalph(expanded.Ralph, target, vars)
	if len(expanded.Children) == 0 {
		return nil
	}
	children, err := expandStep(target, expanded.Children, depth+1, vars)
	if err != nil {
		return err
	}
	expanded.Children = children
	return nil
}

func substituteExpandedStepGate(gate *Gate, target *Step, vars map[string]string) {
	if gate == nil {
		return
	}
	gate.Type = substituteVars(substituteTargetPlaceholders(gate.Type, target), vars)
	gate.ID = substituteVars(substituteTargetPlaceholders(gate.ID, target), vars)
	gate.Timeout = substituteVars(substituteTargetPlaceholders(gate.Timeout, target), vars)
}

func substituteExpandedStepLoop(loop *LoopSpec, target *Step, depth int, vars map[string]string) error {
	if loop == nil {
		return nil
	}
	loop.Until = substituteVars(substituteTargetPlaceholders(loop.Until, target), vars)
	loop.Range = substituteVars(substituteTargetPlaceholders(loop.Range, target), vars)
	loop.Var = substituteVars(substituteTargetPlaceholders(loop.Var, target), vars)
	if len(loop.Body) == 0 {
		return nil
	}
	body, err := expandStep(target, loop.Body, depth+1, vars)
	if err != nil {
		return err
	}
	loop.Body = body
	return nil
}

func substituteExpandedStepOnComplete(onComplete *OnCompleteSpec, target *Step, vars map[string]string) {
	if onComplete == nil {
		return
	}
	onComplete.ForEach = substituteVars(substituteTargetPlaceholders(onComplete.ForEach, target), vars)
	onComplete.Bond = substituteVars(substituteTargetPlaceholders(onComplete.Bond, target), vars)
	for key, value := range onComplete.Vars {
		onComplete.Vars[key] = substituteVars(substituteTargetPlaceholders(value, target), vars)
	}
}

func substituteExpandedStepRalph(ralph *RalphSpec, target *Step, vars map[string]string) {
	if ralph == nil || ralph.Check == nil {
		return
	}
	ralph.Check.Mode = substituteVars(substituteTargetPlaceholders(ralph.Check.Mode, target), vars)
	ralph.Check.Path = substituteVars(substituteTargetPlaceholders(ralph.Check.Path, target), vars)
	ralph.Check.Timeout = substituteVars(substituteTargetPlaceholders(ralph.Check.Timeout, target), vars)
}

func validateExpandedStepTimeouts(steps []*Step, context string) error {
	var errs []string
	validateNestedStepTimeoutsWithOptions(steps, &errs, context, nil, true)
	if len(errs) > 0 {
		return fmt.Errorf("%s: timeout validation failed:\n  - %s", context, strings.Join(errs, "\n  - "))
	}
	return nil
}

func mergeConditionVars(base map[string]string, overrides map[string]string) map[string]string {
	if base == nil && overrides == nil {
		return nil
	}

	merged := make(map[string]string, len(base)+len(overrides))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}

func materializeExpandedStepConditions(steps []*Step, vars map[string]string) ([]*Step, error) {
	if vars == nil {
		return steps, nil
	}

	result := make([]*Step, 0, len(steps))
	for _, step := range steps {
		clone, include, err := materializeExpandedStepCondition(step, vars)
		if err != nil {
			return nil, err
		}
		if include {
			result = append(result, clone)
		}
	}

	return result, nil
}

func materializeExpandedStepCondition(step *Step, vars map[string]string) (*Step, bool, error) {
	resolvable, err := canResolveStepCondition(step.Condition, vars)
	if err != nil {
		return nil, false, fmt.Errorf("step %q: %w", step.ID, err)
	}
	if resolvable {
		include, err := EvaluateStepCondition(step.Condition, vars)
		if err != nil {
			return nil, false, fmt.Errorf("step %q: %w", step.ID, err)
		}
		if !include {
			return nil, false, nil
		}
	}
	clone := cloneStep(step)
	if resolvable {
		clone.Condition = ""
	}
	if len(step.Children) > 0 {
		children, err := materializeExpandedStepConditions(step.Children, vars)
		if err != nil {
			return nil, false, err
		}
		clone.Children = children
	}
	return clone, true, nil
}

func canResolveStepCondition(condition string, vars map[string]string) (bool, error) {
	condition = strings.TrimSpace(condition)
	if condition == "" {
		return true, nil
	}

	if m := stepCondVarPattern.FindStringSubmatch(condition); m != nil {
		_, ok := vars[m[1]]
		return ok, nil
	}
	if m := stepCondNegatedVarPattern.FindStringSubmatch(condition); m != nil {
		_, ok := vars[m[1]]
		return ok, nil
	}
	if m := stepCondComparePattern.FindStringSubmatch(condition); m != nil {
		_, ok := vars[m[1]]
		return ok, nil
	}

	return false, fmt.Errorf("invalid step condition format: %q (expected {{var}} or {{var}} == value)", condition)
}

// substituteTargetPlaceholders replaces {target} and {target.*} placeholders.
func substituteTargetPlaceholders(s string, target *Step) string {
	if s == "" {
		return s
	}

	// Replace {target} with target step ID
	s = strings.ReplaceAll(s, "{target}", target.ID)

	// Replace {target.id} with target step ID
	s = strings.ReplaceAll(s, "{target.id}", target.ID)

	// Replace {target.title} with target step title
	s = strings.ReplaceAll(s, "{target.title}", target.Title)

	// Replace {target.description} with target step description
	s = strings.ReplaceAll(s, "{target.description}", target.Description)

	return s
}

// mergeVars merges formula default vars with rule overrides.
// Override values take precedence over defaults.
func mergeVars(formula *Formula, overrides map[string]string) map[string]string {
	result := make(map[string]string)

	// Start with formula defaults
	for name, def := range formula.Vars {
		if def.Default != nil {
			result[name] = *def.Default
		}
	}

	// Apply overrides (these win)
	for name, value := range overrides {
		result[name] = value
	}

	return result
}

// buildStepMap creates a map of step ID to step (recursive).
func buildStepMap(steps []*Step) map[string]*Step {
	result := make(map[string]*Step)
	for _, step := range steps {
		result[step.ID] = step
		// Add children recursively
		for id, child := range buildStepMap(step.Children) {
			result[id] = child
		}
	}
	return result
}

// replaceStep replaces a step with the given ID with a slice of new steps.
// Searches recursively through children to find and replace the target.
func replaceStep(steps []*Step, targetID string, replacement []*Step) []*Step {
	result := make([]*Step, 0, len(steps)+len(replacement)-1)

	for _, step := range steps {
		if step.ID == targetID {
			// Replace with expanded steps
			result = append(result, replacement...)
		} else {
			// Keep the step, but check children
			if len(step.Children) > 0 {
				// Clone step and replace in children
				clone := cloneStep(step)
				clone.Children = replaceStep(step.Children, targetID, replacement)
				result = append(result, clone)
			} else {
				result = append(result, step)
			}
		}
	}

	return result
}

// UpdateDependenciesForExpansion updates dependency references after expansion.
// When step X is expanded into X.draft, X.refine-1, etc., any step that
// depended on X should now depend on the last step in the expansion.
func UpdateDependenciesForExpansion(steps []*Step, expandedID string, lastExpandedStepID string) []*Step {
	result := make([]*Step, len(steps))

	for i, step := range steps {
		clone := cloneStep(step)

		// Update DependsOn references
		for j, dep := range clone.DependsOn {
			if dep == expandedID {
				clone.DependsOn[j] = lastExpandedStepID
			}
		}

		// Update Needs references
		for j, need := range clone.Needs {
			if need == expandedID {
				clone.Needs[j] = lastExpandedStepID
			}
		}

		// Handle children recursively
		if len(step.Children) > 0 {
			clone.Children = UpdateDependenciesForExpansion(step.Children, expandedID, lastExpandedStepID)
		}

		result[i] = clone
	}

	return result
}

// propagateTargetDeps copies the target step's Needs and DependsOn to the root
// steps of an expansion. Root steps are those whose existing dependencies only
// reference other steps within the expansion (i.e., they have no external deps
// from the template). This preserves cross-expansion dependency chains that would
// otherwise be lost when the target step is replaced.
func propagateTargetDeps(target *Step, expandedSteps []*Step) {
	if len(target.Needs) == 0 && len(target.DependsOn) == 0 {
		return
	}

	expandedIDs := make(map[string]bool, len(expandedSteps))
	for _, s := range expandedSteps {
		expandedIDs[s.ID] = true
	}

	for _, s := range expandedSteps {
		if isExpansionRoot(s, expandedIDs) {
			prependTargetDeps(target, s)
		}
	}
}

func isExpansionRoot(step *Step, expandedIDs map[string]bool) bool {
	for _, need := range step.Needs {
		if expandedIDs[need] {
			return false
		}
	}
	for _, dependency := range step.DependsOn {
		if expandedIDs[dependency] {
			return false
		}
	}
	return true
}

func prependTargetDeps(target, expanded *Step) {
	if len(target.Needs) > 0 {
		expanded.Needs = append(append([]string{}, target.Needs...), expanded.Needs...)
	}
	if len(target.DependsOn) > 0 {
		expanded.DependsOn = append(append([]string{}, target.DependsOn...), expanded.DependsOn...)
	}
}

// MaterializeExpansion converts a standalone expansion formula into a cookable
// form by expanding its Template into Steps. A synthetic target step is created
// using targetID as the step ID and the formula's own name/description for
// {target.title} and {target.description} placeholders.
//
// This enables expansion formulas to be directly instantiated via wisp/pour
// without requiring a Compose wrapper (bd-qzb).
//
// No-op if the formula is not an expansion type, has no Template, or already
// has Steps.
func MaterializeExpansion(f *Formula, targetID string, vars map[string]string) error {
	if f.Type != TypeExpansion || len(f.Template) == 0 || len(f.Steps) > 0 {
		return nil
	}

	target := &Step{
		ID:          targetID,
		Title:       f.Formula,
		Description: f.Description,
	}

	expandedSteps, err := expandStep(target, f.Template, 0, vars)
	if err != nil {
		return fmt.Errorf("materializing expansion %q: %w", f.Formula, err)
	}
	validationSteps, err := FilterStepsByCondition(expandedSteps, vars)
	if err != nil {
		return fmt.Errorf("materializing expansion %q: filtering conditioned steps: %w", f.Formula, err)
	}
	if err := validateExpandedStepTimeouts(validationSteps, fmt.Sprintf("materializing expansion %q", f.Formula)); err != nil {
		return err
	}
	if dups := findDuplicateStepIDs(validationSteps); len(dups) > 0 {
		return fmt.Errorf("materializing expansion %q: duplicate step IDs after expansion: %v", f.Formula, dups)
	}

	f.Steps = expandedSteps
	return nil
}

// MaterializeExpansionForTarget expands an expansion formula's template using
// the provided synthetic target step. Unlike MaterializeExpansion, callers can
// control the target title/description used by {target.*} placeholders.
func MaterializeExpansionForTarget(f *Formula, target *Step, vars map[string]string) error {
	if f.Type != TypeExpansion || len(f.Template) == 0 || len(f.Steps) > 0 {
		return nil
	}
	if target == nil {
		return fmt.Errorf("materializing expansion %q: target is nil", f.Formula)
	}

	expandedSteps, err := expandStep(target, f.Template, 0, vars)
	if err != nil {
		return fmt.Errorf("materializing expansion %q: %w", f.Formula, err)
	}
	validationSteps, err := FilterStepsByCondition(expandedSteps, vars)
	if err != nil {
		return fmt.Errorf("materializing expansion %q: filtering conditioned steps: %w", f.Formula, err)
	}
	if err := validateExpandedStepTimeouts(validationSteps, fmt.Sprintf("materializing expansion %q", f.Formula)); err != nil {
		return err
	}
	if dups := findDuplicateStepIDs(validationSteps); len(dups) > 0 {
		return fmt.Errorf("materializing expansion %q: duplicate step IDs after expansion: %v", f.Formula, dups)
	}

	f.Steps = expandedSteps
	return nil
}

// ApplyInlineExpansions applies Step.Expand fields to inline expansions.
// Steps with the Expand field set are replaced by the referenced expansion template.
// The step's ExpandVars are passed as variable overrides to the expansion.
//
// This differs from compose.Expand in that the expansion is declared inline on the
// step itself rather than in a central compose section.
//
// Returns a new steps slice with inline expansions applied.
// The original steps slice is not modified.
func ApplyInlineExpansions(steps []*Step, parser *Parser) ([]*Step, error) {
	return ApplyInlineExpansionsWithVars(steps, parser, nil)
}

// ApplyInlineExpansionsWithVars applies Step.Expand fields to inline expansions
// using vars for condition filtering during expansion-time validation.
func ApplyInlineExpansionsWithVars(steps []*Step, parser *Parser, vars map[string]string) ([]*Step, error) {
	if parser == nil {
		return steps, nil
	}

	return applyInlineExpansionsRecursive(steps, parser, vars, 0)
}

// applyInlineExpansionsRecursive handles inline expansions for a slice of steps.
// depth tracks recursion to prevent infinite expansion loops.
func applyInlineExpansionsRecursive(steps []*Step, parser *Parser, vars map[string]string, depth int) ([]*Step, error) {
	if depth > DefaultMaxExpansionDepth {
		return nil, fmt.Errorf("inline expansion depth limit exceeded: max %d levels", DefaultMaxExpansionDepth)
	}

	var result []*Step
	for _, step := range steps {
		if step.Expand != "" {
			processedSteps, err := expandInlineStep(step, parser, vars, depth)
			if err != nil {
				return nil, err
			}
			result = append(result, processedSteps...)
			continue
		}
		clone, err := cloneInlineStep(step, parser, vars, depth)
		if err != nil {
			return nil, err
		}
		result = append(result, clone)
	}

	return validateInlineExpansionResult(result, vars)
}

func expandInlineStep(step *Step, parser *Parser, vars map[string]string, depth int) ([]*Step, error) {
	context := fmt.Sprintf("inline expand on step %q", step.ID)
	expFormula, err := loadResolvedExpansionFormula(parser, step.Expand, context)
	if err != nil {
		return nil, err
	}
	expansionVars := mergeVars(expFormula, step.ExpandVars)
	conditionVars := mergeConditionVars(vars, expansionVars)
	expandedSteps, err := expandConfiguredStep(step, expFormula.Template, expansionVars, conditionVars, context)
	if err != nil {
		return nil, err
	}
	propagateTargetDeps(step, expandedSteps)
	return applyInlineExpansionsRecursive(expandedSteps, parser, conditionVars, depth+1)
}

func cloneInlineStep(step *Step, parser *Parser, vars map[string]string, depth int) (*Step, error) {
	clone := cloneStep(step)
	if len(step.Children) == 0 {
		return clone, nil
	}
	processedChildren, err := applyInlineExpansionsRecursive(step.Children, parser, vars, depth)
	if err != nil {
		return nil, err
	}
	clone.Children = processedChildren
	return clone, nil
}

func validateInlineExpansionResult(result []*Step, vars map[string]string) ([]*Step, error) {
	validationSteps := result
	if vars != nil {
		filteredSteps, err := FilterStepsByCondition(result, vars)
		if err != nil {
			return nil, fmt.Errorf("filtering conditioned steps after inline expansion: %w", err)
		}
		validationSteps = filteredSteps
	}
	if dups := findDuplicateStepIDs(validationSteps); len(dups) > 0 {
		return nil, fmt.Errorf("duplicate step IDs after inline expansion: %v", dups)
	}
	return result, nil
}
