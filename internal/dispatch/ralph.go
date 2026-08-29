package dispatch

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/molecule"
)

func processRalphCheck(store beads.Store, bead beads.Bead, opts ProcessOptions) (ControlResult, error) {
	if bead.Metadata["gc.terminal"] == "true" {
		return ControlResult{}, nil
	}
	check, err := loadRalphCheckContext(store, bead)
	if err != nil {
		return ControlResult{}, err
	}
	result, err := runRalphCheck(store, bead, check.subject, check.attempt, opts)
	if err != nil {
		return ControlResult{}, err
	}
	tracef("ralph check-result bead=%s logical=%s attempt=%d outcome=%s exit=%v", bead.ID, check.logicalID, check.attempt, result.Outcome, result.ExitCode)
	if err := persistCheckResult(store, bead.ID, result); err != nil {
		return ControlResult{}, fmt.Errorf("%s: persisting check result: %w", bead.ID, err)
	}

	if result.Outcome == convergence.GatePass {
		return completeRalphPass(store, bead, check)
	}

	if check.attempt >= check.maxAttempts {
		return completeRalphFailure(store, bead, check)
	}
	return retryRalphCheck(store, bead, check, opts)
}

type ralphCheckContext struct {
	attempt     int
	maxAttempts int
	logicalID   string
	subject     beads.Bead
}

func loadRalphCheckContext(store beads.Store, bead beads.Bead) (ralphCheckContext, error) {
	if bead.Metadata["gc.check_mode"] != "exec" {
		return ralphCheckContext{}, fmt.Errorf("%s: unsupported check mode %q", bead.ID, bead.Metadata["gc.check_mode"])
	}
	attempt, err := parseRalphAttempt(bead, "gc.attempt")
	if err != nil {
		return ralphCheckContext{}, err
	}
	maxAttempts, err := parseRalphAttempt(bead, "gc.max_attempts")
	if err != nil {
		return ralphCheckContext{}, err
	}
	logicalID := resolveLogicalBeadID(store, bead)
	if logicalID == "" {
		return ralphCheckContext{}, fmt.Errorf("%s: could not resolve logical bead ID", bead.ID)
	}
	subjectID, err := resolveBlockingSubjectID(store, bead.ID)
	if err != nil {
		return ralphCheckContext{}, fmt.Errorf("%s: resolving subject: %w", bead.ID, err)
	}
	subject, err := store.Get(subjectID)
	if err != nil {
		return ralphCheckContext{}, fmt.Errorf("%s: loading subject %s: %w", bead.ID, subjectID, err)
	}
	return ralphCheckContext{attempt: attempt, maxAttempts: maxAttempts, logicalID: logicalID, subject: subject}, nil
}

func parseRalphAttempt(bead beads.Bead, key string) (int, error) {
	attempt, err := strconv.Atoi(bead.Metadata[key])
	if err != nil || attempt < 1 {
		return 0, fmt.Errorf("%s: invalid %s %q", bead.ID, key, bead.Metadata[key])
	}
	return attempt, nil
}

func completeRalphPass(store beads.Store, bead beads.Bead, check ralphCheckContext) (ControlResult, error) {
	if err := setOutcomeAndClose(store, bead.ID, "pass"); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing passed check: %w", bead.ID, err)
	}
	if outputJSON := check.subject.Metadata["gc.output_json"]; outputJSON != "" {
		if err := store.SetMetadata(check.logicalID, "gc.output_json", outputJSON); err != nil {
			return ControlResult{}, fmt.Errorf("%s: propagating gc.output_json to logical bead: %w", check.logicalID, err)
		}
	}
	if err := setOutcomeAndClose(store, check.logicalID, "pass"); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing logical bead: %w", check.logicalID, err)
	}
	return ControlResult{Processed: true, Action: "pass"}, nil
}

func completeRalphFailure(store beads.Store, bead beads.Bead, check ralphCheckContext) (ControlResult, error) {
	if err := store.SetMetadataBatch(check.logicalID, map[string]string{
		"gc.outcome":        "fail",
		"gc.failed_attempt": strconv.Itoa(check.attempt),
	}); err != nil {
		return ControlResult{}, fmt.Errorf("%s: marking logical failure: %w", check.logicalID, err)
	}
	if err := setOutcomeAndClose(store, bead.ID, "fail"); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing failed check: %w", bead.ID, err)
	}
	if err := setOutcomeAndClose(store, check.logicalID, "fail"); err != nil {
		return ControlResult{}, fmt.Errorf("%s: closing failed logical bead: %w", check.logicalID, err)
	}
	return ControlResult{Processed: true, Action: "fail"}, nil
}

func retryRalphCheck(store beads.Store, bead beads.Bead, check ralphCheckContext, opts ProcessOptions) (ControlResult, error) {
	nextAttempt := check.attempt + 1
	switch bead.Metadata["gc.retry_state"] {
	case "":
		tracef("ralph retry-mark-spawning bead=%s next=%d", bead.ID, nextAttempt)
		if err := store.SetMetadataBatch(bead.ID, map[string]string{
			"gc.retry_state":  "spawning",
			"gc.next_attempt": strconv.Itoa(nextAttempt),
		}); err != nil {
			return ControlResult{}, fmt.Errorf("%s: recording retry spawn start: %w", bead.ID, err)
		}
	case "spawning":
		// Resume partial append below.
	case "spawned":
		// Resume finalization below without cloning again.
	default:
		return ControlResult{}, fmt.Errorf("%s: unsupported gc.retry_state %q", bead.ID, bead.Metadata["gc.retry_state"])
	}
	if bead.Metadata["gc.retry_state"] != "spawned" {
		tracef("ralph retry-append-start bead=%s next=%d", bead.ID, nextAttempt)
		if _, err := appendRalphRetry(store, check.logicalID, check.subject, bead, nextAttempt, opts.CityPath); err != nil {
			return ControlResult{}, fmt.Errorf("%s: appending retry: %w", bead.ID, err)
		}
		tracef("ralph retry-append-done bead=%s next=%d", bead.ID, nextAttempt)
		if err := store.SetMetadataBatch(bead.ID, map[string]string{
			"gc.retry_state":  "spawned",
			"gc.next_attempt": strconv.Itoa(nextAttempt),
		}); err != nil {
			return ControlResult{}, fmt.Errorf("%s: recording retry spawn complete: %w", bead.ID, err)
		}
	}
	tracef("ralph retry-finalize-start bead=%s next=%d", bead.ID, nextAttempt)
	if err := finalizeRalphRetry(store, check.logicalID, bead.ID); err != nil {
		return ControlResult{}, fmt.Errorf("%s: finalizing retry: %w", bead.ID, err)
	}
	tracef("ralph retry-finalize-done bead=%s next=%d", bead.ID, nextAttempt)
	return ControlResult{Processed: true, Action: "retry"}, nil
}

