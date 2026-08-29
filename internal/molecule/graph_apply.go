package molecule

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/formula"
)

// graphApplyEnabled controls whether Instantiate uses the GraphApplyStore
// batch path. When false, falls back to sequential bead creation.
// Set by the daemon config loader from [daemon] formula_v2.
//
// Stored as atomic.Bool so config reload can race safely with in-flight
// instantiation. Each instantiate call snapshots the value once via
// IsGraphApplyEnabled.
var graphApplyEnabled atomic.Bool

// SetGraphApplyEnabled sets the graph-apply batch instantiation flag. Safe
// for concurrent use with IsGraphApplyEnabled; intended for the daemon
// config loader and tests.
func SetGraphApplyEnabled(v bool) {
	graphApplyEnabled.Store(v)
}

// IsGraphApplyEnabled reports whether graph-apply batch instantiation is
// allowed. Safe for concurrent use.
func IsGraphApplyEnabled() bool {
	return graphApplyEnabled.Load()
}

func graphApplyTracef(format string, args ...any) {
	path := os.Getenv("GC_SLING_TRACE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()                                                                                    //nolint:errcheck // best-effort trace log
	fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339Nano), fmt.Sprintf(format, args...)) //nolint:errcheck
}

func instantiateViaGraphApply(ctx context.Context, applier beads.GraphApplyStore, recipe *formula.Recipe, opts Options) (*Result, error) {
	graphApplyTracef("graph-apply enter recipe=%s applier=%T", recipe.Name, applier)
	plan, graphWorkflow, rootKey, err := buildRecipeApplyPlan(recipe, opts)
	if err != nil {
		graphApplyTracef("graph-apply plan-error recipe=%s err=%v", recipe.Name, err)
		return nil, err
	}
	applied, err := applier.ApplyGraphPlan(ctx, plan)
	if err != nil {
		graphApplyTracef("graph-apply apply-error recipe=%s err=%v", recipe.Name, err)
		return nil, err
	}
	if err := beads.ValidateGraphApplyResult(plan, applied); err != nil {
		graphApplyTracef("graph-apply validate-error recipe=%s err=%v", recipe.Name, err)
		return nil, err
	}
	graphApplyTracef("graph-apply applied recipe=%s nodes=%d", recipe.Name, len(applied.IDs))
	rootID := applied.IDs[rootKey]
	if rootID == "" {
		return nil, fmt.Errorf("graph apply result missing root ID for %q", rootKey)
	}
	return &Result{
		RootID:        rootID,
		GraphWorkflow: graphWorkflow,
		IDMapping:     applied.IDs,
		Created:       len(applied.IDs),
	}, nil
}

func instantiateFragmentViaGraphApply(ctx context.Context, store beads.Store, applier beads.GraphApplyStore, recipe *formula.FragmentRecipe, opts FragmentOptions) (*FragmentResult, error) {
	graphApplyTracef("graph-apply fragment-enter root=%s applier=%T", opts.RootID, applier)
	plan, err := buildFragmentApplyPlan(store, recipe, opts)
	if err != nil {
		graphApplyTracef("graph-apply fragment-plan-error root=%s err=%v", opts.RootID, err)
		return nil, err
	}
	applied, err := applier.ApplyGraphPlan(ctx, plan)
	if err != nil {
		graphApplyTracef("graph-apply fragment-apply-error root=%s err=%v", opts.RootID, err)
		return nil, err
	}
	if err := beads.ValidateGraphApplyResult(plan, applied); err != nil {
		graphApplyTracef("graph-apply fragment-validate-error root=%s err=%v", opts.RootID, err)
		return nil, err
	}
	graphApplyTracef("graph-apply fragment-applied root=%s nodes=%d", opts.RootID, len(applied.IDs))
	return &FragmentResult{
		IDMapping: applied.IDs,
		Created:   len(applied.IDs),
	}, nil
}

func buildRecipeApplyPlan(recipe *formula.Recipe, opts Options) (*beads.GraphApplyPlan, bool, string, error) {
	if recipe == nil {
		return nil, false, "", fmt.Errorf("recipe is nil")
	}
	if len(recipe.Steps) == 0 {
		return nil, false, "", fmt.Errorf("recipe %q has no steps", recipe.Name)
	}

	vars := applyVarDefaults(opts.Vars, recipe.Vars)
	priorityOverride := clonePriority(opts.PriorityOverride)
	graphWorkflow := len(recipe.Steps) > 0 && recipe.Steps[0].Metadata["gc.kind"] == "workflow"
	rootKey := recipe.Steps[0].ID
	rootIncluded := false

	plan := &beads.GraphApplyPlan{
		CommitMessage: fmt.Sprintf("gc: instantiate %s", recipe.Name),
		Nodes:         make([]beads.GraphApplyNode, 0, len(recipe.Steps)),
		Edges:         make([]beads.GraphApplyEdge, 0, len(recipe.Deps)),
	}

	nodes, rootIncluded, err := buildRecipeApplyNodes(recipe, opts, vars, priorityOverride, graphWorkflow, rootKey)
	if err != nil {
		return nil, false, "", err
	}
	plan.Nodes = nodes
	if !rootIncluded {
		return nil, false, "", fmt.Errorf("recipe %q root step was not included", recipe.Name)
	}

	appendRecipeApplyEdges(plan, recipe.Deps, recipeApplyIncludedNodes(plan.Nodes))
	appendRecipeWorkflowEdges(plan, graphWorkflow, rootKey)

	return plan, graphWorkflow, rootKey, nil
}

