package api

import (
	"context"
	"errors"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/orders"
)

// OrderListBody is the response body for GET /v0/orders.
type OrderListBody struct {
	Orders []orderResponse `json:"orders" doc:"Registered orders."`
}

// OrderListOutput is the response envelope for GET /v0/orders.
type OrderListOutput struct {
	Body OrderListBody
}

// humaHandleOrderList is the Huma-typed handler for GET /v0/orders.
func (s *Server) humaHandleOrderList(_ context.Context, _ *OrderListInput) (*OrderListOutput, error) {
	aa := s.state.Orders()
	resp := make([]orderResponse, len(aa))
	for i, a := range aa {
		resp[i] = toOrderResponse(a)
	}
	out := &OrderListOutput{}
	out.Body.Orders = resp
	return out, nil
}

// humaHandleOrderGet is the Huma-typed handler for GET /v0/order/{name}.
func (s *Server) humaHandleOrderGet(_ context.Context, input *OrderGetInput) (*struct {
	Body orderResponse
}, error,
) {
	a, err := resolveOrder(s.state.Orders(), input.Name)
	if err != nil {
		if errors.Is(err, errOrderAmbiguous) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error404NotFound(err.Error())
	}
	return &struct {
		Body orderResponse
	}{Body: toOrderResponse(*a)}, nil
}

// OrderCheckListBody is the response body for GET /v0/orders/check.
type OrderCheckListBody struct {
	Checks []orderCheckResponse `json:"checks" doc:"Order trigger evaluations."`
}

// OrderCheckListOutput is the response envelope for GET /v0/orders/check.
type OrderCheckListOutput struct {
	Body OrderCheckListBody
}

// humaHandleOrderCheck is the Huma-typed handler for GET /v0/orders/check.
func (s *Server) humaHandleOrderCheck(_ context.Context, input *OrderCheckInput) (*OrderCheckListOutput, error) {
	aa := s.state.Orders()

	ep := s.state.EventProvider()

	index := s.latestIndex()
	cacheKey := cacheKeyFor("orders-check", input)
	useResponseCache := !input.Fresh && !hasConditionOrder(aa)
	if useResponseCache {
		if body, ok := cachedResponseAs[OrderCheckListBody](s, cacheKey, index); ok {
			return &OrderCheckListOutput{Body: body}, nil
		}
	}

	now := time.Now()
	checks := make([]orderCheckResponse, 0, len(aa))
	for _, a := range aa {
		checks = append(checks, s.orderCheckResponse(a, now, ep, input.Fresh))
	}

	if checks == nil {
		checks = []orderCheckResponse{}
	}

	out := &OrderCheckListOutput{}
	out.Body.Checks = checks
	if useResponseCache {
		s.storeResponse(cacheKey, index, out.Body)
	}
	return out, nil
}

func (s *Server) orderCheckResponse(a orders.Order, now time.Time, ep events.Provider, fresh bool) orderCheckResponse {
	storeInfos, err := orderStoreInfosForState(s.state, a)
	if err != nil {
		storeInfos = nil
	}
	history, _ := orderHistoryBeadsAcrossStoreInfosForCheck(storeInfos, a.ScopedName(), 1, time.Time{}, fresh)
	result := checkOrderTriggerForAPI(a, now, history, storeInfos, ep, fresh)
	response := orderCheckResponse{
		Name:       a.Name,
		ScopedName: a.ScopedName(),
		Rig:        a.Rig,
		Due:        result.Due,
		Reason:     result.Reason,
	}
	if !result.LastRun.IsZero() {
		lastRun := result.LastRun.Format(time.RFC3339)
		response.LastRun = &lastRun
	}
	if len(history) > 0 {
		outcome := lastRunOutcomeFromLabels(history[0].bead.Labels)
		if outcome != "" {
			response.LastRunOutcome = &outcome
		}
	}
	return response
}

