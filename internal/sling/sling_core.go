package sling

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
	"github.com/gastownhall/gascity/internal/telemetry"
)

// validateDeps checks that required SlingDeps fields are non-nil.
func validateDeps(deps SlingDeps) error {
	if deps.Cfg == nil {
		return fmt.Errorf("sling: Cfg is required")
	}
	if deps.Store == nil {
		return fmt.Errorf("sling: Store is required")
	}
	if deps.Runner == nil {
		return fmt.Errorf("sling: Runner is required")
	}
	return nil
}

// DoSling is the core logic for routing work to an agent.
// Returns structured data -- callers format display strings.
func DoSling(opts SlingOpts, deps SlingDeps, querier BeadQuerier) (SlingResult, error) {
	if err := validateDeps(deps); err != nil {
		return SlingResult{}, err
	}
	a := opts.Target
	result, preErr := preflight(opts, deps, querier)
	if preErr != nil {
		return result, preErr
	}
	if result.DryRun || result.Idempotent {
		return result, nil
	}

	beadID := opts.BeadOrFormula

	switch {
	case opts.IsFormula:
		return slingFormula(opts, deps)
	case opts.OnFormula != "":
		return slingOnFormula(opts, deps, querier, beadID, result)
	case !opts.NoFormula && a.EffectiveDefaultSlingFormula() != "":
		return slingDefaultFormula(opts, deps, querier, beadID, result)
	default:
		return slingPlainBead(opts, deps, beadID, result)
	}
}

// preflight performs warnings, idempotency check, dry-run short-circuit,
// and cross-rig guard. Returns a partially populated result.
func preflight(opts SlingOpts, deps SlingDeps, querier BeadQuerier) (SlingResult, error) {
	result := newPreflightResult(opts)
	applyPreflightTargetWarnings(&result, opts.Target, opts.Force)
	if err := validatePreflightGuards(opts, deps); err != nil {
		return result, err
	}
	if done, err := applyPreflightBeadState(&result, opts, deps, querier); done || err != nil {
		return result, err
	}
	if opts.DryRun {
		return completePreflightDryRun(result, opts), nil
	}
	if invalidPreflightScope(opts) {
		return result, fmt.Errorf("--scope-kind/--scope-ref require a formula-backed workflow launch")
	}
	return result, nil
}

func newPreflightResult(opts SlingOpts) SlingResult {
	return SlingResult{Target: opts.Target.QualifiedName()}
}

func applyPreflightTargetWarnings(result *SlingResult, target config.Agent, force bool) {
	if target.Suspended && !force {
		result.AgentSuspended = true
	}
	sp := agentutil.ScaleParamsFor(&target)
	if sp.Max == 0 && !force {
		result.PoolEmpty = true
	}
}

func validatePreflightGuards(opts SlingOpts, deps SlingDeps) error {
	if shouldValidateExistingBead(opts) {
		if err := validateExistingBead(opts.BeadOrFormula, deps); err != nil {
			return err
		}
	}
	if shouldGuardCrossRig(opts) {
		if err := CrossRigRouteError(opts.BeadOrFormula, opts.Target, deps.Cfg); err != nil {
			return err
		}
	}
	return nil
}

func applyPreflightBeadState(result *SlingResult, opts SlingOpts, deps SlingDeps, querier BeadQuerier) (bool, error) {
	if !shouldCheckBeadState(opts) {
		return false, nil
	}
	check := CheckBeadState(querier, opts.BeadOrFormula, opts.Target, deps)
	if check.Idempotent {
		result.Idempotent = true
		result.DryRun = opts.DryRun
		result.BeadID = opts.BeadOrFormula
		result.Method = "bead"
		return true, nil
	}
	result.BeadWarnings = append(result.BeadWarnings, check.Warnings...)
	return false, nil
}

func completePreflightDryRun(result SlingResult, opts SlingOpts) SlingResult {
	result.DryRun = true
	result.BeadID = opts.BeadOrFormula
	result.Method = preflightMethod(opts)
	return result
}

func preflightMethod(opts SlingOpts) string {
	if opts.IsFormula {
		return "formula"
	}
	if opts.OnFormula != "" {
		return "on-formula"
	}
	return "bead"
}

func invalidPreflightScope(opts SlingOpts) bool {
	return opts.ScopeKind != "" && !opts.IsFormula && opts.OnFormula == "" &&
		(opts.NoFormula || opts.Target.EffectiveDefaultSlingFormula() == "")
}

func shouldValidateExistingBead(opts SlingOpts) bool {
	if opts.IsFormula || (opts.DryRun && opts.InlineText) {
		return false
	}
	return !opts.Force || usesFormulaBackedRoute(opts)
}

func usesFormulaBackedRoute(opts SlingOpts) bool {
	return opts.OnFormula != "" || (!opts.NoFormula && opts.Target.EffectiveDefaultSlingFormula() != "")
}

func shouldGuardCrossRig(opts SlingOpts) bool {
	return !opts.IsFormula && !opts.Force && !opts.DryRun
}

func shouldCheckBeadState(opts SlingOpts) bool {
	return !opts.IsFormula && !opts.Force && (!opts.DryRun || !opts.InlineText)
}

func validateExistingBead(beadID string, deps SlingDeps) error {
	querier := deps.ValidationQuerier
	if querier == nil {
		querier = deps.Store
	}
	return validateExistingBeadInQuerier(beadID, deps.StoreRef, querier)
}

func validateExistingBeadInQuerier(beadID, storeRef string, querier BeadQuerier) error {
	storeRef = strings.TrimSpace(storeRef)
	if storeRef == "" {
		storeRef = "local"
	}
	if querier == nil {
		return &BeadLookupError{BeadID: beadID, StoreRef: storeRef, Err: errors.New("store not configured")}
	}
	exists, err := probeBeadInQuerier(querier, beadID)
	if err != nil {
		return &BeadLookupError{BeadID: beadID, StoreRef: storeRef, Err: err}
	}
	if exists {
		return nil
	}
	return &MissingBeadError{BeadID: beadID, StoreRef: storeRef}
}

