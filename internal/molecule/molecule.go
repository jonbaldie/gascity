// Package molecule instantiates compiled formula recipes as bead molecules
// in a Store. It composes the formula compilation layer (Layer 2) with the
// bead store (Layer 1) to implement Gas City's mechanism #7.
//
// The primary entry points are Cook (compile + instantiate) and Instantiate
// (instantiate a pre-compiled Recipe).
package molecule

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/formula"
)

// Options configures molecule instantiation.
type Options struct {
	// Title overrides the root bead's title. If empty, the formula's
	// default title (or {{title}} placeholder after substitution) is used.
	Title string

	// Vars provides variable values for {{placeholder}} substitution in
	// titles, descriptions, and notes. Formula defaults are applied first;
	// these values take precedence.
	Vars map[string]string

	// ParentID attaches the molecule to an existing bead. When set, the
	// root bead's ParentID is set to this value.
	ParentID string

	// IdempotencyKey is set as metadata on the root bead atomically with
	// creation. Used by the convergence loop to prevent duplicate wisps
	// on crash-retry.
	IdempotencyKey string

	// PriorityOverride forces every created bead to use the given priority.
	// When nil, each step's compiled priority is used.
	PriorityOverride *int

	// PreserveRootType keeps the root bead's declared type instead of
	// coercing legacy non-workflow roots to molecule containers. Attach uses
	// this for executable sub-DAG roots such as retry attempts.
	PreserveRootType bool

	// DeferAssignees creates assignable beads without an assignee and stores
	// the intended assignee in metadata for later activation.
	DeferAssignees bool
}

const (
	// DeferredAssigneeMetadataKey stores an assignee withheld during speculative
	// molecule creation. Activating the molecule restores the value as Assignee.
	DeferredAssigneeMetadataKey = "gc.deferred_assignee"

	// DeferredRoutedToMetadataKey stores gc.routed_to withheld during
	// speculative molecule creation.
	DeferredRoutedToMetadataKey = "gc.deferred_routed_to"

	// DeferredExecutionRoutedToMetadataKey stores gc.execution_routed_to withheld
	// during speculative molecule creation.
	DeferredExecutionRoutedToMetadataKey = "gc.deferred_execution_routed_to"

	// DeferredTypeMetadataKey stores the bead type withheld during speculative
	// molecule creation. Speculative actionable work is created as a ready-
	// excluded type and restored on activation.
	DeferredTypeMetadataKey = "gc.deferred_type"
)

// FragmentOptions configures instantiation of a rootless recipe fragment into
// an existing workflow root.
type FragmentOptions struct {
	// RootID is the existing workflow root bead ID to stamp onto all created
	// beads as gc.root_bead_id.
	RootID string

	// Vars provides variable values for {{placeholder}} substitution.
	Vars map[string]string

	// ExternalDeps wires fragment steps to already-existing bead IDs.
	// These deps are embedded at create time so readiness and assignment are
	// correct before the fragment becomes visible to workers.
	ExternalDeps []ExternalDep

	// PriorityOverride forces every created bead to use the given priority.
	// When nil, the existing workflow root's priority is inherited.
	PriorityOverride *int
}

// ExternalDep binds a fragment step to an already-existing bead.
type ExternalDep struct {
	StepID      string
	DependsOnID string
	Type        string
}

// Result holds the outcome of molecule instantiation.
type Result struct {
	// RootID is the store-assigned ID of the root bead.
	RootID string

	// GraphWorkflow reports whether the instantiated recipe root is a graph-first
	// workflow head instead of a legacy molecule root.
	GraphWorkflow bool

	// IDMapping maps recipe step IDs to store-assigned bead IDs.
	IDMapping map[string]string

	// Created is the total number of beads created.
	Created int
}

// FragmentResult reports the outcome of fragment instantiation.
type FragmentResult struct {
	IDMapping map[string]string
	Created   int
}

// Cook compiles a formula by name and instantiates it as a molecule.
// This is the convenience wrapper that most callers should use.
func Cook(ctx context.Context, store beads.Store, formulaName string, searchPaths []string, opts Options) (*Result, error) {
	compileVars := opts.Vars
	if compileVars == nil {
		compileVars = map[string]string{}
	}
	recipe, err := formula.CompileWithoutRuntimeVarValidation(ctx, formulaName, searchPaths, compileVars)
	if err != nil {
		return nil, fmt.Errorf("compiling formula %q: %w", formulaName, err)
	}
	if err := ValidateRecipeRuntimeVars(recipe, opts); err != nil {
		return nil, err
	}
	return Instantiate(ctx, store, recipe, opts)
}

// CookOn compiles a formula and attaches it to an existing bead.
// Shorthand for Cook with opts.ParentID set.
func CookOn(ctx context.Context, store beads.Store, formulaName string, searchPaths []string, opts Options) (*Result, error) {
	if opts.ParentID == "" {
		return nil, fmt.Errorf("CookOn requires Options.ParentID")
	}
	return Cook(ctx, store, formulaName, searchPaths, opts)
}

// AttachOptions configures graph-attach mode for late-bound DAG expansion.
type AttachOptions struct {
	// Title overrides the sub-DAG root bead's title.
	Title string

	// Vars provides variable values for {{placeholder}} substitution.
	Vars map[string]string

	// IdempotencyKey prevents duplicate Attach calls. If non-empty, Attach
	// checks for an existing sub-DAG root with this key before creating beads.
	// Stored as gc.idempotency_key on the sub-DAG root bead.
	IdempotencyKey string

	// ExpectedEpoch enables optimistic concurrency control. If > 0, Attach
	// reads gc.control_epoch from the attach bead and aborts with
	// ErrEpochConflict if it doesn't match. On success, the epoch is
	// incremented atomically with the dep wiring.
	//
	// Callers should always use IdempotencyKey together with ExpectedEpoch
	// to ensure crash-recovery correctness.
	ExpectedEpoch int
}