func hasConditionOrder(aa []orders.Order) bool {
	for _, a := range aa {
		if a.Trigger == "condition" {
			return true
		}
	}
	return false
}

func checkOrderTriggerForAPI(a orders.Order, now time.Time, history []orderHistoryStoreBead, infos []workflowStoreInfo, ep events.Provider, fresh bool) orders.TriggerResult {
	lastRunFn := func(string) (time.Time, error) {
		if len(history) == 0 {
			return time.Time{}, nil
		}
		return history[0].bead.CreatedAt, nil
	}
	var cursorFn orders.CursorFunc
	if a.Trigger == "event" {
		if fresh {
			cursorFn = orders.CursorAcrossStores(storesFromWorkflowInfos(infos)...)
		} else {
			labelSets := make([][]string, 0, len(history))
			for _, row := range history {
				labelSets = append(labelSets, row.bead.Labels)
			}
			cursor := orders.MaxSeqFromLabels(labelSets)
			cursorFn = func(string) uint64 { return cursor }
		}
	}
	return orders.CheckTrigger(a, now, lastRunFn, ep, cursorFn)
}

// orderCheckResponse is the response item for GET /v0/orders/check.
type orderCheckResponse struct {
	Name           string  `json:"name"`
	ScopedName     string  `json:"scoped_name"`
	Rig            string  `json:"rig,omitempty"`
	Due            bool    `json:"due"`
	Reason         string  `json:"reason"`
	LastRun        *string `json:"last_run,omitempty"`
	LastRunOutcome *string `json:"last_run_outcome,omitempty"`
}

// OrderHistoryListBody is the response body for GET /v0/orders/history.
type OrderHistoryListBody struct {
	Entries []orderHistoryEntry `json:"entries" doc:"Order history entries."`
}

// OrderHistoryListOutput is the response envelope for GET /v0/orders/history.
type OrderHistoryListOutput struct {
	Body OrderHistoryListBody
}

// humaHandleOrderHistory is the Huma-typed handler for GET /v0/orders/history.
func (s *Server) humaHandleOrderHistory(_ context.Context, input *OrderHistoryInput) (*OrderHistoryListOutput, error) {
	query, err := parseOrderHistoryInput(input)
	if err != nil {
		return nil, err
	}
	orderDef, known := findOrderHistoryDefinition(s.state.Orders(), query.scopedName)
	storeInfos, err := orderStoreInfosForState(s.state, orderDef)
	if err != nil {
		if errors.Is(err, errNoOrderStores) {
			return nil, huma.Error503ServiceUnavailable(err.Error())
		}
		return nil, huma.Error500InternalServerError(err.Error())
	}

	results, err := orderHistoryBeadsAcrossStoreInfos(storeInfos, query.scopedName, query.limit, query.before)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}

	entries := make([]orderHistoryEntry, 0, len(results))
	for _, result := range results {
		entries = append(entries, orderHistoryEntryFor(result, query.scopedName, orderDef, known))
		if len(entries) >= query.limit {
			break
		}
	}

	out := &OrderHistoryListOutput{}
	out.Body.Entries = entries
	return out, nil
}

type orderHistoryQuery struct {
	scopedName string
	limit      int
	before     time.Time
}

func parseOrderHistoryInput(input *OrderHistoryInput) (orderHistoryQuery, error) {
	if input.ScopedName == "" {
		return orderHistoryQuery{}, huma.Error400BadRequest("scoped_name is required")
	}
	query := orderHistoryQuery{scopedName: input.ScopedName, limit: 20}
	if input.Limit > 0 {
		query.limit = input.Limit
	}
	if input.Before == "" {
		return query, nil
	}
	beforeValue := strings.ReplaceAll(input.Before, " ", "+")
	before, err := time.Parse(time.RFC3339, beforeValue)
	if err != nil {
		return orderHistoryQuery{}, huma.Error400BadRequest("invalid before timestamp: must be RFC3339, got " + strconv.Quote(input.Before))
	}
	query.before = before
	return query, nil
}

