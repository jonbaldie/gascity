package formula

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync/atomic"
)

// Compile loads a formula by name and runs the full compilation pipeline.
// The returned Recipe contains {{variable}} placeholders — substitution
// happens at instantiation time, not compilation time.
//
// vars is used for compile-time template expansion and step condition
// filtering. Passing nil or an empty map leaves required runtime vars
// unresolved for later display/instantiation paths, but required vars used by
// compile-time operators such as loop ranges must still be provided.
// Passing a non-empty map validates that all required vars are present.
//
// The pipeline stages are:
//  1. LoadByName — load formula TOML from search paths
//  2. Resolve — resolve inheritance (extends chains)
//  3. ApplyControlFlow — loops, branches, gates
//  4. ApplyAdvice — inline advice rules
//  5. ApplyInlineExpansions — step-level expand field
//  6. ApplyExpansions — compose.expand/map operators
//  7. Aspect loading + ApplyAdvice for each compose.aspects entry
//  8. FilterStepsByCondition — compile-time step filtering
//  9. MaterializeExpansion — standalone expansion formula handling
//  10. ApplyRalph — expand inline Ralph run/check steps
//  11. toRecipe — flatten step tree to Recipe
func Compile(_ context.Context, name string, searchPaths []string, vars map[string]string) (*Recipe, error) {
	return compileFormula(name, searchPaths, vars, true)
}

// CompileWithoutRuntimeVarValidation compiles a formula while deferring
// required runtime-var checks to the caller. Required vars used by compile-time
// operators are still validated during compilation. Use this for read-only
// display surfaces and runtime paths that need recipe-level validation to
// preserve idempotency or report residual title placeholders alongside missing
// vars.
func CompileWithoutRuntimeVarValidation(_ context.Context, name string, searchPaths []string, vars map[string]string) (*Recipe, error) {
	return compileFormula(name, searchPaths, vars, false)
}

func compileFormula(name string, searchPaths []string, vars map[string]string, validateRuntimeVars bool) (*Recipe, error) {
	parser, resolved, compileVars, err := prepareFormulaCompile(name, searchPaths, vars, validateRuntimeVars)
	if err != nil {
		return nil, err
	}
	if err := applyFormulaStages(name, resolved, parser, compileVars); err != nil {
		return nil, err
	}
	if err := applyStandaloneExpansion(name, resolved, vars); err != nil {
		return nil, err
	}
	if err := applyPostCompileTransforms(name, resolved); err != nil {
		return nil, err
	}

	graphWorkflow, err := isGraphWorkflow(resolved, IsFormulaV2Enabled())
	if err != nil {
		return nil, err
	}
	if graphWorkflow {
		// Stage 12: Add graph-first control beads for graph workflow formulas.
		ApplyGraphControls(resolved)
	}

	// Stage 13: Flatten to Recipe
	return toRecipeWithGraph(resolved, graphWorkflow)
}

func prepareFormulaCompile(name string, searchPaths []string, vars map[string]string, validateRuntimeVars bool) (*Parser, *Formula, map[string]string, error) {
	parser := NewParser(searchPaths...)
	f, err := parser.LoadByName(name)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading formula %q: %w", name, err)
	}
	resolved, err := parser.Resolve(f)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolving formula %q: %w", name, err)
	}
	if validateRuntimeVars && len(vars) > 0 {
		if err := ValidateVars(resolved, vars); err != nil {
			return nil, nil, nil, err
		}
	}
	compileVars := formulaCompileVars(resolved, vars)
	if err := validateCompileTimeVars(resolved, vars); err != nil {
		return nil, nil, nil, err
	}
	return parser, resolved, compileVars, nil
}

func formulaCompileVars(f *Formula, vars map[string]string) map[string]string {
	compileVars := make(map[string]string)
	for vname, def := range f.Vars {
		if def != nil && def.Default != nil {
			compileVars[vname] = *def.Default
		}
	}
	for key, value := range vars {
		compileVars[key] = value
	}
	return compileVars
}