// slingFormula handles the --formula dispatch path.
func slingFormula(opts SlingOpts, deps SlingDeps) (SlingResult, error) {
	a := opts.Target
	method := "formula"
	formulaVars := BuildSlingFormulaVars(opts.BeadOrFormula, "", opts.Vars, a, deps)
	mResult, err := InstantiateSlingFormula(context.Background(), opts.BeadOrFormula, SlingFormulaSearchPaths(deps, a), molecule.Options{
		Title: opts.Title,
		Vars:  formulaVars,
	}, "", opts.ScopeKind, opts.ScopeRef, a, deps)
	if err != nil {
		return SlingResult{Target: a.QualifiedName()}, fmt.Errorf("instantiating formula %q: %w", opts.BeadOrFormula, err)
	}
	if mResult.GraphWorkflow || IsGraphWorkflowAttachment(deps.Store, mResult.RootID) {
		wfResult, wfErr := doStartGraphWorkflow(mResult.RootID, "", a, method, deps)
		wfResult.FormulaName = opts.BeadOrFormula
		return wfResult, wfErr
	}
	result := SlingResult{Target: a.QualifiedName(), FormulaName: opts.BeadOrFormula}
	return finalize(opts, deps, mResult.RootID, method, result)
}

// slingOnFormula handles the --on formula attachment path.
func slingOnFormula(opts SlingOpts, deps SlingDeps, querier BeadQuerier, beadID string, result SlingResult) (SlingResult, error) {
	return slingFormulaAttachment(opts, deps, querier, beadID, result, slingAttachment{
		formulaName: opts.OnFormula,
		method:      "on-formula",
		label:       "formula",
	})
}

// slingDefaultFormula handles the default formula attachment path.
func slingDefaultFormula(opts SlingOpts, deps SlingDeps, querier BeadQuerier, beadID string, result SlingResult) (SlingResult, error) {
	defaultFormula := opts.Target.EffectiveDefaultSlingFormula()
	return slingFormulaAttachment(opts, deps, querier, beadID, result, slingAttachment{
		formulaName: defaultFormula,
		method:      "default-on-formula",
		label:       "default formula",
	})
}

type slingAttachment struct {
	formulaName string
	method      string
	label       string
}

func slingFormulaAttachment(opts SlingOpts, deps SlingDeps, querier BeadQuerier, beadID string, result SlingResult, attachment slingAttachment) (SlingResult, error) {
	a := opts.Target
	formulaVars := BuildSlingFormulaVars(attachment.formulaName, beadID, opts.Vars, a, deps)
	isGraph, err := validateSlingAttachment(context.Background(), attachment, opts, beadID, formulaVars, querier, deps, &result)
	if err != nil {
		return result, err
	}
	run := func() (SlingResult, error) {
		return runSlingAttachment(context.Background(), opts, deps, querier, beadID, result, attachment, formulaVars, a)
	}
	runGraph := func() (pendingSourceWorkflowLaunch, error) {
		mResult, err := instantiateSlingAttachment(context.Background(), opts, deps, querier, beadID, attachment.formulaName, formulaVars, a)
		if err != nil {
			return pendingSourceWorkflowLaunch{}, attachmentError(attachment, beadID, err)
		}
		return pendingGraphWorkflowLaunch(mResult.RootID, beadID, a, attachment.method, attachment.formulaName, deps), nil
	}
	if !isGraph {
		return run()
	}
	return withSourceWorkflowLaunchLock(context.Background(), deps, beadID, opts.Force, runGraph)
}

func validateSlingAttachment(ctx context.Context, attachment slingAttachment, opts SlingOpts, beadID string, formulaVars map[string]string, querier BeadQuerier, deps SlingDeps, result *SlingResult) (bool, error) {
	searchPaths := SlingFormulaSearchPaths(deps, opts.Target)
	isGraph, err := isGraphSlingFormula(ctx, attachment.formulaName, searchPaths, formulaVars)
	if err != nil {
		return false, attachmentError(attachment, beadID, err)
	}
	if err := validateSlingFormulaRuntimeVars(ctx, attachment.formulaName, searchPaths, molecule.Options{Title: opts.Title, Vars: formulaVars}); err != nil {
		return false, attachmentError(attachment, beadID, err)
	}
	checkAttachments := CheckNoMoleculeChildren
	if isGraph && opts.Force {
		checkAttachments = CheckNoMoleculeChildrenAllowLiveWorkflow
	}
	if err := checkAttachments(querier, beadID, deps.Store, result); err != nil {
		return false, fmt.Errorf("%w", err)
	}
	return isGraph, nil
}

func runSlingAttachment(ctx context.Context, opts SlingOpts, deps SlingDeps, querier BeadQuerier, beadID string, result SlingResult, attachment slingAttachment, formulaVars map[string]string, a config.Agent) (SlingResult, error) {
	mResult, err := instantiateSlingAttachment(ctx, opts, deps, querier, beadID, attachment.formulaName, formulaVars, a)
	if err != nil {
		return result, attachmentError(attachment, beadID, err)
	}
	if mResult.GraphWorkflow || IsGraphWorkflowAttachment(deps.Store, mResult.RootID) {
		wfResult, wfErr := doStartGraphWorkflow(mResult.RootID, beadID, a, attachment.method, deps)
		wfResult.FormulaName = attachment.formulaName
		return wfResult, wfErr
	}
	if err := deps.Store.SetMetadata(beadID, "molecule_id", mResult.RootID); err != nil {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("setting molecule_id on %s: %v", beadID, err))
	}
	result.WispRootID = mResult.RootID
	result.FormulaName = attachment.formulaName
	return finalize(opts, deps, beadID, attachment.method, result)
}

func instantiateSlingAttachment(ctx context.Context, opts SlingOpts, deps SlingDeps, querier BeadQuerier, beadID, formulaName string, formulaVars map[string]string, a config.Agent) (*molecule.Result, error) {
	return InstantiateSlingFormula(ctx, formulaName, SlingFormulaSearchPaths(deps, a), molecule.Options{
		Title:            opts.Title,
		Vars:             formulaVars,
		PriorityOverride: BeadPriorityOverride(querier, beadID),
	}, beadID, opts.ScopeKind, opts.ScopeRef, a, deps)
}