func runRalphCheck(store beads.Store, bead, subject beads.Bead, attempt int, opts ProcessOptions) (convergence.GateResult, error) {
	if subject.Metadata["gc.outcome"] == "fail" {
		exitCode := 1
		return convergence.GateResult{
			Outcome:   convergence.GateFail,
			ExitCode:  &exitCode,
			Stderr:    fmt.Sprintf("attempt subject %s already failed", subject.ID),
			Truncated: false,
		}, nil
	}
	paths, err := resolveRalphCheckPaths(store, bead, opts)
	if err != nil {
		return convergence.GateResult{}, err
	}
	timeout, err := ralphCheckTimeout(bead)
	if err != nil {
		return convergence.GateResult{}, err
	}
	conditionBeadID := subject.ID
	if conditionBeadID == "" {
		conditionBeadID = bead.ID
	}
	result := convergence.RunCondition(context.Background(), paths.scriptPath, convergence.ConditionEnv{
		BeadID:    conditionBeadID,
		Iteration: attempt,
		CityPath:  paths.cityPath,
		StorePath: paths.storePath,
		WorkDir:   paths.workDir,
	}, timeout, 0)
	return result, nil
}

type ralphCheckPaths struct {
	scriptPath string
	cityPath   string
	storePath  string
	workDir    string
}

func resolveRalphCheckPaths(store beads.Store, bead beads.Bead, opts ProcessOptions) (ralphCheckPaths, error) {
	checkPath := bead.Metadata["gc.check_path"]
	if checkPath == "" {
		return ralphCheckPaths{}, fmt.Errorf("%s: missing gc.check_path", bead.ID)
	}
	cityPath := opts.CityPath
	if cityPath == "" {
		cityPath = resolveInheritedMetadata(store, bead, "gc.city_path")
	}
	if cityPath == "" {
		return ralphCheckPaths{}, fmt.Errorf("%s: missing city path for exec check", bead.ID)
	}
	storePath := opts.StorePath
	if storePath == "" {
		storePath = cityPath
	}

	workDir := resolveInheritedMetadata(store, bead, "work_dir", "gc.work_dir")
	resolvedWorkDir := ""
	if workDir != "" {
		if filepath.IsAbs(workDir) {
			resolvedWorkDir = workDir
		} else {
			resolvedWorkDir = filepath.Join(storePath, workDir)
		}
	}
	scriptBase := storePath
	if resolvedWorkDir != "" {
		scriptBase = resolvedWorkDir
	}
	scriptPath, err := convergence.ResolveConditionPath(scriptBase, checkPath)
	if err != nil {
		return ralphCheckPaths{}, fmt.Errorf("%s: resolving check path: %w", bead.ID, err)
	}
	return ralphCheckPaths{scriptPath: scriptPath, cityPath: cityPath, storePath: storePath, workDir: resolvedWorkDir}, nil
}

func ralphCheckTimeout(bead beads.Bead) (time.Duration, error) {
	timeout := convergence.DefaultGateTimeout
	// Per-step timeout (from formula step.timeout) applies first as a
	// general override. The check-specific gc.check_timeout (from
	// ralph.check.timeout) takes precedence if also set.
	for _, key := range [...]string{"gc.step_timeout", "gc.check_timeout"} {
		if raw := bead.Metadata[key]; raw != "" {
			parsed, err := parsePositiveRalphTimeout(bead.ID, key, raw)
			if err != nil {
				return 0, err
			}
			timeout = parsed
		}
	}
	return timeout, nil
}

func parsePositiveRalphTimeout(beadID, key, raw string) (time.Duration, error) {
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: parsing %s %q: %w", beadID, key, raw, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s: %s must be positive, got %v", beadID, key, parsed)
	}
	return parsed, nil
}

func persistCheckResult(store beads.Store, beadID string, result convergence.GateResult) error {
	batch := map[string]string{
		"gc.outcome":     result.Outcome,
		"gc.stdout":      result.Stdout,
		"gc.stderr":      result.Stderr,
		"gc.duration_ms": strconv.FormatInt(result.Duration.Milliseconds(), 10),
		"gc.truncated":   strconv.FormatBool(result.Truncated),
	}
	if result.ExitCode != nil {
		batch["gc.exit_code"] = strconv.Itoa(*result.ExitCode)
	} else {
		batch["gc.exit_code"] = ""
	}
	return store.SetMetadataBatch(beadID, batch)
}

func appendRalphRetry(store beads.Store, logicalID string, prevSubject, prevCheck beads.Bead, nextAttempt int, cityPath string) (map[string]string, error) {
	plan, rootBeads, err := prepareRalphRetryPlan(store, logicalID, prevSubject, prevCheck, nextAttempt)
	if err != nil {
		return nil, err
	}
	return appendRalphRetryPlan(store, cityPath, rootBeads, plan)
}

type ralphRetryPlan struct {
	logicalID   string
	prevSubject beads.Bead
	prevCheck   beads.Bead
	attemptSet  map[string]beads.Bead
	oldAttempt  int
	nextAttempt int
	oldScopeRef string
	newScopeRef string
	cfg         *config.City
}

func prepareRalphRetryPlan(store beads.Store, logicalID string, prevSubject, prevCheck beads.Bead, nextAttempt int) (ralphRetryPlan, []beads.Bead, error) {
	var rootBeads []beads.Bead
	rootID := prevSubject.Metadata["gc.root_bead_id"]
	if rootID != "" {
		var err error
		rootBeads, err = listByWorkflowRoot(store, rootID)
		if err != nil {
			return ralphRetryPlan{}, nil, err
		}
	}

	attemptSet, err := collectRalphAttemptBeadsFromBeads(rootBeads, prevSubject)
	if err != nil {
		return ralphRetryPlan{}, nil, err
	}

	oldAttempt, _ := strconv.Atoi(prevSubject.Metadata["gc.attempt"])
	oldScopeRef := prevSubject.Metadata["gc.step_ref"]
	if oldScopeRef == "" {
		oldScopeRef = prevSubject.ID
	}
	newScopeRef := rewriteRalphAttemptRef(oldScopeRef, oldAttempt, nextAttempt)
	if newScopeRef == oldScopeRef && prevSubject.Metadata["gc.step_ref"] == "" {
		newScopeRef = fmt.Sprintf("%s.retry.%d", prevSubject.ID, nextAttempt)
	}
	return ralphRetryPlan{
		logicalID:   logicalID,
		prevSubject: prevSubject,
		prevCheck:   prevCheck,
		attemptSet:  attemptSet,
		oldAttempt:  oldAttempt,
		nextAttempt: nextAttempt,
		oldScopeRef: oldScopeRef,
		newScopeRef: newScopeRef,
	}, rootBeads, nil
}

