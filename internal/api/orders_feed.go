package api

import (
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/orders"
)

const maxOrdersFeedLimit = 500

var orderFeedLogf = newHook(log.Printf)

type monitorFeedItemResponse struct {
	MonitorFeedIdentity
	MonitorFeedScope
	MonitorFeedLinks
}

// MonitorFeedIdentity contains the stable identity fields for a monitor item.
type MonitorFeedIdentity struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Status string `json:"status"`
	Title  string `json:"title"`
}

// MonitorFeedScope contains the scope and timing fields for a monitor item.
type MonitorFeedScope struct {
	ScopeKind string `json:"scope_kind"`
	ScopeRef  string `json:"scope_ref"`
	Target    string `json:"target"`
	StartedAt string `json:"started_at"`
	UpdatedAt string `json:"updated_at"`
}

// MonitorFeedLinks contains related bead and workflow links for a monitor item.
type MonitorFeedLinks struct {
	BeadID             string `json:"bead_id,omitempty"`
	DetailAvailable    bool   `json:"detail_available,omitempty"`
	WorkflowID         string `json:"workflow_id,omitempty"`
	RootBeadID         string `json:"root_bead_id,omitempty"`
	RootStoreRef       string `json:"root_store_ref,omitempty"`
	StoreRef           string `json:"store_ref,omitempty"`
	AttachedBeadID     string `json:"attached_bead_id,omitempty"`
	LogicalBeadID      string `json:"logical_bead_id,omitempty"`
	RunDetailAvailable bool   `json:"run_detail_available,omitempty"`
}

type workflowRunProjection struct {
	WorkflowID     string
	FormulaName    string
	Title          string
	Status         string
	Target         string
	StartedAt      time.Time
	UpdatedAt      time.Time
	ScopeKind      string
	ScopeRef       string
	RootBeadID     string
	RootStoreRef   string
	AttachedBeadID string
}

type workflowRunProjectionResult struct {
	Items         []workflowRunProjection
	Partial       bool
	PartialErrors []string
}

type orderRunFeedResult struct {
	Items         []monitorFeedItemResponse
	Partial       bool
	PartialErrors []string
}

func buildWorkflowRunProjections(state State, requestedScopeKind, requestedScopeRef, formulaNameFilter string) (workflowRunProjectionResult, error) {
	return buildWorkflowRunProjectionsMode(state, requestedScopeKind, requestedScopeRef, formulaNameFilter, false)
}

// buildWorkflowRunProjectionsRootOnly builds workflow run projections using
// only root beads and their open children. It intentionally skips per-root
// closed-child lookups for speed, so status and UpdatedAt may lag behind
// the full projection path.
func buildWorkflowRunProjectionsRootOnly(state State, requestedScopeKind, requestedScopeRef string) (workflowRunProjectionResult, error) {
	return buildWorkflowRunProjectionsMode(state, requestedScopeKind, requestedScopeRef, "", true)
}

func buildWorkflowRunProjectionsMode(state State, requestedScopeKind, requestedScopeRef, formulaNameFilter string, rootOnly bool) (workflowRunProjectionResult, error) {
	stores := workflowStores(state)
	projections := make([]workflowRunProjection, 0)
	partialErrors := make([]string, 0)
	cityScopeRef := workflowCityScopeRef(state.CityName())
	includeAllForCity := requestedScopeKind == "city" && requestedScopeRef == cityScopeRef
	var requestedScopeErr error

	for _, info := range stores {
		if info.store == nil {
			continue
		}
		storeResult := buildWorkflowProjectionsForStore(info, cityScopeRef, requestedScopeKind, requestedScopeRef, formulaNameFilter, includeAllForCity, rootOnly)
		projections = append(projections, storeResult.projections...)
		partialErrors = append(partialErrors, storeResult.partialErrors...)
		if requestedScopeErr == nil {
			requestedScopeErr = storeResult.requestedScopeErr
		}
	}

	if len(projections) == 0 && requestedScopeErr != nil && !includeAllForCity {
		return workflowRunProjectionResult{}, requestedScopeErr
	}

	sortWorkflowRunProjections(projections)

	return workflowRunProjectionResult{
		Items:         projections,
		Partial:       len(partialErrors) > 0,
		PartialErrors: partialErrors,
	}, nil
}