func attachmentError(attachment slingAttachment, beadID string, err error) error {
	return fmt.Errorf("instantiating %s %q on %s: %w", attachment.label, attachment.formulaName, beadID, err)
}

// slingPlainBead handles plain bead routing (no formula).
func slingPlainBead(opts SlingOpts, deps SlingDeps, beadID string, result SlingResult) (SlingResult, error) {
	return finalize(opts, deps, beadID, "bead", result)
}

// finalize executes the sling command, records telemetry, sets merge
// metadata, creates auto-convoy, pokes the controller, and signals nudge.
func finalize(opts SlingOpts, deps SlingDeps, beadID, method string, result SlingResult) (SlingResult, error) {
	a := opts.Target

	// Execute routing -- prefer typed Router, fall back to shell Runner.
	if err := routeSlingBead(a, deps, beadID); err != nil {
		telemetry.RecordSling(context.Background(), a.QualifiedName(), TargetType(&a), method, err)
		return result, fmt.Errorf("%w", err)
	}
	telemetry.RecordSling(context.Background(), a.QualifiedName(), TargetType(&a), method, nil)

	// Merge strategy metadata.
	applyMergeStrategyMetadata(&result, opts, deps, beadID)

	// Auto-convoy.
	applyAutoConvoy(&result, opts, deps, beadID)

	result.BeadID = beadID
	result.Method = method

	// Poke controller.
	if !opts.SkipPoke && deps.Notify != nil {
		deps.Notify.PokeController(deps.CityPath)
	}

	// Signal nudge.
	if opts.Nudge {
		result.NudgeAgent = &a
	}

	return result, nil
}

func routeSlingBead(a config.Agent, deps SlingDeps, beadID string) error {
	slingEnv := ResolveSlingEnv(a, deps)
	rigDir := SlingDirForBead(deps.Cfg, deps.CityPath, beadID)
	if deps.Router != nil {
		return deps.Router.Route(context.Background(), RouteRequest{
			BeadID:  beadID,
			Target:  a.QualifiedName(),
			WorkDir: rigDir,
			Env:     slingEnv,
		})
	}
	slingCmd := BuildSlingCommandForAgent("sling_query", a.EffectiveSlingQuery(), beadID, deps.CityPath, deps.CityName, a, deps.Cfg.Rigs, deps.Stderr)
	_, err := deps.Runner(rigDir, slingCmd, slingEnv)
	return err
}

func applyMergeStrategyMetadata(result *SlingResult, opts SlingOpts, deps SlingDeps, beadID string) {
	if opts.Merge == "" || deps.Store == nil {
		return
	}
	if err := deps.Store.SetMetadata(beadID, "merge_strategy", opts.Merge); err != nil {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("setting merge strategy: %v", err))
	}
}

func applyAutoConvoy(result *SlingResult, opts SlingOpts, deps SlingDeps, beadID string) {
	if opts.NoConvoy || opts.IsFormula || deps.Store == nil {
		return
	}
	exists, err := ProbeBeadInStore(deps.Store, beadID)
	if err != nil {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("checking bead before auto-convoy: %v", err))
		return
	}
	if !exists {
		appendMissingConvoyWarning(result, opts.Force, beadID)
		return
	}
	createAutoConvoy(result, opts, deps, beadID)
}

func appendMissingConvoyWarning(result *SlingResult, force bool, beadID string) {
	if force {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("forced dispatch skipped missing-bead validation for %s; no local auto-convoy created", beadID))
		return
	}
	result.MetadataErrors = append(result.MetadataErrors,
		fmt.Sprintf("skipping auto-convoy: bead %s is not present in the local store", beadID))
}

func createAutoConvoy(result *SlingResult, opts SlingOpts, deps SlingDeps, beadID string) {
	var convoyLabels []string
	if opts.Owned {
		convoyLabels = []string{"owned"}
	}
	convoy, err := deps.Store.Create(beads.Bead{
		Title:  fmt.Sprintf("sling-%s", beadID),
		Type:   "convoy",
		Labels: convoyLabels,
	})
	if err != nil {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("creating auto-convoy: %v", err))
		return
	}
	parentID := convoy.ID
	if err := deps.Store.Update(beadID, beads.UpdateOpts{ParentID: &parentID}); err != nil {
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("linking bead to convoy: %v", err))
		return
	}
	result.ConvoyID = convoy.ID
}

// doStartGraphWorkflow performs post-instantiation graph workflow setup.
func doStartGraphWorkflow(rootID, sourceBeadID string, a config.Agent, method string, deps SlingDeps) (SlingResult, error) {
	var result SlingResult
	result.Target = a.QualifiedName()
	result.Method = method
	result.WorkflowID = rootID
	result.BeadID = rootID

	SlingTracef("workflow-start begin root=%s source=%s agent=%s method=%s", rootID, sourceBeadID, a.QualifiedName(), method)

	if err := PromoteWorkflowLaunchBead(deps.Store, rootID); err != nil {
		return result, fmt.Errorf("setting workflow root %s in_progress: %w", rootID, err)
	}
	if sourceBeadID != "" {
		if err := deps.Store.SetMetadata(rootID, "gc.source_bead_id", sourceBeadID); err != nil {
			return result, fmt.Errorf("setting gc.source_bead_id on workflow %s: %w", rootID, err)
		}
		if sourceStoreRef := strings.TrimSpace(deps.StoreRef); sourceStoreRef != "" {
			if err := deps.Store.SetMetadata(rootID, sourceworkflow.SourceStoreRefMetadataKey, sourceStoreRef); err != nil {
				return result, fmt.Errorf("setting %s on workflow %s: %w", sourceworkflow.SourceStoreRefMetadataKey, rootID, err)
			}
		}
		// Graph workflow launches repoint the source bead at the active root so
		// witness/source lookups resume from the workflow currently in control.
		if err := deps.Store.SetMetadata(sourceBeadID, "workflow_id", rootID); err != nil {
			return result, fmt.Errorf("setting workflow_id on %s: %w", sourceBeadID, err)
		}
	}
	telemetry.RecordSling(context.Background(), a.QualifiedName(), TargetType(&a), method, nil)
	if deps.Notify != nil {
		deps.Notify.PokeController(deps.CityPath)
	}
	if deps.Notify != nil {
		deps.Notify.PokeControlDispatch(deps.CityPath)
	}
	return result, nil
}

