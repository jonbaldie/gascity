// Package dispatch implements workflow execution, fan-out, and lifecycle management.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/molecule"
)

var fanoutVarPattern = regexp.MustCompile(`\{([^}]+)\}`)

func processFanout(store beads.Store, bead beads.Bead, opts ProcessOptions) (ControlResult, error) {
	if result, handled, err := processFanoutState(store, bead); handled || err != nil {
		return result, err
	}
	work, err := prepareFanoutWork(store, bead, opts)
	if err != nil {
		return ControlResult{}, err
	}
	if work.source.Metadata["gc.outcome"] == "fail" {
		return closeFanoutControl(store, bead, "fail", "fanout-fail", "failed")
	}
	if len(work.items) == 0 {
		return closeFanoutControl(store, bead, "pass", "fanout-empty", "empty")
	}
	return spawnFanoutFragments(work)
}

func processFanoutState(store beads.Store, bead beads.Bead) (ControlResult, bool, error) {
	switch bead.Metadata["gc.fanout_state"] {
	case "spawned":
		outcome, err := resolveFinalizeOutcome(store, bead.ID)
		if err != nil {
			if errors.Is(err, errFinalizePending) {
				return ControlResult{}, true, nil
			}
			return ControlResult{}, true, fmt.Errorf("%s: resolving fanout outcome: %w", bead.ID, err)
		}
		result, err := closeFanoutControl(store, bead, outcome, "fanout-"+outcome, "")
		return result, true, err
	case "", "spawning":
		// Continue below. "spawning" means a previous attempt may have created
		// some or all child fragments before the control bead could persist its
		// terminal spawned state.
		return ControlResult{}, false, nil
	default:
		return ControlResult{}, true, fmt.Errorf("%s: unsupported gc.fanout_state %q", bead.ID, bead.Metadata["gc.fanout_state"])
	}
}

func closeFanoutControl(store beads.Store, bead beads.Bead, outcome, action, context string) (ControlResult, error) {
	if err := setOutcomeAndClose(store, bead.ID, outcome); err != nil {
		if context == "" {
			return ControlResult{}, fmt.Errorf("%s: closing fanout: %w", bead.ID, err)
		}
		return ControlResult{}, fmt.Errorf("%s: closing %s fanout: %w", bead.ID, context, err)
	}
	closedBead, err := store.Get(bead.ID)
	if err != nil {
		if context == "" {
			return ControlResult{}, fmt.Errorf("%s: reloading closed fanout: %w", bead.ID, err)
		}
		return ControlResult{}, fmt.Errorf("%s: reloading %s fanout: %w", bead.ID, context, err)
	}
	scopeResult, err := reconcileTerminalScopedMember(store, closedBead)
	if err != nil {
		return ControlResult{}, err
	}
	return ControlResult{Processed: true, Action: action, Skipped: scopeResult.Skipped}, nil
}

type fanoutWork struct {
	store         beads.Store
	bead          beads.Bead
	opts          ProcessOptions
	rootID        string
	sourceRef     string
	workflowBeads []beads.Bead
	source        beads.Bead
	items         []interface{}
	bondVars      map[string]string
	mode          string
}

func prepareFanoutWork(store beads.Store, bead beads.Bead, opts ProcessOptions) (fanoutWork, error) {
	rootID, workflowBeads, err := loadFanoutWorkflow(store, bead)
	if err != nil {
		return fanoutWork{}, err
	}
	sourceRef, source, err := loadFanoutSource(workflowBeads, rootID, bead)
	if err != nil {
		return fanoutWork{}, err
	}
	if source.Metadata["gc.outcome"] == "fail" {
		return fanoutWork{store: store, bead: bead, source: source}, nil
	}

	items, err := resolveFanoutItems(source, bead.Metadata["gc.for_each"])
	if err != nil {
		return fanoutWork{}, fmt.Errorf("%s: resolving items: %w", bead.ID, err)
	}
	bondVars, mode, err := prepareFanoutSpawn(store, bead, opts)
	if err != nil {
		return fanoutWork{}, err
	}
	return fanoutWork{
		store:         store,
		bead:          bead,
		opts:          opts,
		rootID:        rootID,
		sourceRef:     sourceRef,
		workflowBeads: workflowBeads,
		source:        source,
		items:         items,
		bondVars:      bondVars,
		mode:          mode,
	}, nil
}