// ErrEpochConflict is returned when AttachOptions.ExpectedEpoch does not match
// the attach bead's gc.control_epoch. This indicates another processor already
// advanced the control bead.
var ErrEpochConflict = errors.New("attach epoch conflict")

// AttachResult holds the outcome of a graph-attach operation.
type AttachResult struct {
	// RootID is the store-assigned ID of the sub-DAG root bead.
	RootID string

	// WorkflowRootID is the gc.root_bead_id inherited from the parent workflow.
	WorkflowRootID string

	// Created is the total number of beads created in the sub-DAG.
	Created int

	// IDMapping maps recipe step IDs to store-assigned bead IDs.
	IDMapping map[string]string

	// Duplicate is true when IdempotencyKey matched an existing sub-DAG.
	// RootID and IDMapping are populated from the existing sub-DAG.
	Duplicate bool
}

// Attach grafts a compiled recipe as a sub-DAG onto an existing workflow bead.
// The attach bead gains a blocking dependency on the sub-DAG root, preventing
// it from closing until the sub-DAG completes. All sub-DAG beads inherit the
// parent workflow's gc.root_bead_id.
//
// This is the core primitive for late-bound DAG expansion — any agent, script,
// or workflow step can call it to expand a bead into a sub-workflow at runtime.
//
// NOTE: Attach mutates the input recipe's Steps metadata in-place, stamping
// gc.root_bead_id, gc.root_store_ref, and gc.idempotency_key onto steps.
// Callers must not reuse the recipe after calling Attach.
//
// Idempotency: if IdempotencyKey is set and a sub-DAG root with that key
// already exists under the attach bead's workflow, the existing result is
// returned with Duplicate=true and no new beads are created.
//
// Fencing: if ExpectedEpoch is set, Attach verifies the attach bead's
// gc.control_epoch matches before proceeding. On success, the epoch is
// incremented. This prevents concurrent processors from spawning duplicate
// attempts.
func Attach(ctx context.Context, store beads.Store, recipe *formula.Recipe, attachBeadID string, opts AttachOptions) (*AttachResult, error) {
	if err := validateAttachInput(recipe, attachBeadID); err != nil {
		return nil, err
	}

	parentBead, rootBeadID, rootStoreRef, err := attachParent(store, attachBeadID)
	if err != nil {
		return nil, err
	}

	// Idempotency is checked before epoch fencing so crash retries with stale
	// epochs still return an existing result.
	existing, err := attachExisting(store, rootBeadID, attachBeadID, opts.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	result, err := instantiateAttach(ctx, store, recipe, opts, parentBead, rootBeadID, rootStoreRef)
	if err != nil {
		return nil, err
	}

	if err := finishAttach(store, attachBeadID, result.RootID, opts.ExpectedEpoch); err != nil {
		return nil, err
	}

	return &AttachResult{
		RootID:         result.RootID,
		WorkflowRootID: rootBeadID,
		Created:        result.Created,
		IDMapping:      result.IDMapping,
	}, nil
}

func instantiateAttach(ctx context.Context, store beads.Store, recipe *formula.Recipe, opts AttachOptions, parentBead beads.Bead, rootBeadID, rootStoreRef string) (*Result, error) {
	if err := verifyAttachEpoch(parentBead, opts.ExpectedEpoch); err != nil {
		return nil, err
	}
	if err := ValidateRecipeRuntimeVars(recipe, Options{Title: opts.Title, Vars: opts.Vars}); err != nil {
		return nil, fmt.Errorf("validate runtime vars: %w", err)
	}
	stampAttachMetadata(recipe, rootBeadID, rootStoreRef, opts.IdempotencyKey)
	result, err := Instantiate(ctx, store, recipe, Options{
		Title:            opts.Title,
		Vars:             opts.Vars,
		PriorityOverride: clonePriority(parentBead.Priority),
		PreserveRootType: true,
	})
	if err != nil {
		return nil, fmt.Errorf("instantiate: %w", err)
	}
	return result, nil
}

func validateAttachInput(recipe *formula.Recipe, attachBeadID string) error {
	if recipe == nil {
		return fmt.Errorf("recipe is nil")
	}
	if attachBeadID == "" {
		return fmt.Errorf("attach bead ID is required")
	}
	return nil
}

func attachParent(store beads.Store, attachBeadID string) (beads.Bead, string, string, error) {
	parentBead, err := store.Get(attachBeadID)
	if err != nil {
		return beads.Bead{}, "", "", fmt.Errorf("attach bead %s: %w", attachBeadID, err)
	}
	rootBeadID := parentBead.Metadata["gc.root_bead_id"]
	if rootBeadID == "" {
		rootBeadID = attachBeadID
	}
	return parentBead, rootBeadID, parentBead.Metadata["gc.root_store_ref"], nil
}

func attachExisting(store beads.Store, rootBeadID, attachBeadID, key string) (*AttachResult, error) {
	if key == "" {
		return nil, nil
	}
	existing, err := findExistingAttach(store, rootBeadID, attachBeadID, key)
	if err != nil {
		return nil, fmt.Errorf("idempotency check: %w", err)
	}
	return existing, nil
}

func verifyAttachEpoch(parentBead beads.Bead, expectedEpoch int) error {
	if expectedEpoch <= 0 {
		return nil
	}
	currentEpoch := 0
	if raw := parentBead.Metadata["gc.control_epoch"]; raw != "" {
		currentEpoch, _ = strconv.Atoi(raw)
	}
	if currentEpoch != expectedEpoch {
		return ErrEpochConflict
	}
	return nil
}

func stampAttachMetadata(recipe *formula.Recipe, rootBeadID, rootStoreRef, idempotencyKey string) {
	for i := range recipe.Steps {
		if recipe.Steps[i].Metadata == nil {
			recipe.Steps[i].Metadata = make(map[string]string)
		}
		recipe.Steps[i].Metadata["gc.root_bead_id"] = rootBeadID
		if rootStoreRef != "" {
			recipe.Steps[i].Metadata["gc.root_store_ref"] = rootStoreRef
		}
	}
	if idempotencyKey == "" || len(recipe.Steps) == 0 {
		return
	}
	if recipe.Steps[0].Metadata == nil {
		recipe.Steps[0].Metadata = make(map[string]string)
	}
	recipe.Steps[0].Metadata["gc.idempotency_key"] = idempotencyKey
}

func finishAttach(store beads.Store, attachBeadID, rootID string, expectedEpoch int) error {
	if err := store.DepAdd(attachBeadID, rootID, "blocks"); err != nil {
		return fmt.Errorf("dep %s -> %s: %w", attachBeadID, rootID, err)
	}
	if expectedEpoch <= 0 {
		return nil
	}
	nextEpoch := strconv.Itoa(expectedEpoch + 1)
	if err := store.SetMetadata(attachBeadID, "gc.control_epoch", nextEpoch); err != nil {
		return fmt.Errorf("incrementing epoch on %s: %w", attachBeadID, err)
	}
	return nil
}

// findExistingAttach checks if a sub-DAG root with the given idempotency key
// already exists in the workflow. Returns nil if not found.
func findExistingAttach(store beads.Store, rootBeadID, attachBeadID, key string) (*AttachResult, error) {
	all, err := store.List(beads.ListQuery{
		Metadata: map[string]string{
			"gc.idempotency_key": key,
			"gc.root_bead_id":    rootBeadID,
		},
	})
	if err != nil {
		return nil, err
	}
	for _, b := range all {
		if !matchesExistingAttach(b, key, rootBeadID) {
			continue
		}
		if err := ensureAttachDependency(store, attachBeadID, b.ID); err != nil {
			return nil, err
		}
		return &AttachResult{
			RootID:         b.ID,
			WorkflowRootID: rootBeadID,
			Duplicate:      true,
		}, nil
	}
	return nil, nil
}

func matchesExistingAttach(bead beads.Bead, key, rootBeadID string) bool {
	return bead.Metadata["gc.idempotency_key"] == key && bead.Metadata["gc.root_bead_id"] == rootBeadID
}

func ensureAttachDependency(store beads.Store, attachBeadID, rootID string) error {
	deps, err := store.DepList(attachBeadID, "down")
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if dep.DependsOnID == rootID && dep.Type == "blocks" {
			return nil
		}
	}
	return store.DepAdd(attachBeadID, rootID, "blocks")
}