type pendingSourceWorkflowLaunch struct {
	workflowID string
	storeRef   string
	finalize   func() (SlingResult, error)
	rollback   func() error
}

type sourceWorkflowRoot struct {
	root     beads.Bead
	store    beads.Store
	storeRef string
}

type workflowRestoreState struct {
	rootID    string
	store     beads.Store
	storeRef  string
	snapshots []sourceworkflow.WorkflowBeadSnapshot
}

func listSourceWorkflowRoots(deps SlingDeps, sourceBeadID string) ([]sourceWorkflowRoot, error) {
	sourceStoreRef := strings.TrimSpace(deps.StoreRef)
	if deps.SourceWorkflowStores == nil {
		return sourceWorkflowRootsForStore(deps.Store, sourceBeadID, sourceStoreRef, sourceStoreRef)
	}
	stores, err := deps.SourceWorkflowStores()
	if err != nil {
		return nil, err
	}
	roots := make([]sourceWorkflowRoot, 0)
	seen := make(map[string]struct{}, len(stores))
	for i, info := range stores {
		var added []sourceWorkflowRoot
		added, err = sourceWorkflowRootsForIndexedStore(info, i, sourceBeadID, sourceStoreRef, seen)
		if err != nil {
			return nil, err
		}
		roots = append(roots, added...)
	}
	slices.SortFunc(roots, func(a, b sourceWorkflowRoot) int {
		if cmp := strings.Compare(a.storeRef, b.storeRef); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.root.ID, b.root.ID)
	})
	return roots, nil
}

func sourceWorkflowRootsForStore(store beads.Store, sourceBeadID, sourceStoreRef, rootStoreRef string) ([]sourceWorkflowRoot, error) {
	roots, err := sourceworkflow.ListLiveRoots(store, sourceBeadID, sourceStoreRef, rootStoreRef)
	if err != nil {
		return nil, err
	}
	out := make([]sourceWorkflowRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, sourceWorkflowRoot{root: root, store: store, storeRef: rootStoreRef})
	}
	return out, nil
}

func sourceWorkflowRootsForIndexedStore(info SourceWorkflowStore, index int, sourceBeadID, sourceStoreRef string, seen map[string]struct{}) ([]sourceWorkflowRoot, error) {
	if info.Store == nil {
		return nil, nil
	}
	rootStoreRef := strings.TrimSpace(info.StoreRef)
	roots, err := sourceWorkflowRootsForStore(info.Store, sourceBeadID, sourceStoreRef, rootStoreRef)
	if err != nil {
		return nil, err
	}
	return unseenSourceWorkflowRoots(roots, rootStoreRef, index, seen), nil
}

func unseenSourceWorkflowRoots(roots []sourceWorkflowRoot, storeRef string, index int, seen map[string]struct{}) []sourceWorkflowRoot {
	keyScope := storeRef
	if keyScope == "" {
		keyScope = fmt.Sprintf("store#%d", index)
	}
	out := make([]sourceWorkflowRoot, 0, len(roots))
	for _, root := range roots {
		key := keyScope + "\x00" + root.root.ID
		if _, found := seen[key]; found {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, root)
	}
	return out
}

func pendingGraphWorkflowLaunch(rootID, sourceBeadID string, a config.Agent, method, formulaName string, deps SlingDeps) pendingSourceWorkflowLaunch {
	return pendingSourceWorkflowLaunch{
		workflowID: rootID,
		storeRef:   strings.TrimSpace(deps.StoreRef),
		finalize: func() (SlingResult, error) {
			result, err := doStartGraphWorkflow(rootID, sourceBeadID, a, method, deps)
			result.FormulaName = formulaName
			return result, err
		},
		rollback: func() error {
			_, err := sourceworkflow.CloseWorkflowSubtree(deps.Store, rootID)
			return err
		},
	}
}

func sameWorkflowRoot(root sourceWorkflowRoot, workflowID, storeRef string) bool {
	return root.root.ID == strings.TrimSpace(workflowID) &&
		sourceworkflow.NormalizeSourceStoreRef(root.storeRef) == sourceworkflow.NormalizeSourceStoreRef(storeRef)
}

func blockingWorkflowIDs(roots []sourceWorkflowRoot) []string {
	ids := make([]string, 0, len(roots))
	for _, root := range roots {
		if root.root.ID == "" {
			continue
		}
		ids = append(ids, root.root.ID)
	}
	slices.Sort(ids)
	return ids
}

func snapshotBlockingWorkflowState(roots []sourceWorkflowRoot, replacement pendingSourceWorkflowLaunch) ([]workflowRestoreState, error) {
	states := make([]workflowRestoreState, 0, len(roots))
	for _, root := range roots {
		if root.root.ID == "" || sameWorkflowRoot(root, replacement.workflowID, replacement.storeRef) {
			continue
		}
		snapshots, err := sourceworkflow.SnapshotOpenWorkflowBeads(root.store, root.root.ID)
		if err != nil {
			return nil, err
		}
		states = append(states, workflowRestoreState{
			rootID:    root.root.ID,
			store:     root.store,
			storeRef:  root.storeRef,
			snapshots: snapshots,
		})
	}
	return states, nil
}

func restoreBlockingWorkflowState(states []workflowRestoreState) error {
	var restoreErr error
	for _, state := range states {
		if err := sourceworkflow.RestoreWorkflowBeads(state.store, state.snapshots); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore workflow %s in %s: %w", state.rootID, state.storeRef, err))
		}
	}
	return restoreErr
}

func rollbackSourceWorkflowReplacement(launch pendingSourceWorkflowLaunch, store beads.Store, sourceBeadID, previousWorkflowID string, states []workflowRestoreState) error {
	var rollbackErr error
	if launch.rollback != nil {
		if err := launch.rollback(); err != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("rollback new workflow %s: %w", launch.workflowID, err))
		}
	}
	if sourceBeadID != "" {
		if err := store.SetMetadata(sourceBeadID, "workflow_id", previousWorkflowID); err != nil && !errors.Is(err, beads.ErrNotFound) {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restore source workflow_id on %s: %w", sourceBeadID, err))
		}
	}
	if err := restoreBlockingWorkflowState(states); err != nil {
		rollbackErr = errors.Join(rollbackErr, err)
	}
	return rollbackErr
}

