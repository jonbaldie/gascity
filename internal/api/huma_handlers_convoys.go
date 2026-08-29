package api

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gastownhall/gascity/internal/beads"
)

// convoyProgress is the shared {total, closed} progress shape used by
// simple convoy detail and check responses.
type convoyProgress struct {
	Total  int `json:"total" doc:"Total child bead count."`
	Closed int `json:"closed" doc:"Closed child bead count."`
}

// convoyGetResponse is the response for GET /v0/convoy/{id}. It is a union
// of two cases:
//   - Graph/workflow convoys: fields are populated from the embedded
//     workflowSnapshotResponse and the simple-convoy fields are absent.
//   - Simple convoys (type=convoy bead with children): Convoy, Children,
//     and Progress are populated; the workflow fields are absent.
//
// The embedded pointer to workflowSnapshotResponse is nil for simple
// convoys, so its fields are omitted from the JSON output.
type convoyGetResponse struct {
	*workflowSnapshotResponse
	Convoy   *beads.Bead     `json:"convoy,omitempty" doc:"Simple convoy bead (non-workflow case)."`
	Children []beads.Bead    `json:"children,omitempty" doc:"Direct child beads (non-workflow case)."`
	Progress *convoyProgress `json:"progress,omitempty" doc:"Child bead progress (non-workflow case)."`
}

// convoyCheckResponse is the response for GET /v0/convoy/{id}/check.
type convoyCheckResponse struct {
	ConvoyID string `json:"convoy_id" doc:"Convoy ID."`
	Total    int    `json:"total" doc:"Total child bead count."`
	Closed   int    `json:"closed" doc:"Closed child bead count."`
	Complete bool   `json:"complete" doc:"True when all child beads are closed and total > 0."`
}

// workflowDeleteResponse is the response for DELETE /v0/workflow/{workflow_id}.
// Partial/PartialErrors fire when the teardown swept beads but one or
// more operations (list, close, dep-remove, delete) failed mid-way;
// clients see exact counts for what succeeded plus the failed steps.
type workflowDeleteResponse struct {
	WorkflowID    string   `json:"workflow_id" doc:"Workflow ID."`
	Closed        int      `json:"closed" doc:"Number of beads closed."`
	Deleted       int      `json:"deleted" doc:"Number of beads deleted."`
	Partial       bool     `json:"partial,omitempty" doc:"True when one or more teardown steps failed; Closed/Deleted still reflect what succeeded."`
	PartialErrors []string `json:"partial_errors,omitempty" doc:"Human-readable errors from failed teardown steps."`
}

// humaHandleConvoyList is the Huma-typed handler for GET /v0/convoys.
func (s *Server) humaHandleConvoyList(ctx context.Context, input *ConvoyListInput) (*ListOutput[beads.Bead], error) {
	bp := input.toBlockingParams()
	if isBlocking(bp) {
		waitForChange(ctx, s.state.EventProvider(), bp)
	}
	pp := convoyListPageParams(input)
	convoys, pa := s.listConvoyBeads()
	if pa.totalOutage() {
		return nil, pa.outageError()
	}
	return convoyListResponse(s.latestIndex(), convoys, pa, pp), nil
}

func convoyListPageParams(input *ConvoyListInput) pageParams {
	pp := pageParams{Limit: 50}
	if input.Limit > 0 {
		pp.Limit = input.Limit
		if pp.Limit > maxPaginationLimit {
			pp.Limit = maxPaginationLimit
		}
	}
	if input.Cursor != "" {
		pp.Offset = decodeCursor(input.Cursor)
		pp.IsPaging = true
	}
	return pp
}

func (s *Server) listConvoyBeads() ([]beads.Bead, partialAggregator) {
	stores := s.state.BeadStores()
	var convoys []beads.Bead
	var pa partialAggregator
	for _, rigName := range sortedRigNames(stores) {
		pa.attempt()
		list, err := stores[rigName].List(beads.ListQuery{Type: "convoy"})
		if err != nil {
			pa.record("rig "+rigName, err)
			continue
		}
		pa.success()
		convoys = append(convoys, list...)
	}
	return convoys, pa
}