// Instantiate creates beads from a pre-compiled Recipe. Use this when
// you need to inspect or modify the Recipe before instantiation.
//
// Steps are created in order (root first, then children depth-first).
// Dependencies are wired after all beads exist. On partial failure,
// already-created beads are marked with "molecule_failed" metadata
// for cleanup.
func Instantiate(ctx context.Context, store beads.Store, recipe *formula.Recipe, opts Options) (*Result, error) {
	_ = ctx // reserved for future cancellation support

	if recipe == nil {
		return nil, fmt.Errorf("recipe is nil")
	}
	if len(recipe.Steps) == 0 {
		return nil, fmt.Errorf("recipe %q has no steps", recipe.Name)
	}
	if !opts.DeferAssignees && IsGraphApplyEnabled() {
		if applier, ok := store.(beads.GraphApplyStore); ok {
			return instantiateViaGraphApply(ctx, applier, recipe, opts)
		}
		graphApplyTracef("graph-apply unavailable recipe=%s store=%T", recipe.Name, store)
	}

	// Merge variable defaults from recipe with caller-provided vars.
	vars := applyVarDefaults(opts.Vars, recipe.Vars)
	priorityOverride := clonePriority(opts.PriorityOverride)
	state := newInstantiateState(recipe)
	if err := instantiateSteps(store, recipe, vars, priorityOverride, opts, state); err != nil {
		return nil, err
	}
	if err := wireInstantiateDependencies(store, recipe, state); err != nil {
		return nil, err
	}
	if err := assignInstantiateAssignees(store, state); err != nil {
		return nil, err
	}

	return &Result{
		RootID:        firstCreatedID(state.createdIDs),
		GraphWorkflow: state.graphWorkflow,
		IDMapping:     state.idMapping,
		Created:       len(state.createdIDs),
	}, nil
}

type instantiateState struct {
	idMapping           map[string]string
	createdParentByStep map[string]string
	createdIDs          []string
	embeddedDeps        map[string]bool
	pendingAssignees    map[string]string
	graphWorkflow       bool
	rootStepID          string
}

func newInstantiateState(recipe *formula.Recipe) *instantiateState {
	return &instantiateState{
		idMapping:           make(map[string]string, len(recipe.Steps)),
		createdParentByStep: make(map[string]string, len(recipe.Steps)),
		embeddedDeps:        make(map[string]bool),
		pendingAssignees:    make(map[string]string),
		graphWorkflow:       recipe.Steps[0].Metadata["gc.kind"] == "workflow",
		rootStepID:          recipe.Steps[0].ID,
	}
}

func instantiateSteps(store beads.Store, recipe *formula.Recipe, vars map[string]string, priorityOverride *int, opts Options, state *instantiateState) error {
	for i, step := range recipe.Steps {
		if recipe.RootOnly && i > 0 {
			break
		}
		if err := instantiateStep(store, recipe, step, vars, priorityOverride, opts, state); err != nil {
			return err
		}
	}
	return nil
}