func loadFanoutWorkflow(store beads.Store, bead beads.Bead) (string, []beads.Bead, error) {
	rootID := bead.Metadata["gc.root_bead_id"]
	if rootID == "" {
		return "", nil, fmt.Errorf("%s: missing gc.root_bead_id", bead.ID)
	}
	workflowBeads, err := listByWorkflowRoot(store, rootID)
	if err != nil {
		return "", nil, fmt.Errorf("%s: listing workflow beads: %w", bead.ID, err)
	}
	return rootID, workflowBeads, nil
}

func loadFanoutSource(workflowBeads []beads.Bead, rootID string, bead beads.Bead) (string, beads.Bead, error) {
	sourceRef := bead.Metadata["gc.control_for"]
	if sourceRef == "" {
		return "", beads.Bead{}, fmt.Errorf("%s: missing gc.control_for", bead.ID)
	}
	source, err := resolveWorkflowStepByRefFromBeads(workflowBeads, rootID, sourceRef)
	if err != nil {
		return "", beads.Bead{}, fmt.Errorf("%s: resolving source step %q: %w", bead.ID, sourceRef, err)
	}
	return sourceRef, source, nil
}

func prepareFanoutSpawn(store beads.Store, bead beads.Bead, opts ProcessOptions) (map[string]string, string, error) {
	if len(opts.FormulaSearchPaths) == 0 {
		return nil, "", fmt.Errorf("%s: missing formula search paths", bead.ID)
	}
	bondVars, err := parseFanoutVars(bead.Metadata["gc.bond_vars"])
	if err != nil {
		return nil, "", fmt.Errorf("%s: parsing gc.bond_vars: %w", bead.ID, err)
	}
	mode := bead.Metadata["gc.fanout_mode"]
	if mode == "" {
		mode = "parallel"
	}
	if err := markFanoutSpawning(store, bead); err != nil {
		return nil, "", err
	}
	return bondVars, mode, nil
}

func markFanoutSpawning(store beads.Store, bead beads.Bead) error {
	if bead.Metadata["gc.fanout_state"] != "" {
		return nil
	}
	if err := store.SetMetadataBatch(bead.ID, map[string]string{"gc.fanout_state": "spawning"}); err != nil {
		return fmt.Errorf("%s: recording fanout spawn start: %w", bead.ID, err)
	}
	return nil
}

func spawnFanoutFragments(work fanoutWork) (ControlResult, error) {

	var previousSinkIDs []string
	totalCreated := 0
	for index, item := range work.items {
		sinkIDs, created, err := spawnFanoutFragment(work, index, item, previousSinkIDs)
		if err != nil {
			return ControlResult{}, err
		}
		totalCreated += created
		if err := addFanoutSinkDeps(work.store, work.bead.ID, sinkIDs); err != nil {
			return ControlResult{}, err
		}
		if len(sinkIDs) > 0 {
			previousSinkIDs = sinkIDs
		}
	}

	if err := work.store.SetMetadataBatch(work.bead.ID, map[string]string{
		"gc.fanout_state":  "spawned",
		"gc.spawned_count": strconv.Itoa(len(work.items)),
	}); err != nil {
		return ControlResult{}, fmt.Errorf("%s: recording fanout state: %w", work.bead.ID, err)
	}
	return ControlResult{Processed: true, Action: "fanout-spawn", Created: totalCreated}, nil
}