func convoyListResponse(index uint64, convoys []beads.Bead, pa partialAggregator, pp pageParams) *ListOutput[beads.Bead] {
	if convoys == nil {
		convoys = []beads.Bead{}
	}

	if !pp.IsPaging {
		total := len(convoys)
		if pp.Limit < len(convoys) {
			convoys = convoys[:pp.Limit]
		}
		return &ListOutput[beads.Bead]{
			Index: index,
			Body: ListBody[beads.Bead]{
				Items:         convoys,
				Total:         total,
				Partial:       pa.partial(),
				PartialErrors: pa.messages(),
			},
		}
	}

	page, total, nextCursor := paginate(convoys, pp)
	if page == nil {
		page = []beads.Bead{}
	}
	return &ListOutput[beads.Bead]{
		Index: index,
		Body: ListBody[beads.Bead]{
			Items:         page,
			Total:         total,
			NextCursor:    nextCursor,
			Partial:       pa.partial(),
			PartialErrors: pa.messages(),
		},
	}
}

// humaHandleConvoyGet is the Huma-typed handler for GET /v0/convoy/{id}.
func (s *Server) humaHandleConvoyGet(_ context.Context, input *ConvoyGetInput) (*IndexOutput[convoyGetResponse], error) {
	id := input.ID

	// Formula-compiled convoy (graph workflow): build the full DAG snapshot.
	if isGraphConvoyID(s, id) {
		return s.convoyGraphResponse(id)
	}
	return s.convoySimpleResponse(id)
}

func (s *Server) convoyGraphResponse(id string) (*IndexOutput[convoyGetResponse], error) {
	index := s.latestIndex()
	snapshot, err := s.buildWorkflowSnapshot(id, "", "", index)
	if err != nil {
		if errors.Is(err, errWorkflowNotFound) {
			return nil, huma.Error404NotFound("workflow " + id + " not found")
		}
		return nil, huma.Error500InternalServerError("workflow snapshot failed")
	}
	return &IndexOutput[convoyGetResponse]{Index: index, Body: convoyGetResponse{workflowSnapshotResponse: snapshot}}, nil
}

func (s *Server) convoySimpleResponse(id string) (*IndexOutput[convoyGetResponse], error) {
	stores := s.state.BeadStores()
	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error404NotFound("bead " + id + " is not a convoy")
		}

		return s.simpleConvoyResponse(store, b)
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

func (s *Server) simpleConvoyResponse(store beads.Store, convoy beads.Bead) (*IndexOutput[convoyGetResponse], error) {
	children, err := store.List(beads.ListQuery{ParentID: convoy.ID, IncludeClosed: true, Sort: beads.SortCreatedAsc})
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	if children == nil {
		children = []beads.Bead{}
	}
	closed := 0
	for _, child := range children {
		if child.Status == "closed" {
			closed++
		}
	}
	return &IndexOutput[convoyGetResponse]{Index: s.latestIndex(), Body: convoyGetResponse{
		Convoy: &convoy, Children: children, Progress: &convoyProgress{Total: len(children), Closed: closed},
	}}, nil
}