func instantiateStep(store beads.Store, recipe *formula.Recipe, step formula.RecipeStep, vars map[string]string, priorityOverride *int, opts Options, state *instantiateState) error {
	b := stepToBead(step, vars, priorityOverride)
	if opts.DeferAssignees {
		deferBeadRouting(&b)
	}
	hasFutureBlocker := embedInstantiateDeps(&b, step.ID, recipe.Deps, state)
	if step.IsRoot {
		prepareInstantiateRoot(&b, recipe, step, vars, opts)
	} else {
		prepareInstantiateChild(&b, recipe, step, hasFutureBlocker, state)
	}
	if err := validateInstantiateBead(step.ID, b); err != nil {
		markFailed(store, state.createdIDs)
		return err
	}
	created, err := store.Create(b)
	if err != nil {
		markFailed(store, state.createdIDs)
		return fmt.Errorf("creating bead for step %q: %w", step.ID, err)
	}
	state.idMapping[step.ID] = created.ID
	state.createdParentByStep[step.ID] = created.ParentID
	state.createdIDs = append(state.createdIDs, created.ID)
	return nil
}

func embedInstantiateDeps(b *beads.Bead, stepID string, deps []formula.RecipeDep, state *instantiateState) bool {
	hasFutureBlocker := false
	for _, dep := range deps {
		if dep.StepID != stepID || dep.Type == "parent-child" {
			continue
		}
		dependsOnBeadID, ok := state.idMapping[dep.DependsOnID]
		if !ok || dependsOnBeadID == "" {
			hasFutureBlocker = true
			continue
		}
		b.Needs = appendBeadNeed(b.Needs, dep.Type, dependsOnBeadID)
		state.embeddedDeps[dependencyKey(dep)] = true
	}
	return hasFutureBlocker
}

func appendBeadNeed(needs []string, depType, beadID string) []string {
	if depType == "blocks" {
		return append(needs, beadID)
	}
	return append(needs, depType+":"+beadID)
}

func dependencyKey(dep formula.RecipeDep) string {
	return dep.StepID + "|" + dep.DependsOnID + "|" + dep.Type
}

func prepareInstantiateRoot(b *beads.Bead, recipe *formula.Recipe, step formula.RecipeStep, vars map[string]string, opts Options) {
	if !opts.PreserveRootType && step.Metadata["gc.kind"] != "workflow" {
		b.Type = "molecule"
	}
	b.Ref = recipe.Name
	if opts.Title != "" {
		b.Title = formula.Substitute(opts.Title, vars)
	}
	if opts.ParentID != "" && step.Metadata["gc.kind"] != "workflow" {
		b.ParentID = opts.ParentID
	}
	if opts.IdempotencyKey != "" {
		ensureBeadMetadataWithCapacity(b, 1)
		b.Metadata["idempotency_key"] = opts.IdempotencyKey
	}
}

func prepareInstantiateChild(b *beads.Bead, recipe *formula.Recipe, step formula.RecipeStep, hasFutureBlocker bool, state *instantiateState) {
	if parentStepID := instantiateParentStepID(recipe.Deps, step.ID); parentStepID != "" {
		b.ParentID = state.idMapping[parentStepID]
	}
	b.Ref = step.ID
	ensureBeadMetadataWithCapacity(b, 1)
	if b.Metadata["gc.step_ref"] == "" {
		b.Metadata["gc.step_ref"] = step.ID
	}
	stampInstantiateRootID(b, step, state)
	stampInstantiateLogicalID(b, step, state)
	deferInstantiateAssignee(b, step.ID, hasFutureBlocker, state)
}

func instantiateParentStepID(deps []formula.RecipeDep, stepID string) string {
	for _, dep := range deps {
		if dep.StepID == stepID && dep.Type == "parent-child" {
			return dep.DependsOnID
		}
	}
	return ""
}

func ensureBeadMetadataWithCapacity(b *beads.Bead, extra int) {
	if b.Metadata == nil {
		b.Metadata = make(map[string]string, extra)
	}
}

func stampInstantiateRootID(b *beads.Bead, step formula.RecipeStep, state *instantiateState) {
	if !state.graphWorkflow && step.Metadata["gc.kind"] == "" {
		return
	}
	if b.Metadata["gc.root_bead_id"] == "" {
		if rootBeadID := state.idMapping[state.rootStepID]; rootBeadID != "" {
			b.Metadata["gc.root_bead_id"] = rootBeadID
		}
	}
}

func stampInstantiateLogicalID(b *beads.Bead, step formula.RecipeStep, state *instantiateState) {
	logicalStepID, ok := logicalRecipeStepID(step)
	if !ok {
		return
	}
	logicalBeadID, exists := state.idMapping[logicalStepID]
	if !exists {
		return
	}
	ensureBeadMetadataWithCapacity(b, 1)
	b.Metadata["gc.logical_bead_id"] = logicalBeadID
}

func deferInstantiateAssignee(b *beads.Bead, stepID string, hasFutureBlocker bool, state *instantiateState) {
	if !state.graphWorkflow || b.Assignee == "" || !hasFutureBlocker {
		return
	}
	state.pendingAssignees[stepID] = b.Assignee
	b.Assignee = ""
}

func validateInstantiateBead(stepID string, b beads.Bead) error {
	if strings.Contains(b.Title, "{{") {
		if residual := formula.CheckResidualVars(b.Title); len(residual) > 0 {
			return fmt.Errorf("step %q: bead title contains unresolved variable(s) %s — missing or misspelled --var(s)?", stepID, strings.Join(residual, ", "))
		}
	}
	return validateTimeoutMetadataVars(stepID, b.Metadata)
}

func wireInstantiateDependencies(store beads.Store, recipe *formula.Recipe, state *instantiateState) error {
	if recipe.RootOnly {
		return nil
	}
	for _, dep := range recipe.Deps {
		if err := wireInstantiateDependency(store, dep, state); err != nil {
			return err
		}
	}
	return nil
}

