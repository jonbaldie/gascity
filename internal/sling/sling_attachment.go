package sling

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// BeadFromGetters tries multiple BeadQuerier implementations and returns
// the first successful result.
func BeadFromGetters(id string, getters ...BeadQuerier) (beads.Bead, bool) {
	for _, getter := range getters {
		if getter == nil {
			continue
		}
		b, err := getter.Get(id)
		if err == nil {
			return b, true
		}
	}
	return beads.Bead{}, false
}

// CollectAttachedBeads finds all molecule/workflow attachments for a parent bead.
func CollectAttachedBeads(parent beads.Bead, store beads.Store, childQuerier BeadChildQuerier) ([]beads.Bead, error) {
	var (
		attachments []beads.Bead
		firstErr    error
	)
	seen := make(map[string]struct{})

	for _, id := range []string{parent.Metadata["molecule_id"], parent.Metadata["workflow_id"]} {
		attached, added, err := attachedBeadByID(store, id, seen)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if added {
			attachments = append(attachments, attached)
		}
	}

	if childQuerier != nil {
		children, err := attachedChildBeads(parent.ID, childQuerier, seen)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			attachments = append(attachments, children...)
		}
	}

	return attachments, firstErr
}

func attachedBeadByID(store beads.Store, id string, seen map[string]struct{}) (beads.Bead, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" || store == nil {
		return beads.Bead{}, false, nil
	}
	if _, found := seen[id]; found {
		return beads.Bead{}, false, nil
	}
	attached, err := store.Get(id)
	if err != nil {
		return beads.Bead{}, false, err
	}
	seen[id] = struct{}{}
	return attached, true, nil
}

func attachedChildBeads(parentID string, childQuerier BeadChildQuerier, seen map[string]struct{}) ([]beads.Bead, error) {
	children, err := childQuerier.List(beads.ListQuery{ParentID: parentID, Sort: beads.SortCreatedAsc})
	if err != nil {
		return nil, err
	}
	attachments := make([]beads.Bead, 0, len(children))
	for _, child := range children {
		if !IsAttachedRoot(child) {
			continue
		}
		if _, found := seen[child.ID]; found {
			continue
		}
		seen[child.ID] = struct{}{}
		attachments = append(attachments, child)
	}
	return attachments, nil
}

// AttachmentLabel returns "workflow" or "molecule" based on the bead type.
func AttachmentLabel(b beads.Bead) string {
	if IsWorkflowAttachment(b) {
		return "workflow"
	}
	return "molecule"
}

// IsAttachedRoot reports whether a bead is a workflow or molecule root.
func IsAttachedRoot(b beads.Bead) bool {
	return IsWorkflowAttachment(b) || IsMoleculeAttachment(b)
}

// IsWorkflowAttachment reports whether a bead is a graph.v2 workflow attachment.
func IsWorkflowAttachment(b beads.Bead) bool {
	return strings.EqualFold(strings.TrimSpace(b.Metadata["gc.kind"]), "workflow") ||
		strings.EqualFold(strings.TrimSpace(b.Metadata["gc.formula_contract"]), "graph.v2")
}

// IsMoleculeAttachment reports whether a bead is a molecule attachment.
func IsMoleculeAttachment(b beads.Bead) bool {
	return strings.EqualFold(strings.TrimSpace(b.Type), "molecule")
}

// FindBlockingMolecule checks if the bead has any open attached molecule
// or wisp children. Returns the blocking attachment's label and ID, or
// empty strings if none. Read-only -- does not auto-burn.
func FindBlockingMolecule(q BeadQuerier, beadID string, store beads.Store) (label, id string) {
	parent, ok := BeadFromGetters(beadID, q, store)
	if !ok {
		return "", ""
	}
	var childQuerier BeadChildQuerier
	if cq, ok := q.(BeadChildQuerier); ok {
		childQuerier = cq
	} else if cq, ok := any(store).(BeadChildQuerier); ok {
		childQuerier = cq
	}
	attachments, err := CollectAttachedBeads(parent, store, childQuerier)
	if err != nil && len(attachments) == 0 {
		return "", ""
	}
	for _, attached := range attachments {
		if attached.Status != "closed" {
			return AttachmentLabel(attached), attached.ID
		}
	}
	return "", ""
}