// humaHandleConvoyCreate is the Huma-typed handler for POST /v0/convoys.
// Title required via struct tag on ConvoyCreateInput.
func (s *Server) humaHandleConvoyCreate(_ context.Context, input *ConvoyCreateInput) (*IndexOutput[beads.Bead], error) {
	store := s.findStore(input.Body.Rig)
	if store == nil {
		return nil, huma.Error400BadRequest("rig is required when multiple rigs are configured")
	}

	// Pre-validate all items exist AND capture their current parent so
	// a mid-link failure can roll each one back, not just delete the
	// new convoy and leave items pointing at a deleted ID.
	prevParent := make(map[string]string, len(input.Body.Items))
	for _, itemID := range input.Body.Items {
		item, err := store.Get(itemID)
		if err != nil {
			return nil, storeError(err)
		}
		prevParent[itemID] = item.ParentID
	}

	convoy, err := store.Create(beads.Bead{
		Title: input.Body.Title,
		Type:  "convoy",
	})
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}

	// Link child items to convoy one at a time. On first failure,
	// roll back previously-reparented items to their original
	// parents (via rollbackConvoyMembership) and THEN delete the
	// new convoy bead. Earlier code deleted the convoy without
	// restoring item parents, leaving items pointing at a deleted
	// convoy ID — a worse state than half-populated.
	applied := make([]string, 0, len(input.Body.Items))
	for _, itemID := range input.Body.Items {
		pid := convoy.ID
		if err := store.Update(itemID, beads.UpdateOpts{ParentID: &pid}); err != nil {
			rollbackConvoyMembership(store, applied, prevParent, "convoy.create")
			if delErr := store.Delete(convoy.ID); delErr != nil {
				log.Printf("gc api: convoy create rollback: delete %s after link failure: %v", convoy.ID, delErr)
			}
			return nil, huma.Error500InternalServerError("failed to link item " + itemID + ": " + err.Error())
		}
		applied = append(applied, itemID)
	}

	return &IndexOutput[beads.Bead]{
		Index: s.latestIndex(),
		Body:  convoy,
	}, nil
}

// humaHandleConvoyAdd is the Huma-typed handler for POST /v0/convoy/{id}/add.
// Applies each parent-link update one at a time; on first failure, rolls
// back previously-applied updates so the convoy never ends up half-added.
func (s *Server) humaHandleConvoyAdd(_ context.Context, input *ConvoyAddInput) (*OKResponse, error) {
	id := input.ID
	stores := s.state.BeadStores()
	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error400BadRequest("bead " + id + " is not a convoy")
		}
		// Pre-validate all items exist and capture their previous parent
		// so rollback can restore it if one of the Updates later fails.
		prevParent := make(map[string]string, len(input.Body.Items))
		for _, itemID := range input.Body.Items {
			item, err := store.Get(itemID)
			if err != nil {
				return nil, storeError(err)
			}
			prevParent[itemID] = item.ParentID
		}
		applied := make([]string, 0, len(input.Body.Items))
		for _, itemID := range input.Body.Items {
			pid := id
			if err := store.Update(itemID, beads.UpdateOpts{ParentID: &pid}); err != nil {
				rollbackConvoyMembership(store, applied, prevParent, "convoy.add")
				return nil, huma.Error500InternalServerError("failed to link item " + itemID + ": " + err.Error())
			}
			applied = append(applied, itemID)
		}
		resp := &OKResponse{}
		resp.Body.Status = "updated"
		return resp, nil
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

// humaHandleConvoyRemove is the Huma-typed handler for POST /v0/convoy/{id}/remove.
func (s *Server) humaHandleConvoyRemove(_ context.Context, input *ConvoyRemoveInput) (*OKResponse, error) {
	id := input.ID
	stores := s.state.BeadStores()
	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error400BadRequest("bead " + id + " is not a convoy")
		}
		if err := removeConvoyItems(store, id, input.Body.Items); err != nil {
			return nil, err
		}
		resp := &OKResponse{}
		resp.Body.Status = "updated"
		return resp, nil
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

func removeConvoyItems(store beads.Store, convoyID string, itemIDs []string) error {
	if err := validateConvoyRemovalItems(store, convoyID, itemIDs); err != nil {
		return err
	}
	prevParent := make(map[string]string, len(itemIDs))
	for _, itemID := range itemIDs {
		prevParent[itemID] = convoyID
	}
	empty := ""
	applied := make([]string, 0, len(itemIDs))
	for _, itemID := range itemIDs {
		if err := store.Update(itemID, beads.UpdateOpts{ParentID: &empty}); err != nil {
			rollbackConvoyMembership(store, applied, prevParent, "convoy.remove")
			return huma.Error500InternalServerError("failed to unlink item " + itemID + ": " + err.Error())
		}
		applied = append(applied, itemID)
	}
	return nil
}

func validateConvoyRemovalItems(store beads.Store, convoyID string, itemIDs []string) error {
	for _, itemID := range itemIDs {
		item, err := store.Get(itemID)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				return huma.Error404NotFound("item " + itemID + " not found")
			}
			return huma.Error500InternalServerError(err.Error())
		}
		if item.ParentID != convoyID {
			return huma.Error400BadRequest("item " + itemID + " does not belong to convoy " + convoyID)
		}
	}
	return nil
}