func wireInstantiateDependency(store beads.Store, dep formula.RecipeDep, state *instantiateState) error {
	fromID, fromOK := state.idMapping[dep.StepID]
	toID, toOK := state.idMapping[dep.DependsOnID]
	if !fromOK || !toOK || state.embeddedDeps[dependencyKey(dep)] {
		return nil
	}
	if dep.Type == "parent-child" && state.createdParentByStep[dep.StepID] != toID {
		parentID := toID
		if err := store.Update(fromID, beads.UpdateOpts{ParentID: &parentID}); err != nil {
			markFailed(store, state.createdIDs)
			return fmt.Errorf("setting parent for dep %s->%s: %w", dep.StepID, dep.DependsOnID, err)
		}
		state.createdParentByStep[dep.StepID] = toID
	}
	if err := store.DepAdd(fromID, toID, dep.Type); err != nil {
		markFailed(store, state.createdIDs)
		return fmt.Errorf("wiring dep %s->%s: %w", dep.StepID, dep.DependsOnID, err)
	}
	return nil
}

func assignInstantiateAssignees(store beads.Store, state *instantiateState) error {
	if !state.graphWorkflow {
		return nil
	}
	for stepID, assignee := range state.pendingAssignees {
		if assignee == "" {
			continue
		}
		beadID, ok := state.idMapping[stepID]
		if !ok || beadID == "" {
			continue
		}
		if err := store.Update(beadID, beads.UpdateOpts{Assignee: &assignee}); err != nil {
			markFailed(store, state.createdIDs)
			return fmt.Errorf("assigning graph step %q: %w", stepID, err)
		}
	}
	return nil
}

func firstCreatedID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// InstantiateFragment creates beads from a rootless recipe fragment and stamps
// them onto an existing workflow root.
func InstantiateFragment(ctx context.Context, store beads.Store, recipe *formula.FragmentRecipe, opts FragmentOptions) (*FragmentResult, error) {
	_ = ctx

	if err := validateFragmentInput(recipe, opts.RootID); err != nil {
		return nil, err
	}
	if len(recipe.Steps) == 0 {
		return &FragmentResult{IDMapping: map[string]string{}}, nil
	}
	priorityOverride, err := fragmentPriority(store, opts)
	if err != nil {
		return nil, err
	}
	if IsGraphApplyEnabled() {
		if applier, ok := store.(beads.GraphApplyStore); ok {
			opts.PriorityOverride = priorityOverride
			return instantiateFragmentViaGraphApply(ctx, store, applier, recipe, opts)
		}
		graphApplyTracef("graph-apply fragment-unavailable root=%s store=%T", opts.RootID, store)
	}
	return instantiateFragmentDAG(store, recipe, opts, priorityOverride)
}

func instantiateFragmentDAG(store beads.Store, recipe *formula.FragmentRecipe, opts FragmentOptions, priorityOverride *int) (*FragmentResult, error) {
	vars := applyVarDefaults(opts.Vars, recipe.Vars)
	existingLogicalBeadIDs, err := existingLogicalBeadIDIndex(store, opts.RootID)
	if err != nil {
		return nil, fmt.Errorf("indexing existing logical beads: %w", err)
	}
	externalDepsByStep, err := groupExternalDeps(opts.ExternalDeps)
	if err != nil {
		return nil, err
	}
	recipeParentByStep := recipeParentDeps(recipe.Deps)
	state := newFragmentState(recipe)
	steps := fragmentInstantiation{
		store:                  store,
		recipe:                 recipe,
		vars:                   vars,
		priorityOverride:       priorityOverride,
		rootID:                 opts.RootID,
		externalDepsByStep:     externalDepsByStep,
		recipeParentByStep:     recipeParentByStep,
		existingLogicalBeadIDs: existingLogicalBeadIDs,
		state:                  state,
	}
	if err := instantiateFragmentSteps(&steps); err != nil {
		return nil, err
	}
	if err := wireFragmentDependencies(store, recipe, state); err != nil {
		return nil, err
	}
	if err := wireExternalFragmentDependencies(store, externalDepsByStep, recipeParentByStep, state); err != nil {
		return nil, err
	}
	if err := assignFragmentAssignees(store, state); err != nil {
		return nil, err
	}

	return &FragmentResult{
		IDMapping: state.idMapping,
		Created:   len(state.createdIDs),
	}, nil
}

func validateFragmentInput(recipe *formula.FragmentRecipe, rootID string) error {
	if recipe == nil {
		return fmt.Errorf("recipe is nil")
	}
	if rootID == "" {
		return fmt.Errorf("fragment instantiation requires RootID")
	}
	return nil
}

func fragmentPriority(store beads.Store, opts FragmentOptions) (*int, error) {
	priorityOverride := clonePriority(opts.PriorityOverride)
	if priorityOverride != nil {
		return priorityOverride, nil
	}
	root, err := store.Get(opts.RootID)
	if err != nil {
		return nil, fmt.Errorf("loading root bead %s: %w", opts.RootID, err)
	}
	return clonePriority(root.Priority), nil
}

func newFragmentState(recipe *formula.FragmentRecipe) *instantiateState {
	return &instantiateState{
		idMapping:           make(map[string]string, len(recipe.Steps)),
		createdParentByStep: make(map[string]string, len(recipe.Steps)),
		embeddedDeps:        make(map[string]bool),
		pendingAssignees:    make(map[string]string),
	}
}

type fragmentInstantiation struct {
	store                  beads.Store
	recipe                 *formula.FragmentRecipe
	vars                   map[string]string
	priorityOverride       *int
	rootID                 string
	externalDepsByStep     map[string][]ExternalDep
	recipeParentByStep     map[string]string
	existingLogicalBeadIDs map[string]string
	state                  *instantiateState
}

func instantiateFragmentSteps(inst *fragmentInstantiation) error {
	for _, step := range inst.recipe.Steps {
		if err := instantiateFragmentStep(inst, step); err != nil {
			return err
		}
	}
	return nil
}