func applyFormulaStages(name string, resolved *Formula, parser *Parser, compileVars map[string]string) error {
	controlFlowSteps, err := ApplyControlFlowWithVars(resolved.Steps, resolved.Compose, compileVars)
	if err != nil {
		return fmt.Errorf("applying control flow to %q: %w", name, err)
	}
	resolved.Steps = controlFlowSteps
	if len(resolved.Advice) > 0 {
		resolved.Steps = ApplyAdvice(resolved.Steps, resolved.Advice)
	}
	inlineExpandedSteps, err := ApplyInlineExpansionsWithVars(resolved.Steps, parser, compileVars)
	if err != nil {
		return fmt.Errorf("applying inline expansions to %q: %w", name, err)
	}
	resolved.Steps = inlineExpandedSteps
	if hasFormulaExpansions(resolved) {
		expandedSteps, err := ApplyExpansionsWithVars(resolved.Steps, resolved.Compose, parser, compileVars)
		if err != nil {
			return fmt.Errorf("applying expansions to %q: %w", name, err)
		}
		resolved.Steps = expandedSteps
	}
	if err := applyFormulaAspects(resolved, parser); err != nil {
		return err
	}
	filteredSteps, err := FilterStepsByCondition(resolved.Steps, compileVars)
	if err != nil {
		return fmt.Errorf("filtering steps by condition: %w", err)
	}
	resolved.Steps = filteredSteps
	return nil
}

func hasFormulaExpansions(f *Formula) bool {
	return f.Compose != nil && (len(f.Compose.Expand) > 0 || len(f.Compose.Map) > 0)
}

func applyFormulaAspects(resolved *Formula, parser *Parser) error {
	if resolved.Compose == nil || len(resolved.Compose.Aspects) == 0 {
		return nil
	}
	for _, aspectName := range resolved.Compose.Aspects {
		aspectFormula, err := parser.LoadByName(aspectName)
		if err != nil {
			return fmt.Errorf("loading aspect %q: %w", aspectName, err)
		}
		if aspectFormula.Type != TypeAspect {
			return fmt.Errorf("%q is not an aspect formula (type=%s)", aspectName, aspectFormula.Type)
		}
		if len(aspectFormula.Advice) > 0 {
			resolved.Steps = ApplyAdvice(resolved.Steps, aspectFormula.Advice)
		}
	}
	return nil
}

func applyStandaloneExpansion(name string, resolved *Formula, vars map[string]string) error {
	if resolved.Type != TypeExpansion || len(resolved.Template) == 0 {
		return nil
	}
	expansionVars := formulaCompileVars(resolved, vars)
	if err := MaterializeExpansion(resolved, "main", expansionVars); err != nil {
		return fmt.Errorf("standalone expansion %q: %w", name, err)
	}
	filteredSteps, err := FilterStepsByCondition(resolved.Steps, expansionVars)
	if err != nil {
		return fmt.Errorf("filtering conditioned steps in standalone expansion %q: %w", name, err)
	}
	resolved.Steps = filteredSteps
	return nil
}

func applyPostCompileTransforms(name string, resolved *Formula) error {
	retrySteps, err := ApplyRetries(resolved.Steps)
	if err != nil {
		return fmt.Errorf("applying retry transforms to %q: %w", name, err)
	}
	resolved.Steps = retrySteps
	ralphSteps, err := ApplyRalph(resolved.Steps)
	if err != nil {
		return fmt.Errorf("applying ralph transforms to %q: %w", name, err)
	}
	resolved.Steps = ralphSteps
	return nil
}

func validateCompileTimeVars(f *Formula, values map[string]string) error {
	if f == nil || len(f.Vars) == 0 {
		return nil
	}
	refs := make(map[string]bool)
	collectCompileTimeVarRefs(f.Steps, refs)
	collectCompileTimeVarRefs(f.Template, refs)
	if len(refs) == 0 {
		return nil
	}
	defs := make(map[string]*VarDef)
	for name := range refs {
		def := f.Vars[name]
		if def != nil {
			defs[name] = def
		}
	}
	return ValidateVarDefs(defs, ApplyDefaults(f, values))
}

func collectCompileTimeVarRefs(steps []*Step, refs map[string]bool) {
	for _, step := range steps {
		if step == nil {
			continue
		}
		if step.Loop != nil && step.Loop.Range != "" {
			for _, match := range rangeVarPattern.FindAllStringSubmatch(step.Loop.Range, -1) {
				refs[match[1]] = true
			}
		}
		collectStepConditionVarRefs(step.Condition, refs)
		collectCompileTimeVarRefs(step.Children, refs)
		if step.Loop != nil {
			collectCompileTimeVarRefs(step.Loop.Body, refs)
		}
	}
}

func collectStepConditionVarRefs(condition string, refs map[string]bool) {
	condition = strings.TrimSpace(condition)
	if condition == "" {
		return
	}
	for _, pattern := range []*regexp.Regexp{
		stepCondVarPattern,
		stepCondNegatedVarPattern,
		stepCondComparePattern,
	} {
		if match := pattern.FindStringSubmatch(condition); match != nil {
			refs[match[1]] = true
			return
		}
	}
}