func appendRalphRetryPlan(store beads.Store, cityPath string, rootBeads []beads.Bead, plan ralphRetryPlan) (map[string]string, error) {
	if existing, err := resolveExistingRalphRetryFromBeads(store, rootBeads, plan); err != nil {
		return nil, err
	} else if len(existing) > 0 {
		if err := restoreRalphRetryDependency(store, plan, existing); err != nil {
			return nil, err
		}
		return existing, nil
	}
	plan.cfg = loadAttemptRouteConfig(cityPath)
	if molecule.IsGraphApplyEnabled() {
		if applier, ok := store.(beads.GraphApplyStore); ok {
			return appendRalphRetryViaGraphApply(store, applier, plan)
		}
	}
	return appendRalphRetryLegacy(store, plan)
}

func restoreRalphRetryDependency(store beads.Store, plan ralphRetryPlan, mapping map[string]string) error {
	newCheckID := mapping[plan.prevCheck.ID]
	if newCheckID == "" {
		return nil
	}
	if err := store.DepAdd(plan.logicalID, newCheckID, "blocks"); err != nil {
		return fmt.Errorf("restoring logical->check dep: %w", err)
	}
	return nil
}

func appendRalphRetryLegacy(store beads.Store, plan ralphRetryPlan) (map[string]string, error) {
	mapping := make(map[string]string, len(plan.attemptSet)+1)
	pendingAssignees := make(map[string]string, len(plan.attemptSet)+1)
	ordered := orderedRalphRetryBeads(plan.attemptSet)

	newSubject, err := createRalphRetrySubject(store, plan)
	if err != nil {
		return nil, err
	}
	mapping[plan.prevSubject.ID] = newSubject.ID
	if preservedAssignee := retryPreservedAssigneeWithConfig(plan.prevSubject, plan.cfg); preservedAssignee != "" {
		pendingAssignees[plan.prevSubject.ID] = preservedAssignee
	}
	if err := createRalphRetryAttemptBeads(store, plan, ordered, mapping, pendingAssignees); err != nil {
		return nil, err
	}
	newCheck, err := createRalphRetryCheck(store, plan)
	if err != nil {
		return nil, err
	}
	mapping[plan.prevCheck.ID] = newCheck.ID
	if preservedAssignee := retryPreservedAssigneeWithConfig(plan.prevCheck, plan.cfg); preservedAssignee != "" {
		pendingAssignees[plan.prevCheck.ID] = preservedAssignee
	}
	if err := remapRalphRetryLogicalIDs(store, plan, ordered, mapping, newCheck.ID); err != nil {
		return nil, err
	}
	if err := wireRalphRetryDependencies(store, plan, ordered, mapping, newCheck.ID, pendingAssignees); err != nil {
		return nil, err
	}
	return mapping, nil
}

func createRalphRetrySubject(store beads.Store, plan ralphRetryPlan) (beads.Bead, error) {
	meta := retryCloneMetadata(plan.prevSubject, plan, false)
	return store.Create(beads.Bead{
		Title:       plan.prevSubject.Title,
		Description: plan.prevSubject.Description,
		Type:        plan.prevSubject.Type,
		Ref:         cloneRef(meta, plan.prevSubject.Ref),
		ParentID:    plan.prevSubject.ParentID,
		Assignee:    "",
		Labels:      removeAttemptPoolLabels(plan.prevSubject.Labels),
		Metadata:    meta,
	})
}

func createRalphRetryAttemptBeads(store beads.Store, plan ralphRetryPlan, ordered []beads.Bead, mapping, pendingAssignees map[string]string) error {
	for _, old := range ordered {
		if old.ID == plan.prevSubject.ID {
			continue
		}
		meta := retryCloneMetadata(old, plan, false)
		if currentScopeRef := strings.TrimSpace(meta["gc.scope_ref"]); currentScopeRef != "" {
			meta["gc.scope_ref"] = rewriteRetryScopeRef(currentScopeRef, plan.oldScopeRef, plan.newScopeRef, plan.prevSubject.ID)
		}
		created, err := store.Create(beads.Bead{
			Title:       old.Title,
			Description: old.Description,
			Type:        old.Type,
			Ref:         cloneRef(meta, old.Ref),
			ParentID:    old.ParentID,
			Assignee:    "",
			Labels:      removeAttemptPoolLabels(old.Labels),
			Metadata:    meta,
		})
		if err != nil {
			return err
		}
		mapping[old.ID] = created.ID
		if preservedAssignee := retryPreservedAssigneeWithConfig(old, plan.cfg); preservedAssignee != "" {
			pendingAssignees[old.ID] = preservedAssignee
		}
	}
	return nil
}

func createRalphRetryCheck(store beads.Store, plan ralphRetryPlan) (beads.Bead, error) {
	meta := retryCloneMetadata(plan.prevCheck, plan, true)
	return store.Create(beads.Bead{
		Title:       plan.prevCheck.Title,
		Description: plan.prevCheck.Description,
		Type:        plan.prevCheck.Type,
		Ref:         cloneRef(meta, plan.prevCheck.Ref),
		ParentID:    plan.prevCheck.ParentID,
		Assignee:    "",
		Labels:      removeAttemptPoolLabels(plan.prevCheck.Labels),
		Metadata:    meta,
	})
}

func retryCloneMetadata(old beads.Bead, plan ralphRetryPlan, terminal bool) map[string]string {
	meta := cloneMetadata(old.Metadata)
	clearRetryEphemera(meta)
	meta["gc.attempt"] = strconv.Itoa(plan.nextAttempt)
	meta["gc.retry_from"] = old.ID
	if terminal {
		meta["gc.terminal"] = ""
	}
	if old.ID == plan.prevSubject.ID {
		meta["gc.logical_bead_id"] = plan.logicalID
	}
	meta["gc.step_ref"] = rewriteRetryStepRef(meta, old.Ref, plan.oldScopeRef, plan.newScopeRef, plan.oldAttempt, plan.nextAttempt)
	if controlFor := strings.TrimSpace(meta["gc.control_for"]); controlFor != "" {
		meta["gc.control_for"] = rewriteRetryControlFor(meta, controlFor, plan.oldScopeRef, plan.newScopeRef, plan.oldAttempt, plan.nextAttempt)
	}
	return meta
}