type workflowStoreProjectionResult struct {
	projections       []workflowRunProjection
	partialErrors     []string
	requestedScopeErr error
}

func buildWorkflowProjectionsForStore(info workflowStoreInfo, cityScopeRef, requestedScopeKind, requestedScopeRef, formulaNameFilter string, includeAllForCity, rootOnly bool) workflowStoreProjectionResult {
	openBeads, result, ok := listWorkflowProjectionOpenBeads(info, requestedScopeKind, requestedScopeRef, includeAllForCity)
	if !ok {
		return result
	}
	openChildrenByRoot := groupWorkflowOpenChildren(openBeads)
	roots, rootResult := listWorkflowProjectionRootState(info, openBeads, requestedScopeKind, requestedScopeRef, includeAllForCity, rootOnly)
	result.requestedScopeErr = rootResult.requestedScopeErr
	result.partialErrors = append(result.partialErrors, rootResult.partialErrors...)
	for _, root := range roots {
		projection, ok, partial := workflowProjectionForRoot(info, root, cityScopeRef, requestedScopeKind, requestedScopeRef, formulaNameFilter, includeAllForCity, rootOnly, openChildrenByRoot)
		if ok {
			result.projections = append(result.projections, projection)
		}
		result.partialErrors = append(result.partialErrors, partial...)
	}
	return result
}

func listWorkflowProjectionOpenBeads(info workflowStoreInfo, requestedScopeKind, requestedScopeRef string, includeAllForCity bool) ([]beads.Bead, workflowStoreProjectionResult, bool) {
	openBeads, err := listActiveWorkflowProjectionBeads(info.store)
	if err == nil {
		return openBeads, workflowStoreProjectionResult{}, true
	}
	result := workflowStoreProjectionResult{}
	if info.scopeKind == requestedScopeKind && info.scopeRef == requestedScopeRef {
		result.requestedScopeErr = err
	}
	if includeAllForCity {
		result.partialErrors = []string{info.ref + " store unavailable"}
		log.Printf("api: workflow run projection list failed for %s: %v", info.ref, err)
	}
	return nil, result, false
}

func listWorkflowProjectionRootState(info workflowStoreInfo, openBeads []beads.Bead, requestedScopeKind, requestedScopeRef string, includeAllForCity, rootOnly bool) ([]beads.Bead, workflowStoreProjectionResult) {
	roots, err := listWorkflowProjectionRoots(info.store, openBeads)
	result := workflowStoreProjectionResult{}
	if err == nil {
		return roots, result
	}
	if rootOnly && info.scopeKind == requestedScopeKind && info.scopeRef == requestedScopeRef {
		result.requestedScopeErr = err
	}
	log.Printf("api: workflow run projection closed-root list failed for %s: %v", info.ref, err)
	if includeAllForCity || rootOnly {
		result.partialErrors = []string{info.ref + " workflow history incomplete"}
	}
	return roots, result
}

func groupWorkflowOpenChildren(openBeads []beads.Bead) map[string][]beads.Bead {
	grouped := make(map[string][]beads.Bead)
	for _, bead := range openBeads {
		rootID := strings.TrimSpace(bead.Metadata["gc.root_bead_id"])
		if rootID != "" {
			grouped[rootID] = append(grouped[rootID], bead)
		}
	}
	return grouped
}