// rollbackConvoyMembership reverses a series of ParentID updates. If a
// rollback Update itself fails, the inconsistent state is logged — an
// operator-visible signal that a reconciler or follow-up delete is
// needed. Best-effort: walks applied in reverse so later-applied items
// are restored first.
func rollbackConvoyMembership(store beads.Store, applied []string, prevParent map[string]string, op string) {
	for i := len(applied) - 1; i >= 0; i-- {
		itemID := applied[i]
		prev := prevParent[itemID]
		if err := store.Update(itemID, beads.UpdateOpts{ParentID: &prev}); err != nil {
			log.Printf("gc api: %s rollback failed for item %s (→ %q): %v", op, itemID, prev, err)
		}
	}
}

// humaHandleConvoyCheck is the Huma-typed handler for GET /v0/convoy/{id}/check.
func (s *Server) humaHandleConvoyCheck(_ context.Context, input *ConvoyCheckInput) (*IndexOutput[convoyCheckResponse], error) {
	id := input.ID
	stores := s.state.BeadStores()

	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error400BadRequest("bead " + id + " is not a convoy")
		}

		children, err := store.List(beads.ListQuery{
			ParentID:      id,
			IncludeClosed: true,
			Sort:          beads.SortCreatedAsc,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}

		total := len(children)
		closed := 0
		for _, c := range children {
			if c.Status == "closed" {
				closed++
			}
		}

		complete := total > 0 && closed == total
		return &IndexOutput[convoyCheckResponse]{
			Index: s.latestIndex(),
			Body: convoyCheckResponse{
				ConvoyID: id,
				Total:    total,
				Closed:   closed,
				Complete: complete,
			},
		}, nil
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

// humaHandleConvoyClose is the Huma-typed handler for POST /v0/convoy/{id}/close.
func (s *Server) humaHandleConvoyClose(_ context.Context, input *ConvoyCloseInput) (*OKResponse, error) {
	id := input.ID
	stores := s.state.BeadStores()

	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error400BadRequest("bead " + id + " is not a convoy")
		}
		if err := store.Close(id); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		resp := &OKResponse{}
		resp.Body.Status = "closed"
		return resp, nil
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

// humaHandleConvoyDelete is the Huma-typed handler for DELETE /v0/convoy/{id}.
func (s *Server) humaHandleConvoyDelete(_ context.Context, input *ConvoyDeleteInput) (*OKResponse, error) {
	id := input.ID

	// Formula-compiled convoy (graph workflow): delegate to the workflow
	// delete logic which tears down the full DAG.
	if isGraphConvoyID(s, id) {
		return s.humaDeleteWorkflow(id)
	}

	stores := s.state.BeadStores()
	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		b, err := store.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if b.Type != "convoy" {
			return nil, huma.Error400BadRequest("bead " + id + " is not a convoy")
		}
		if err := store.Close(id); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		resp := &OKResponse{}
		resp.Body.Status = "closed"
		return resp, nil
	}
	return nil, huma.Error404NotFound("convoy " + id + " not found")
}

// humaDeleteWorkflow handles workflow convoy deletion through the Huma handler.
func (s *Server) humaDeleteWorkflow(workflowID string) (*OKResponse, error) {
	stores := s.workflowStores()
	found := false

	for _, info := range stores {
		if info.store == nil {
			continue
		}
		ids := discoverWorkflowIDs(info, workflowID, nil)
		if len(ids) == 0 {
			continue
		}
		found = true
		info.store.CloseAll(ids, map[string]string{"gc.outcome": "skipped"}) //nolint:errcheck
	}

	if !found {
		return nil, huma.Error404NotFound("workflow " + workflowID + " not found")
	}

	resp := &OKResponse{}
	resp.Body.Status = "deleted"
	return resp, nil
}