func remapRalphRetryLogicalIDs(store beads.Store, plan ralphRetryPlan, ordered []beads.Bead, mapping map[string]string, newCheckID string) error {
	for _, old := range ordered {
		newID := mapping[old.ID]
		if newID == "" {
			continue
		}
		if remapped := remappedLogicalBeadID(mapping, old.Metadata["gc.logical_bead_id"]); remapped != "" {
			if err := store.SetMetadata(newID, "gc.logical_bead_id", remapped); err != nil {
				return fmt.Errorf("remapping logical bead for retry clone %s: %w", newID, err)
			}
		}
	}
	if remapped := remappedLogicalBeadID(mapping, plan.prevCheck.Metadata["gc.logical_bead_id"]); remapped != "" {
		if err := store.SetMetadata(newCheckID, "gc.logical_bead_id", remapped); err != nil {
			return fmt.Errorf("remapping logical bead for retry check %s: %w", newCheckID, err)
		}
	}
	return nil
}

func wireRalphRetryDependencies(store beads.Store, plan ralphRetryPlan, ordered []beads.Bead, mapping map[string]string, newCheckID string, pendingAssignees map[string]string) error {
	for _, old := range ordered {
		if err := copyRetryDeps(store, old.ID, mapping[old.ID], mapping); err != nil {
			return err
		}
	}
	if err := copyRetryDeps(store, plan.prevCheck.ID, newCheckID, mapping); err != nil {
		return err
	}
	if err := store.DepAdd(plan.logicalID, newCheckID, "blocks"); err != nil {
		return fmt.Errorf("creating logical->check dep: %w", err)
	}
	return assignRalphRetryAssignees(store, mapping, pendingAssignees)
}

func assignRalphRetryAssignees(store beads.Store, mapping map[string]string, pendingAssignees map[string]string) error {
	for _, oldID := range sortedRetryAssigneeIDs(pendingAssignees) {
		assignee := pendingAssignees[oldID]
		newID := mapping[oldID]
		if assignee == "" || newID == "" {
			continue
		}
		if err := store.Update(newID, beads.UpdateOpts{Assignee: &assignee}); err != nil {
			return fmt.Errorf("assigning retry bead %s: %w", newID, err)
		}
	}
	return nil
}

func appendRalphRetryViaGraphApply(store beads.Store, applier beads.GraphApplyStore, retry ralphRetryPlan) (map[string]string, error) {
	ordered := orderedRalphRetryBeads(retry.attemptSet)
	attemptIDs := make(map[string]bool, len(retry.attemptSet)+1)
	for _, bead := range ordered {
		attemptIDs[bead.ID] = true
	}
	attemptIDs[retry.prevCheck.ID] = true

	plan := &beads.GraphApplyPlan{
		CommitMessage: fmt.Sprintf("gc: ralph retry %s attempt %d", retry.logicalID, retry.nextAttempt),
		Nodes:         make([]beads.GraphApplyNode, 0, len(retry.attemptSet)+1),
		Edges:         make([]beads.GraphApplyEdge, 0, len(retry.attemptSet)*2),
	}

	plan.Nodes = append(plan.Nodes, buildRalphRetryGraphNode(retry.prevSubject, retry.logicalID, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt, attemptIDs, retry.cfg))
	for _, old := range ordered {
		if old.ID == retry.prevSubject.ID {
			continue
		}
		plan.Nodes = append(plan.Nodes, buildRalphRetryGraphNode(old, retry.logicalID, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt, attemptIDs, retry.cfg))
	}
	plan.Nodes = append(plan.Nodes, buildRalphRetryGraphNode(retry.prevCheck, retry.logicalID, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt, attemptIDs, retry.cfg))

	if err := appendRalphRetryGraphEdgesForBeads(plan, store, ordered, retry.prevCheck.ID, attemptIDs); err != nil {
		return nil, err
	}
	plan.Edges = append(plan.Edges, beads.GraphApplyEdge{
		FromID: retry.logicalID,
		ToKey:  retry.prevCheck.ID,
		Type:   "blocks",
	})

	tracef("ralph retry-graph-apply-start logical=%s next=%d nodes=%d edges=%d", retry.logicalID, retry.nextAttempt, len(plan.Nodes), len(plan.Edges))
	applied, err := applier.ApplyGraphPlan(context.Background(), plan)
	if err != nil {
		return nil, err
	}
	if err := beads.ValidateGraphApplyResult(plan, applied); err != nil {
		return nil, err
	}
	tracef("ralph retry-graph-apply-done logical=%s next=%d nodes=%d", retry.logicalID, retry.nextAttempt, len(applied.IDs))

	mapping := make(map[string]string, len(applied.IDs))
	for oldID, newID := range applied.IDs {
		mapping[oldID] = newID
	}
	return mapping, nil
}

func orderedRalphRetryBeads(attemptSet map[string]beads.Bead) []beads.Bead {
	ordered := make([]beads.Bead, 0, len(attemptSet))
	for _, bead := range attemptSet {
		ordered = append(ordered, bead)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].ID < ordered[j].ID
		}
		return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
	})
	return ordered
}

func appendRalphRetryGraphEdgesForBeads(plan *beads.GraphApplyPlan, store beads.Store, ordered []beads.Bead, prevCheckID string, attemptIDs map[string]bool) error {
	for _, old := range ordered {
		if err := appendRalphRetryGraphEdges(plan, store, old.ID, attemptIDs); err != nil {
			return err
		}
	}
	if err := appendRalphRetryGraphEdges(plan, store, prevCheckID, attemptIDs); err != nil {
		return err
	}
	return nil
}

