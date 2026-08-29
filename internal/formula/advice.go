// Package formula provides advice operators for step transformations.
//
// Advice operators are Lisp-style transformations that insert steps
// before, after, or around matching target steps. They enable
// cross-cutting concerns like logging, security scanning, or
// approval gates to be applied declaratively.
//
// Supported patterns:
//   - "design" - exact match
//   - "*.implement" - suffix match (any step ending in .implement)
//   - "shiny.*" - prefix match (any step starting with shiny.)
//   - "*" - match all steps
package formula

import (
	"path/filepath"
	"strings"
)

// MatchGlob checks if a step ID matches a glob pattern.
// Supported patterns:
//   - "exact" - exact match
//   - "*.suffix" - ends with .suffix
//   - "prefix.*" - starts with prefix.
//   - "*" - matches everything
//   - "prefix.*.suffix" - starts with prefix. and ends with .suffix
func MatchGlob(pattern, stepID string) bool {
	// Use filepath.Match for basic glob support
	matched, err := filepath.Match(pattern, stepID)
	if err == nil && matched {
		return true
	}

	// Handle additional patterns
	if pattern == "*" {
		return true
	}

	// *.suffix pattern (e.g., "*.implement")
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // ".implement"
		return strings.HasSuffix(stepID, suffix)
	}

	// prefix.* pattern (e.g., "shiny.*")
	if strings.HasSuffix(pattern, ".*") {
		prefix := pattern[:len(pattern)-1] // "shiny."
		return strings.HasPrefix(stepID, prefix)
	}

	// Exact match
	return pattern == stepID
}

// ApplyAdvice transforms a formula's steps by applying advice rules.
// Returns a new steps slice with advice steps inserted.
// The original steps slice is not modified.
//
// Self-matching prevention: Advice only matches steps that
// existed BEFORE this call. Steps inserted by advice (before/after/around)
// are not matched, preventing infinite recursion.
func ApplyAdvice(steps []*Step, advice []*AdviceRule) []*Step {
	if len(advice) == 0 {
		return steps
	}

	// Collect original step IDs to prevent self-matching
	originalIDs := collectStepIDs(steps)

	return applyAdviceWithGuard(steps, advice, originalIDs)
}

// ApplyAdviceToOriginalOnly applies advice rules but only matches steps
// whose IDs are in the originalIDs set. This prevents aspects from matching
// steps they themselves inserted.
func applyAdviceWithGuard(steps []*Step, advice []*AdviceRule, originalIDs map[string]bool) []*Step {
	result := make([]*Step, 0, len(steps)*2) // Pre-allocate for insertions
	for _, step := range steps {
		if !originalIDs[step.ID] {
			result = append(result, step)
			continue
		}
		result = append(result, adviceStepsForTarget(step, advice)...)
	}
	return result
}

func adviceStepsForTarget(step *Step, advice []*AdviceRule) []*Step {
	beforeSteps, afterSteps := collectAdviceSteps(step, advice)
	chainBeforeAdviceSteps(beforeSteps)
	clonedStep := cloneStep(step)
	if len(beforeSteps) > 0 {
		clonedStep.Needs = appendUnique(clonedStep.Needs, beforeSteps[len(beforeSteps)-1].ID)
	}
	if len(step.Children) > 0 {
		clonedStep.Children = ApplyAdvice(step.Children, advice)
	}
	result := append([]*Step{}, beforeSteps...)
	result = append(result, clonedStep)
	return appendAfterAdviceSteps(result, afterSteps, step.ID)
}

func collectAdviceSteps(step *Step, advice []*AdviceRule) ([]*Step, []*Step) {
	var beforeSteps, afterSteps []*Step
	for _, rule := range advice {
		if !MatchGlob(rule.Target, step.ID) {
			continue
		}
		beforeSteps = appendAdviceBefore(beforeSteps, rule, step)
		afterSteps = appendAdviceAfter(afterSteps, rule, step)
	}
	return beforeSteps, afterSteps
}

func appendAdviceBefore(steps []*Step, rule *AdviceRule, target *Step) []*Step {
	if rule.Before != nil {
		steps = append(steps, adviceStepToStep(rule.Before, target))
	}
	if rule.Around != nil {
		for _, adviceStep := range rule.Around.Before {
			steps = append(steps, adviceStepToStep(adviceStep, target))
		}
	}
	return steps
}

func appendAdviceAfter(steps []*Step, rule *AdviceRule, target *Step) []*Step {
	if rule.After != nil {
		steps = append(steps, adviceStepToStep(rule.After, target))
	}
	if rule.Around != nil {
		for _, adviceStep := range rule.Around.After {
			steps = append(steps, adviceStepToStep(adviceStep, target))
		}
	}
	return steps
}

func chainBeforeAdviceSteps(steps []*Step) {
	stepCount := len(steps)
	for i := 1; i < stepCount; i++ {
		steps[i].Needs = appendUnique(steps[i].Needs, steps[i-1].ID)
	}
}