func discoverWorkflowIDs(info workflowStoreInfo, workflowID string, record func(string, error)) []string {
	collector := workflowIDCollector{seen: make(map[string]struct{}, 4), rootSeen: make(map[string]struct{}, 2)}
	collectWorkflowRoots(info, workflowID, record, &collector)
	collectWorkflowDescendants(info, record, &collector)
	return collector.ids
}

type workflowIDCollector struct {
	seen     map[string]struct{}
	rootSeen map[string]struct{}
	rootIDs  []string
	ids      []string
}

func (c *workflowIDCollector) addID(id string) {
	if id == "" {
		return
	}
	if _, ok := c.seen[id]; ok {
		return
	}
	c.seen[id] = struct{}{}
	c.ids = append(c.ids, id)
}

func (c *workflowIDCollector) addRoot(root beads.Bead, workflowID string) {
	if !isWorkflowRoot(root) || !matchesWorkflowID(root, workflowID) {
		return
	}
	if _, ok := c.rootSeen[root.ID]; ok {
		return
	}
	c.rootSeen[root.ID] = struct{}{}
	c.rootIDs = append(c.rootIDs, root.ID)
	c.addID(root.ID)
}

func collectWorkflowRoots(info workflowStoreInfo, workflowID string, record func(string, error), collector *workflowIDCollector) {
	if root, err := info.store.Get(workflowID); err == nil {
		collector.addRoot(root, workflowID)
	} else if record != nil && !errors.Is(err, beads.ErrNotFound) {
		record("store "+info.scopeRef+" get root", err)
	}
	if roots, err := info.store.List(beads.ListQuery{Metadata: map[string]string{
		"gc.kind": "workflow", "gc.workflow_id": workflowID,
	}, IncludeClosed: true}); err == nil {
		for _, root := range roots {
			collector.addRoot(root, workflowID)
		}
	} else if record != nil {
		record("store "+info.scopeRef+" list roots", err)
	}
}

func collectWorkflowDescendants(info workflowStoreInfo, record func(string, error), collector *workflowIDCollector) {
	for _, rootID := range collector.rootIDs {
		all, err := info.store.List(beads.ListQuery{Metadata: map[string]string{"gc.root_bead_id": rootID}, IncludeClosed: true})
		if err != nil {
			if record != nil {
				record("store "+info.scopeRef+" list descendants", err)
			}
			continue
		}
		for _, bead := range all {
			collector.addID(bead.ID)
		}
	}
}

// storeError converts a bead store error into the appropriate Huma error.
func storeError(err error) error {
	if errors.Is(err, beads.ErrNotFound) {
		return huma.Error404NotFound(err.Error())
	}
	return huma.Error500InternalServerError(err.Error())
}

// humaHandleWorkflowGet is the Huma-typed handler for GET /v0/workflow/{workflow_id}.
// Backward-compatible alias for the convoy/workflow snapshot endpoint.
func (s *Server) humaHandleWorkflowGet(_ context.Context, input *WorkflowGetInput) (*IndexOutput[workflowSnapshotResponse], error) {
	workflowID := strings.TrimSpace(input.WorkflowID)
	if workflowID == "" {
		return nil, huma.Error400BadRequest("convoy id is required")
	}

	scopeKind, scopeRef, scopeErr := parseOptionalWorkflowRequestScope(input.ScopeKind, input.ScopeRef)
	if scopeErr != "" {
		return nil, huma.Error400BadRequest(scopeErr)
	}
	index := s.latestIndex()

	snapshot, err := s.buildWorkflowSnapshot(workflowID, scopeKind, scopeRef, index)
	if err != nil {
		if errors.Is(err, errWorkflowNotFound) {
			return nil, huma.Error404NotFound("workflow " + workflowID + " not found")
		}
		return nil, huma.Error500InternalServerError("workflow snapshot failed")
	}

	return &IndexOutput[workflowSnapshotResponse]{
		Index: index,
		Body:  *snapshot,
	}, nil
}