func listWorkflowProjectionRoots(store beads.Store, openBeads []beads.Bead) ([]beads.Bead, error) {
	roots, err := store.List(beads.ListQuery{Metadata: map[string]string{
		"gc.kind": "workflow", "gc.formula_contract": "graph.v2",
	}, IncludeClosed: true})
	if err == nil {
		return roots, nil
	}
	for _, bead := range openBeads {
		if isWorkflowRoot(bead) && strings.TrimSpace(bead.Metadata["gc.formula_contract"]) == "graph.v2" {
			roots = append(roots, bead)
		}
	}
	return roots, err
}

func workflowProjectionForRoot(info workflowStoreInfo, root beads.Bead, cityScopeRef, requestedScopeKind, requestedScopeRef, formulaNameFilter string, includeAllForCity, rootOnly bool, openChildren map[string][]beads.Bead) (workflowRunProjection, bool, []string) {
	if !isWorkflowRoot(root) {
		return workflowRunProjection{}, false, nil
	}
	if formulaNameFilter != "" && workflowFormulaName(root) != formulaNameFilter {
		return workflowRunProjection{}, false, nil
	}
	scopeKind, scopeRef := workflowProjectionScope(info, root, cityScopeRef, requestedScopeKind, requestedScopeRef)
	if !includeAllForCity && (scopeKind != requestedScopeKind || scopeRef != requestedScopeRef) {
		return workflowRunProjection{}, false, nil
	}
	runBeads, partial := workflowRunBeads(info, root, openChildren[root.ID], rootOnly)
	return workflowRunProjection{WorkflowID: resolvedWorkflowID(root), FormulaName: workflowFormulaName(root), Title: workflowProjectionTitle(root), Status: normalizeMonitorStatus(aggregateWorkflowRunStatus(root, runBeads)), Target: workflowProjectionTarget(root), StartedAt: root.CreatedAt, UpdatedAt: workflowProjectionUpdatedAt(runBeads), ScopeKind: scopeKind, ScopeRef: scopeRef, RootBeadID: root.ID, RootStoreRef: info.ref, AttachedBeadID: strings.TrimSpace(root.Metadata["gc.source_bead_id"])}, true, partial
}

func workflowRunBeads(info workflowStoreInfo, root beads.Bead, openChildren []beads.Bead, rootOnly bool) ([]beads.Bead, []string) {
	runBeads := append([]beads.Bead{root}, openChildren...)
	if rootOnly {
		return runBeads, nil
	}
	children, err := info.store.List(beads.ListQuery{Metadata: map[string]string{"gc.root_bead_id": root.ID}, IncludeClosed: true})
	if err != nil {
		log.Printf("api: workflow run projection child list failed for %s root %s: %v", info.ref, root.ID, err)
		return runBeads, []string{root.ID + " workflow history incomplete"}
	}
	seen := make(map[string]bool, len(runBeads))
	for _, existing := range runBeads {
		seen[existing.ID] = true
	}
	for _, child := range children {
		if !seen[child.ID] {
			runBeads = append(runBeads, child)
		}
	}
	return runBeads, nil
}

func listActiveWorkflowProjectionBeads(store beads.Store) ([]beads.Bead, error) {
	// Preserve the old ListOpen() semantics as a single active snapshot. A
	// union of separate open/in_progress queries can miss beads that change
	// status between reads, so this is one of the intentional raw scans until
	// ListQuery grows a multi-status selector.
	return store.List(beads.ListQuery{AllowScan: true})
}

func buildOrderRunFeedItems(state State, requestedScopeKind, requestedScopeRef string) (orderRunFeedResult, error) {
	stores := workflowStores(state)
	orderByScopedName := make(map[string]orders.Order, len(state.Orders()))
	for _, order := range state.Orders() {
		orderByScopedName[order.ScopedName()] = order
	}

	cityScopeRef := workflowCityScopeRef(state.CityName())
	includeAllForCity := requestedScopeKind == "city" && requestedScopeRef == cityScopeRef
	items := make([]monitorFeedItemResponse, 0)
	partialErrors := make([]string, 0)
	var requestedScopeErr error
	for _, info := range stores {
		if info.store == nil {
			continue
		}
		storeResult := buildOrderRunFeedItemsForStore(info, orderByScopedName, cityScopeRef, requestedScopeKind, requestedScopeRef, includeAllForCity)
		items = append(items, storeResult.items...)
		partialErrors = append(partialErrors, storeResult.partialErrors...)
		if requestedScopeErr == nil {
			requestedScopeErr = storeResult.requestedScopeErr
		}
	}

	if requestedScopeErr != nil && !includeAllForCity {
		return orderRunFeedResult{}, requestedScopeErr
	}

	return orderRunFeedResult{
		Items:         items,
		Partial:       len(partialErrors) > 0,
		PartialErrors: partialErrors,
	}, nil
}