func toRecipeWithGraph(f *Formula, graphWorkflow bool) (*Recipe, error) {
	r := &Recipe{
		Name:        f.Formula,
		Description: f.Description,
		Vars:        f.Vars,
		Phase:       f.Phase,
		Pour:        f.Pour,
	}

	// Determine root title: use {{title}} placeholder if the variable
	// is defined, otherwise fall back to formula name.
	rootTitle := f.Formula
	if _, hasTitle := f.Vars["title"]; hasTitle {
		rootTitle = "{{title}}"
	}
	rootDesc := f.Description
	if _, hasDesc := f.Vars["desc"]; hasDesc {
		rootDesc = "{{desc}}"
	}

	// Root step
	rootType := "molecule"
	if graphWorkflow {
		rootType = "task"
	}

	rootStep := RecipeStep{
		ID:          f.Formula,
		Title:       rootTitle,
		Description: rootDesc,
		Type:        rootType,
		IsRoot:      true,
	}
	if graphWorkflow {
		rootStep.Metadata = map[string]string{"gc.kind": "workflow"}
		rootStep.Metadata["gc.formula_contract"] = "graph.v2"
	}
	defPriority := 2
	rootStep.Priority = &defPriority
	r.Steps = append(r.Steps, rootStep)

	// Determine RootOnly: vapor-phase formulas that don't explicitly
	// request pour get root-only by default.
	if !f.Pour && f.Phase == "vapor" {
		r.RootOnly = true
	}

	// Flatten step tree
	idMapping := make(map[string]string) // step.ID -> namespaced ID
	flattenSteps(f.Steps, f.Formula, idMapping, &r.Steps, &r.Deps, graphWorkflow)

	// Collect dependency edges from depends_on/needs/waits_for
	collectRecipeDeps(f.Steps, idMapping, &r.Deps)
	if graphWorkflow {
		addWorkflowRootDeps(f.Formula, f.Steps, idMapping, &r.Deps)
		orderedSteps, err := orderGraphRecipeSteps(f.Formula, r.Steps, r.Deps)
		if err != nil {
			return nil, err
		}
		r.Steps = orderedSteps
	}

	return r, nil
}

func orderGraphRecipeSteps(rootID string, steps []RecipeStep, deps []RecipeDep) ([]RecipeStep, error) {
	if len(steps) <= 2 {
		return steps, nil
	}
	root, orderedIDs, stepByID, order, inDegree, edges := indexGraphSteps(rootID, steps)
	addGraphDependencyEdges(rootID, deps, inDegree, edges)
	ready := initialGraphReady(orderedIDs, inDegree)
	result := []RecipeStep{root}
	readyCount := len(ready)
	for readyCount > 0 {
		id, remaining := takeBestGraphReady(ready, order)
		ready = remaining
		result = append(result, stepByID[id])
		ready = append(ready, releaseGraphEdges(id, edges, inDegree)...)
		readyCount = len(ready)
	}
	if len(result) != len(steps) {
		return nil, fmt.Errorf("graph.v2 formula %q contains a dependency cycle", rootID)
	}
	return result, nil
}

func indexGraphSteps(rootID string, steps []RecipeStep) (RecipeStep, []string, map[string]RecipeStep, map[string]int, map[string]int, map[string][]string) {
	stepByID := make(map[string]RecipeStep, len(steps))
	order := make(map[string]int, len(steps))
	inDegree := make(map[string]int, len(steps))
	edges := make(map[string][]string, len(steps))

	root := steps[0]
	orderedIDs := make([]string, 0, len(steps)-1)
	for i, step := range steps {
		stepByID[step.ID] = step
		order[step.ID] = i
		if step.ID == rootID {
			root = step
			continue
		}
		orderedIDs = append(orderedIDs, step.ID)
		inDegree[step.ID] = 0
	}
	return root, orderedIDs, stepByID, order, inDegree, edges
}

func addGraphDependencyEdges(rootID string, deps []RecipeDep, inDegree map[string]int, edges map[string][]string) {
	for _, dep := range deps {
		if dep.Type == "parent-child" || dep.StepID == rootID {
			continue
		}
		if _, ok := inDegree[dep.StepID]; !ok {
			continue
		}
		if _, ok := inDegree[dep.DependsOnID]; !ok {
			continue
		}
		edges[dep.DependsOnID] = append(edges[dep.DependsOnID], dep.StepID)
		inDegree[dep.StepID]++
	}
}