func withSourceWorkflowLaunchLock(ctx context.Context, deps SlingDeps, sourceBeadID string, force bool, fn func() (pendingSourceWorkflowLaunch, error)) (SlingResult, error) {
	sourceBeadID = sourceworkflow.NormalizeSourceBeadID(sourceBeadID)
	if sourceBeadID == "" {
		launch, err := fn()
		if err != nil {
			return SlingResult{}, err
		}
		return launch.finalize()
	}
	var result SlingResult
	err := sourceworkflow.WithLock(ctx, deps.CityPath, sourceWorkflowLockScope(deps), sourceBeadID, func() error {
		var err error
		result, err = completeSourceWorkflowLaunch(deps, sourceBeadID, force, fn)
		return err
	})
	return result, err
}

func completeSourceWorkflowLaunch(deps SlingDeps, sourceBeadID string, force bool, fn func() (pendingSourceWorkflowLaunch, error)) (SlingResult, error) {
	previousWorkflowID, blockingRoots, err := loadSourceWorkflowState(deps, sourceBeadID)
	if err != nil {
		return SlingResult{}, err
	}
	if err := rejectSourceWorkflowConflict(sourceBeadID, force, blockingRoots); err != nil {
		return SlingResult{}, err
	}
	launch, err := fn()
	if err != nil {
		return SlingResult{}, err
	}
	if launch.workflowID == "" {
		return SlingResult{}, fmt.Errorf("source workflow launch for %s returned empty workflow id", sourceBeadID)
	}
	restoreState, err := snapshotBlockingWorkflowState(blockingRoots, launch)
	if err != nil {
		return SlingResult{}, rollbackLaunchError(err, launch, deps, sourceBeadID, previousWorkflowID, nil)
	}
	if err := closeSupersededWorkflows(blockingRoots, launch, force, deps, sourceBeadID, previousWorkflowID, restoreState); err != nil {
		return SlingResult{}, err
	}
	return finalizeSourceWorkflowLaunch(deps, sourceBeadID, launch, previousWorkflowID, restoreState)
}

func finalizeSourceWorkflowLaunch(deps SlingDeps, sourceBeadID string, launch pendingSourceWorkflowLaunch, previousWorkflowID string, restoreState []workflowRestoreState) (SlingResult, error) {
	result, err := launch.finalize()
	if err != nil {
		return SlingResult{}, rollbackLaunchError(err, launch, deps, sourceBeadID, previousWorkflowID, restoreState)
	}
	if err := verifySourceWorkflowLaunch(deps, sourceBeadID, launch, &result); err != nil {
		return SlingResult{}, rollbackLaunchError(err, launch, deps, sourceBeadID, previousWorkflowID, restoreState)
	}
	return result, nil
}

func loadSourceWorkflowState(deps SlingDeps, sourceBeadID string) (string, []sourceWorkflowRoot, error) {
	previousWorkflowID := ""
	sourceBead, err := deps.Store.Get(sourceBeadID)
	if err != nil && !errors.Is(err, beads.ErrNotFound) {
		return "", nil, fmt.Errorf("get source bead %s: %w", sourceBeadID, err)
	}
	if err == nil {
		previousWorkflowID = strings.TrimSpace(sourceBead.Metadata["workflow_id"])
	}
	roots, err := listSourceWorkflowRoots(deps, sourceBeadID)
	if err != nil {
		return "", nil, fmt.Errorf("list live workflows for %s: %w", sourceBeadID, err)
	}
	return previousWorkflowID, append([]sourceWorkflowRoot(nil), roots...), nil
}

func rejectSourceWorkflowConflict(sourceBeadID string, force bool, roots []sourceWorkflowRoot) error {
	if force || len(roots) == 0 {
		return nil
	}
	return &sourceworkflow.ConflictError{
		SourceBeadID: sourceBeadID,
		WorkflowIDs:  blockingWorkflowIDs(roots),
	}
}

func closeSupersededWorkflows(roots []sourceWorkflowRoot, launch pendingSourceWorkflowLaunch, force bool, deps SlingDeps, sourceBeadID, previousWorkflowID string, restoreState []workflowRestoreState) error {
	if !force {
		return nil
	}
	for _, root := range roots {
		if root.root.ID == "" || sameWorkflowRoot(root, launch.workflowID, launch.storeRef) {
			continue
		}
		if _, err := sourceworkflow.CloseWorkflowSubtree(root.store, root.root.ID); err != nil {
			closeErr := fmt.Errorf("close superseded workflow %s for %s: %w", root.root.ID, sourceBeadID, err)
			return rollbackLaunchError(closeErr, launch, deps, sourceBeadID, previousWorkflowID, restoreState)
		}
	}
	return nil
}

func rollbackLaunchError(err error, launch pendingSourceWorkflowLaunch, deps SlingDeps, sourceBeadID, previousWorkflowID string, restoreState []workflowRestoreState) error {
	if rollbackErr := rollbackSourceWorkflowReplacement(launch, deps.Store, sourceBeadID, previousWorkflowID, restoreState); rollbackErr != nil {
		return errors.Join(err, rollbackErr)
	}
	return err
}

func verifySourceWorkflowLaunch(deps SlingDeps, sourceBeadID string, launch pendingSourceWorkflowLaunch, result *SlingResult) error {
	roots, err := listSourceWorkflowRoots(deps, sourceBeadID)
	if err != nil {
		// A transient store error while re-listing is recoverable because
		// finalize already succeeded while the lock is still held.
		result.MetadataErrors = append(result.MetadataErrors,
			fmt.Sprintf("verify live workflows for %s: %v", sourceBeadID, err))
		return nil
	}
	if slices.ContainsFunc(roots, func(root sourceWorkflowRoot) bool {
		return sameWorkflowRoot(root, result.WorkflowID, launch.storeRef)
	}) {
		return nil
	}
	return fmt.Errorf("workflow %s not visible for source bead %s after launch", result.WorkflowID, sourceBeadID)
}