func findOrderHistoryDefinition(ordersList []orders.Order, scopedName string) (orders.Order, bool) {
	for _, order := range ordersList {
		if order.ScopedName() == scopedName {
			return order, true
		}
	}
	order := orders.Order{Name: scopedName}
	if idx := strings.Index(scopedName, ":rig:"); idx >= 0 {
		order.Name = scopedName[:idx]
		order.Rig = scopedName[idx+5:]
	}
	return order, false
}

func orderHistoryEntryFor(result orderHistoryStoreBead, scopedName string, order orders.Order, known bool) orderHistoryEntry {
	name, rig := orderHistoryNameAndRig(scopedName, order, known)
	bead := result.bead
	entry := orderHistoryEntry{
		BeadID:        bead.ID,
		StoreRef:      result.storeRef,
		Name:          name,
		ScopedName:    scopedName,
		Rig:           rig,
		CreatedAt:     bead.CreatedAt.Format(time.RFC3339),
		Labels:        bead.Labels,
		CaptureOutput: known && order.IsExec(),
	}
	entry.DurationMs, entry.ExitCode = orderHistoryMetadata(bead)
	entry.HasOutput = entry.CaptureOutput
	return entry
}

func orderHistoryNameAndRig(scopedName string, order orders.Order, known bool) (string, string) {
	if known {
		return order.Name, order.Rig
	}
	idx := strings.Index(scopedName, ":rig:")
	if idx < 0 {
		return scopedName, ""
	}
	return scopedName[:idx], scopedName[idx+5:]
}

func orderHistoryMetadata(bead beads.Bead) (*string, *string) {
	if bead.Metadata == nil {
		return nil, nil
	}
	duration, durationOK := bead.Metadata["convergence.gate_duration_ms"]
	exitCode, exitCodeOK := bead.Metadata["convergence.gate_exit_code"]
	if !durationOK || duration == "" {
		duration = ""
	}
	if !exitCodeOK || exitCode == "" {
		exitCode = ""
	}
	var durationPtr, exitCodePtr *string
	if duration != "" {
		durationPtr = &duration
	}
	if exitCode != "" {
		exitCodePtr = &exitCode
	}
	return durationPtr, exitCodePtr
}

// orderHistoryEntry is a single entry in the order history response.
type orderHistoryEntry struct {
	BeadID        string   `json:"bead_id"`
	StoreRef      string   `json:"store_ref"`
	Name          string   `json:"name"`
	ScopedName    string   `json:"scoped_name"`
	Rig           string   `json:"rig,omitempty"`
	CreatedAt     string   `json:"created_at"`
	Labels        []string `json:"labels"`
	DurationMs    *string  `json:"duration_ms,omitempty"`
	ExitCode      *string  `json:"exit_code,omitempty"`
	Signal        *string  `json:"signal,omitempty"`
	Error         *string  `json:"error,omitempty"`
	WispRootID    *string  `json:"wisp_root_id,omitempty"`
	CaptureOutput bool     `json:"capture_output"`
	HasOutput     bool     `json:"has_output"`
}

// humaHandleOrderHistoryDetail is the Huma-typed handler for GET /v0/order/history/{bead_id}.
func (s *Server) humaHandleOrderHistoryDetail(_ context.Context, input *OrderHistoryDetailInput) (*struct {
	Body orderHistoryDetailResponse
}, error,
) {
	storeInfos := workflowStores(s.state)
	if input.StoreRef != "" {
		info, ok := workflowStoreByRef(s.state, input.StoreRef)
		if !ok {
			return nil, huma.Error404NotFound("store not found")
		}
		storeInfos = []workflowStoreInfo{info}
	}
	result, err := orderHistoryBeadAcrossStoreInfos(storeInfos, input.BeadID)
	if err != nil {
		return nil, orderHistoryDetailError(err)
	}

	return &struct {
		Body orderHistoryDetailResponse
	}{Body: orderHistoryDetailResponseFor(result)}, nil
}