func appendAfterAdviceSteps(result, steps []*Step, originalID string) []*Step {
	for i, step := range steps {
		dependencyID := originalID
		if i > 0 {
			dependencyID = steps[i-1].ID
		}
		step.Needs = appendUnique(step.Needs, dependencyID)
		result = append(result, step)
	}
	return result
}

// adviceStepToStep converts an AdviceStep to a Step.
// Substitutes {step.id} placeholders with the target step's ID.
func adviceStepToStep(as *AdviceStep, target *Step) *Step {
	// Substitute {step.id} in ID and Title
	id := substituteStepRef(as.ID, target)
	title := substituteStepRef(as.Title, target)
	if title == "" {
		title = id
	}
	desc := substituteStepRef(as.Description, target)

	return &Step{
		ID:          id,
		Title:       title,
		Description: desc,
		Type:        as.Type,
		stepAdvanced: stepAdvanced{
			SourceFormula: target.SourceFormula, // Inherit source formula from target
			// SourceLocation will be "advice" to indicate this came from advice transformation
			SourceLocation: "advice",
		},
	}
}

// substituteStepRef replaces {step.id} with the target step's ID.
func substituteStepRef(s string, target *Step) string {
	s = strings.ReplaceAll(s, "{step.id}", target.ID)
	s = strings.ReplaceAll(s, "{step.title}", target.Title)
	return s
}

// cloneStep creates a shallow copy of a step.
func cloneStep(s *Step) *Step {
	clone := *s
	clone.DependsOn = cloneStrings(s.DependsOn)
	clone.Needs = cloneStrings(s.Needs)
	clone.Labels = cloneStrings(s.Labels)
	clone.Metadata = cloneStringMap(s.Metadata)
	clone.ExpandVars = cloneStringMap(s.ExpandVars)
	clone.Gate = cloneGateSpec(s.Gate)
	clone.Loop = cloneLoopSpec(s.Loop)
	clone.OnComplete = cloneOnComplete(s.OnComplete)
	clone.Ralph = cloneRalphSpec(s.Ralph)
	clone.Retry = cloneRetrySpec(s.Retry)
	// Don't deep copy children here - ApplyAdvice handles that recursively
	return &clone
}

func cloneStrings(values []string) []string {
	if len(values) == 0 {
		return values
	}
	return append([]string(nil), values...)
}

func cloneStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return values
	}
	clone := make(map[string]string, len(values))
	for key, value := range values {
		clone[key] = value
	}
	return clone
}

func cloneGateSpec(spec *Gate) *Gate {
	if spec == nil {
		return nil
	}
	clone := *spec
	return &clone
}

// cloneOnComplete creates a deep copy of an OnCompleteSpec.
func cloneOnComplete(oc *OnCompleteSpec) *OnCompleteSpec {
	if oc == nil {
		return nil
	}
	clone := *oc
	if len(oc.Vars) > 0 {
		clone.Vars = make(map[string]string, len(oc.Vars))
		for k, v := range oc.Vars {
			clone.Vars[k] = v
		}
	}
	return &clone
}

func cloneRalphSpec(spec *RalphSpec) *RalphSpec {
	if spec == nil {
		return nil
	}
	clone := *spec
	if spec.Check != nil {
		checkClone := *spec.Check
		clone.Check = &checkClone
	}
	return &clone
}

func cloneRetrySpec(spec *RetrySpec) *RetrySpec {
	if spec == nil {
		return nil
	}
	clone := *spec
	return &clone
}

// appendUnique appends an item to a slice if not already present.
func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}

// collectStepIDs returns a set of all step IDs (including nested children).
// Used by ApplyAdvice to prevent self-matching.
func collectStepIDs(steps []*Step) map[string]bool {
	ids := make(map[string]bool)
	var collect func([]*Step)
	collect = func(steps []*Step) {
		for _, step := range steps {
			ids[step.ID] = true
			if len(step.Children) > 0 {
				collect(step.Children)
			}
		}
	}
	collect(steps)
	return ids
}

// MatchPointcut checks if a step matches a pointcut.
func MatchPointcut(pc *Pointcut, step *Step) bool {
	// Glob match on step ID
	if pc.Glob != "" && !MatchGlob(pc.Glob, step.ID) {
		return false
	}

	// Type match
	if pc.Type != "" && step.Type != pc.Type {
		return false
	}

	// Label match
	if pc.Label != "" {
		found := false
		for _, l := range step.Labels {
			if l == pc.Label {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	return true
}

// MatchAnyPointcut checks if a step matches any pointcut in the list.
func MatchAnyPointcut(pointcuts []*Pointcut, step *Step) bool {
	if len(pointcuts) == 0 {
		return true // No pointcuts means match all
	}
	for _, pc := range pointcuts {
		if MatchPointcut(pc, step) {
			return true
		}
	}
	return false
}