// attachBatchFormula launches one batch-child formula. The caller passes the
// pre-computed isGraph flag from the one-shot formula compile at the top of
// DoSlingBatch so that compiling N times for N children becomes a single
// compile per batch.
func attachBatchFormula(ctx context.Context, opts SlingOpts, deps SlingDeps, child beads.Bead, a config.Agent, formulaName, formulaLabel, method string, isGraph bool) (SlingResult, error) {
	childVars := BuildSlingFormulaVars(formulaName, child.ID, opts.Vars, a, deps)
	run := func() (SlingResult, error) {
		mResult, err := InstantiateSlingFormula(ctx, formulaName, SlingFormulaSearchPaths(deps, a), molecule.Options{
			Title:            opts.Title,
			Vars:             childVars,
			PriorityOverride: ClonePriorityPtr(child.Priority),
		}, child.ID, opts.ScopeKind, opts.ScopeRef, a, deps)
		if err != nil {
			return SlingResult{}, fmt.Errorf("instantiating %s %q on %s: %w", formulaLabel, formulaName, child.ID, err)
		}
		if mResult.GraphWorkflow || IsGraphWorkflowAttachment(deps.Store, mResult.RootID) {
			wfResult, wfErr := doStartGraphWorkflow(mResult.RootID, child.ID, a, method, deps)
			wfResult.FormulaName = formulaName
			return wfResult, wfErr
		}
		result := SlingResult{
			BeadID:      child.ID,
			Target:      a.QualifiedName(),
			Method:      method,
			WispRootID:  mResult.RootID,
			FormulaName: formulaName,
		}
		if err := deps.Store.SetMetadata(child.ID, "molecule_id", mResult.RootID); err != nil {
			result.MetadataErrors = append(result.MetadataErrors,
				fmt.Sprintf("setting molecule_id on %s: %v", child.ID, err))
		}
		return result, nil
	}
	runGraph := func() (pendingSourceWorkflowLaunch, error) {
		mResult, err := InstantiateSlingFormula(ctx, formulaName, SlingFormulaSearchPaths(deps, a), molecule.Options{
			Title:            opts.Title,
			Vars:             childVars,
			PriorityOverride: ClonePriorityPtr(child.Priority),
		}, child.ID, opts.ScopeKind, opts.ScopeRef, a, deps)
		if err != nil {
			return pendingSourceWorkflowLaunch{}, fmt.Errorf("instantiating %s %q on %s: %w", formulaLabel, formulaName, child.ID, err)
		}
		return pendingGraphWorkflowLaunch(mResult.RootID, child.ID, a, method, formulaName, deps), nil
	}
	if !isGraph {
		return run()
	}
	return withSourceWorkflowLaunchLock(ctx, deps, child.ID, opts.Force, runGraph)
}

func isGraphSlingFormula(ctx context.Context, formulaName string, searchPaths []string, vars map[string]string) (bool, error) {
	recipe, err := formula.CompileWithoutRuntimeVarValidation(ctx, formulaName, searchPaths, vars)
	if err != nil {
		return false, err
	}
	return IsCompiledGraphWorkflow(recipe), nil
}

func validateSlingFormulaRuntimeVars(ctx context.Context, formulaName string, searchPaths []string, opts molecule.Options) error {
	recipe, err := formula.CompileWithoutRuntimeVarValidation(ctx, formulaName, searchPaths, opts.Vars)
	if err != nil {
		return err
	}
	return molecule.ValidateRecipeRuntimeVars(recipe, opts)
}

func validateBatchSlingFormulaRuntimeVars(ctx context.Context, formulaName string, searchPaths []string, opts SlingOpts, open []beads.Bead, a config.Agent, deps SlingDeps) error {
	for _, child := range open {
		childVars := BuildSlingFormulaVars(formulaName, child.ID, opts.Vars, a, deps)
		if err := validateSlingFormulaRuntimeVars(ctx, formulaName, searchPaths, molecule.Options{
			Title: opts.Title,
			Vars:  childVars,
		}); err != nil {
			return fmt.Errorf("child %s: %w", child.ID, err)
		}
	}
	return nil
}

func sourceWorkflowLockScope(deps SlingDeps) string {
	cityPath := strings.TrimSpace(deps.CityPath)
	if cityPath == "" {
		return strings.TrimSpace(deps.StoreRef)
	}
	storeRef := strings.TrimSpace(deps.StoreRef)
	switch {
	case storeRef == "", strings.HasPrefix(storeRef, "city:"):
		return filepath.Clean(cityPath)
	case strings.HasPrefix(storeRef, "rig:"):
		rigName := strings.TrimPrefix(storeRef, "rig:")
		if deps.Cfg != nil {
			for _, rig := range deps.Cfg.Rigs {
				if rig.Name != rigName {
					continue
				}
				rigPath := rig.Path
				if !filepath.IsAbs(rigPath) {
					rigPath = filepath.Join(cityPath, rigPath)
				}
				return filepath.Clean(rigPath)
			}
		}
	}
	return storeRef
}

// DoSlingBatch handles convoy expansion before delegating to DoSling.
func DoSlingBatch(opts SlingOpts, deps SlingDeps, querier BeadChildQuerier) (SlingResult, error) {
	if opts.IsFormula || querier == nil {
		return DoSling(opts, deps, querier)
	}
	return runSlingBatch(opts, deps, querier)
}

func runSlingBatch(opts SlingOpts, deps SlingDeps, querier BeadChildQuerier) (SlingResult, error) {
	a := opts.Target
	target, err := resolveSlingBatchTarget(opts, deps, querier)
	if err != nil {
		return SlingResult{Target: a.QualifiedName()}, err
	}
	if target.delegate {
		return delegateSlingBatch(opts, deps, target.querier)
	}
	isContainer, err := validateSlingBatchTarget(opts, deps, target)
	if err != nil {
		return SlingResult{}, err
	}
	if !isContainer {
		return delegateSlingBatchWithValidation(opts, deps, target)
	}
	children, open, skipped, err := loadSlingBatchChildren(target)
	if err != nil {
		return SlingResult{}, err
	}
	if err := guardSlingBatchRoute(opts, deps, target.bead); err != nil {
		return SlingResult{}, err
	}
	if opts.DryRun {
		return slingBatchPreview(a, target.bead, children, open, skipped), nil
	}
	work := newSlingBatchWork(opts, deps, target, children, open, skipped)
	return executeSlingBatch(work)
}