func buildRecipeApplyNodes(recipe *formula.Recipe, opts Options, vars map[string]string, priorityOverride *int, graphWorkflow bool, rootKey string) ([]beads.GraphApplyNode, bool, error) {
	nodes := make([]beads.GraphApplyNode, 0, len(recipe.Steps))
	rootIncluded := false
	for i, step := range recipe.Steps {
		if recipe.RootOnly && i > 0 {
			break
		}
		node, err := buildRecipeApplyNode(step, opts, vars, priorityOverride, graphWorkflow, rootKey)
		if err != nil {
			return nil, false, err
		}
		if step.IsRoot {
			rootIncluded = true
		}
		nodes = append(nodes, node)
	}
	return nodes, rootIncluded, nil
}

func buildRecipeApplyNode(step formula.RecipeStep, opts Options, vars map[string]string, priorityOverride *int, graphWorkflow bool, rootKey string) (beads.GraphApplyNode, error) {
	node, err := recipeStepToGraphNode(step, vars, priorityOverride)
	if err != nil {
		return beads.GraphApplyNode{}, err
	}
	if opts.DeferAssignees {
		deferGraphNodeRouting(&node)
	}
	if step.IsRoot {
		configureRecipeRootNode(&node, step, opts, vars)
	} else {
		configureRecipeChildNode(&node, step, graphWorkflow, rootKey)
	}
	if err := validateGraphApplyNode(step.ID, node); err != nil {
		return beads.GraphApplyNode{}, err
	}
	return node, nil
}

func configureRecipeRootNode(node *beads.GraphApplyNode, step formula.RecipeStep, opts Options, vars map[string]string) {
	if !opts.PreserveRootType && step.Metadata["gc.kind"] != "workflow" {
		node.Type = "molecule"
	}
	if opts.Title != "" {
		node.Title = formula.Substitute(opts.Title, vars)
	}
	if opts.ParentID != "" && step.Metadata["gc.kind"] != "workflow" {
		node.ParentID = opts.ParentID
	}
	if opts.IdempotencyKey != "" {
		ensureGraphNodeMetadata(node)
		node.Metadata["idempotency_key"] = opts.IdempotencyKey
	}
}

func configureRecipeChildNode(node *beads.GraphApplyNode, step formula.RecipeStep, graphWorkflow bool, rootKey string) {
	ensureGraphNodeMetadata(node)
	if node.Metadata["gc.step_ref"] == "" {
		node.Metadata["gc.step_ref"] = step.ID
	}
	if (graphWorkflow || step.Metadata["gc.kind"] != "") && node.Metadata["gc.root_bead_id"] == "" {
		if node.MetadataRefs == nil {
			node.MetadataRefs = make(map[string]string, 1)
		}
		node.MetadataRefs["gc.root_bead_id"] = rootKey
	}
	if logicalStepID, ok := logicalRecipeStepID(step); ok {
		if node.MetadataRefs == nil {
			node.MetadataRefs = make(map[string]string, 1)
		}
		node.MetadataRefs["gc.logical_bead_id"] = logicalStepID
	}
	if node.Assignee != "" {
		node.AssignAfterCreate = true
	}
}

func validateGraphApplyNode(stepID string, node beads.GraphApplyNode) error {
	if strings.Contains(node.Title, "{{") {
		if residual := formula.CheckResidualVars(node.Title); len(residual) > 0 {
			return fmt.Errorf("step %q: bead title contains unresolved variable(s) %s — missing or misspelled --var(s)?", stepID, strings.Join(residual, ", "))
		}
	}
	return validateTimeoutMetadataVars(stepID, node.Metadata)
}

func recipeApplyIncludedNodes(nodes []beads.GraphApplyNode) map[string]bool {
	included := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		included[node.Key] = true
	}
	return included
}