func spawnFanoutFragment(work fanoutWork, index int, item interface{}, previousSinkIDs []string) ([]string, int, error) {
	targetRef := work.sourceRef + ".item." + strconv.Itoa(index+1)
	target := &formula.Step{
		ID:          targetRef,
		Title:       work.source.Title,
		Description: work.source.Description,
	}
	itemVars := materializeFanoutVars(work.bondVars, item, index)
	fragment, err := formula.CompileExpansionFragment(context.Background(), work.bead.Metadata["gc.bond"], work.opts.FormulaSearchPaths, target, itemVars)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: compiling fragment %d: %w", work.bead.ID, index+1, err)
	}
	if work.opts.PrepareFragment != nil {
		if err := work.opts.PrepareFragment(fragment, work.source); err != nil {
			return nil, 0, fmt.Errorf("%s: preparing fragment %d: %w", work.bead.ID, index+1, err)
		}
	}
	externalDeps := expectedFragmentExternalDeps(fragment, work.mode, previousSinkIDs)
	existingMapping, err := resolveExistingFragmentInstanceFromBeads(work.store, work.workflowBeads, work.rootID, fragment, externalDeps)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: resuming fragment %d: %w", work.bead.ID, index+1, err)
	}

	var idMapping map[string]string
	totalCreated := 0
	if len(existingMapping) > 0 {
		idMapping = existingMapping
	} else {
		inst, err := molecule.InstantiateFragment(context.Background(), work.store, fragment, molecule.FragmentOptions{
			RootID:       work.rootID,
			Vars:         itemVars,
			ExternalDeps: externalDeps,
		})
		if err != nil {
			return nil, 0, fmt.Errorf("%s: instantiating fragment %d: %w", work.bead.ID, index+1, err)
		}
		totalCreated += inst.Created
		idMapping = inst.IDMapping
	}

	sinkIDs := mapStepIDs(fragment.Sinks, idMapping)
	return sinkIDs, totalCreated, nil
}

func addFanoutSinkDeps(store beads.Store, fanoutID string, sinkIDs []string) error {
	for _, sinkID := range sinkIDs {
		if err := store.DepAdd(fanoutID, sinkID, "blocks"); err != nil {
			return fmt.Errorf("%s: wiring fanout blocker: %w", fanoutID, err)
		}
	}
	return nil
}

func resolveExistingFragmentInstanceFromBeads(store beads.Store, all []beads.Bead, _ string, fragment *formula.FragmentRecipe, externalDeps []molecule.ExternalDep) (map[string]string, error) {
	if fragment == nil || len(fragment.Steps) == 0 {
		return nil, nil
	}
	expected := expectedFragmentStepIDs(fragment)
	mapping, partial, err := collectExistingFragmentBeads(all, expected, len(fragment.Steps))
	if err != nil {
		return nil, err
	}
	return finalizeExistingFragmentInstance(store, fragment, mapping, partial, externalDeps)
}

func expectedFragmentStepIDs(fragment *formula.FragmentRecipe) map[string]struct{} {
	expected := make(map[string]struct{}, len(fragment.Steps))
	for _, step := range fragment.Steps {
		expected[step.ID] = struct{}{}
	}
	return expected
}

func collectExistingFragmentBeads(all []beads.Bead, expected map[string]struct{}, capacity int) (map[string]string, map[string]beads.Bead, error) {
	mapping := make(map[string]string, capacity)
	partial := make(map[string]beads.Bead, capacity)
	for _, bead := range all {
		if bead.Metadata["gc.partial_fragment"] == "true" {
			continue
		}
		stepRef := bead.Metadata["gc.step_ref"]
		if stepRef == "" {
			continue
		}
		if _, ok := expected[stepRef]; !ok {
			continue
		}
		if existing := mapping[stepRef]; existing != "" && existing != bead.ID {
			return nil, nil, fmt.Errorf("duplicate fragment bead for %s (%s, %s)", stepRef, existing, bead.ID)
		}
		mapping[stepRef] = bead.ID
		partial[bead.ID] = bead
	}
	return mapping, partial, nil
}