func instantiateFragmentStep(inst *fragmentInstantiation, step formula.RecipeStep) error {
	b := stepToBead(step, inst.vars, inst.priorityOverride)
	hasFutureBlocker := embedInstantiateDeps(&b, step.ID, inst.recipe.Deps, inst.state)
	appendExternalFragmentNeeds(&b, inst.externalDepsByStep[step.ID])
	setFragmentParent(&b, step.ID, inst.recipe.Deps, inst.externalDepsByStep[step.ID], inst.recipeParentByStep, inst.state)
	prepareFragmentMetadata(&b, step, inst.rootID, inst.existingLogicalBeadIDs, inst.state)
	deferFragmentAssignee(&b, step.ID, hasFutureBlocker, inst.state)
	if err := validateInstantiateBead(step.ID, b); err != nil {
		markFailed(inst.store, inst.state.createdIDs)
		return err
	}
	created, err := inst.store.Create(b)
	if err != nil {
		markFailed(inst.store, inst.state.createdIDs)
		return fmt.Errorf("creating fragment bead for step %q: %w", step.ID, err)
	}
	inst.state.idMapping[step.ID] = created.ID
	inst.state.createdParentByStep[step.ID] = created.ParentID
	inst.state.createdIDs = append(inst.state.createdIDs, created.ID)
	return nil
}

func appendExternalFragmentNeeds(b *beads.Bead, deps []ExternalDep) {
	for _, dep := range deps {
		if dep.Type != "parent-child" {
			b.Needs = appendBeadNeed(b.Needs, dep.Type, dep.DependsOnID)
		}
	}
}

func setFragmentParent(b *beads.Bead, stepID string, recipeDeps []formula.RecipeDep, externalDeps []ExternalDep, recipeParentByStep map[string]string, state *instantiateState) {
	if parentStepID := instantiateParentStepID(recipeDeps, stepID); parentStepID != "" {
		b.ParentID = state.idMapping[parentStepID]
	}
	if b.ParentID != "" || recipeParentByStep[stepID] != "" {
		return
	}
	for _, dep := range externalDeps {
		if dep.Type == "parent-child" && dep.DependsOnID != "" {
			b.ParentID = dep.DependsOnID
			return
		}
	}
}

func prepareFragmentMetadata(b *beads.Bead, step formula.RecipeStep, rootID string, existingLogicalBeadIDs map[string]string, state *instantiateState) {
	ensureBeadMetadataWithCapacity(b, 2)
	if b.Metadata["gc.step_ref"] == "" {
		b.Metadata["gc.step_ref"] = step.ID
	}
	b.Metadata["gc.root_bead_id"] = rootID
	b.Ref = step.ID
	logicalStepID, ok := logicalRecipeStepID(step)
	if !ok {
		return
	}
	if logicalBeadID, exists := state.idMapping[logicalStepID]; exists {
		b.Metadata["gc.logical_bead_id"] = logicalBeadID
		return
	}
	if logicalBeadID := existingLogicalBeadIDs[logicalStepID]; logicalBeadID != "" {
		b.Metadata["gc.logical_bead_id"] = logicalBeadID
	}
}

func deferFragmentAssignee(b *beads.Bead, stepID string, hasFutureBlocker bool, state *instantiateState) {
	if b.Assignee == "" || !hasFutureBlocker {
		return
	}
	state.pendingAssignees[stepID] = b.Assignee
	b.Assignee = ""
}

func wireFragmentDependencies(store beads.Store, recipe *formula.FragmentRecipe, state *instantiateState) error {
	for _, dep := range recipe.Deps {
		if err := wireFragmentDependency(store, dep, state); err != nil {
			return err
		}
	}
	return nil
}

func wireFragmentDependency(store beads.Store, dep formula.RecipeDep, state *instantiateState) error {
	fromID, fromOK := state.idMapping[dep.StepID]
	toID, toOK := state.idMapping[dep.DependsOnID]
	if !fromOK || !toOK || state.embeddedDeps[dependencyKey(dep)] {
		return nil
	}
	if dep.Type == "parent-child" && state.createdParentByStep[dep.StepID] != toID {
		parentID := toID
		if err := store.Update(fromID, beads.UpdateOpts{ParentID: &parentID}); err != nil {
			markFailed(store, state.createdIDs)
			return fmt.Errorf("setting fragment parent for dep %s->%s: %w", dep.StepID, dep.DependsOnID, err)
		}
		state.createdParentByStep[dep.StepID] = toID
	}
	if err := store.DepAdd(fromID, toID, dep.Type); err != nil {
		markFailed(store, state.createdIDs)
		return fmt.Errorf("wiring fragment dep %s->%s: %w", dep.StepID, dep.DependsOnID, err)
	}
	return nil
}

func wireExternalFragmentDependencies(store beads.Store, externalDepsByStep map[string][]ExternalDep, recipeParentByStep map[string]string, state *instantiateState) error {
	for stepID, deps := range externalDepsByStep {
		if recipeParentByStep[stepID] != "" {
			continue
		}
		fromID, ok := state.idMapping[stepID]
		if !ok {
			continue
		}
		for _, dep := range deps {
			if dep.Type != "parent-child" {
				continue
			}
			if err := store.DepAdd(fromID, dep.DependsOnID, dep.Type); err != nil {
				markFailed(store, state.createdIDs)
				return fmt.Errorf("wiring external fragment dep %s->%s: %w", stepID, dep.DependsOnID, err)
			}
		}
	}
	return nil
}

func assignFragmentAssignees(store beads.Store, state *instantiateState) error {
	for stepID, assignee := range state.pendingAssignees {
		if assignee == "" {
			continue
		}
		beadID, ok := state.idMapping[stepID]
		if !ok || beadID == "" {
			continue
		}
		if err := store.Update(beadID, beads.UpdateOpts{Assignee: &assignee}); err != nil {
			markFailed(store, state.createdIDs)
			return fmt.Errorf("assigning fragment step %q: %w", stepID, err)
		}
	}
	return nil
}