func orderHistoryDetailError(err error) error {
	if errors.Is(err, beads.ErrNotFound) {
		return huma.Error404NotFound("bead not found")
	}
	if errors.Is(err, errNoOrderStores) {
		return huma.Error503ServiceUnavailable(err.Error())
	}
	return huma.Error500InternalServerError(err.Error())
}

func orderHistoryDetailResponseFor(result orderHistoryStoreBead) orderHistoryDetailResponse {
	bead := result.bead
	return orderHistoryDetailResponse{
		BeadID:    bead.ID,
		StoreRef:  result.storeRef,
		CreatedAt: bead.CreatedAt.Format(time.RFC3339),
		Labels:    bead.Labels,
		Output:    orderHistoryDetailOutput(bead),
	}
}

func orderHistoryDetailOutput(bead beads.Bead) string {
	if bead.Metadata == nil {
		return ""
	}
	output := bead.Metadata["convergence.gate_stdout"]
	stderr := bead.Metadata["convergence.gate_stderr"]
	if output == "" {
		return stderr
	}
	if stderr == "" {
		return output
	}
	return output + "\n" + stderr
}

// orderHistoryDetailResponse is the response for GET /v0/order/history/{bead_id}.
type orderHistoryDetailResponse struct {
	BeadID    string   `json:"bead_id"`
	StoreRef  string   `json:"store_ref"`
	CreatedAt string   `json:"created_at"`
	Labels    []string `json:"labels"`
	Output    string   `json:"output"`
}

type orderHistoryStoreBead struct {
	storeRef string
	bead     beads.Bead
}

func orderStoreInfosForState(state State, a orders.Order) ([]workflowStoreInfo, error) {
	cityName := workflowCityScopeRef(state.CityName())
	infos := make([]workflowStoreInfo, 0, 2)
	if strings.TrimSpace(a.Rig) != "" {
		if rigStore := state.BeadStore(a.Rig); rigStore != nil {
			infos = append(infos, workflowStoreInfo{
				ref:       "rig:" + a.Rig,
				scopeKind: "rig",
				scopeRef:  a.Rig,
				store:     rigStore,
			})
		}
	}

	if cityStore := state.CityBeadStore(); cityStore != nil {
		infos = append(infos, workflowStoreInfo{
			ref:       "city:" + cityName,
			scopeKind: "city",
			scopeRef:  cityName,
			store:     cityStore,
		})
	}

	if len(infos) == 0 {
		return nil, errNoOrderStores
	}
	return infos, nil
}

func storesFromWorkflowInfos(infos []workflowStoreInfo) []beads.Store {
	stores := make([]beads.Store, 0, len(infos))
	for _, info := range infos {
		if info.store != nil {
			stores = append(stores, info.store)
		}
	}
	return stores
}

func orderHistoryBeadsAcrossStoreInfosForCheck(infos []workflowStoreInfo, scopedName string, limit int, beforeTime time.Time, fresh bool) ([]orderHistoryStoreBead, error) {
	if fresh {
		return orderHistoryBeadsAcrossStoreInfos(infos, scopedName, limit, beforeTime)
	}
	return orderHistoryBeadsAcrossStoreInfosCachedFirst(infos, scopedName, limit, beforeTime)
}

func orderHistoryBeadsAcrossStoreInfosCachedFirst(infos []workflowStoreInfo, scopedName string, limit int, beforeTime time.Time) ([]orderHistoryStoreBead, error) {
	return orderHistoryBeadsAcrossStoreInfosMode(infos, scopedName, limit, beforeTime, true)
}

func orderHistoryBeadsAcrossStoreInfos(infos []workflowStoreInfo, scopedName string, limit int, beforeTime time.Time) ([]orderHistoryStoreBead, error) {
	return orderHistoryBeadsAcrossStoreInfosMode(infos, scopedName, limit, beforeTime, false)
}