func finalizeExistingFragmentInstance(store beads.Store, fragment *formula.FragmentRecipe, mapping map[string]string, partial map[string]beads.Bead, externalDeps []molecule.ExternalDep) (map[string]string, error) {
	if len(mapping) == 0 {
		return nil, nil
	}
	if len(mapping) != len(fragment.Steps) {
		if err := discardPartialFragmentInstance(store, partial); err != nil {
			return nil, fmt.Errorf("recovering partial fragment instance for %s: %w", fragment.Name, err)
		}
		return nil, nil
	}
	complete, err := fragmentInstanceComplete(store, fragment, mapping, externalDeps)
	if err != nil {
		return nil, err
	}
	if complete {
		return mapping, nil
	}
	if err := discardPartialFragmentInstance(store, partial); err != nil {
		return nil, fmt.Errorf("recovering incompletely wired fragment instance for %s: %w", fragment.Name, err)
	}
	return nil, nil
}

func fragmentInstanceComplete(store beads.Store, fragment *formula.FragmentRecipe, mapping map[string]string, externalDeps []molecule.ExternalDep) (bool, error) {
	if fragment == nil {
		return false, fmt.Errorf("fragment is nil")
	}
	stepByID, complete, err := fragmentStepsComplete(store, fragment, mapping)
	if err != nil || !complete {
		return complete, err
	}
	complete, err = fragmentDependenciesComplete(store, fragment, stepByID, mapping)
	if err != nil || !complete {
		return complete, err
	}
	return fragmentExternalDependenciesComplete(store, externalDeps, mapping)
}

func fragmentStepsComplete(store beads.Store, fragment *formula.FragmentRecipe, mapping map[string]string) (map[string]formula.RecipeStep, bool, error) {
	stepByID := make(map[string]formula.RecipeStep, len(fragment.Steps))
	for _, step := range fragment.Steps {
		stepByID[step.ID] = step
	}
	for _, step := range fragment.Steps {
		beadID := mapping[step.ID]
		if beadID == "" {
			return stepByID, false, nil
		}
		bead, err := store.Get(beadID)
		if err != nil {
			return stepByID, false, err
		}
		if bead.Assignee != step.Assignee {
			return stepByID, false, nil
		}
	}
	return stepByID, true, nil
}

func fragmentDependenciesComplete(store beads.Store, fragment *formula.FragmentRecipe, stepByID map[string]formula.RecipeStep, mapping map[string]string) (bool, error) {
	for _, dep := range fragment.Deps {
		if dep.Type == "parent-child" {
			continue
		}
		fromID := mapping[dep.StepID]
		toID := mapping[dep.DependsOnID]
		if fromID == "" || toID == "" {
			return false, nil
		}
		found, err := fragmentDependencyPresent(store, fromID, toID, dep.Type)
		if err != nil {
			return false, err
		}
		if !found {
			ok, err := fragmentDepSatisfiedDynamically(store, stepByID, dep, mapping)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
		}
	}
	return true, nil
}

func fragmentExternalDependenciesComplete(store beads.Store, externalDeps []molecule.ExternalDep, mapping map[string]string) (bool, error) {
	for _, dep := range externalDeps {
		fromID := mapping[dep.StepID]
		if fromID == "" || dep.DependsOnID == "" {
			return false, nil
		}
		depType := dep.Type
		if depType == "" {
			depType = "blocks"
		}
		found, err := beadHasDep(store, fromID, dep.DependsOnID, depType)
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
	}

	return true, nil
}

func fragmentDependencyPresent(store beads.Store, fromID, toID, depType string) (bool, error) {
	deps, err := store.DepList(fromID, "down")
	if err != nil {
		return false, err
	}
	for _, existing := range deps {
		if existing.Type == depType && existing.DependsOnID == toID {
			return true, nil
		}
	}
	return false, nil
}