func buildRalphRetryGraphNode(old beads.Bead, logicalID, oldScopeRef, newScopeRef string, oldAttempt, nextAttempt int, attemptIDs map[string]bool, cfg *config.City) beads.GraphApplyNode {
	meta := cloneMetadata(old.Metadata)
	clearRetryEphemera(meta)
	meta["gc.attempt"] = strconv.Itoa(nextAttempt)
	meta["gc.retry_from"] = old.ID
	if currentScopeRef := strings.TrimSpace(meta["gc.scope_ref"]); currentScopeRef != "" {
		meta["gc.scope_ref"] = rewriteRetryScopeRef(currentScopeRef, oldScopeRef, newScopeRef, old.ID)
	}
	meta["gc.step_ref"] = rewriteRetryStepRef(meta, old.Ref, oldScopeRef, newScopeRef, oldAttempt, nextAttempt)
	if controlFor := strings.TrimSpace(meta["gc.control_for"]); controlFor != "" {
		meta["gc.control_for"] = rewriteRetryControlFor(meta, controlFor, oldScopeRef, newScopeRef, oldAttempt, nextAttempt)
	}
	metadataRefs := map[string]string(nil)
	if oldLogicalID := strings.TrimSpace(old.Metadata["gc.logical_bead_id"]); oldLogicalID != "" {
		if attemptIDs[oldLogicalID] {
			metadataRefs = make(map[string]string, 1)
			metadataRefs["gc.logical_bead_id"] = oldLogicalID
			delete(meta, "gc.logical_bead_id")
		} else {
			meta["gc.logical_bead_id"] = oldLogicalID
		}
	} else if kind := meta["gc.kind"]; kind == "scope" || kind == "check" {
		meta["gc.logical_bead_id"] = logicalID
	}
	parentKey := ""
	parentID := old.ParentID
	if attemptIDs[old.ParentID] {
		parentKey = old.ParentID
		parentID = ""
	}
	assignee := retryPreservedAssigneeWithConfig(old, cfg)
	return beads.GraphApplyNode{
		Key:               old.ID,
		Title:             old.Title,
		Description:       old.Description,
		Type:              old.Type,
		Assignee:          assignee,
		AssignAfterCreate: assignee != "",
		From:              old.From,
		Labels:            removeAttemptPoolLabels(old.Labels),
		Metadata:          meta,
		MetadataRefs:      metadataRefs,
		ParentKey:         parentKey,
		ParentID:          parentID,
	}
}

func retryPreservedAssignee(bead beads.Bead, cityPath string) string {
	return retryPreservedAssigneeWithConfig(bead, loadAttemptRouteConfig(cityPath))
}

func retryPreservedAssigneeWithConfig(bead beads.Bead, cfg *config.City) string {
	if bead.Assignee == "" {
		return ""
	}
	if beadUsesMetadataPoolRouteWithConfig(bead, cfg) {
		return ""
	}
	return bead.Assignee
}

func appendRalphRetryGraphEdges(plan *beads.GraphApplyPlan, store beads.Store, oldID string, attemptIDs map[string]bool) error {
	deps, err := store.DepList(oldID, "down")
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if dep.Type == "parent-child" {
			continue
		}
		edge := beads.GraphApplyEdge{
			FromKey: oldID,
			Type:    dep.Type,
		}
		if attemptIDs[dep.DependsOnID] {
			edge.ToKey = dep.DependsOnID
		} else {
			edge.ToID = dep.DependsOnID
		}
		plan.Edges = append(plan.Edges, edge)
	}
	return nil
}

func finalizeRalphRetry(store beads.Store, logicalID, checkID string) error {
	if err := store.DepRemove(logicalID, checkID); err != nil {
		return err
	}
	check, err := store.Get(checkID)
	if err != nil {
		return err
	}
	if check.Status == "closed" {
		return nil
	}
	return setOutcomeAndClose(store, checkID, "fail")
}

func collectRalphAttemptBeads(store beads.Store, subject beads.Bead) (map[string]beads.Bead, error) {
	if subject.Metadata["gc.kind"] != "scope" {
		return map[string]beads.Bead{subject.ID: subject}, nil
	}
	rootID := subject.Metadata["gc.root_bead_id"]
	if rootID == "" {
		return nil, fmt.Errorf("%s: missing gc.root_bead_id", subject.ID)
	}
	all, err := listByWorkflowRoot(store, rootID)
	if err != nil {
		return nil, err
	}
	return collectRalphAttemptBeadsFromBeads(all, subject)
}

func collectRalphAttemptBeadsFromBeads(all []beads.Bead, subject beads.Bead) (map[string]beads.Bead, error) {
	out := map[string]beads.Bead{
		subject.ID: subject,
	}
	if subject.Metadata["gc.kind"] != "scope" {
		return out, nil
	}
	scopeRef := subject.Metadata["gc.step_ref"]
	if scopeRef == "" {
		scopeRef = subject.ID
	}
	for _, bead := range all {
		if bead.Metadata["gc.dynamic_fragment"] == "true" {
			continue
		}
		if matchesRalphRetryScope(bead.Metadata["gc.scope_ref"], scopeRef, subject.ID) {
			out[bead.ID] = bead
		}
	}
	return out, nil
}

func matchesRalphRetryScope(beadScopeRef, scopeRef, subjectID string) bool {
	beadScopeRef = strings.TrimSpace(beadScopeRef)
	if beadScopeRef == "" {
		return false
	}
	if beadScopeRef == scopeRef || beadScopeRef == subjectID {
		return true
	}
	return scopeRef != "" && strings.HasSuffix(scopeRef, "."+beadScopeRef)
}

func rewriteRetryScopeRef(beadScopeRef, oldScopeRef, newScopeRef, subjectID string) string {
	if !matchesRalphRetryScope(beadScopeRef, oldScopeRef, subjectID) {
		return beadScopeRef
	}
	return newScopeRef
}

func copyRetryDeps(store beads.Store, oldID, newID string, mapping map[string]string) error {
	deps, err := store.DepList(oldID, "down")
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if dep.Type != "blocks" && dep.Type != "waits-for" && dep.Type != "conditional-blocks" {
			continue
		}
		targetID, skip, err := retryDependencyTarget(store, dep.DependsOnID, mapping)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if err := store.DepAdd(newID, targetID, dep.Type); err != nil {
			return fmt.Errorf("copying dep %s->%s (%s): %w", newID, targetID, dep.Type, err)
		}
	}
	return nil
}

func retryDependencyTarget(store beads.Store, targetID string, mapping map[string]string) (string, bool, error) {
	if mapped, ok := mapping[targetID]; ok {
		return mapped, false, nil
	}
	target, err := store.Get(targetID)
	if err != nil {
		return "", false, err
	}
	if target.Metadata["gc.dynamic_fragment"] == "true" {
		return "", true, nil
	}
	return targetID, false, nil
}

func resolveLogicalBeadID(store beads.Store, bead beads.Bead) string {
	if logicalID := strings.TrimSpace(bead.Metadata["gc.logical_bead_id"]); logicalID != "" {
		return logicalID
	}
	if logicalID := logicalIDFromBlockingDependency(store, bead); logicalID != "" {
		return logicalID
	}
	return logicalIDFromWorkflowRoot(store, bead)
}