func orderHistoryBeadsAcrossStoreInfosMode(infos []workflowStoreInfo, scopedName string, limit int, beforeTime time.Time, cachedFirst bool) ([]orderHistoryStoreBead, error) {
	if len(infos) == 0 {
		return nil, errNoOrderStores
	}

	label := "order-run:" + scopedName
	seen := make(map[string]bool)
	results := make([]orderHistoryStoreBead, 0)
	for i, info := range infos {
		if info.store == nil {
			continue
		}
		rows, err := listOrderHistoryRows(info, beads.ListQuery{
			Label:         label,
			CreatedBefore: beforeTime,
			Limit:         limit,
			IncludeClosed: true,
			Sort:          beads.SortCreatedDesc,
		}, cachedFirst)
		if err != nil {
			if i == 0 {
				return nil, err
			}
			log.Printf("api: order history list failed for %s: %v", info.ref, err)
			continue
		}
		results = appendOrderHistoryRows(results, seen, info, rows, beforeTime)
	}

	sort.SliceStable(results, func(i, j int) bool {
		return results[i].bead.CreatedAt.After(results[j].bead.CreatedAt)
	})
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func listOrderHistoryRows(info workflowStoreInfo, query beads.ListQuery, cachedFirst bool) ([]beads.Bead, error) {
	if cachedFirst {
		if cached, ok := info.store.(cachedListStore); ok {
			if rows, cacheOK := cached.CachedList(query); cacheOK {
				return rows, nil
			}
		}
	}
	return info.store.List(query)
}

func appendOrderHistoryRows(results []orderHistoryStoreBead, seen map[string]bool, info workflowStoreInfo, rows []beads.Bead, beforeTime time.Time) []orderHistoryStoreBead {
	for _, row := range rows {
		if !beforeTime.IsZero() && !row.CreatedAt.Before(beforeTime) {
			continue
		}
		key := info.ref + "\x00" + row.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		results = append(results, orderHistoryStoreBead{storeRef: info.ref, bead: row})
	}
	return results
}

func orderHistoryBeadAcrossStoreInfos(infos []workflowStoreInfo, beadID string) (orderHistoryStoreBead, error) {
	if len(infos) == 0 {
		return orderHistoryStoreBead{}, errNoOrderStores
	}

	var lastErr error
	for _, info := range infos {
		if info.store == nil {
			continue
		}
		bead, err := info.store.Get(beadID)
		if err == nil {
			return orderHistoryStoreBead{storeRef: info.ref, bead: bead}, nil
		}
		if errors.Is(err, beads.ErrNotFound) {
			continue
		}
		lastErr = err
	}
	if lastErr != nil {
		return orderHistoryStoreBead{}, lastErr
	}
	return orderHistoryStoreBead{}, beads.ErrNotFound
}

// humaHandleOrderEnable is the Huma-typed handler for POST /v0/order/{name}/enable.
func (s *Server) humaHandleOrderEnable(_ context.Context, input *OrderEnableInput) (*OKResponse, error) {
	return s.setOrderEnabledHuma(input.Name, true)
}

// humaHandleOrderDisable is the Huma-typed handler for POST /v0/order/{name}/disable.
func (s *Server) humaHandleOrderDisable(_ context.Context, input *OrderDisableInput) (*OKResponse, error) {
	return s.setOrderEnabledHuma(input.Name, false)
}

// ordersFeedBody is the response body for GET /v0/orders/feed.
type ordersFeedBody struct {
	Items         []monitorFeedItemResponse `json:"items"`
	Partial       bool                      `json:"partial"`
	PartialErrors []string                  `json:"partial_errors,omitempty"`
}

// humaHandleOrdersFeed is the Huma-typed handler for GET /v0/orders/feed.
func (s *Server) humaHandleOrdersFeed(_ context.Context, input *OrdersFeedInput) (*struct {
	Body ordersFeedBody
}, error,
) {
	scopeKind, scopeRef, scopeErr := parseWorkflowRequestScope(input.ScopeKind, input.ScopeRef)
	if scopeErr != "" {
		return nil, huma.Error400BadRequest(scopeErr)
	}

	limit := normalizeFeedLimit(input.Limit)
	index := s.latestIndex()

	cacheKey := "orders-feed?" + scopeKind + "|" + scopeRef + "|" + strconv.Itoa(input.Limit)
	if body, ok := cachedResponseAs[ordersFeedBody](s, cacheKey, index); ok {
		return &struct {
			Body ordersFeedBody
		}{Body: body}, nil
	}

	body, err := s.buildOrdersFeedBody(scopeKind, scopeRef, limit)
	if err != nil {
		return nil, err
	}

	s.storeResponse(cacheKey, index, body)

	return &struct {
		Body ordersFeedBody
	}{Body: body}, nil
}

func (s *Server) buildOrdersFeedBody(scopeKind, scopeRef string, limit int) (ordersFeedBody, error) {
	workflowRuns, err := buildWorkflowRunProjections(s.state, scopeKind, scopeRef, "")
	if err != nil {
		return ordersFeedBody{}, huma.Error500InternalServerError("workflow feed failed")
	}
	orderRuns, err := buildOrderRunFeedItems(s.state, scopeKind, scopeRef)
	if err != nil {
		return ordersFeedBody{}, huma.Error500InternalServerError("order feed failed")
	}

	items := make([]monitorFeedItemResponse, 0, len(workflowRuns.Items)+len(orderRuns.Items))
	for _, run := range workflowRuns.Items {
		items = append(items, workflowRunProjectionFeedItem(run))
	}
	items = append(items, orderRuns.Items...)
	sortOrderFeedItems(items)
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}

	body := ordersFeedBody{Items: items, Partial: workflowRuns.Partial || orderRuns.Partial}
	body.PartialErrors = appendUniqueStrings(body.PartialErrors, workflowRuns.PartialErrors...)
	body.PartialErrors = appendUniqueStrings(body.PartialErrors, orderRuns.PartialErrors...)
	return body, nil
}