func expectedFragmentExternalDeps(fragment *formula.FragmentRecipe, mode string, previousSinkIDs []string) []molecule.ExternalDep {
	if fragment == nil || mode != "sequential" || len(previousSinkIDs) == 0 {
		return nil
	}
	externalDeps := make([]molecule.ExternalDep, 0, len(fragment.Entries)*len(previousSinkIDs))
	for _, entryID := range fragment.Entries {
		for _, prevSinkID := range previousSinkIDs {
			externalDeps = append(externalDeps, molecule.ExternalDep{
				StepID:      entryID,
				DependsOnID: prevSinkID,
				Type:        "blocks",
			})
		}
	}
	return externalDeps
}

func beadHasDep(store beads.Store, fromID, toID, depType string) (bool, error) {
	deps, err := store.DepList(fromID, "down")
	if err != nil {
		return false, err
	}
	for _, dep := range deps {
		if dep.Type == depType && dep.DependsOnID == toID {
			return true, nil
		}
	}
	return false, nil
}

func fragmentDepSatisfiedDynamically(store beads.Store, stepByID map[string]formula.RecipeStep, dep formula.RecipeDep, mapping map[string]string) (bool, error) {
	if !dynamicFragmentDependencyKind(stepByID, dep) {
		return false, nil
	}
	logicalID := mapping[dep.StepID]
	if logicalID == "" {
		return false, nil
	}
	return dynamicFragmentDependencyMatch(store, logicalID)
}

func dynamicFragmentDependencyKind(stepByID map[string]formula.RecipeStep, dep formula.RecipeDep) bool {
	fromStep, fromOK := stepByID[dep.StepID]
	toStep, toOK := stepByID[dep.DependsOnID]
	return fromOK && toOK && dep.Type == "blocks" &&
		fromStep.Metadata["gc.kind"] == "ralph" && toStep.Metadata["gc.kind"] == "check"
}

func dynamicFragmentDependencyMatch(store beads.Store, logicalID string) (bool, error) {
	deps, err := store.DepList(logicalID, "down")
	if err != nil {
		return false, err
	}
	for _, existing := range deps {
		if existing.Type != "blocks" {
			continue
		}
		check, err := store.Get(existing.DependsOnID)
		if err != nil {
			return false, err
		}
		if check.Metadata["gc.kind"] != "check" {
			continue
		}
		if check.Metadata["gc.logical_bead_id"] == logicalID {
			return true, nil
		}
	}
	return false, nil
}

func discardPartialFragmentInstance(store beads.Store, partial map[string]beads.Bead) error {
	if len(partial) == 0 {
		return nil
	}

	pending := make(map[string]beads.Bead, len(partial))
	for id, bead := range partial {
		pending[id] = bead
	}

	pendingCount := len(pending)
	for pendingCount > 0 {
		removed, progress, err := discardReadyPartialFragmentBeads(store, pending)
		if err != nil {
			return err
		}
		pendingCount -= removed
		if progress {
			continue
		}
		return fmt.Errorf("unable to discard partial fragment beads: %v", sortedPendingFragmentIDs(pending))
	}

	return nil
}

func discardReadyPartialFragmentBeads(store beads.Store, pending map[string]beads.Bead) (int, bool, error) {
	removed := 0
	for _, id := range sortedPendingFragmentIDs(pending) {
		if !canDiscardPartialFragmentBead(store, id, pending) {
			continue
		}
		if err := discardPartialFragmentBead(store, id, pending[id]); err != nil {
			return removed, false, err
		}
		delete(pending, id)
		removed++
	}
	return removed, removed > 0, nil
}

func discardPartialFragmentBead(store beads.Store, id string, bead beads.Bead) error {
	if err := detachIncomingDeps(store, id); err != nil {
		return err
	}
	if err := store.SetMetadataBatch(id, map[string]string{
		"gc.outcome":          "skipped",
		"gc.partial_fragment": "true",
	}); err != nil {
		return err
	}
	if bead.Status != "closed" {
		if err := store.Close(id); err != nil {
			return fmt.Errorf("closing partial fragment bead %s: %w", id, err)
		}
	}
	return nil
}