type orderRunFeedStoreResult struct {
	items             []monitorFeedItemResponse
	partialErrors     []string
	requestedScopeErr error
}

func buildOrderRunFeedItemsForStore(info workflowStoreInfo, definitions map[string]orders.Order, cityScopeRef, requestedScopeKind, requestedScopeRef string, includeAllForCity bool) orderRunFeedStoreResult {
	results, err := info.store.List(beads.ListQuery{Label: "order-tracking", Sort: beads.SortCreatedDesc})
	if err != nil {
		result := orderRunFeedStoreResult{}
		if info.scopeKind == requestedScopeKind && info.scopeRef == requestedScopeRef {
			result.requestedScopeErr = err
		}
		if includeAllForCity {
			result.partialErrors = []string{info.ref + " store unavailable"}
			log.Printf("api: order feed list failed for %s: %v", info.ref, err)
		}
		return result
	}
	result := orderRunFeedStoreResult{}
	for _, bead := range results {
		item, ok := orderRunFeedItemFor(info, bead, definitions, cityScopeRef, requestedScopeKind, requestedScopeRef, includeAllForCity)
		if ok {
			result.items = append(result.items, item)
		}
	}
	return result
}

func orderRunFeedItemFor(info workflowStoreInfo, bead beads.Bead, definitions map[string]orders.Order, cityScopeRef, requestedScopeKind, requestedScopeRef string, includeAllForCity bool) (monitorFeedItemResponse, bool) {
	scopedName := orderTrackingScopedName(bead)
	if scopedName == "" {
		return monitorFeedItemResponse{}, false
	}
	scopeKind, scopeRef := orderTrackingScope(scopedName, cityScopeRef)
	if !includeAllForCity && (scopeKind != requestedScopeKind || scopeRef != requestedScopeRef) {
		return monitorFeedItemResponse{}, false
	}
	orderDef, known := definitions[scopedName]
	return monitorFeedItemResponse{
		MonitorFeedIdentity: MonitorFeedIdentity{
			ID:     "order:" + info.ref + ":" + bead.ID,
			Type:   orderTrackingType(orderDef, known, bead),
			Status: normalizeMonitorStatus(orderTrackingStatus(bead)),
			Title:  orderTrackingTitle(scopedName, orderDef, known),
		},
		MonitorFeedScope: MonitorFeedScope{
			ScopeKind: scopeKind,
			ScopeRef:  scopeRef,
			Target:    orderTrackingTarget(orderDef, known, bead),
			StartedAt: bead.CreatedAt.Format(time.RFC3339Nano),
			UpdatedAt: orderTrackingUpdatedAt(info.store, bead, scopedName).Format(time.RFC3339Nano),
		},
		MonitorFeedLinks: MonitorFeedLinks{
			BeadID:             bead.ID,
			StoreRef:           info.ref,
			DetailAvailable:    known && orderDef.IsExec(),
			RunDetailAvailable: known && orderDef.IsExec(),
		},
	}, true
}