func recipeParentDeps(deps []formula.RecipeDep) map[string]string {
	parents := make(map[string]string)
	for _, dep := range deps {
		if dep.Type == "parent-child" && dep.StepID != "" && dep.DependsOnID != "" && parents[dep.StepID] == "" {
			parents[dep.StepID] = dep.DependsOnID
		}
	}
	return parents
}

func groupExternalDeps(deps []ExternalDep) (map[string][]ExternalDep, error) {
	byStep := make(map[string][]ExternalDep)
	parentByStep := make(map[string]string)
	for _, dep := range deps {
		if dep.StepID == "" || dep.DependsOnID == "" {
			continue
		}
		if dep.Type == "" {
			dep.Type = "blocks"
		}
		if dep.Type == "parent-child" {
			if parentByStep[dep.StepID] != "" {
				return nil, fmt.Errorf("step %q has multiple external parent-child deps", dep.StepID)
			}
			parentByStep[dep.StepID] = dep.DependsOnID
		}
		byStep[dep.StepID] = append(byStep[dep.StepID], dep)
	}
	return byStep, nil
}

// stepToBead converts a RecipeStep to a Bead with variable substitution.
func stepToBead(step formula.RecipeStep, vars map[string]string, priorityOverride *int) beads.Bead {
	stepType := step.Type
	if stepType == "" {
		stepType = "task"
	}

	b := beads.Bead{
		Title:       formula.Substitute(step.Title, vars),
		Description: formula.Substitute(step.Description, vars),
		Type:        stepType,
		Priority:    resolveStepPriority(step, priorityOverride),
		Labels:      substituteLabels(step.Labels, vars),
		Assignee:    formula.Substitute(step.Assignee, vars),
	}

	// Merge step metadata + notes into bead metadata.
	if len(step.Metadata) > 0 || step.Notes != "" {
		b.Metadata = make(map[string]string, len(step.Metadata)+1)
		for k, v := range step.Metadata {
			b.Metadata[k] = formula.Substitute(v, vars)
		}
		if step.Notes != "" {
			b.Metadata["notes"] = formula.Substitute(step.Notes, vars)
		}
	}

	return b
}

func validateTimeoutMetadataVars(stepID string, metadata map[string]string) error {
	for _, key := range []string{"gc.step_timeout", "gc.check_timeout"} {
		raw := metadata[key]
		if raw == "" {
			continue
		}
		if residual := formula.CheckResidualTimeoutVars(raw); len(residual) > 0 {
			return fmt.Errorf("step %q: metadata %s contains unresolved timeout variable(s) %s — missing or misspelled --var(s)?", stepID, key, strings.Join(residual, ", "))
		}
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("step %q: metadata %s has invalid timeout %q: %w", stepID, key, raw, err)
		}
		if parsed <= 0 {
			return fmt.Errorf("step %q: metadata %s timeout must be positive, got %v", stepID, key, parsed)
		}
	}
	return nil
}

func deferBeadRouting(b *beads.Bead) {
	beadType := b.Type
	if beadType == "" {
		beadType = "task"
	}
	if !beads.IsReadyExcludedType(beadType) {
		ensureBeadMetadata(b)
		b.Metadata[DeferredTypeMetadataKey] = beadType
		b.Type = "gate"
	}
	if b.Assignee != "" {
		ensureBeadMetadata(b)
		b.Metadata[DeferredAssigneeMetadataKey] = b.Assignee
		b.Assignee = ""
	}
	deferBeadMetadataValue(b, "gc.routed_to", DeferredRoutedToMetadataKey)
	deferBeadMetadataValue(b, "gc.execution_routed_to", DeferredExecutionRoutedToMetadataKey)
}

func deferBeadMetadataValue(b *beads.Bead, sourceKey, deferredKey string) {
	if b.Metadata == nil {
		return
	}
	if value := b.Metadata[sourceKey]; value != "" {
		b.Metadata[deferredKey] = value
		delete(b.Metadata, sourceKey)
	}
}

func ensureBeadMetadata(b *beads.Bead) {
	if b.Metadata == nil {
		b.Metadata = make(map[string]string, 1)
	}
}

// substituteLabels applies variable substitution to each label.
func substituteLabels(labels []string, vars map[string]string) []string {
	if len(labels) == 0 {
		return labels
	}
	out := make([]string, len(labels))
	for i, l := range labels {
		out[i] = formula.Substitute(l, vars)
	}
	return out
}

func resolveStepPriority(step formula.RecipeStep, priorityOverride *int) *int {
	if priorityOverride != nil {
		return clonePriority(priorityOverride)
	}
	return clonePriority(step.Priority)
}

func clonePriority(v *int) *int {
	if v == nil {
		return nil
	}
	cloned := *v
	return &cloned
}

// applyVarDefaults merges formula variable defaults with caller-provided
// vars. Caller values take precedence over defaults.
func applyVarDefaults(vars map[string]string, defs map[string]*formula.VarDef) map[string]string {
	result := make(map[string]string, len(vars)+len(defs))
	for name, def := range defs {
		if def != nil && def.Default != nil {
			result[name] = *def.Default
		}
	}
	for k, v := range vars {
		result[k] = v
	}
	return result
}

// ValidateRecipeRuntimeVars validates runtime variables for a compiled recipe.
// It checks declared formula vars, unresolved title placeholders, and avoids
// duplicating title errors for vars that were already reported as required.
func ValidateRecipeRuntimeVars(recipe *formula.Recipe, opts Options) error {
	validationVars := runtimeValidationVars(recipe, opts)
	validationErrs, missingRequired := formula.CollectVarValidationErrors(recipe.Vars, validationVars)
	titleErrs := unresolvedTitleValidationErrorsWithVars(recipe, opts, validationVars, missingRequired)
	if len(validationErrs) == 0 && len(titleErrs) == 0 {
		return nil
	}
	errs := make([]string, 0, len(validationErrs)+len(titleErrs))
	errs = append(errs, validationErrs...)
	errs = append(errs, titleErrs...)
	return fmt.Errorf("variable validation failed:\n  - %s", strings.Join(errs, "\n  - "))
}