// HasMoleculeChildren reports whether the bead has any open attached
// molecule or wisp children. Read-only -- does not auto-burn.
func HasMoleculeChildren(q BeadQuerier, beadID string, store beads.Store) bool {
	label, _ := FindBlockingMolecule(q, beadID, store)
	return label != ""
}

// CloseAttachedSubtree closes an attached workflow or molecule root and any
// open descendants beneath it.
func CloseAttachedSubtree(store beads.Store, attached beads.Bead) (int, error) {
	if store == nil {
		return 0, fmt.Errorf("store unavailable")
	}
	if IsWorkflowAttachment(attached) {
		return sourceworkflow.CloseWorkflowSubtree(store, attached.ID)
	}
	return molecule.CloseSubtree(store, attached.ID)
}

func clearAttachmentMetadata(store beads.Store, parent beads.Bead, attached beads.Bead) error {
	if store == nil || strings.TrimSpace(parent.ID) == "" || strings.TrimSpace(attached.ID) == "" {
		return nil
	}
	if strings.TrimSpace(parent.Metadata["workflow_id"]) == attached.ID {
		if err := store.SetMetadata(parent.ID, "workflow_id", ""); err != nil {
			return err
		}
	}
	if strings.TrimSpace(parent.Metadata["molecule_id"]) == attached.ID {
		if err := store.SetMetadata(parent.ID, "molecule_id", ""); err != nil {
			return err
		}
	}
	return nil
}

func attachmentChildQuerier(q BeadQuerier, store beads.Store) BeadChildQuerier {
	if cq, ok := q.(BeadChildQuerier); ok {
		return cq
	}
	if cq, ok := any(store).(BeadChildQuerier); ok {
		return cq
	}
	return nil
}

func checkNoMoleculeChildren(q BeadQuerier, beadID string, store beads.Store, result *SlingResult, allowLiveWorkflow bool) error {
	parent, ok := BeadFromGetters(beadID, q, store)
	if !ok {
		return nil
	}
	attachments, err := CollectAttachedBeads(parent, store, attachmentChildQuerier(q, store))
	if err != nil && len(attachments) == 0 {
		return nil
	}

	for _, attached := range attachments {
		if err := checkAttachedMolecule(parent, beadID, attached, store, result, allowLiveWorkflow); err != nil {
			return err
		}
	}
	return nil
}

func checkAttachedMolecule(parent beads.Bead, beadID string, attached beads.Bead, store beads.Store, result *SlingResult, allowLiveWorkflow bool) error {
	if attached.Status == "closed" {
		return nil
	}
	if IsWorkflowAttachment(attached) {
		return checkAttachedWorkflow(beadID, attached, allowLiveWorkflow)
	}
	if strings.TrimSpace(parent.Assignee) == "" && store != nil {
		burned, err := autoBurnAttachedMolecule(parent, attached, store, result)
		if err != nil {
			return err
		}
		if burned {
			return nil
		}
	}
	return fmt.Errorf("bead %s already has attached %s %s", beadID, AttachmentLabel(attached), attached.ID)
}

func checkAttachedWorkflow(beadID string, attached beads.Bead, allowLiveWorkflow bool) error {
	if allowLiveWorkflow {
		return nil
	}
	return &sourceworkflow.ConflictError{
		SourceBeadID: beadID,
		WorkflowIDs:  []string{attached.ID},
	}
}

func autoBurnAttachedMolecule(parent, attached beads.Bead, store beads.Store, result *SlingResult) (bool, error) {
	if _, err := CloseAttachedSubtree(store, attached); err != nil {
		return false, nil
	}
	if err := clearAttachmentMetadata(store, parent, attached); err != nil {
		return true, err
	}
	result.AutoBurned = append(result.AutoBurned, attached.ID)
	return true, nil
}

// CheckNoMoleculeChildren returns an error if the bead already has an attached
// molecule or wisp child that is still open. Auto-burn messages go to result.AutoBurned.
func CheckNoMoleculeChildren(q BeadQuerier, beadID string, store beads.Store, result *SlingResult) error {
	return checkNoMoleculeChildren(q, beadID, store, result, false)
}