func orderTrackingUpdatedAt(store beads.Store, tracking beads.Bead, scopedName string) time.Time {
	updatedAt := tracking.CreatedAt
	if store == nil || strings.TrimSpace(scopedName) == "" {
		return updatedAt
	}

	runs, err := store.List(beads.ListQuery{
		Label: "order-run:" + scopedName,
		Limit: 1,
		Sort:  beads.SortCreatedDesc,
	})
	if err != nil {
		orderFeedLogf.v("api: order feed update lookup failed for %s bead %s: %v", scopedName, tracking.ID, err)
		return updatedAt
	}
	if len(runs) > 0 && runs[0].CreatedAt.After(updatedAt) {
		updatedAt = runs[0].CreatedAt
	}
	return updatedAt
}

func workflowProjectionScope(info workflowStoreInfo, root beads.Bead, cityScopeRef, requestedScopeKind, requestedScopeRef string) (string, string) {
	if scopeKind, scopeRef := workflowRootScope(root); scopeKind != "" && scopeRef != "" {
		return scopeKind, scopeRef
	}
	if preserveRequestedWorkflowScope(info, root, requestedScopeKind, requestedScopeRef, cityScopeRef) {
		return requestedScopeKind, requestedScopeRef
	}
	return info.scopeKind, info.scopeRef
}

func workflowFormulaName(root beads.Bead) string {
	if name := strings.TrimSpace(root.Ref); name != "" {
		return name
	}
	if name := strings.TrimSpace(root.Metadata["gc.formula_name"]); name != "" {
		return name
	}
	return root.ID
}

func workflowProjectionTitle(root beads.Bead) string {
	if title := strings.TrimSpace(root.Title); title != "" {
		return title
	}
	return workflowFormulaName(root)
}

func workflowProjectionTarget(root beads.Bead) string {
	for _, key := range []string{"gc.run_target", "gc.execution_routed_to", "gc.routed_to"} {
		if value := strings.TrimSpace(root.Metadata[key]); value != "" {
			return value
		}
	}
	return "workflow"
}

func workflowProjectionUpdatedAt(beadsForRun []beads.Bead) time.Time {
	var updatedAt time.Time
	for _, bead := range beadsForRun {
		if bead.CreatedAt.After(updatedAt) {
			updatedAt = bead.CreatedAt
		}
	}
	return updatedAt
}

func aggregateWorkflowRunStatus(root beads.Bead, beadsForRun []beads.Bead) string {
	if status := workflowStatus(root); isTerminalWorkflowStatus(status) {
		return status
	}

	best := workflowStatus(root)
	bestRank := statusRank(best)
	for _, bead := range beadsForRun {
		status := workflowStatus(bead)
		if status == "" {
			continue
		}
		rank := statusRank(status)
		if rank > bestRank {
			best = status
			bestRank = rank
		}
	}
	return best
}

func orderTrackingScopedName(bead beads.Bead) string {
	for _, label := range bead.Labels {
		if scopedName, ok := strings.CutPrefix(label, "order-run:"); ok && strings.TrimSpace(scopedName) != "" {
			return strings.TrimSpace(scopedName)
		}
	}
	return ""
}

func orderTrackingScope(scopedName, cityScopeRef string) (string, string) {
	if idx := strings.LastIndex(scopedName, ":rig:"); idx >= 0 {
		return "rig", scopedName[idx+5:]
	}
	return "city", cityScopeRef
}

func orderTrackingTitle(scopedName string, orderDef orders.Order, found bool) string {
	if found && strings.TrimSpace(orderDef.Name) != "" {
		return orderDef.Name
	}
	if idx := strings.LastIndex(scopedName, ":rig:"); idx >= 0 {
		return scopedName[:idx]
	}
	return scopedName
}

func orderTrackingTarget(orderDef orders.Order, found bool, bead beads.Bead) string {
	if found {
		if orderDef.IsExec() {
			return "exec"
		}
		if orderDef.Pool != "" {
			return qualifyOrderFeedTarget(orderDef.Pool, orderDef.Rig)
		}
		if orderDef.Formula != "" {
			return orderDef.Formula
		}
	}
	if containsString(bead.Labels, "exec") || containsString(bead.Labels, "exec-failed") {
		return "exec"
	}
	return "formula"
}