func runtimeValidationVars(recipe *formula.Recipe, opts Options) map[string]string {
	if opts.Title == "" || recipe == nil || recipe.Vars == nil {
		return opts.Vars
	}
	if _, ok := recipe.Vars["title"]; !ok {
		return opts.Vars
	}
	vars := applyVarDefaults(opts.Vars, recipe.Vars)
	result := make(map[string]string, len(vars)+1)
	for k, v := range vars {
		result[k] = v
	}
	result["title"] = formula.Substitute(opts.Title, vars)
	return result
}

func unresolvedTitleValidationErrorsWithVars(recipe *formula.Recipe, opts Options, providedVars map[string]string, missingRequired map[string]bool) []string {
	if recipe == nil || len(recipe.Steps) == 0 {
		return nil
	}
	vars := applyVarDefaults(providedVars, recipe.Vars)
	errs := make([]string, 0)
	for i, step := range recipe.Steps {
		if recipe.RootOnly && i > 0 {
			break
		}
		if err := unresolvedStepTitleError(step, opts.Title, vars, missingRequired); err != "" {
			errs = append(errs, err)
		}
	}
	return errs
}

func unresolvedStepTitleError(step formula.RecipeStep, titleOverride string, vars map[string]string, missingRequired map[string]bool) string {
	rawTitle := step.Title
	if step.IsRoot && titleOverride != "" {
		rawTitle = titleOverride
	}
	title := formula.Substitute(rawTitle, vars)
	if !strings.Contains(title, "{{") {
		return ""
	}
	unexplained := unexplainedTitleVariables(formula.CheckResidualVars(title), missingRequired)
	if len(unexplained) == 0 {
		return ""
	}
	return fmt.Sprintf(`step %q: bead title contains unresolved variable(s) %s — missing or misspelled --var(s)?`,
		step.ID, strings.Join(unexplained, ", "))
}

func unexplainedTitleVariables(names []string, missingRequired map[string]bool) []string {
	unexplained := make([]string, 0, len(names))
	for _, name := range names {
		if !missingRequired[name] {
			unexplained = append(unexplained, name)
		}
	}
	return unexplained
}

// markFailed sets "molecule_failed" metadata on all created beads.
// Best-effort: errors are silently ignored since we're already in an
// error path.
func markFailed(store beads.Store, ids []string) {
	for _, id := range ids {
		_ = store.SetMetadata(id, "molecule_failed", "true")
	}
}

func logicalRecipeStepID(step formula.RecipeStep) (string, bool) {
	kind := step.Metadata["gc.kind"]
	if attempt := step.Metadata["gc.attempt"]; attempt != "" {
		if logicalID, ok := logicalAttemptStepID(step.ID, kind, attempt); ok {
			return logicalID, true
		}
	}
	if logicalID := step.Metadata["gc.ralph_step_id"]; logicalID != "" && isRalphLogicalKind(kind) {
		return logicalID, true
	}
	if !isLogicalRecipeKind(kind) {
		return "", false
	}
	return logicalSuffixStepID(step.ID)
}

func logicalAttemptStepID(stepID, kind, attempt string) (string, bool) {
	if suffix := logicalAttemptSuffix(kind, attempt); suffix != "" {
		if trimmed, ok := trimAttemptSuffix(stepID, suffix); ok {
			return trimmed, true
		}
	}
	for _, suffix := range []string{".attempt." + attempt, ".iteration." + attempt} {
		if trimmed, ok := trimAttemptSuffix(stepID, suffix); ok {
			return trimmed, true
		}
	}
	return "", false
}

func logicalAttemptSuffix(kind, attempt string) string {
	suffix := ""
	switch kind {
	case "run", "scope", "retry-run":
		suffix = ".run."
	case "check":
		suffix = ".check."
	case "retry-eval":
		suffix = ".eval."
	}
	if suffix == "" {
		return ""
	}
	return suffix + attempt
}

func isRalphLogicalKind(kind string) bool {
	return kind == "run" || kind == "check" || kind == "scope"
}

func isLogicalRecipeKind(kind string) bool {
	return isRalphLogicalKind(kind) || kind == "retry-run" || kind == "retry-eval"
}

func logicalSuffixStepID(stepID string) (string, bool) {
	for _, prefix := range []string{".run.", ".check.", ".eval."} {
		if idx := strings.LastIndex(stepID, prefix); idx > 0 {
			return stepID[:idx], true
		}
	}
	return "", false
}

func trimAttemptSuffix(id, suffix string) (string, bool) {
	if suffix == "" || !strings.HasSuffix(id, suffix) {
		return "", false
	}
	return strings.TrimSuffix(id, suffix), true
}

func existingLogicalBeadIDIndex(store beads.Store, rootID string) (map[string]string, error) {
	all, err := store.List(beads.ListQuery{
		Metadata: map[string]string{"gc.root_bead_id": rootID},
	})
	if err != nil {
		return nil, err
	}
	index := make(map[string]string)
	for _, bead := range all {
		switch bead.Metadata["gc.kind"] {
		case "ralph", "retry":
		default:
			continue
		}
		if bead.ID != rootID && bead.Metadata["gc.root_bead_id"] != rootID {
			continue
		}
		if stepRef := bead.Metadata["gc.step_ref"]; stepRef != "" {
			index[stepRef] = bead.ID
		}
		if stepID := bead.Metadata["gc.step_id"]; stepID != "" {
			index[stepID] = bead.ID
		}
	}
	return index, nil
}
