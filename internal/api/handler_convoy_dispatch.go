package api

import (
	"errors"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

var errWorkflowNotFound = errors.New("workflow not found")

// Response types (workflowSnapshotResponse, workflowBeadResponse,
// workflowDepResponse, LogicalNode, ScopeGroup) live in
// huma_types_convoys.go so every response-body struct has one
// canonical home. This file contains only the dispatch helpers that
// populate them from the bead store.

type workflowStoreInfo struct {
	ref       string
	scopeKind string
	scopeRef  string
	store     beads.Store
}

type workflowRootMatch struct {
	info workflowStoreInfo
	root beads.Bead
}

type workflowSnapshotSearchResult struct {
	storesScanned []string
	matches       []workflowRootMatch
	listPartial   bool
	firstListErr  error
	cityScopeRef  string
}

type workflowStoreScanResult struct {
	matches     []workflowRootMatch
	listPartial bool
	firstGetErr error
}

type workflowSnapshotBeads struct {
	beads   []beads.Bead
	index   map[string]beads.Bead
	depMap  map[string][]beads.Dep
	usedSQL bool
}

func (s *Server) buildWorkflowSnapshot(workflowID, fallbackScopeKind, fallbackScopeRef string, snapshotIndex uint64) (*workflowSnapshotResponse, error) {
	// Fast path: resolve the correct store and fetch the entire snapshot via SQL.
	if snap, err := s.tryFullWorkflowSQL(workflowID, fallbackScopeKind, fallbackScopeRef, snapshotIndex); err == nil {
		return snap, nil
	}

	search := s.searchWorkflowStores(workflowID)
	match, ok := selectWorkflowRootMatch(search.matches, fallbackScopeKind, fallbackScopeRef, search.cityScopeRef)
	if !ok {
		return nil, workflowSnapshotSearchError(search.firstListErr)
	}

	return s.snapshotFromStore(match.info, match.root, fallbackScopeKind, fallbackScopeRef, search.cityScopeRef, search.storesScanned, search.listPartial, snapshotIndex)
}

func (s *Server) snapshotFromStore(info workflowStoreInfo, root beads.Bead, fallbackScopeKind, fallbackScopeRef, cityScopeRef string, storesScanned []string, listPartial bool, snapshotIndex uint64) (*workflowSnapshotResponse, error) {
	// Try direct SQL path — ~500x faster than N+1 bd subprocess calls.
	data, err := s.loadWorkflowSnapshotBeads(info, root.ID)
	if err != nil {
		return nil, err
	}
	if len(data.beads) == 0 {
		return nil, errWorkflowNotFound
	}

	// Update root from the fetched data (SQL path may have richer data)
	if updated, ok := data.index[root.ID]; ok {
		root = updated
	}

	workflowDeps, partial := collectWorkflowDeps(workflowSnapshotStore(info, data), data.index)
	partial = partial || listPartial
	scopeKind, scopeRef := workflowSnapshotScope(info, root, fallbackScopeKind, fallbackScopeRef, cityScopeRef)

	return newWorkflowSnapshotResponse(info, root, scopeKind, scopeRef, workflowSQLBeadResponses(data.beads), workflowDeps, partial, storesScanned, snapshotIndex), nil
}

func (s *Server) searchWorkflowStores(workflowID string) workflowSnapshotSearchResult {
	stores := s.workflowStores()
	result := workflowSnapshotSearchResult{
		storesScanned: make([]string, 0, len(stores)),
		matches:       make([]workflowRootMatch, 0),
	}
	seenStoreRefs := make(map[string]bool, len(stores))
	for _, info := range stores {
		if info.store == nil {
			continue
		}
		result.recordStore(info, seenStoreRefs)
		scan := scanWorkflowStore(info, workflowID)
		result.matches = append(result.matches, scan.matches...)
		result.listPartial = result.listPartial || scan.listPartial
		if result.firstListErr == nil {
			result.firstListErr = scan.firstGetErr
		}
	}
	return result
}

func (result *workflowSnapshotSearchResult) recordStore(info workflowStoreInfo, seenStoreRefs map[string]bool) {
	if result.cityScopeRef == "" && info.scopeKind == "city" {
		result.cityScopeRef = info.scopeRef
	}
	if seenStoreRefs[info.ref] {
		return
	}
	result.storesScanned = append(result.storesScanned, info.ref)
	seenStoreRefs[info.ref] = true
}

func workflowSnapshotSearchError(firstListErr error) error {
	if firstListErr != nil {
		return firstListErr
	}
	return errWorkflowNotFound
}

func scanWorkflowStore(info workflowStoreInfo, workflowID string) workflowStoreScanResult {
	result := workflowStoreScanResult{}
	if root, err := info.store.Get(workflowID); err == nil {
		if isWorkflowRoot(root) && matchesWorkflowID(root, workflowID) {
			result.matches = append(result.matches, workflowRootMatch{info: info, root: root})
		}
	} else if !errors.Is(err, beads.ErrNotFound) {
		result.firstGetErr = err
	}

	roots, err := info.store.List(beads.ListQuery{
		Metadata: map[string]string{
			"gc.kind":        "workflow",
			"gc.workflow_id": workflowID,
		},
		IncludeClosed: true,
	})
	if err != nil {
		result.listPartial = true
		return result
	}
	return appendWorkflowRootMatches(result, info, roots, workflowID)
}

func appendWorkflowRootMatches(result workflowStoreScanResult, info workflowStoreInfo, roots []beads.Bead, workflowID string) workflowStoreScanResult {
	for _, bead := range roots {
		if matchesWorkflowID(bead, workflowID) {
			result.matches = append(result.matches, workflowRootMatch{info: info, root: bead})
		}
	}
	return result
}

func (s *Server) loadWorkflowSnapshotBeads(info workflowStoreInfo, rootID string) (workflowSnapshotBeads, error) {
	workflowBeads, beadIndex, depMap, sqlErr := s.tryWorkflowSQL(info, rootID)
	if sqlErr == nil && len(workflowBeads) > 0 {
		return workflowSnapshotBeads{beads: workflowBeads, index: beadIndex, depMap: depMap, usedSQL: true}, nil
	}

	workflowBeads, beadIndex, err := loadWorkflowBeadsFromStore(info.store, rootID)
	if err != nil {
		return workflowSnapshotBeads{}, err
	}
	return workflowSnapshotBeads{beads: workflowBeads, index: beadIndex}, nil
}

func loadWorkflowBeadsFromStore(store beads.Store, rootID string) ([]beads.Bead, map[string]beads.Bead, error) {
	all, err := store.List(beads.ListQuery{
		Metadata:      map[string]string{"gc.root_bead_id": rootID},
		IncludeClosed: true,
	})
	if err != nil {
		return nil, nil, err
	}

	workflowBeads := make([]beads.Bead, 0, len(all)+1)
	seen := make(map[string]struct{}, len(all)+1)
	if freshRoot, err := store.Get(rootID); err == nil {
		workflowBeads = appendUniqueWorkflowBead(workflowBeads, seen, freshRoot)
	}
	for _, bead := range all {
		workflowBeads = appendUniqueWorkflowBead(workflowBeads, seen, bead)
	}
	return workflowBeads, indexWorkflowBeads(workflowBeads), nil
}

func appendUniqueWorkflowBead(workflowBeads []beads.Bead, seen map[string]struct{}, bead beads.Bead) []beads.Bead {
	if bead.ID == "" {
		return workflowBeads
	}
	if _, ok := seen[bead.ID]; ok {
		return workflowBeads
	}
	seen[bead.ID] = struct{}{}
	return append(workflowBeads, bead)
}

func indexWorkflowBeads(workflowBeads []beads.Bead) map[string]beads.Bead {
	beadIndex := make(map[string]beads.Bead, len(workflowBeads))
	for _, bead := range workflowBeads {
		beadIndex[bead.ID] = bead
	}
	return beadIndex
}

func workflowSnapshotStore(info workflowStoreInfo, data workflowSnapshotBeads) beads.Store {
	if data.usedSQL {
		return &prefetchedDepStore{deps: data.depMap}
	}
	if prefetchedDeps, ok := prefetchedDepsForWorkflowBeads(data.beads); ok {
		return &prefetchedDepStore{deps: prefetchedDeps}
	}
	return info.store
}

func newWorkflowSnapshotResponse(info workflowStoreInfo, root beads.Bead, scopeKind, scopeRef string, beadResponses []workflowBeadResponse, workflowDeps []workflowDepResponse, partial bool, storesScanned []string, snapshotIndex uint64) *workflowSnapshotResponse {
	snapshot := &workflowSnapshotResponse{
		WorkflowID:        resolvedWorkflowID(root),
		RootBeadID:        root.ID,
		RootStoreRef:      info.ref,
		ScopeKind:         scopeKind,
		ScopeRef:          scopeRef,
		Beads:             beadResponses,
		Deps:              workflowDeps,
		LogicalNodes:      []LogicalNode{},
		LogicalEdges:      []workflowDepResponse{},
		ScopeGroups:       []ScopeGroup{},
		Partial:           partial,
		ResolvedRootStore: info.ref,
		StoresScanned:     storesScanned,
		SnapshotVersion:   snapshotIndex,
	}
	if snapshotIndex > 0 {
		snapshot.SnapshotEventSeq = &snapshotIndex
	}
	return snapshot
}

func isWorkflowRoot(bead beads.Bead) bool {
	return strings.TrimSpace(bead.Metadata["gc.kind"]) == "workflow"
}

// isGraphConvoyBead reports whether a bead is a formula-compiled graph
// convoy (as opposed to a simple parent-child convoy).
func isGraphConvoyBead(b beads.Bead) bool {
	return isWorkflowRoot(b)
}

func resolvedWorkflowID(root beads.Bead) string {
	if workflowID := strings.TrimSpace(root.Metadata["gc.workflow_id"]); workflowID != "" {
		return workflowID
	}
	return root.ID
}

func matchesWorkflowID(root beads.Bead, workflowID string) bool {
	workflowID = strings.TrimSpace(workflowID)
	if workflowID == "" {
		return false
	}
	return root.ID == workflowID || resolvedWorkflowID(root) == workflowID
}

func selectWorkflowRootMatch(matches []workflowRootMatch, requestedScopeKind, requestedScopeRef, cityScopeRef string) (workflowRootMatch, bool) {
	if len(matches) == 0 {
		return workflowRootMatch{}, false
	}
	if requestedScopeKind == "" || requestedScopeRef == "" {
		return matches[0], true
	}

	filtered := make([]workflowRootMatch, 0, len(matches))
	for _, match := range matches {
		if workflowScopeMatches(match.info, match.root, requestedScopeKind, requestedScopeRef) {
			filtered = append(filtered, match)
		}
	}
	switch len(filtered) {
	case 0:
		// Older workflows may not stamp logical scope on the root, and city-
		// scoped workflows can still live in a rig store. Preserve the caller
		// scope only for that legacy city-on-rig case when the workflow ID is
		// unique across scanned stores.
		if len(matches) == 1 && preserveRequestedWorkflowScope(matches[0].info, matches[0].root, requestedScopeKind, requestedScopeRef, cityScopeRef) {
			return matches[0], true
		}
		return workflowRootMatch{}, false
	default:
		return filtered[0], true
	}
}

func workflowScopeMatches(info workflowStoreInfo, root beads.Bead, requestedScopeKind, requestedScopeRef string) bool {
	scopeKind, scopeRef := workflowSelectionScope(info, root)
	return scopeKind == requestedScopeKind && scopeRef == requestedScopeRef
}

func workflowSelectionScope(info workflowStoreInfo, root beads.Bead) (string, string) {
	if scopeKind, scopeRef := workflowRootScope(root); scopeKind != "" && scopeRef != "" {
		return scopeKind, scopeRef
	}
	return info.scopeKind, info.scopeRef
}

func workflowEventScope(info workflowStoreInfo, root beads.Bead, cityScopeRef string) (string, string) {
	if scopeKind, scopeRef := workflowRootScope(root); scopeKind != "" && scopeRef != "" {
		return scopeKind, scopeRef
	}
	// Event projections favor the logical city scope for legacy rig-stored
	// workflows whose roots predate explicit scope stamping. That keeps live
	// event scopes aligned with the snapshot API's preserved city-scope reads
	// for those legacy workflows, while root_store_ref still exposes the
	// physical store for callers that need it.
	if info.scopeKind == "rig" {
		return "city", workflowCityScopeRef(cityScopeRef)
	}
	return info.scopeKind, info.scopeRef
}

func workflowSnapshotScope(info workflowStoreInfo, root beads.Bead, requestedScopeKind, requestedScopeRef, cityScopeRef string) (string, string) {
	if scopeKind, scopeRef := workflowRootScope(root); scopeKind != "" && scopeRef != "" {
		return scopeKind, scopeRef
	}
	if preserveRequestedWorkflowScope(info, root, requestedScopeKind, requestedScopeRef, cityScopeRef) {
		return requestedScopeKind, requestedScopeRef
	}
	return info.scopeKind, info.scopeRef
}

func preserveRequestedWorkflowScope(info workflowStoreInfo, root beads.Bead, requestedScopeKind, requestedScopeRef, cityScopeRef string) bool {
	if requestedScopeKind != "city" || requestedScopeRef == "" {
		return false
	}
	if info.scopeKind != "rig" {
		return false
	}
	if strings.TrimSpace(cityScopeRef) == "" || requestedScopeRef != strings.TrimSpace(cityScopeRef) {
		return false
	}
	scopeKind, scopeRef := workflowRootScope(root)
	return scopeKind == "" || scopeRef == ""
}

func parseWorkflowRequestScope(rawScopeKind, rawScopeRef string) (string, string, string) {
	scopeKind := strings.TrimSpace(rawScopeKind)
	scopeRef := strings.TrimSpace(rawScopeRef)
	if scopeKind == "" && scopeRef == "" {
		return "", "", "scope_kind and scope_ref are required"
	}
	if scopeKind == "" || scopeRef == "" {
		return "", "", "scope_kind and scope_ref must be provided together"
	}
	switch scopeKind {
	case "city", "rig":
		return scopeKind, scopeRef, ""
	default:
		return "", "", "scope_kind must be 'city' or 'rig'"
	}
}

func parseOptionalWorkflowRequestScope(rawScopeKind, rawScopeRef string) (string, string, string) {
	scopeKind := strings.TrimSpace(rawScopeKind)
	scopeRef := strings.TrimSpace(rawScopeRef)
	if scopeKind == "" && scopeRef == "" {
		return "", "", ""
	}
	return parseWorkflowRequestScope(scopeKind, scopeRef)
}

func workflowRootScope(root beads.Bead) (string, string) {
	scopeKind := strings.TrimSpace(root.Metadata["gc.scope_kind"])
	scopeRef := strings.TrimSpace(root.Metadata["gc.scope_ref"])
	if scopeKind == "" || scopeRef == "" {
		return "", ""
	}
	return scopeKind, scopeRef
}

// collectWorkflowDeps returns the physical bead-to-bead dependencies.
// Logical edge computation is handled by the MC server's presentation layer.
func collectWorkflowDeps(store beads.Store, beadIndex map[string]beads.Bead) ([]workflowDepResponse, bool) {
	workflowDeps := make([]workflowDepResponse, 0)
	seen := map[string]bool{}
	partial := false

	for beadID := range beadIndex {
		deps, err := store.DepList(beadID, "down")
		if err != nil {
			partial = true
			continue
		}
		for _, dep := range deps {
			if _, ok := beadIndex[dep.DependsOnID]; !ok {
				continue
			}
			edge := workflowDepResponse{
				From: dep.DependsOnID,
				To:   dep.IssueID,
				Kind: dep.Type,
			}
			key := edge.From + "|" + edge.To + "|" + edge.Kind
			if !seen[key] {
				workflowDeps = append(workflowDeps, edge)
				seen[key] = true
			}
		}
	}

	return workflowDeps, partial
}

func prefetchedDepsForWorkflowBeads(workflowBeads []beads.Bead) (map[string][]beads.Dep, bool) {
	depMap := make(map[string][]beads.Dep)
	hasPrefetchedDeps := false

	for _, bead := range workflowBeads {
		if bead.Dependencies == nil {
			continue
		}
		hasPrefetchedDeps = true
		if len(bead.Dependencies) == 0 {
			depMap[bead.ID] = nil
			continue
		}
		depMap[bead.ID] = append([]beads.Dep(nil), bead.Dependencies...)
	}

	return depMap, hasPrefetchedDeps
}

// findCanonicalControl finds the earliest retry/ralph control bead that
// shares the same gc.step_id as the given control bead. This collapses
// controls across ralph iterations (e.g., iteration.1.review-own-code and
// iteration.2.review-own-code) into a single logical node. Returns "" if
// this bead is already the canonical one or no match is found.

func workflowAttempt(bead beads.Bead) *int {
	if attempt := workflowAttemptValue(bead); attempt > 0 {
		return &attempt
	}
	return nil
}

func workflowAttemptValue(bead beads.Bead) int {
	raw := strings.TrimSpace(bead.Metadata["gc.attempt"])
	if raw == "" {
		return 0
	}
	v, _ := strconv.Atoi(raw)
	return v
}

func isTerminalWorkflowStatus(status string) bool {
	switch status {
	case "completed", "skipped", "failed":
		return true
	}
	return false
}

func statusRank(status string) int {
	switch status {
	case "active":
		return 5
	case "pending":
		return 4
	case "failed":
		return 3
	case "skipped":
		return 2
	case "completed":
		return 1
	}
	return 0
}

func containsString(values []string, target string) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

func metadataInt(meta map[string]string, key string) int {
	if meta == nil {
		return 0
	}
	value := strings.TrimSpace(meta[key])
	if value == "" {
		return 0
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return parsed
}

func cloneStringMap(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func workflowKind(bead beads.Bead) string {
	if bead.Metadata != nil {
		if kind := strings.TrimSpace(bead.Metadata["gc.kind"]); kind != "" {
			return kind
		}
	}
	return strings.TrimSpace(bead.Type)
}

func workflowStatus(bead beads.Bead) string {
	outcome := strings.TrimSpace(bead.Metadata["gc.outcome"])
	hasAssignment := strings.TrimSpace(bead.Assignee) != ""
	switch strings.TrimSpace(bead.Status) {
	case "closed":
		switch outcome {
		case "fail":
			return "failed"
		case "skipped":
			return "skipped"
		}
		return "completed"
	case "in_progress":
		if hasAssignment {
			return "active"
		}
		return "pending"
	case "open":
		return "pending"
	default:
		switch outcome {
		case "fail":
			return "failed"
		case "skipped":
			return "skipped"
		}
		return strings.TrimSpace(bead.Status)
	}
}

func workflowStores(state State) []workflowStoreInfo {
	beadStores := state.BeadStores()
	stores := make([]workflowStoreInfo, 0, len(beadStores)+1)
	cityName := workflowCityScopeRef(state.CityName())

	if cityStore := state.CityBeadStore(); cityStore != nil {
		stores = append(stores, workflowStoreInfo{
			ref:       "city:" + cityName,
			scopeKind: "city",
			scopeRef:  cityName,
			store:     cityStore,
		})
	}

	for _, rigName := range sortedRigNames(beadStores) {
		if rigName == cityName {
			continue
		}
		store := state.BeadStore(rigName)
		if store == nil {
			continue
		}
		stores = append(stores, workflowStoreInfo{
			ref:       "rig:" + rigName,
			scopeKind: "rig",
			scopeRef:  rigName,
			store:     store,
		})
	}

	return stores
}

func workflowStoreByRef(state State, ref string) (workflowStoreInfo, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return workflowStoreInfo{}, false
	}

	kind, scopeRef, ok := strings.Cut(ref, ":")
	if !ok {
		return workflowStoreInfo{}, false
	}
	scopeRef = strings.TrimSpace(scopeRef)
	if scopeRef == "" {
		return workflowStoreInfo{}, false
	}

	switch strings.TrimSpace(kind) {
	case "city":
		cityStore := state.CityBeadStore()
		cityName := workflowCityScopeRef(state.CityName())
		if cityStore == nil || scopeRef != cityName {
			return workflowStoreInfo{}, false
		}
		return workflowStoreInfo{
			ref:       "city:" + cityName,
			scopeKind: "city",
			scopeRef:  cityName,
			store:     cityStore,
		}, true
	case "rig":
		store := state.BeadStore(scopeRef)
		if store == nil {
			return workflowStoreInfo{}, false
		}
		return workflowStoreInfo{
			ref:       "rig:" + scopeRef,
			scopeKind: "rig",
			scopeRef:  scopeRef,
			store:     store,
		}, true
	}
	return workflowStoreInfo{}, false
}

func (s *Server) workflowStores() []workflowStoreInfo {
	return workflowStores(s.state)
}

func workflowCityScopeRef(cityName string) string {
	cityName = strings.TrimSpace(cityName)
	if cityName == "" {
		return "city"
	}
	return cityName
}