func canDiscardPartialFragmentBead(store beads.Store, beadID string, pending map[string]beads.Bead) bool {
	deps, err := store.DepList(beadID, "up")
	if err != nil {
		return false
	}
	for _, dep := range deps {
		if dep.Type != "blocks" {
			continue
		}
		if _, blocked := pending[dep.IssueID]; blocked {
			return false
		}
	}
	return true
}

func sortedPendingFragmentIDs(pending map[string]beads.Bead) []string {
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func detachIncomingDeps(store beads.Store, beadID string) error {
	deps, err := store.DepList(beadID, "up")
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if err := store.DepRemove(dep.IssueID, beadID); err != nil {
			return fmt.Errorf("removing incoming dep %s -> %s: %w", dep.IssueID, beadID, err)
		}
	}
	return nil
}

func resolveWorkflowStepByRefFromBeads(all []beads.Bead, rootID, stepRef string) (beads.Bead, error) {
	var suffixMatch *beads.Bead
	for _, bead := range all {
		ref := bead.Metadata["gc.step_ref"]
		if ref == stepRef {
			return bead, nil
		}
		if suffixMatch == nil && strings.HasSuffix(ref, "."+stepRef) {
			match := bead
			suffixMatch = &match
		}
	}
	if suffixMatch != nil {
		return *suffixMatch, nil
	}
	return beads.Bead{}, fmt.Errorf("step ref %q not found under root %s", stepRef, rootID)
}

func resolveFanoutItems(source beads.Bead, forEach string) ([]interface{}, error) {
	if !strings.HasPrefix(forEach, "output.") {
		return nil, fmt.Errorf("for_each must start with output. (got %q)", forEach)
	}
	raw := source.Metadata["gc.output_json"]
	if raw == "" {
		return nil, fmt.Errorf("source bead %s is missing gc.output_json (required by on_complete fanout; producer must set metadata before close)", source.ID)
	}
	var output interface{}
	if err := json.Unmarshal([]byte(raw), &output); err != nil {
		return nil, fmt.Errorf("parsing gc.output_json: %w", err)
	}

	current := output
	for _, part := range strings.Split(strings.TrimPrefix(forEach, "output."), ".") {
		obj, ok := current.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("output path %q does not resolve to an array", forEach)
		}
		current = obj[part]
	}

	values, ok := current.([]interface{})
	if !ok {
		return nil, fmt.Errorf("output path %q is not an array", forEach)
	}
	return values, nil
}

func parseFanoutVars(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var vars map[string]string
	if err := json.Unmarshal([]byte(raw), &vars); err != nil {
		return nil, err
	}
	return vars, nil
}

func materializeFanoutVars(spec map[string]string, item interface{}, index int) map[string]string {
	if len(spec) == 0 {
		return nil
	}
	vars := make(map[string]string, len(spec))
	for key, template := range spec {
		vars[key] = substituteFanoutTemplate(template, item, index)
	}
	return vars
}

func substituteFanoutTemplate(template string, item interface{}, index int) string {
	return fanoutVarPattern.ReplaceAllStringFunc(template, func(match string) string {
		token := fanoutVarPattern.FindStringSubmatch(match)[1]
		switch {
		case token == "index":
			return strconv.Itoa(index)
		case token == "item":
			return fmt.Sprintf("%v", item)
		case strings.HasPrefix(token, "item."):
			if value, ok := lookupItemValue(item, strings.TrimPrefix(token, "item.")); ok {
				return fmt.Sprintf("%v", value)
			}
			return ""
		default:
			return match
		}
	})
}

func lookupItemValue(item interface{}, path string) (interface{}, bool) {
	current := item
	for _, part := range strings.Split(path, ".") {
		obj, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		current, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func mapStepIDs(stepIDs []string, idMapping map[string]string) []string {
	if len(stepIDs) == 0 {
		return nil
	}
	mapped := make([]string, 0, len(stepIDs))
	for _, stepID := range stepIDs {
		if beadID := idMapping[stepID]; beadID != "" {
			mapped = append(mapped, beadID)
		}
	}
	return mapped
}