func sortOrderFeedItems(items []monitorFeedItemResponse) {
	sort.SliceStable(items, func(i, j int) bool {
		iRank := monitorStatusRank(items[i].Status)
		jRank := monitorStatusRank(items[j].Status)
		if iRank != jRank {
			return iRank < jRank
		}
		iTypeRank := monitorItemRank(items[i])
		jTypeRank := monitorItemRank(items[j])
		if iTypeRank != jTypeRank {
			return iTypeRank < jTypeRank
		}
		iUpdated := parseMonitorTimestamp(items[i].UpdatedAt)
		jUpdated := parseMonitorTimestamp(items[j].UpdatedAt)
		if !iUpdated.Equal(jUpdated) {
			return iUpdated.After(jUpdated)
		}
		return items[i].Title < items[j].Title
	})
}

func appendUniqueStrings(dst []string, values ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, value := range dst {
		seen[value] = true
	}
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		dst = append(dst, value)
	}
	return dst
}

func (s *Server) setOrderEnabledHuma(name string, enabled bool) (*OKResponse, error) {
	sm, ok := s.state.(StateMutator)
	if !ok {
		return nil, errMutationsNotSupported
	}

	a, err := resolveOrder(s.state.Orders(), name)
	if err != nil {
		if errors.Is(err, errOrderAmbiguous) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error404NotFound(err.Error())
	}

	if enabled {
		err = sm.EnableOrder(a.Name, a.Rig)
	} else {
		err = sm.DisableOrder(a.Name, a.Rig)
	}
	if err != nil {
		return nil, mutationError(err)
	}

	resp := &OKResponse{}
	if enabled {
		resp.Body.Status = "enabled"
	} else {
		resp.Body.Status = "disabled"
	}
	return resp, nil
}