func initialGraphReady(orderedIDs []string, inDegree map[string]int) []string {
	ready := make([]string, 0)
	for _, id := range orderedIDs {
		if inDegree[id] == 0 {
			ready = append(ready, id)
		}
	}
	return ready
}

func takeBestGraphReady(ready []string, order map[string]int) (string, []string) {
	bestIdx := 0
	candidateCount := len(ready)
	for i := 1; i < candidateCount; i++ {
		if order[ready[i]] < order[ready[bestIdx]] {
			bestIdx = i
		}
	}
	id := ready[bestIdx]
	return id, append(ready[:bestIdx], ready[bestIdx+1:]...)
}

func releaseGraphEdges(id string, edges map[string][]string, inDegree map[string]int) []string {
	var ready []string
	for _, next := range edges[id] {
		inDegree[next]--
		if inDegree[next] == 0 {
			ready = append(ready, next)
		}
	}
	return ready
}

// flattenSteps recursively converts formula Steps into RecipeSteps,
// generating namespaced IDs and parent-child dependency edges where applicable.
func flattenSteps(steps []*Step, parentID string, idMapping map[string]string, out *[]RecipeStep, deps *[]RecipeDep, graphWorkflow bool) {
	for _, step := range steps {
		issueID := parentID + "." + step.ID
		idMapping[step.ID] = issueID
		rs := recipeStepFromFormulaStep(step, issueID, idMapping)

		*out = append(*out, rs)

		// Ralph-generated graph nodes intentionally avoid parent-child semantics.
		// They are linked only through explicit blocking deps.
		if !graphWorkflow && !isDetachedGraphStep(step) {
			*deps = append(*deps, RecipeDep{
				StepID:      issueID,
				DependsOnID: parentID,
				Type:        "parent-child",
			})
		}

		// Gate issue synthesis
		if step.Gate != nil {
			gateID := parentID + ".gate-" + step.ID
			gateTitle := fmt.Sprintf("Gate: %s", step.Gate.Type)
			if step.Gate.ID != "" {
				gateTitle = fmt.Sprintf("Gate: %s %s", step.Gate.Type, step.Gate.ID)
			}

			gateStep := RecipeStep{
				ID:          gateID,
				Title:       gateTitle,
				Description: fmt.Sprintf("Async gate for step %s", step.ID),
				Type:        "gate",
				Gate: &RecipeGate{
					Type:    step.Gate.Type,
					ID:      step.Gate.ID,
					Timeout: step.Gate.Timeout,
				},
			}
			defP := 2
			gateStep.Priority = &defP
			*out = append(*out, gateStep)

			idMapping["gate-"+step.ID] = gateID

			// Gate is a child of the parent
			if !graphWorkflow {
				*deps = append(*deps, RecipeDep{
					StepID:      gateID,
					DependsOnID: parentID,
					Type:        "parent-child",
				})
			}
			// Step depends on gate (gate blocks the step)
			*deps = append(*deps, RecipeDep{
				StepID:      issueID,
				DependsOnID: gateID,
				Type:        "blocks",
			})
		}

		// Recurse into children
		if len(step.Children) > 0 {
			flattenSteps(step.Children, issueID, idMapping, out, deps, graphWorkflow)
		}
	}
}

func recipeStepFromFormulaStep(step *Step, issueID string, idMapping map[string]string) RecipeStep {
	stepType := step.Type
	if stepType == "" {
		stepType = "task"
	}
	if len(step.Children) > 0 {
		stepType = "epic"
	}
	metadata := step.Metadata
	if isSourceSpecStep(step) {
		metadata = maps.Clone(step.Metadata)
		if mapped := idMapping[metadata["gc.spec_for_ref"]]; mapped != "" {
			metadata["gc.spec_for_ref"] = mapped
		}
	}
	rs := RecipeStep{ID: issueID, Title: step.Title, Description: step.Description, Notes: step.Notes, Type: stepType, Priority: step.Priority, Labels: step.Labels, Assignee: step.Assignee, Metadata: metadata}
	if step.WaitsFor != "" {
		rs.Labels = append(rs.Labels, "gate:"+step.WaitsFor)
	}
	return rs
}

// formulaV2Enabled controls whether graph.v2 formula compilation is allowed.
// When false, isGraphWorkflow returns an error for formulas that explicitly
// declare the graph.v2 contract.
// Set by the daemon config loader from [daemon] formula_v2.
//
// Stored as atomic.Bool so config reload can race safely with in-flight
// compilation without flipping a compile into the hard formula_v2 error.
// Each compile snapshots the value once via IsFormulaV2Enabled at the top
// of toRecipe.
var formulaV2Enabled atomic.Bool