// CheckBatchNoMoleculeChildren checks all open children for existing molecule
// attachments before any wisps are created.
func CheckBatchNoMoleculeChildren(q BeadChildQuerier, open []beads.Bead, store beads.Store, result *SlingResult) error {
	return checkBatchNoMoleculeChildren(q, open, store, result, false)
}

// CheckNoMoleculeChildrenAllowLiveWorkflow is like CheckNoMoleculeChildren
// but permits an existing live workflow attachment (used on --force graph
// launches that will supersede the existing root under the source-workflow
// lock).
func CheckNoMoleculeChildrenAllowLiveWorkflow(q BeadQuerier, beadID string, store beads.Store, result *SlingResult) error {
	return checkNoMoleculeChildren(q, beadID, store, result, true)
}

// CheckBatchNoMoleculeChildrenAllowLiveWorkflow is the batch variant of
// CheckNoMoleculeChildrenAllowLiveWorkflow.
func CheckBatchNoMoleculeChildrenAllowLiveWorkflow(q BeadChildQuerier, open []beads.Bead, store beads.Store, result *SlingResult) error {
	return checkBatchNoMoleculeChildren(q, open, store, result, true)
}

type batchWorkflowConflict struct {
	childID    string
	workflowID string
}

func checkBatchNoMoleculeChildren(q BeadChildQuerier, open []beads.Bead, store beads.Store, result *SlingResult, allowLiveWorkflow bool) error {
	var problems []string
	var workflowConflicts []batchWorkflowConflict
	for _, child := range open {
		childProblems, childConflicts, err := checkBatchChild(q, child, store, result, allowLiveWorkflow)
		if err != nil {
			return err
		}
		problems = append(problems, childProblems...)
		workflowConflicts = append(workflowConflicts, childConflicts...)
	}
	return batchAttachmentError(problems, workflowConflicts)
}

func checkBatchChild(q BeadChildQuerier, child beads.Bead, store beads.Store, result *SlingResult, allowLiveWorkflow bool) ([]string, []batchWorkflowConflict, error) {
	attachments, err := CollectAttachedBeads(child, store, q)
	if err != nil && len(attachments) == 0 {
		return nil, nil, nil
	}

	var problems []string
	var conflicts []batchWorkflowConflict
	for _, attached := range attachments {
		problem, conflict, err := checkBatchAttachment(child, attached, store, result, allowLiveWorkflow)
		if err != nil {
			return nil, nil, err
		}
		if problem != "" {
			problems = append(problems, problem)
		}
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
		}
	}
	return problems, conflicts, nil
}

func checkBatchAttachment(child, attached beads.Bead, store beads.Store, result *SlingResult, allowLiveWorkflow bool) (string, *batchWorkflowConflict, error) {
	if attached.Status == "closed" {
		return "", nil, nil
	}
	if IsWorkflowAttachment(attached) {
		if allowLiveWorkflow {
			return "", nil, nil
		}
		return batchAttachmentProblem(child, attached), &batchWorkflowConflict{
			childID:    child.ID,
			workflowID: attached.ID,
		}, nil
	}
	if strings.TrimSpace(child.Assignee) == "" && store != nil {
		burned, err := autoBurnAttachedMolecule(child, attached, store, result)
		if err != nil {
			return "", nil, err
		}
		if burned {
			return "", nil, nil
		}
	}
	return batchAttachmentProblem(child, attached), nil, nil
}

func batchAttachmentProblem(child, attached beads.Bead) string {
	return fmt.Sprintf("%s (has %s %s)", child.ID, AttachmentLabel(attached), attached.ID)
}