func appendRecipeApplyEdges(plan *beads.GraphApplyPlan, deps []formula.RecipeDep, included map[string]bool) {
	for _, dep := range deps {
		if !included[dep.StepID] || !included[dep.DependsOnID] {
			continue
		}
		plan.Edges = append(plan.Edges, beads.GraphApplyEdge{
			FromKey:  dep.StepID,
			ToKey:    dep.DependsOnID,
			Type:     dep.Type,
			Metadata: dep.Metadata,
		})
		if dep.Type == "parent-child" {
			setNodeParentRef(plan.Nodes, dep.StepID, dep.DependsOnID, "")
		}
	}
}

func appendRecipeWorkflowEdges(plan *beads.GraphApplyPlan, graphWorkflow bool, rootKey string) {
	if !graphWorkflow || rootKey == "" {
		return
	}
	for _, node := range plan.Nodes {
		if node.Key == rootKey {
			continue
		}
		plan.Edges = append(plan.Edges, beads.GraphApplyEdge{FromKey: node.Key, ToKey: rootKey, Type: "tracks"})
	}
}

func deferGraphNodeRouting(node *beads.GraphApplyNode) {
	if node.Assignee != "" {
		ensureGraphNodeMetadata(node)
		node.Metadata[DeferredAssigneeMetadataKey] = node.Assignee
		node.Assignee = ""
		node.AssignAfterCreate = false
	}
	deferGraphNodeMetadataValue(node, "gc.routed_to", DeferredRoutedToMetadataKey)
	deferGraphNodeMetadataValue(node, "gc.execution_routed_to", DeferredExecutionRoutedToMetadataKey)
}

func deferGraphNodeMetadataValue(node *beads.GraphApplyNode, sourceKey, deferredKey string) {
	if node.Metadata == nil {
		return
	}
	if value := node.Metadata[sourceKey]; value != "" {
		node.Metadata[deferredKey] = value
		delete(node.Metadata, sourceKey)
	}
}

func ensureGraphNodeMetadata(node *beads.GraphApplyNode) {
	if node.Metadata == nil {
		node.Metadata = make(map[string]string, 1)
	}
}

func buildFragmentApplyPlan(store beads.Store, recipe *formula.FragmentRecipe, opts FragmentOptions) (*beads.GraphApplyPlan, error) {
	if recipe == nil {
		return nil, fmt.Errorf("recipe is nil")
	}
	if opts.RootID == "" {
		return nil, fmt.Errorf("fragment instantiation requires RootID")
	}
	if len(recipe.Steps) == 0 {
		return &beads.GraphApplyPlan{}, nil
	}

	existingLogicalBeadIDs, err := existingLogicalBeadIDIndex(store, opts.RootID)
	if err != nil {
		return nil, fmt.Errorf("indexing existing logical beads: %w", err)
	}
	priorityOverride := clonePriority(opts.PriorityOverride)
	if priorityOverride == nil {
		root, err := store.Get(opts.RootID)
		if err != nil {
			return nil, fmt.Errorf("loading root bead %s: %w", opts.RootID, err)
		}
		priorityOverride = clonePriority(root.Priority)
	}
	vars := applyVarDefaults(opts.Vars, recipe.Vars)
	externalDepsByStep, err := groupExternalDeps(opts.ExternalDeps)
	if err != nil {
		return nil, err
	}
	recipeParentByStep := recipeParentDeps(recipe.Deps)

	plan := &beads.GraphApplyPlan{
		CommitMessage: fmt.Sprintf("gc: instantiate fragment into %s", opts.RootID),
		Nodes:         make([]beads.GraphApplyNode, 0, len(recipe.Steps)),
		Edges:         make([]beads.GraphApplyEdge, 0, len(recipe.Deps)+len(opts.ExternalDeps)),
	}

	fragmentNodes, fragmentEdges, err := buildFragmentApplyNodes(recipe, opts, vars, priorityOverride, existingLogicalBeadIDs, externalDepsByStep, recipeParentByStep)
	if err != nil {
		return nil, err
	}
	plan.Nodes = fragmentNodes
	plan.Edges = append(plan.Edges, fragmentEdges...)

	appendFragmentRecipeEdges(plan, recipe.Deps)
	appendFragmentRootEdges(plan, opts.RootID)

	return plan, nil
}

func appendFragmentRecipeEdges(plan *beads.GraphApplyPlan, deps []formula.RecipeDep) {
	for _, dep := range deps {
		plan.Edges = append(plan.Edges, beads.GraphApplyEdge{
			FromKey:  dep.StepID,
			ToKey:    dep.DependsOnID,
			Type:     dep.Type,
			Metadata: dep.Metadata,
		})
		if dep.Type == "parent-child" {
			setNodeParentRef(plan.Nodes, dep.StepID, dep.DependsOnID, "")
		}
	}
}

func appendFragmentRootEdges(plan *beads.GraphApplyPlan, rootID string) {
	for _, node := range plan.Nodes {
		plan.Edges = append(plan.Edges, beads.GraphApplyEdge{FromKey: node.Key, ToID: rootID, Type: "tracks"})
	}
}