func logicalIDFromBlockingDependency(store beads.Store, bead beads.Bead) string {
	deps, err := store.DepList(bead.ID, "up")
	if err != nil {
		return ""
	}
	for _, dep := range deps {
		if dep.Type != "blocks" {
			continue
		}
		candidate, err := store.Get(dep.IssueID)
		if err == nil && isRalphLogicalKind(candidate.Metadata["gc.kind"]) {
			return candidate.ID
		}
	}
	return ""
}

func isRalphLogicalKind(kind string) bool {
	return kind == "ralph" || kind == "retry"
}

func logicalIDFromWorkflowRoot(store beads.Store, bead beads.Bead) string {
	rootID := strings.TrimSpace(bead.Metadata["gc.root_bead_id"])
	if rootID == "" {
		return ""
	}
	candidates := logicalIDCandidateRefs(bead)
	if len(candidates) == 0 {
		return ""
	}
	all, err := listByWorkflowRoot(store, rootID)
	if err != nil {
		return ""
	}
	return findLogicalIDByStepRef(all, candidates)
}

func logicalIDCandidateRefs(bead beads.Bead) []string {
	candidates := make([]string, 0, 2)
	if controlledRef := scopeCheckControlledStepRef(bead); controlledRef != "" {
		candidates = append(candidates, controlledRef)
	}
	if logicalRef := logicalStepRefForAttemptBead(bead); logicalRef != "" {
		for _, candidate := range candidates {
			if candidate == logicalRef {
				return candidates
			}
		}
		candidates = append(candidates, logicalRef)
	}
	return candidates
}

func findLogicalIDByStepRef(all []beads.Bead, refs []string) string {
	for _, ref := range refs {
		for _, candidate := range all {
			if !isRalphLogicalKind(candidate.Metadata["gc.kind"]) {
				continue
			}
			candidateRef := strings.TrimSpace(candidate.Metadata["gc.step_ref"])
			if candidateRef == "" {
				candidateRef = strings.TrimSpace(candidate.Ref)
			}
			if candidateRef == ref {
				return candidate.ID
			}
		}
	}
	return ""
}

func logicalStepRefForAttemptBead(bead beads.Bead) string {
	stepRef := attemptBeadStepRef(bead)
	if stepRef == "" {
		return ""
	}
	kind := strings.TrimSpace(bead.Metadata["gc.kind"])
	normalized := normalizeScopeCheckStepRef(stepRef, kind)
	attempt := strings.TrimSpace(bead.Metadata["gc.attempt"])
	if trimmed, ok := trimAttemptStepRefForKind(normalized, kind, attempt); ok {
		return trimmed
	}
	return trimLogicalAttemptStepRef(stepRef, normalized, kind)
}

func attemptBeadStepRef(bead beads.Bead) string {
	if stepRef := strings.TrimSpace(bead.Metadata["gc.step_ref"]); stepRef != "" {
		return stepRef
	}
	return strings.TrimSpace(bead.Ref)
}

func normalizeScopeCheckStepRef(stepRef, kind string) string {
	if kind == "scope-check" && strings.HasSuffix(stepRef, "-scope-check") {
		return strings.TrimSuffix(stepRef, "-scope-check")
	}
	return stepRef
}

func trimLogicalAttemptStepRef(stepRef, normalized, kind string) string {
	// For scope-check beads, prefer trimming attempt patterns from the
	// normalized ref (e.g., .eval.1 from a nested retry scope-check) to
	// resolve to the logical retry/ralph step. Fall back to normalized ref
	// for flat scope-checks that don't have attempt patterns.
	if kind == "scope-check" && normalized != stepRef {
		if trimmed, ok := trimRightmostAttemptStepRef(normalized); ok {
			return trimmed
		}
		return normalized
	}
	if trimmed, ok := trimRightmostAttemptStepRef(normalized); ok {
		return trimmed
	}
	return ""
}

func scopeCheckControlledStepRef(bead beads.Bead) string {
	if strings.TrimSpace(bead.Metadata["gc.kind"]) != "scope-check" {
		return ""
	}
	stepRef := strings.TrimSpace(bead.Metadata["gc.step_ref"])
	if stepRef == "" {
		stepRef = strings.TrimSpace(bead.Ref)
	}
	if stepRef == "" || !strings.HasSuffix(stepRef, "-scope-check") {
		return ""
	}
	return strings.TrimSuffix(stepRef, "-scope-check")
}

func trimAttemptStepRefForKind(stepRef, kind, attempt string) (string, bool) {
	if attempt == "" {
		return "", false
	}
	switch kind {
	case "run", "scope", "retry-run":
		return trimAttemptStepRefSuffix(stepRef, ".run."+attempt)
	case "check":
		return trimAttemptStepRefSuffix(stepRef, ".check."+attempt)
	case "retry-eval":
		return trimAttemptStepRefSuffix(stepRef, ".eval."+attempt)
	default:
		return "", false
	}
}

func trimRightmostAttemptStepRef(stepRef string) (string, bool) {
	best := -1
	for _, prefix := range []string{".run.", ".check.", ".eval.", ".iteration.", ".attempt."} {
		if idx := strings.LastIndex(stepRef, prefix); idx > best {
			best = idx
		}
	}
	if best <= 0 {
		return "", false
	}
	return stepRef[:best], true
}

func trimAttemptStepRefSuffix(stepRef, suffix string) (string, bool) {
	if suffix == "" || !strings.HasSuffix(stepRef, suffix) {
		return "", false
	}
	return strings.TrimSuffix(stepRef, suffix), true
}

func resolveInheritedMetadata(store beads.Store, bead beads.Bead, keys ...string) string {
	current := bead
	visited := map[string]struct{}{}
	for {
		if value := inheritedMetadataValue(current, keys); value != "" {
			return value
		}
		next, ok := nextInheritedMetadataBead(store, current, visited)
		if !ok {
			return ""
		}
		current = next
	}
}

func inheritedMetadataValue(bead beads.Bead, keys []string) string {
	for _, key := range keys {
		if value := bead.Metadata[key]; value != "" {
			return value
		}
	}
	return ""
}

func nextInheritedMetadataBead(store beads.Store, bead beads.Bead, visited map[string]struct{}) (beads.Bead, bool) {
	for _, id := range inheritedMetadataParentIDs(bead) {
		if _, seen := visited[id]; seen {
			continue
		}
		parent, err := store.Get(id)
		if err != nil {
			continue
		}
		visited[id] = struct{}{}
		return parent, true
	}
	return beads.Bead{}, false
}