type slingBatchTarget struct {
	bead             beads.Bead
	querier          BeadChildQuerier
	containerQuerier BeadQuerier
	delegate         bool
}

func resolveSlingBatchTarget(opts SlingOpts, deps SlingDeps, querier BeadChildQuerier) (slingBatchTarget, error) {
	target := slingBatchTarget{querier: querier, containerQuerier: BeadQuerier(querier)}
	b, err := querier.Get(opts.BeadOrFormula)
	if err == nil {
		target.bead = b
		return target, nil
	}
	if !errors.Is(err, beads.ErrNotFound) {
		return target, &BeadLookupError{BeadID: opts.BeadOrFormula, StoreRef: deps.StoreRef, Err: err}
	}
	selected, ok := selectedStoreContainer(opts, deps)
	if !ok {
		target.delegate = true
		return target, nil
	}
	// The caller's querier could not see the container, so deps.Store
	// becomes authoritative for both validation and child expansion.
	target.bead = selected
	target.querier = deps.Store
	target.containerQuerier = deps.Store
	return target, nil
}

func validateSlingBatchTarget(opts SlingOpts, deps SlingDeps, target slingBatchTarget) (bool, error) {
	if target.bead.Type == "epic" || beads.IsContainerType(target.bead.Type) {
		if shouldValidateExistingBead(opts) {
			if err := validateExistingBeadInQuerier(opts.BeadOrFormula, deps.StoreRef, target.containerQuerier); err != nil {
				return false, err
			}
		}
	}
	if target.bead.Type == "epic" {
		return false, fmt.Errorf("bead %s is an epic; first-class support is for convoys only", target.bead.ID)
	}
	return beads.IsContainerType(target.bead.Type), nil
}

func delegateSlingBatch(opts SlingOpts, deps SlingDeps, querier BeadChildQuerier) (SlingResult, error) {
	singleOpts := opts
	singleOpts.IsFormula = false
	return DoSling(singleOpts, deps, querier)
}

func delegateSlingBatchWithValidation(opts SlingOpts, deps SlingDeps, target slingBatchTarget) (SlingResult, error) {
	singleOpts := opts
	singleOpts.IsFormula = false
	singleDeps := deps
	singleDeps.ValidationQuerier = target.containerQuerier
	return DoSling(singleOpts, singleDeps, target.querier)
}

func loadSlingBatchChildren(target slingBatchTarget) ([]beads.Bead, []beads.Bead, []beads.Bead, error) {
	children, err := target.querier.List(beads.ListQuery{ParentID: target.bead.ID, IncludeClosed: true, Sort: beads.SortCreatedAsc})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("listing children of %s: %w", target.bead.ID, err)
	}
	var open, skipped []beads.Bead
	for _, child := range children {
		if child.Status == "open" {
			open = append(open, child)
			continue
		}
		skipped = append(skipped, child)
	}
	if len(open) == 0 {
		return nil, nil, nil, fmt.Errorf("%s %s has no open children", target.bead.Type, target.bead.ID)
	}
	return children, open, skipped, nil
}

func guardSlingBatchRoute(opts SlingOpts, deps SlingDeps, bead beads.Bead) error {
	if opts.Force || opts.DryRun {
		return nil
	}
	if err := CrossRigRouteError(bead.ID, opts.Target, deps.Cfg); err != nil {
		return err
	}
	return nil
}

func slingBatchPreview(a config.Agent, bead beads.Bead, children, open, skipped []beads.Bead) SlingResult {
	return SlingResult{
		DryRun: true,
		Target: a.QualifiedName(),
		BeadID: bead.ID,
		Method: "batch",
		SlingBatchResult: SlingBatchResult{
			ContainerType: bead.Type,
			Total:         len(children),
			Routed:        len(open),
			Skipped:       len(skipped),
		},
	}
}

type slingBatchWork struct {
	opts         SlingOpts
	deps         SlingDeps
	target       slingBatchTarget
	agent        config.Agent
	children     []beads.Bead
	open         []beads.Bead
	skipped      []beads.Bead
	result       SlingResult
	formulaName  string
	formulaLabel string
	isGraph      bool
	batchMethod  string
	stats        slingBatchStats
}

type slingBatchStats struct {
	routed      int
	failed      int
	idempotent  int
	childErrors []error
}

func newSlingBatchWork(opts SlingOpts, deps SlingDeps, target slingBatchTarget, children, open, skipped []beads.Bead) slingBatchWork {
	return slingBatchWork{
		opts:     opts,
		deps:     deps,
		target:   target,
		agent:    opts.Target,
		children: children,
		open:     open,
		skipped:  skipped,
		result: SlingResult{
			Target: opts.Target.QualifiedName(),
			BeadID: target.bead.ID,
			SlingBatchResult: SlingBatchResult{
				ContainerType: target.bead.Type,
			},
		},
	}
}

func executeSlingBatch(work slingBatchWork) (SlingResult, error) {
	if err := prepareSlingBatchRouting(&work); err != nil {
		return work.result, err
	}
	routeSlingBatchChildren(&work)
	appendSlingBatchSkipped(&work)
	return finishSlingBatch(work)
}

func prepareSlingBatchRouting(work *slingBatchWork) error {
	work.formulaName = slingBatchFormulaName(work.opts, work.agent)
	work.formulaLabel = slingBatchFormulaLabel(work.opts)
	if work.formulaName != "" {
		if err := prepareSlingBatchFormula(work); err != nil {
			return err
		}
	}
	work.batchMethod = slingBatchMethod(work.opts, work.agent)
	work.result.Method = work.batchMethod
	work.result.Total = len(work.children)
	return nil
}

func slingBatchFormulaName(opts SlingOpts, a config.Agent) string {
	if opts.OnFormula != "" {
		return opts.OnFormula
	}
	if !opts.IsFormula && !opts.NoFormula {
		return a.EffectiveDefaultSlingFormula()
	}
	return ""
}