func qualifyOrderFeedTarget(pool, rig string) string {
	if rig == "" || strings.Contains(pool, "/") {
		return pool
	}
	return rig + "/" + pool
}

func orderTrackingType(orderDef orders.Order, found bool, bead beads.Bead) string {
	if found {
		if orderDef.IsExec() {
			return "exec"
		}
		return "formula"
	}
	if containsString(bead.Labels, "exec") || containsString(bead.Labels, "exec-failed") {
		return "exec"
	}
	return "formula"
}

func orderTrackingStatus(bead beads.Bead) string {
	if strings.TrimSpace(bead.Status) != "closed" {
		return "active"
	}
	if containsString(bead.Labels, "exec-failed") ||
		containsString(bead.Labels, "wisp-canceled") ||
		containsString(bead.Labels, "wisp-failed") {
		return "failed"
	}
	return "completed"
}

// normalizeFeedLimit clamps a caller-supplied feed limit to a sensible
// range. 0 (or negative) means "use the default"; anything past the
// hard ceiling is clipped.
func normalizeFeedLimit(raw int) int {
	limit := 50
	if raw > 0 {
		limit = raw
	}
	if limit > maxOrdersFeedLimit {
		return maxOrdersFeedLimit
	}
	return limit
}

// parseOrdersFeedLimit keeps the string-input path alive for the feed
// helpers that still read untyped config values. Prefer normalizeFeedLimit
// in typed handlers.
func parseOrdersFeedLimit(raw string) int {
	parsed, _ := strconv.Atoi(strings.TrimSpace(raw))
	return normalizeFeedLimit(parsed)
}

func workflowRunProjectionFeedItem(run workflowRunProjection) monitorFeedItemResponse {
	return monitorFeedItemResponse{
		MonitorFeedIdentity: MonitorFeedIdentity{
			ID:     run.WorkflowID,
			Type:   "formula",
			Status: run.Status,
			Title:  run.Title,
		},
		MonitorFeedScope: MonitorFeedScope{
			ScopeKind: run.ScopeKind,
			ScopeRef:  run.ScopeRef,
			Target:    run.Target,
			StartedAt: run.StartedAt.Format(time.RFC3339Nano),
			UpdatedAt: run.UpdatedAt.Format(time.RFC3339Nano),
		},
		MonitorFeedLinks: MonitorFeedLinks{
			WorkflowID:         run.WorkflowID,
			RootBeadID:         run.RootBeadID,
			RootStoreRef:       run.RootStoreRef,
			AttachedBeadID:     run.AttachedBeadID,
			LogicalBeadID:      run.RootBeadID,
			RunDetailAvailable: true,
		},
	}
}

func sortWorkflowRunProjections(projections []workflowRunProjection) {
	sort.SliceStable(projections, func(i, j int) bool {
		iRank := monitorStatusRank(projections[i].Status)
		jRank := monitorStatusRank(projections[j].Status)
		if iRank != jRank {
			return iRank < jRank
		}
		if !projections[i].UpdatedAt.Equal(projections[j].UpdatedAt) {
			return projections[i].UpdatedAt.After(projections[j].UpdatedAt)
		}
		return projections[i].WorkflowID < projections[j].WorkflowID
	})
}

func normalizeMonitorStatus(status string) string {
	switch status {
	case "completed":
		return "done"
	default:
		return status
	}
}

func monitorStatusRank(status string) int {
	switch status {
	case "active":
		return 0
	case "pending":
		return 1
	case "failed":
		return 2
	case "done":
		return 3
	case "skipped":
		return 4
	default:
		return 5
	}
}

func monitorItemRank(item monitorFeedItemResponse) int {
	if strings.TrimSpace(item.WorkflowID) != "" {
		return 0
	}
	if item.Type == "formula" {
		return 1
	}
	return 2
}

func parseMonitorTimestamp(raw string) time.Time {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return ts
}