// SetFormulaV2Enabled sets the graph.v2 formula compilation flag. Safe for
// concurrent use with IsFormulaV2Enabled; intended for the daemon config
// loader and tests.
func SetFormulaV2Enabled(v bool) {
	formulaV2Enabled.Store(v)
}

// IsFormulaV2Enabled reports whether graph.v2 formula compilation is
// allowed. Safe for concurrent use.
func IsFormulaV2Enabled() bool {
	return formulaV2Enabled.Load()
}

func isGraphWorkflow(f *Formula, v2Enabled bool) (bool, error) {
	if f == nil {
		return false, nil
	}
	graphWorkflow := declaresGraphV2Contract(f)
	if !graphWorkflow {
		return false, nil
	}
	if !v2Enabled {
		return false, fmt.Errorf("formula %q declares contract graph.v2 but formula_v2 is disabled; enable [daemon] formula_v2 or remove the graph.v2 contract", f.Formula)
	}
	return true, nil
}

func declaresGraphV2Contract(f *Formula) bool {
	return f != nil && strings.EqualFold(strings.TrimSpace(f.Contract), "graph.v2")
}

func isDetachedGraphStep(step *Step) bool {
	if step == nil {
		return false
	}
	switch step.Metadata["gc.kind"] {
	case "ralph", "run", "check", "retry", "retry-run", "retry-eval":
		return true
	default:
		return false
	}
}

func addWorkflowRootDeps(rootID string, steps []*Step, idMapping map[string]string, deps *[]RecipeDep) {
	for _, step := range steps {
		if step != nil && step.Metadata["gc.kind"] == "workflow-finalize" {
			if issueID, ok := idMapping[step.ID]; ok {
				*deps = append(*deps, RecipeDep{
					StepID:      rootID,
					DependsOnID: issueID,
					Type:        "blocks",
				})
			}
			return
		}
	}
	for _, step := range steps {
		if !isWorkflowRootBlocker(step) {
			continue
		}
		issueID, ok := idMapping[step.ID]
		if !ok {
			continue
		}
		*deps = append(*deps, RecipeDep{
			StepID:      rootID,
			DependsOnID: issueID,
			Type:        "blocks",
		})
	}
}

func isWorkflowRootBlocker(step *Step) bool {
	if step == nil {
		return false
	}
	switch step.Metadata["gc.kind"] {
	case "run", "check", "retry-run", "retry-eval", "spec":
		return false
	default:
		return true
	}
}

// collectRecipeDeps traverses the step tree and collects dependency edges
// from depends_on, needs, and waits_for fields.
func collectRecipeDeps(steps []*Step, idMapping map[string]string, deps *[]RecipeDep) {
	for _, step := range steps {
		issueID := idMapping[step.ID]
		collectNamedRecipeDeps(step.DependsOn, issueID, idMapping, deps)
		collectNamedRecipeDeps(step.Needs, issueID, idMapping, deps)
		collectWaitRecipeDep(step, issueID, idMapping, deps)
		if len(step.Children) > 0 {
			collectRecipeDeps(step.Children, idMapping, deps)
		}
	}
}

func collectNamedRecipeDeps(names []string, issueID string, idMapping map[string]string, deps *[]RecipeDep) {
	for _, name := range names {
		depIssueID, ok := idMapping[name]
		if !ok {
			continue
		}
		*deps = append(*deps, RecipeDep{
			StepID:      issueID,
			DependsOnID: depIssueID,
			Type:        "blocks",
		})
	}
}

func collectWaitRecipeDep(step *Step, issueID string, idMapping map[string]string, deps *[]RecipeDep) {
	if step.WaitsFor == "" {
		return
	}
	waitsForSpec := ParseWaitsFor(step.WaitsFor)
	if waitsForSpec == nil {
		return
	}
	spawnerStepID := waitsForSpec.SpawnerID
	if spawnerStepID == "" && len(step.Needs) > 0 {
		spawnerStepID = step.Needs[0]
	}
	if spawnerStepID == "" {
		return
	}
	spawnerIssueID, ok := idMapping[spawnerStepID]
	if !ok {
		return
	}
	metadata := fmt.Sprintf(`{"gate":%q}`, waitsForSpec.Gate)
	*deps = append(*deps, RecipeDep{
		StepID:      issueID,
		DependsOnID: spawnerIssueID,
		Type:        "waits-for",
		Metadata:    metadata,
	})
}