func slingBatchFormulaLabel(opts SlingOpts) string {
	if opts.OnFormula != "" {
		return "formula"
	}
	return "default formula"
}

func slingBatchMethod(opts SlingOpts, a config.Agent) string {
	switch {
	case opts.OnFormula != "":
		return "batch-on"
	case !opts.NoFormula && a.EffectiveDefaultSlingFormula() != "":
		return "batch-default-on"
	default:
		return "batch"
	}
}

func prepareSlingBatchFormula(work *slingBatchWork) error {
	formulaVars := BuildSlingFormulaVars(work.formulaName, "", work.opts.Vars, work.agent, work.deps)
	searchPaths := SlingFormulaSearchPaths(work.deps, work.agent)
	isGraph, err := isGraphSlingFormula(context.Background(), work.formulaName, searchPaths, formulaVars)
	if err != nil {
		return fmt.Errorf("instantiating formula %q on %s %s: %w", work.formulaName, work.target.bead.Type, work.target.bead.ID, err)
	}
	if err := validateBatchSlingFormulaRuntimeVars(context.Background(), work.formulaName, searchPaths, work.opts, work.open, work.agent, work.deps); err != nil {
		return fmt.Errorf("instantiating formula %q on %s %s: %w", work.formulaName, work.target.bead.Type, work.target.bead.ID, err)
	}
	checkAttachments := CheckBatchNoMoleculeChildren
	if isGraph && work.opts.Force {
		checkAttachments = CheckBatchNoMoleculeChildrenAllowLiveWorkflow
	}
	if err := checkAttachments(work.target.querier, work.open, work.deps.Store, &work.result); err != nil {
		return fmt.Errorf("%w", err)
	}
	work.isGraph = isGraph
	return nil
}

func routeSlingBatchChildren(work *slingBatchWork) {
	for _, child := range work.open {
		childResult, err := routeSlingBatchChild(work, child)
		work.result.Children = append(work.result.Children, childResult)
		switch {
		case childResult.Skipped:
			work.stats.idempotent++
		case err != nil:
			work.stats.failed++
			work.stats.childErrors = append(work.stats.childErrors, err)
		case childResult.Routed:
			work.stats.routed++
		}
	}
}

func routeSlingBatchChild(work *slingBatchWork, child beads.Bead) (SlingChildResult, error) {
	childResult := SlingChildResult{BeadID: child.ID}
	if !work.opts.Force {
		check := CheckBeadState(work.target.querier, child.ID, work.agent, work.deps)
		if check.Idempotent {
			childResult.Skipped = true
			return childResult, nil
		}
		work.result.BeadWarnings = append(work.result.BeadWarnings, check.Warnings...)
	}
	if work.formulaName != "" {
		formulaResult, err := attachBatchFormula(context.Background(), work.opts, work.deps, child, work.agent, work.formulaName, work.formulaLabel, work.batchMethod, work.isGraph)
		if err != nil {
			return failSlingBatchChild(work, childResult, err)
		}
		childResult.FormulaName = formulaResult.FormulaName
		childResult.WorkflowID = formulaResult.WorkflowID
		childResult.WispRootID = formulaResult.WispRootID
		work.result.MetadataErrors = append(work.result.MetadataErrors, formulaResult.MetadataErrors...)
		if formulaResult.WorkflowID != "" {
			childResult.Routed = true
			return childResult, nil
		}
	}
	if err := routeSlingBatchBead(work, child); err != nil {
		return failSlingBatchChild(work, childResult, err)
	}
	telemetry.RecordSling(context.Background(), work.agent.QualifiedName(), TargetType(&work.agent), work.batchMethod, nil)
	childResult.Routed = true
	return childResult, nil
}

func failSlingBatchChild(work *slingBatchWork, child SlingChildResult, err error) (SlingChildResult, error) {
	child.Failed = true
	child.FailReason = err.Error()
	telemetry.RecordSling(context.Background(), work.agent.QualifiedName(), TargetType(&work.agent), work.batchMethod, err)
	return child, err
}

func routeSlingBatchBead(work *slingBatchWork, child beads.Bead) error {
	childEnv := ResolveSlingEnv(work.agent, work.deps)
	rigDir := SlingDirForBead(work.deps.Cfg, work.deps.CityPath, child.ID)
	if work.deps.Router != nil {
		return work.deps.Router.Route(context.Background(), RouteRequest{
			BeadID:  child.ID,
			Target:  work.agent.QualifiedName(),
			WorkDir: rigDir,
			Env:     childEnv,
		})
	}
	slingCmd := BuildSlingCommandForAgent("sling_query", work.agent.EffectiveSlingQuery(), child.ID, work.deps.CityPath, work.deps.CityName, work.agent, work.deps.Cfg.Rigs, work.deps.Stderr)
	_, err := work.deps.Runner(rigDir, slingCmd, childEnv)
	return err
}

func appendSlingBatchSkipped(work *slingBatchWork) {
	for _, child := range work.skipped {
		work.result.Children = append(work.result.Children, SlingChildResult{
			BeadID:  child.ID,
			Status:  child.Status,
			Skipped: true,
		})
	}
}

func finishSlingBatch(work slingBatchWork) (SlingResult, error) {
	work.result.Routed = work.stats.routed
	work.result.Failed = work.stats.failed
	work.result.Skipped = work.stats.idempotent + len(work.skipped)
	work.result.IdempotentCt = work.stats.idempotent
	if work.opts.Nudge && work.stats.routed > 0 {
		work.result.NudgeAgent = &work.agent
	}
	if work.stats.failed == 0 {
		return work.result, nil
	}
	summary := fmt.Errorf("%d/%d children failed", work.stats.failed, len(work.open))
	joined := append([]error{summary}, work.stats.childErrors...)
	return work.result, errors.Join(joined...)
}

func selectedStoreContainer(opts SlingOpts, deps SlingDeps) (beads.Bead, bool) {
	if deps.Store == nil {
		return beads.Bead{}, false
	}
	b, err := deps.Store.Get(opts.BeadOrFormula)
	if err != nil {
		return beads.Bead{}, false
	}
	return b, b.Type == "epic" || beads.IsContainerType(b.Type)
}