func buildFragmentApplyNodes(
	recipe *formula.FragmentRecipe,
	opts FragmentOptions,
	vars map[string]string,
	priorityOverride *int,
	existingLogicalBeadIDs map[string]string,
	externalDepsByStep map[string][]ExternalDep,
	recipeParentByStep map[string]string,
) ([]beads.GraphApplyNode, []beads.GraphApplyEdge, error) {
	ctx := fragmentApplyNodeContext{
		rootID:                 opts.RootID,
		vars:                   vars,
		priorityOverride:       priorityOverride,
		existingLogicalBeadIDs: existingLogicalBeadIDs,
		externalDepsByStep:     externalDepsByStep,
		recipeParentByStep:     recipeParentByStep,
	}
	nodes := make([]beads.GraphApplyNode, 0, len(recipe.Steps))
	edges := make([]beads.GraphApplyEdge, 0, len(externalDepsByStep))
	for _, step := range recipe.Steps {
		node, nodeEdges, err := buildFragmentApplyNode(step, ctx)
		if err != nil {
			return nil, nil, err
		}
		nodes = append(nodes, node)
		edges = append(edges, nodeEdges...)
	}
	return nodes, edges, nil
}

type fragmentApplyNodeContext struct {
	rootID                 string
	vars                   map[string]string
	priorityOverride       *int
	existingLogicalBeadIDs map[string]string
	externalDepsByStep     map[string][]ExternalDep
	recipeParentByStep     map[string]string
}

func buildFragmentApplyNode(step formula.RecipeStep, ctx fragmentApplyNodeContext) (beads.GraphApplyNode, []beads.GraphApplyEdge, error) {
	node, err := recipeStepToGraphNode(step, ctx.vars, ctx.priorityOverride)
	if err != nil {
		return beads.GraphApplyNode{}, nil, err
	}
	ensureGraphNodeMetadata(&node)
	if node.Metadata["gc.step_ref"] == "" {
		node.Metadata["gc.step_ref"] = step.ID
	}
	node.Metadata["gc.root_bead_id"] = ctx.rootID
	configureFragmentLogicalID(&node, step, ctx.existingLogicalBeadIDs)
	if node.Assignee != "" {
		node.AssignAfterCreate = true
	}
	edges := fragmentExternalEdges(&node, step, ctx.externalDepsByStep[step.ID], ctx.recipeParentByStep)
	if err := validateGraphApplyNode(step.ID, node); err != nil {
		return beads.GraphApplyNode{}, nil, err
	}
	return node, edges, nil
}

func configureFragmentLogicalID(node *beads.GraphApplyNode, step formula.RecipeStep, existing map[string]string) {
	logicalStepID, ok := logicalRecipeStepID(step)
	if !ok {
		return
	}
	if existingLogicalBeadID := existing[logicalStepID]; existingLogicalBeadID != "" {
		node.Metadata["gc.logical_bead_id"] = existingLogicalBeadID
		return
	}
	if node.MetadataRefs == nil {
		node.MetadataRefs = make(map[string]string, 1)
	}
	node.MetadataRefs["gc.logical_bead_id"] = logicalStepID
}

func fragmentExternalEdges(node *beads.GraphApplyNode, step formula.RecipeStep, deps []ExternalDep, recipeParentByStep map[string]string) []beads.GraphApplyEdge {
	edges := make([]beads.GraphApplyEdge, 0, len(deps))
	for _, dep := range deps {
		if dep.Type == "parent-child" && recipeParentByStep[step.ID] != "" {
			continue
		}
		if dep.Type == "parent-child" {
			node.ParentID = dep.DependsOnID
		}
		edges = append(edges, beads.GraphApplyEdge{FromKey: step.ID, ToID: dep.DependsOnID, Type: dep.Type})
	}
	return edges
}

func recipeStepToGraphNode(step formula.RecipeStep, vars map[string]string, priorityOverride *int) (beads.GraphApplyNode, error) { //nolint:unparam // error return reserved for future validation
	b := stepToBead(step, vars, priorityOverride)
	return beads.GraphApplyNode{
		Key:         step.ID,
		Title:       b.Title,
		Type:        b.Type,
		Priority:    clonePriority(b.Priority),
		Description: b.Description,
		Assignee:    b.Assignee,
		From:        b.From,
		Labels:      slices.Clone(b.Labels),
		Metadata:    maps.Clone(b.Metadata),
	}, nil
}

func setNodeParentRef(nodes []beads.GraphApplyNode, stepID, parentKey, parentID string) {
	for i := range nodes {
		if nodes[i].Key != stepID {
			continue
		}
		if parentKey != "" {
			nodes[i].ParentKey = parentKey
			nodes[i].ParentID = ""
		}
		if parentID != "" {
			nodes[i].ParentID = parentID
		}
		return
	}
}