// humaHandleWorkflowDelete is the Huma-typed handler for DELETE /v0/workflow/{workflow_id}.
// Backward-compatible alias for the convoy/workflow delete endpoint.
func (s *Server) humaHandleWorkflowDelete(_ context.Context, input *WorkflowDeleteInput) (*struct {
	Body workflowDeleteResponse
}, error,
) {
	request, err := parseWorkflowDeleteRequest(input)
	if err != nil {
		return nil, err
	}

	stores := s.workflowStores()
	result := workflowDeleteResult{}
	found := false
	var pa partialAggregator

	for _, info := range stores {
		if !workflowDeleteStoreIncluded(info, request.scopeKind, request.scopeRef) {
			continue
		}
		storeResult := deleteWorkflowFromStore(info, request.workflowID, request.delete, &pa)
		if storeResult.found {
			found = true
		}
		result.closed += storeResult.closed
		result.deleted += storeResult.deleted
	}

	if !found {
		return nil, huma.Error404NotFound("workflow " + request.workflowID + " not found")
	}

	return &struct {
		Body workflowDeleteResponse
	}{Body: workflowDeleteResponse{
		WorkflowID:    request.workflowID,
		Closed:        result.closed,
		Deleted:       result.deleted,
		Partial:       pa.partial(),
		PartialErrors: pa.messages(),
	}}, nil
}

type workflowDeleteRequest struct {
	workflowID string
	scopeKind  string
	scopeRef   string
	delete     bool
}

type workflowDeleteResult struct {
	closed  int
	deleted int
	found   bool
}

func parseWorkflowDeleteRequest(input *WorkflowDeleteInput) (workflowDeleteRequest, error) {
	workflowID := strings.TrimSpace(input.WorkflowID)
	if workflowID == "" {
		return workflowDeleteRequest{}, huma.Error400BadRequest("convoy id is required")
	}
	return workflowDeleteRequest{workflowID: workflowID, scopeKind: strings.TrimSpace(input.ScopeKind), scopeRef: strings.TrimSpace(input.ScopeRef), delete: input.Delete}, nil
}

func workflowDeleteStoreIncluded(info workflowStoreInfo, scopeKind, scopeRef string) bool {
	if info.store == nil {
		return false
	}
	if scopeKind != "" && info.scopeKind != scopeKind {
		return false
	}
	return scopeRef == "" || info.scopeRef == scopeRef
}

func deleteWorkflowFromStore(info workflowStoreInfo, workflowID string, deleteFromStore bool, pa *partialAggregator) workflowDeleteResult {
	ids := discoverWorkflowIDs(info, workflowID, pa.record)
	if len(ids) == 0 {
		return workflowDeleteResult{}
	}
	n, err := info.store.CloseAll(ids, map[string]string{"gc.outcome": "skipped"})
	if err != nil {
		pa.record("store "+info.scopeRef+" close", err)
	}
	result := workflowDeleteResult{closed: n, found: true}
	if deleteFromStore {
		result.deleted = deleteWorkflowBeads(info, ids, pa)
	}
	return result
}

func deleteWorkflowBeads(info workflowStoreInfo, ids []string, pa *partialAggregator) int {
	deleted := 0
	for _, id := range ids {
		removeWorkflowDependencies(info, id, pa)
		if err := info.store.Delete(id); err != nil {
			pa.record("store "+info.scopeRef+" delete "+id, err)
			continue
		}
		deleted++
	}
	return deleted
}

func removeWorkflowDependencies(info workflowStoreInfo, id string, pa *partialAggregator) {
	removeWorkflowDependencyDirection(info, id, "down", pa)
	removeWorkflowDependencyDirection(info, id, "up", pa)
}

func removeWorkflowDependencyDirection(info workflowStoreInfo, id, direction string, pa *partialAggregator) {
	deps, err := info.store.DepList(id, direction)
	if err != nil {
		pa.record("store "+info.scopeRef+" dep-list "+direction+" "+id, err)
		return
	}
	for _, dep := range deps {
		issueID, dependsOnID := id, dep.DependsOnID
		if direction == "up" {
			issueID, dependsOnID = dep.IssueID, id
		}
		if err := info.store.DepRemove(issueID, dependsOnID); err != nil {
			pa.record("store "+info.scopeRef+" dep-remove "+issueID+"→"+dependsOnID, err)
		}
	}
}