func inheritedMetadataParentIDs(bead beads.Bead) []string {
	ids := make([]string, 0, 2)
	if bead.ParentID != "" {
		ids = append(ids, bead.ParentID)
	}
	rootID := bead.Metadata["gc.root_bead_id"]
	if rootID != "" && rootID != bead.ID {
		ids = append(ids, rootID)
	}
	return ids
}

func cloneMetadata(meta map[string]string) map[string]string {
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}

func clearRetryEphemera(meta map[string]string) {
	if meta == nil {
		return
	}
	for _, key := range []string{
		"gc.outcome",
		"gc.exit_code",
		"gc.stdout",
		"gc.stderr",
		"gc.output_json",
		"gc.duration_ms",
		"gc.truncated",
		"gc.terminal",
		"gc.failed_attempt",
		"gc.fanout_state",
		"gc.spawned_count",
		"gc.retry_state",
		"gc.next_attempt",
		"gc.partial_retry",
		"gc.failure_class",
		"gc.failure_reason",
		"gc.final_disposition",
		"gc.closed_by_attempt",
		"gc.last_failure_class",
		"gc.retry_session_recycled",
		"review.verdict",
		"design_review.verdict",
		"code_review.verdict",
	} {
		delete(meta, key)
	}
}

func cloneRef(meta map[string]string, fallback string) string {
	if meta != nil && meta["gc.step_ref"] != "" {
		return meta["gc.step_ref"]
	}
	return fallback
}

func rewriteRetryStepRef(meta map[string]string, fallbackRef, oldScopeRef, newScopeRef string, oldAttempt, nextAttempt int) string {
	stepRef := fallbackRef
	if meta != nil && meta["gc.step_ref"] != "" {
		stepRef = meta["gc.step_ref"]
	}
	if stepRef == "" {
		return ""
	}
	if stepRef == oldScopeRef {
		return newScopeRef
	}
	if oldScopeRef != "" && strings.HasPrefix(stepRef, oldScopeRef+".") {
		return newScopeRef + strings.TrimPrefix(stepRef, oldScopeRef)
	}
	return rewriteRalphAttemptRef(stepRef, oldAttempt, nextAttempt)
}

func rewriteRetryControlRef(controlFor, oldScopeRef, newScopeRef string, oldAttempt, nextAttempt int) string {
	return rewriteRetryStepRef(map[string]string{"gc.step_ref": controlFor}, controlFor, oldScopeRef, newScopeRef, oldAttempt, nextAttempt)
}

func rewriteRetryControlFor(meta map[string]string, controlFor, oldScopeRef, newScopeRef string, oldAttempt, nextAttempt int) string {
	if kind := strings.TrimSpace(meta["gc.kind"]); kind == "scope-check" {
		if stepRef := strings.TrimSpace(meta["gc.step_ref"]); strings.HasSuffix(stepRef, "-scope-check") {
			return strings.TrimSuffix(stepRef, "-scope-check")
		}
	}
	return rewriteRetryControlRef(controlFor, oldScopeRef, newScopeRef, oldAttempt, nextAttempt)
}

func remappedLogicalBeadID(mapping map[string]string, raw string) string {
	logicalID := strings.TrimSpace(raw)
	if logicalID == "" {
		return ""
	}
	if mapped := mapping[logicalID]; mapped != "" {
		return mapped
	}
	return logicalID
}

func resolveExistingRalphRetryFromBeads(store beads.Store, all []beads.Bead, retry ralphRetryPlan) (map[string]string, error) {
	rootID := retry.prevSubject.Metadata["gc.root_bead_id"]
	if rootID == "" {
		return nil, fmt.Errorf("%s: missing gc.root_bead_id", retry.prevSubject.ID)
	}
	expected := expectedRalphRetryStepRefs(retry)
	mapping, partial, err := findExistingRalphRetryBeads(all, expected)
	if err != nil {
		return nil, err
	}
	return resolveExistingRalphRetryMatch(store, retry, expected, mapping, partial)
}

func expectedRalphRetryStepRefs(retry ralphRetryPlan) map[string]string {
	expected := make(map[string]string, len(retry.attemptSet)+1)
	expected[rewriteRetryStepRef(retry.prevSubject.Metadata, retry.prevSubject.Ref, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt)] = retry.prevSubject.ID
	for _, old := range retry.attemptSet {
		if old.ID == retry.prevSubject.ID {
			continue
		}
		expected[rewriteRetryStepRef(old.Metadata, old.Ref, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt)] = old.ID
	}
	expected[rewriteRetryStepRef(retry.prevCheck.Metadata, retry.prevCheck.Ref, retry.oldScopeRef, retry.newScopeRef, retry.oldAttempt, retry.nextAttempt)] = retry.prevCheck.ID
	return expected
}

func findExistingRalphRetryBeads(all []beads.Bead, expected map[string]string) (map[string]string, map[string]beads.Bead, error) {
	mapping := make(map[string]string, len(expected))
	partial := make(map[string]beads.Bead, len(expected))
	for _, bead := range all {
		if bead.Metadata["gc.partial_retry"] == "true" {
			continue
		}
		stepRef := bead.Metadata["gc.step_ref"]
		oldID, ok := expected[stepRef]
		if !ok || stepRef == "" {
			continue
		}
		if existing := mapping[oldID]; existing != "" && existing != bead.ID {
			return nil, nil, fmt.Errorf("duplicate retry bead for %s (%s, %s)", stepRef, existing, bead.ID)
		}
		mapping[oldID] = bead.ID
		partial[bead.ID] = bead
	}
	return mapping, partial, nil
}

func resolveExistingRalphRetryMatch(store beads.Store, retry ralphRetryPlan, expected map[string]string, mapping map[string]string, partial map[string]beads.Bead) (map[string]string, error) {
	if len(mapping) == 0 {
		return nil, nil
	}
	if len(mapping) != len(expected) {
		return nil, discardExistingRalphRetryPartial(store, retry, partial, "recovering partial retry append")
	}
	complete, err := ralphRetryAppendComplete(store, retry.logicalID, retry.prevCheck.ID, retry.attemptSet, mapping)
	if err != nil {
		return nil, err
	}
	if complete {
		return mapping, nil
	}
	return nil, discardExistingRalphRetryPartial(store, retry, partial, "recovering incompletely wired retry append")
}

func discardExistingRalphRetryPartial(store beads.Store, retry ralphRetryPlan, partial map[string]beads.Bead, action string) error {
	if err := discardPartialRalphRetry(store, partial); err != nil {
		return fmt.Errorf("%s for %s: %w", action, retry.prevSubject.ID, err)
	}
	return nil
}