func batchAttachmentError(problems []string, workflowConflicts []batchWorkflowConflict) error {
	if len(problems) == 0 {
		return nil
	}
	summary := fmt.Errorf("cannot use --on: beads already have attached molecules: %s",
		strings.Join(problems, ", "))
	if len(workflowConflicts) == 0 {
		return summary
	}
	// Emit one typed ConflictError per conflicted child so cleanup hints
	// stay correctly attributed. Collapsing into a single error keyed to
	// the first child misreports which source bead owns each blocking
	// workflow — users running the suggested `gc workflow delete-source
	// <first-child>` command would see unrelated workflow IDs and only
	// clean up part of the batch. Group blocking workflow IDs by child,
	// then join them alongside the legacy summary; the CLI walks the
	// error chain to render one cleanup hint per affected child.
	conflictsByChild, childOrder := groupBatchWorkflowConflicts(workflowConflicts)
	joined := make([]error, 0, len(childOrder)+1)
	for _, childID := range childOrder {
		joined = append(joined, &sourceworkflow.ConflictError{
			SourceBeadID: childID,
			WorkflowIDs:  conflictsByChild[childID],
		})
	}
	joined = append(joined, summary)
	return errors.Join(joined...)
}

func groupBatchWorkflowConflicts(workflowConflicts []batchWorkflowConflict) (map[string][]string, []string) {
	conflictsByChild := make(map[string][]string, len(workflowConflicts))
	childOrder := make([]string, 0, len(workflowConflicts))
	for _, conflict := range workflowConflicts {
		if _, seen := conflictsByChild[conflict.childID]; !seen {
			childOrder = append(childOrder, conflict.childID)
		}
		conflictsByChild[conflict.childID] = append(conflictsByChild[conflict.childID], conflict.workflowID)
	}
	return conflictsByChild, childOrder
}

// CheckBeadState checks whether a bead is already routed and returns a
// structured result. Best-effort: nil querier or query failure → empty result.
func CheckBeadState(q BeadQuerier, beadID string, a config.Agent, _ SlingDeps) BeadCheckResult {
	if q == nil {
		return BeadCheckResult{}
	}
	b, err := q.Get(beadID)
	if err != nil {
		return BeadCheckResult{}
	}

	if IsCustomSlingQuery(a) {
		return beadStateWarnings(beadID, b)
	}

	target := a.QualifiedName()
	if result, handled := checkRoutedBeadState(beadID, b, target); handled {
		return result
	}

	if !agentutil.IsMultiSessionAgent(&a) {
		return checkSingleSessionBeadState(beadID, b, target)
	}

	return checkMultiSessionBeadState(beadID, b, target)
}

func checkRoutedBeadState(beadID string, b beads.Bead, target string) (BeadCheckResult, bool) {
	if strings.TrimSpace(b.Metadata["gc.routed_to"]) != target {
		return BeadCheckResult{}, false
	}
	if b.Assignee == "" || b.Assignee == target {
		return BeadCheckResult{Idempotent: true}, true
	}
	return BeadCheckResult{
		Warnings: []string{fmt.Sprintf("warning: bead %s routed to %q but assigned to %q", beadID, target, b.Assignee)},
	}, true
}

func checkSingleSessionBeadState(beadID string, b beads.Bead, target string) BeadCheckResult {
	if b.Assignee == target {
		return BeadCheckResult{Idempotent: true}
	}
	return beadStateWarnings(beadID, b)
}

func checkMultiSessionBeadState(beadID string, b beads.Bead, target string) BeadCheckResult {
	if strings.TrimSpace(b.Metadata["gc.routed_to"]) == "" {
		poolLabel := "pool:" + target
		if hasBeadLabel(b, poolLabel) {
			return BeadCheckResult{Idempotent: true}
		}
	}
	return beadStateWarnings(beadID, b)
}

func beadStateWarnings(beadID string, b beads.Bead) BeadCheckResult {
	var warnings []string
	if b.Assignee != "" {
		warnings = append(warnings, fmt.Sprintf("warning: bead %s already assigned to %q", beadID, b.Assignee))
	}
	if routedTo := strings.TrimSpace(b.Metadata["gc.routed_to"]); routedTo != "" {
		warnings = append(warnings, fmt.Sprintf("warning: bead %s already routed to %q", beadID, routedTo))
	}
	for _, label := range b.Labels {
		if strings.HasPrefix(label, "pool:") {
			warnings = append(warnings, fmt.Sprintf("warning: bead %s already has pool label %q", beadID, label))
		}
	}
	return BeadCheckResult{Warnings: warnings}
}

func hasBeadLabel(b beads.Bead, want string) bool {
	for _, label := range b.Labels {
		if label == want {
			return true
		}
	}
	return false
}