func ralphRetryAppendComplete(store beads.Store, logicalID, prevCheckID string, attemptSet map[string]beads.Bead, mapping map[string]string) (bool, error) {
	newCheckID := mapping[prevCheckID]
	if newCheckID == "" {
		return false, nil
	}
	if complete, err := retryDependenciesComplete(store, prevCheckID, newCheckID, attemptSet, mapping); err != nil || !complete {
		return complete, err
	}
	if complete, err := retryAssigneesComplete(store, prevCheckID, newCheckID, attemptSet, mapping); err != nil || !complete {
		return complete, err
	}
	return logicalRetryCheckDependencyPresent(store, logicalID, newCheckID)
}

func retryDependenciesComplete(store beads.Store, prevCheckID, newCheckID string, attemptSet map[string]beads.Bead, mapping map[string]string) (bool, error) {
	for _, old := range attemptSet {
		newID := mapping[old.ID]
		if newID == "" {
			return false, nil
		}
		complete, err := copiedDepsPresent(store, old.ID, newID, mapping)
		if err != nil || !complete {
			return complete, err
		}
	}
	return copiedDepsPresent(store, prevCheckID, newCheckID, mapping)
}

func retryAssigneesComplete(store beads.Store, prevCheckID, newCheckID string, attemptSet map[string]beads.Bead, mapping map[string]string) (bool, error) {
	for _, old := range attemptSet {
		newID := mapping[old.ID]
		if newID == "" {
			return false, nil
		}
		matches, err := retryAssigneeMatches(store, old.ID, newID)
		if err != nil || !matches {
			return matches, err
		}
	}
	return retryAssigneeMatches(store, prevCheckID, newCheckID)
}

func retryAssigneeMatches(store beads.Store, oldID, newID string) (bool, error) {
	oldBead, err := store.Get(oldID)
	if err != nil {
		return false, err
	}
	newBead, err := store.Get(newID)
	if err != nil {
		return false, err
	}
	return newBead.Assignee == oldBead.Assignee, nil
}

func logicalRetryCheckDependencyPresent(store beads.Store, logicalID, newCheckID string) (bool, error) {
	deps, err := store.DepList(logicalID, "down")
	if err != nil {
		return false, err
	}
	for _, dep := range deps {
		if dep.Type == "blocks" && dep.DependsOnID == newCheckID {
			return true, nil
		}
	}
	return false, nil
}

func copiedDepsPresent(store beads.Store, oldID, newID string, mapping map[string]string) (bool, error) {
	oldDeps, err := store.DepList(oldID, "down")
	if err != nil {
		return false, err
	}
	newDeps, err := store.DepList(newID, "down")
	if err != nil {
		return false, err
	}
	for _, oldDep := range oldDeps {
		if !isRetryDependencyType(oldDep.Type) {
			continue
		}
		targetID, include, err := retryDependencyTargetForPresence(store, oldDep.DependsOnID, mapping)
		if err != nil {
			return false, err
		}
		if !include {
			continue
		}
		if !containsRetryDependency(newDeps, oldDep.Type, targetID) {
			return false, nil
		}
	}
	return true, nil
}

func isRetryDependencyType(depType string) bool {
	return depType == "blocks" || depType == "waits-for" || depType == "conditional-blocks"
}

func retryDependencyTargetForPresence(store beads.Store, targetID string, mapping map[string]string) (string, bool, error) {
	if mapped, ok := mapping[targetID]; ok {
		return mapped, true, nil
	}
	target, err := store.Get(targetID)
	if err != nil {
		return "", false, err
	}
	if target.Metadata["gc.dynamic_fragment"] == "true" {
		return "", false, nil
	}
	return targetID, true, nil
}

func containsRetryDependency(deps []beads.Dep, depType, targetID string) bool {
	for _, dep := range deps {
		if dep.Type == depType && dep.DependsOnID == targetID {
			return true
		}
	}
	return false
}

func discardPartialRalphRetry(store beads.Store, partial map[string]beads.Bead) error {
	if len(partial) == 0 {
		return nil
	}

	pending := make(map[string]beads.Bead, len(partial))
	for id, bead := range partial {
		pending[id] = bead
	}

	for hasPendingRalphRetryBeads(pending) {
		removed, err := discardAvailablePartialRalphRetryBeads(store, pending)
		if err != nil {
			return err
		}
		if removed == 0 {
			return fmt.Errorf("unable to discard partial retry beads: %v", sortedPendingFragmentIDs(pending))
		}
	}
	return nil
}

func hasPendingRalphRetryBeads(pending map[string]beads.Bead) bool {
	return len(pending) > 0
}

func discardAvailablePartialRalphRetryBeads(store beads.Store, pending map[string]beads.Bead) (int, error) {
	removed := 0
	for _, id := range sortedPendingFragmentIDs(pending) {
		if !canDiscardPartialFragmentBead(store, id, pending) {
			continue
		}
		if err := discardPartialRalphRetryBead(store, id, pending[id]); err != nil {
			return removed, err
		}
		delete(pending, id)
		removed++
	}
	return removed, nil
}

func discardPartialRalphRetryBead(store beads.Store, id string, bead beads.Bead) error {
	if err := detachIncomingDeps(store, id); err != nil {
		return err
	}
	if err := store.SetMetadataBatch(id, map[string]string{
		"gc.outcome":       "skipped",
		"gc.partial_retry": "true",
	}); err != nil {
		return err
	}
	if bead.Status != "closed" {
		if err := store.Close(id); err != nil {
			return fmt.Errorf("closing partial retry bead %s: %w", id, err)
		}
	}
	return nil
}

func sortedRetryAssigneeIDs(pending map[string]string) []string {
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func rewriteRalphAttemptRef(ref string, oldAttempt, nextAttempt int) string {
	if ref == "" || oldAttempt < 1 || nextAttempt < 1 {
		return ref
	}
	if rewritten, ok := rewriteAttemptSegment(ref, "run", oldAttempt, nextAttempt); ok {
		return rewritten
	}
	if rewritten, ok := rewriteAttemptSegment(ref, "check", oldAttempt, nextAttempt); ok {
		return rewritten
	}
	return ref
}

func rewriteAttemptSegment(ref, kind string, oldAttempt, nextAttempt int) (string, bool) {
	needle := "." + kind + "." + strconv.Itoa(oldAttempt)
	index := strings.LastIndex(ref, needle)
	if index < 0 {
		return "", false
	}
	end := index + len(needle)
	if end < len(ref) && ref[end] != '.' {
		return "", false
	}
	replacement := "." + kind + "." + strconv.Itoa(nextAttempt)
	return ref[:index] + replacement + ref[end:], true
}
