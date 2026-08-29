package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/execenv"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/orders"
)

const labelOrderTracking = "order-tracking"

// orderDispatcher evaluates order trigger conditions and dispatches due
// orders as wisps or exec scripts. Follows the nil-guard tracker pattern:
// nil means no auto-dispatchable orders exist.
//
// dispatch is fire-and-forget: trigger evaluation is synchronous, but each due
// order's dispatch action runs in its own goroutine. The tracking bead
// is created before the goroutine launches to prevent re-fire on the next tick.
type orderDispatcher interface {
	dispatch(_ context.Context, _ string, _ time.Time)
}

var _ = (*memoryOrderDispatcher).dispatch

// ExecRunner runs a shell command with context, working directory, and
// environment variables. Returns combined stdout or an error.
type ExecRunner func(ctx context.Context, command, dir string, env []string) ([]byte, error)

// shellExecRunner is the production ExecRunner using os/exec.
func shellExecRunner(ctx context.Context, command, dir string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = mergeOrderExecEnv(cmd.Environ(), env)
	return cmd.CombinedOutput()
}

func mergeOrderExecEnv(environ, env []string) []string {
	out := mergeRuntimeEnv(environ, nil)
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			out = removeEnvKey(out, key)
		}
	}
	return append(out, env...)
}

func logDispatchError(stderr io.Writer, format string, args ...any) {
	msg := execenv.RedactText(fmt.Sprintf(format, args...), os.Environ())
	log.Print(msg)
	if stderr != nil {
		fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
	}
}

type orderStoreFunc func(execStoreTarget) (beads.Store, error)

// memoryOrderDispatcher is the production implementation.
type memoryOrderDispatcher struct {
	aa         []orders.Order
	storeFn    orderStoreFunc
	ep         events.Provider
	execRun    ExecRunner
	rec        events.Recorder
	stderr     io.Writer
	maxTimeout time.Duration
	cfg        *config.City
	cityName   string

	cacheMu      sync.Mutex
	lastRunCache map[string]time.Time
}

// buildOrderDispatcher scans formula layers for orders and returns a
// dispatcher. Returns nil if no auto-dispatchable orders are found.
// Scans both city-level and per-rig orders. Rig orders get their Rig
// field stamped so they use independent scoped labels.
func buildOrderDispatcher(cityPath string, cfg *config.City, rec events.Recorder, stderr io.Writer) orderDispatcher {
	allAA, err := scanAllOrders(cityPath, cfg, stderr, "gc start: order scan")
	if err != nil {
		logDispatchError(stderr, "gc start: order scan: %v", err)
		return nil
	}
	if len(cfg.Orders.Overrides) > 0 {
		if err := orders.ApplyOverrides(allAA, convertOverrides(cfg.Orders.Overrides)); err != nil {
			logDispatchError(stderr, "gc start: order overrides: %v", err)
		}
	}

	// Filter out manual-trigger orders — they are never auto-dispatched.
	var auto []orders.Order
	for _, a := range allAA {
		if a.Trigger != "manual" {
			auto = append(auto, a)
		}
	}
	if len(auto) == 0 {
		return nil
	}

	// Extract events.Provider from recorder if available.
	// FileRecorder implements Provider; Discard does not.
	var ep events.Provider
	if p, ok := rec.(events.Provider); ok {
		ep = p
	}

	return &memoryOrderDispatcher{
		aa: auto,
		storeFn: func(target execStoreTarget) (beads.Store, error) {
			return openStoreAtForCity(target.ScopeRoot, cityPath)
		},
		ep:         ep,
		execRun:    shellExecRunner,
		rec:        rec,
		stderr:     stderr,
		maxTimeout: cfg.Orders.MaxTimeoutDuration(),
		cfg:        cfg,
		cityName:   loadedCityName(cfg, cityPath),
	}
}

func (m *memoryOrderDispatcher) dispatch(ctx context.Context, cityPath string, now time.Time) {
	dispatchOrders(m, ctx, cityPath, now)
}

func dispatchOrders(m *memoryOrderDispatcher, ctx context.Context, cityPath string, now time.Time) {
	// Skip all order dispatch when the city is suspended.
	if m.cfg != nil && citySuspended(m.cfg) {
		return
	}
	state := orderDispatchState{
		m:        m,
		ctx:      ctx,
		cityPath: cityPath,
		now:      now,
		stores:   make(map[string]beads.Store),
	}
	for _, a := range m.aa {
		dispatchOrder(state, a)
	}
}

type orderDispatchState struct {
	m        *memoryOrderDispatcher
	ctx      context.Context
	cityPath string
	now      time.Time
	stores   map[string]beads.Store
}

type orderDispatchStores struct {
	target   execStoreTarget
	store    beads.Store
	gate     []beads.Store
	gateKeys []string
}

func dispatchOrder(state orderDispatchState, a orders.Order) {
	if orderRigSuspended(state.m, a) {
		return
	}
	stores, ok := prepareOrderDispatchStores(state, a)
	if !ok || !orderDispatchDue(state, a, stores) {
		return
	}
	scoped := a.ScopedName()
	hasOpenWork, err := hasOpenWorkInStoresStrict(stores.gate, scoped)
	if err != nil {
		logDispatchError(state.m.stderr, "gc: order dispatch: checking open work for %s: %v", scoped, err)
		return
	}
	if hasOpenWork {
		return
	}
	trackingBead, err := stores.store.Create(beads.Bead{
		Title:  "order:" + scoped,
		Labels: []string{"order-run:" + scoped, labelOrderTracking},
	})
	if err != nil {
		logDispatchError(state.m.stderr, "gc: order dispatch: creating tracking bead for %s: %v", scoped, err)
		return
	}
	rememberLastRun(state.m, scoped, stores.gateKeys, trackingBead.CreatedAt)
	go dispatchOne(state.m, state.ctx, stores.store, stores.target, a, state.cityPath, trackingBead.ID)
}

func prepareOrderDispatchStores(state orderDispatchState, a orders.Order) (orderDispatchStores, bool) {
	target, err := resolveOrderStoreTarget(state.cityPath, state.m.cfg, a)
	if err != nil {
		logDispatchError(state.m.stderr, "gc: order dispatch: resolving target for %s: %v", a.ScopedName(), err)
		return orderDispatchStores{}, false
	}
	storeKey := orderStoreTargetKey(target)
	store, ok := state.stores[storeKey]
	if !ok {
		store, err = state.m.storeFn(target)
		if err != nil {
			logDispatchError(state.m.stderr, "gc: order dispatch: opening %s store for %s: %v", target.ScopeKind, a.ScopedName(), err)
			return orderDispatchStores{}, false
		}
		state.stores[storeKey] = store
	}
	legacyStore, ok := legacyCityStoreForTarget(state.m, state.cityPath, target, state.stores)
	if !ok {
		return orderDispatchStores{}, false
	}
	gate := []beads.Store{store}
	gateKeys := []string{storeKey}
	if legacyStore != nil {
		gate = append(gate, legacyStore)
		gateKeys = append(gateKeys, orderStoreTargetKey(legacyOrderCityTarget(state.cityPath, state.m.cfg)))
	}
	return orderDispatchStores{
		target:   target,
		store:    store,
		gate:     gate,
		gateKeys: gateKeys,
	}, true
}

func orderDispatchDue(state orderDispatchState, a orders.Order, stores orderDispatchStores) bool {
	baseLastRunFn := orders.LastRunAcrossStores(stores.gate...)
	var lastRunErr error
	var lastRunFromCache bool
	lastRunFn := func(orderName string) (time.Time, error) {
		last, fromCache, err := cachedLastRun(state.m, orderName, stores.gateKeys, baseLastRunFn)
		if err != nil {
			lastRunErr = err
		}
		if fromCache {
			lastRunFromCache = true
		}
		return last, err
	}
	cursorFn, ok := orderDispatchCursor(state.m, a, stores.gate)
	if !ok {
		return false
	}
	triggerOpts := orderTriggerOptionsForTarget(state.cityPath, state.m.cfg, stores.target, a)
	result := orders.CheckTriggerWithOptions(a, state.now, lastRunFn, state.m.ep, cursorFn, triggerOpts)
	if lastRunErr != nil {
		logDispatchError(state.m.stderr, "gc: order dispatch: reading last run for %s: %v", a.ScopedName(), lastRunErr)
		return false
	}
	if !result.Due {
		return false
	}
	if !lastRunFromCache || !orderTriggerUsesLastRun(a) {
		return true
	}
	return refreshOrderDispatchDue(state, a, stores, baseLastRunFn, cursorFn, triggerOpts, result)
}

func refreshOrderDispatchDue(state orderDispatchState, a orders.Order, stores orderDispatchStores, baseLastRunFn orders.LastRunFunc, cursorFn orders.CursorFunc, triggerOpts orders.TriggerOptions, result orders.TriggerResult) bool {
	refreshedLastRun, err := baseLastRunFn(a.ScopedName())
	if err != nil {
		logDispatchError(state.m.stderr, "gc: order dispatch: refreshing last run for %s: %v", a.ScopedName(), err)
		return false
	}
	if !refreshedLastRun.After(result.LastRun) {
		return true
	}
	rememberLastRun(state.m, a.ScopedName(), stores.gateKeys, refreshedLastRun)
	refreshedLastRunFn := func(string) (time.Time, error) { return refreshedLastRun, nil }
	return orders.CheckTriggerWithOptions(a, state.now, refreshedLastRunFn, state.m.ep, cursorFn, triggerOpts).Due
}

func orderDispatchCursor(m *memoryOrderDispatcher, a orders.Order, stores []beads.Store) (orders.CursorFunc, bool) {
	cursorFn := orders.CursorAcrossStores(stores...)
	if a.Trigger != "event" {
		return cursorFn, true
	}
	cursor, err := bdCursorAcrossStores(a.ScopedName(), stores...)
	if err != nil {
		logDispatchError(m.stderr, "gc: order dispatch: reading event cursor for %s: %v", a.ScopedName(), err)
		return nil, false
	}
	return func(string) uint64 { return cursor }, true
}

func legacyCityStoreForTarget(m *memoryOrderDispatcher, cityPath string, target execStoreTarget, stores map[string]beads.Store) (beads.Store, bool) {
	if !legacyOrderCityFallbackNeeded(cityPath, target) {
		return nil, true
	}
	legacyTarget := legacyOrderCityTarget(cityPath, m.cfg)
	key := orderStoreTargetKey(legacyTarget)
	if store, ok := stores[key]; ok {
		return store, true
	}
	store, err := m.storeFn(legacyTarget)
	if err != nil {
		logDispatchError(m.stderr, "gc: order dispatch: opening legacy city store for rig order fallback: %v", err)
		return nil, false
	}
	stores[key] = store
	return store, true
}

func cachedLastRun(m *memoryOrderDispatcher, orderName string, storeKeys []string, read orders.LastRunFunc) (time.Time, bool, error) {
	key := orderHistoryCacheKey(orderName, storeKeys)
	m.cacheMu.Lock()
	if m.lastRunCache != nil {
		if last, ok := m.lastRunCache[key]; ok {
			m.cacheMu.Unlock()
			return last, true, nil
		}
	}
	m.cacheMu.Unlock()

	last, err := read(orderName)
	if err != nil {
		return time.Time{}, false, err
	}
	rememberLastRun(m, orderName, storeKeys, last)
	return last, false, nil
}

func rememberLastRun(m *memoryOrderDispatcher, orderName string, storeKeys []string, last time.Time) {
	key := orderHistoryCacheKey(orderName, storeKeys)
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.lastRunCache == nil {
		m.lastRunCache = make(map[string]time.Time)
	}
	if existing, ok := m.lastRunCache[key]; !ok || existing.IsZero() || last.After(existing) {
		m.lastRunCache[key] = last
	}
}

func orderHistoryCacheKey(orderName string, storeKeys []string) string {
	return orderName + "\x00" + strings.Join(storeKeys, "\x00")
}

func orderTriggerUsesLastRun(a orders.Order) bool {
	return a.Trigger == "cooldown" || a.Trigger == "cron"
}

// dispatchOne runs a single order dispatch in its own goroutine.
// For exec orders, runs the script directly. For formula orders,
// instantiates a wisp. Emits events and updates the tracking bead.
func dispatchOne(m *memoryOrderDispatcher, ctx context.Context, store beads.Store, target execStoreTarget, a orders.Order, cityPath, trackingID string) {
	defer store.Close(trackingID) //nolint:errcheck // best-effort close

	timeout := effectiveTimeout(a, m.maxTimeout)
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	scoped := a.ScopedName()
	m.rec.Record(events.Event{
		Type:    events.OrderFired,
		Actor:   "controller",
		Subject: scoped,
	})

	if a.IsExec() {
		dispatchExec(m, childCtx, store, target, a, cityPath, trackingID)
	} else {
		dispatchWisp(m, childCtx, store, a, cityPath, trackingID)
	}
}

// dispatchExec runs an exec order's shell command.
func dispatchExec(m *memoryOrderDispatcher, ctx context.Context, store beads.Store, target execStoreTarget, a orders.Order, cityPath, trackingID string) {
	scoped := a.ScopedName()
	labels := []string{"exec"}

	env := orderExecEnv(cityPath, m.cfg, target, a)
	output, err := m.execRun(ctx, a.Exec, target.ScopeRoot, env)
	if err != nil {
		redactionEnv := append(os.Environ(), env...)
		errMsg := execenv.RedactText(err.Error(), redactionEnv)
		labels = append(labels, "exec-failed")
		logDispatchError(m.stderr, "gc: order exec %s failed: %s", scoped, errMsg)
		if len(output) > 0 {
			logDispatchError(m.stderr, "gc: order exec %s output: %s", scoped, execenv.RedactText(string(output), redactionEnv))
		}
		m.rec.Record(events.Event{
			Type:    events.OrderFailed,
			Actor:   "controller",
			Subject: scoped,
			Message: errMsg,
		})
	} else {
		m.rec.Record(events.Event{
			Type:    events.OrderCompleted,
			Actor:   "controller",
			Subject: scoped,
		})
	}

	// Label tracking bead with outcome via store (not CLI).
	store.Update(trackingID, beads.UpdateOpts{Labels: labels}) //nolint:errcheck // best-effort
}

// dispatchWisp instantiates a wisp from the order's formula.
func dispatchWisp(m *memoryOrderDispatcher, ctx context.Context, store beads.Store, a orders.Order, cityPath, trackingID string) {
	scoped := a.ScopedName()
	if err := ctx.Err(); err != nil {
		recordOrderFailure(m, scoped, err)
		store.Update(trackingID, beads.UpdateOpts{Labels: []string{"wisp", "wisp-canceled"}}) //nolint:errcheck // best-effort
		return
	}

	headSeq := orderEventHead(m, a)
	recipe, err := compileOrderRecipe(ctx, a)
	if err != nil {
		failWispDispatch(m, store, trackingID, scoped, a, headSeq, err)
		return
	}
	if err := molecule.ValidateRecipeRuntimeVars(recipe, molecule.Options{}); err != nil {
		failWispDispatch(m, store, trackingID, scoped, a, headSeq, err)
		return
	}

	pool, err := orderDispatchPool(a, m.cfg)
	if err != nil {
		logDispatchError(m.stderr, "gc: order %s: %v", scoped, err)
		failWispDispatch(m, store, trackingID, scoped, a, headSeq, err)
		return
	}

	rootID, err := instantiateOrderWisp(ctx, store, recipe, m, a, pool, cityPath, scoped)
	if err != nil {
		failWispDispatch(m, store, trackingID, scoped, a, headSeq, err)
		return
	}
	if err := stampOrderWisp(store, rootID, a, scoped, headSeq, pool, m.ep); err != nil {
		// Label failure is critical for duplicate-dispatch prevention.
		// Log and emit an event so operators can investigate.
		logDispatchError(m.stderr, "gc: order %s: failed to label wisp %s: %v", scoped, rootID, err)
		m.rec.Record(events.Event{
			Type:    events.OrderFailed,
			Actor:   "controller",
			Subject: scoped,
			Message: fmt.Sprintf("wisp %s created but label failed: %v", rootID, err),
		})
		markTrackingFailure(m, store, trackingID, scoped, a, headSeq)
		return
	}

	m.rec.Record(events.Event{
		Type:    events.OrderCompleted,
		Actor:   "controller",
		Subject: scoped,
	})

	// Label tracking bead with outcome.
	store.Update(trackingID, beads.UpdateOpts{Labels: []string{"wisp"}}) //nolint:errcheck // best-effort
}

func recordOrderFailure(m *memoryOrderDispatcher, scoped string, err error) {
	m.rec.Record(events.Event{
		Type:    events.OrderFailed,
		Actor:   "controller",
		Subject: scoped,
		Message: err.Error(),
	})
}

func failWispDispatch(m *memoryOrderDispatcher, store beads.Store, trackingID, scoped string, a orders.Order, headSeq uint64, err error) {
	recordOrderFailure(m, scoped, err)
	markTrackingFailure(m, store, trackingID, scoped, a, headSeq)
}

func orderEventHead(m *memoryOrderDispatcher, a orders.Order) uint64 {
	if a.Trigger != "event" || m.ep == nil {
		return 0
	}
	headSeq, _ := m.ep.LatestSeq()
	return headSeq
}

func compileOrderRecipe(ctx context.Context, a orders.Order) (*formula.Recipe, error) {
	var searchPaths []string
	if a.FormulaLayer != "" {
		searchPaths = []string{a.FormulaLayer}
	}
	return formula.CompileWithoutRuntimeVarValidation(ctx, a.Formula, searchPaths, nil)
}

func orderDispatchPool(a orders.Order, cfg *config.City) (string, error) {
	if a.Pool == "" {
		return "", nil
	}
	return qualifyOrderPool(a, cfg)
}

func instantiateOrderWisp(ctx context.Context, store beads.Store, recipe *formula.Recipe, m *memoryOrderDispatcher, a orders.Order, pool, cityPath, scoped string) (string, error) {
	if a.Pool != "" {
		if err := applyGraphRouting(graphRoutingRequest{
			recipe:   recipe,
			routedTo: pool,
			store:    store,
			cityName: m.cityName,
			cityPath: cityPath,
			cfg:      m.cfg,
		}); err != nil {
			logDispatchError(m.stderr, "gc: order %s: routing decoration failed: %v", scoped, err)
		}
	}
	cookResult, err := molecule.Instantiate(ctx, store, recipe, molecule.Options{})
	if err != nil {
		return "", err
	}
	return cookResult.RootID, nil
}

func stampOrderWisp(store beads.Store, rootID string, a orders.Order, scoped string, headSeq uint64, pool string, ep events.Provider) error {
	update := beads.UpdateOpts{Labels: []string{"order-run:" + scoped}}
	if a.Trigger == "event" && ep != nil {
		update.Labels = append(update.Labels,
			fmt.Sprintf("order:%s", scoped),
			fmt.Sprintf("seq:%d", headSeq),
		)
	}
	if a.Pool != "" {
		update.Metadata = map[string]string{"gc.routed_to": pool}
	}
	return store.Update(rootID, update)
}

// orderRigSuspended reports whether the order targets a suspended rig.
// It derives the effective target rig from the qualified pool (after
// rig-prefix resolution) using the canonical ParseQualifiedName parser,
// then checks whether that rig is suspended.
func orderRigSuspended(m *memoryOrderDispatcher, a orders.Order) bool {
	if m.cfg == nil {
		return false
	}
	qualified, err := qualifyOrderPool(a, m.cfg)
	if err != nil {
		return rigSuspendedByName(m, a.Rig)
	}
	rigName, _ := config.ParseQualifiedName(qualified)
	if rigName == "" {
		rigName = a.Rig
	}
	return rigSuspendedByName(m, rigName)
}

func markTrackingFailure(m *memoryOrderDispatcher, store beads.Store, trackingID, scoped string, a orders.Order, headSeq uint64) {
	labels := []string{"wisp", "wisp-failed"}
	if a.Trigger == "event" && headSeq > 0 {
		labels = append(labels,
			fmt.Sprintf("order:%s", scoped),
			fmt.Sprintf("seq:%d", headSeq),
		)
	}
	if err := store.Update(trackingID, beads.UpdateOpts{Labels: labels}); err != nil {
		logDispatchError(m.stderr, "gc: order %s: failed to mark tracking bead %s as failed: %v", scoped, trackingID, err)
	}
}

func rigSuspendedByName(m *memoryOrderDispatcher, rigName string) bool {
	if rigName == "" {
		return false
	}
	for _, r := range m.cfg.Rigs {
		if r.Name == rigName {
			return r.Suspended
		}
	}
	return false
}

// hasOpenWorkStrict reports whether any non-closed work or tracking bead
// exists for this order. Open tracking beads represent in-flight dispatch and
// must block condition/event orders that do not consult LastRun.
func hasOpenWorkStrict(store beads.Store, scopedName string) (bool, error) {
	results, err := store.List(beads.ListQuery{
		Label: "order-run:" + scopedName,
		Sort:  beads.SortCreatedDesc,
	})
	if err != nil {
		return false, fmt.Errorf("listing order work beads: %w", err)
	}
	for _, b := range results {
		if b.Status != "closed" {
			return true, nil
		}
	}
	return false, nil
}

func hasOpenWorkInStoresStrict(stores []beads.Store, scopedName string) (bool, error) {
	for _, store := range stores {
		if store == nil {
			continue
		}
		hasOpen, err := hasOpenWorkStrict(store, scopedName)
		if err != nil {
			return false, err
		}
		if hasOpen {
			return true, nil
		}
	}
	return false, nil
}

// sweepOrphanedOrderTracking closes any open order-tracking beads left
// behind by a previous controller instance. Returns the count of beads
// closed. This is non-fatal: dispatch proceeds even if the sweep fails.
func sweepOrphanedOrderTracking(store beads.Store) (int, error) {
	// ListByLabel without IncludeClosed returns only open beads.
	all, err := store.ListByLabel(labelOrderTracking, 0)
	if err != nil {
		return 0, fmt.Errorf("listing order-tracking beads: %w", err)
	}
	if len(all) == 0 {
		return 0, nil
	}
	ids := make([]string, len(all))
	for i, b := range all {
		ids[i] = b.ID
	}
	n, err := store.CloseAll(ids, nil)
	if err != nil {
		return n, fmt.Errorf("closing orphaned order-tracking beads: %w", err)
	}
	return n, nil
}

// sweepOrphanedOrderTrackingRetry calls sweepOrphanedOrderTracking with
// bounded retries. On startup the bead store's backing server may not be
// query-ready yet (dolt cold-start race, #753). Errors are retried; the
// total count of beads closed across attempts is returned. Retrying on
// partial closes is safe because beads.Store.CloseAll skips already-closed
// beads (see internal/beads/beads.go). The wrapper sleeps for up to
// attempts*backoff in the worst case.
func sweepOrphanedOrderTrackingRetry(store beads.Store, attempts int, backoff time.Duration) (int, error) { //nolint:unparam // attempts is configurable for testability
	if attempts <= 0 {
		attempts = 1
	}
	total := 0
	var err error
	for i := range attempts {
		var n int
		n, err = sweepOrphanedOrderTracking(store)
		total += n
		if err == nil {
			return total, nil
		}
		if i == attempts-1 {
			return total, fmt.Errorf("sweep failed after %d attempts: %w", attempts, err)
		}
		time.Sleep(backoff)
	}
	return total, err
}

// effectiveTimeout returns the timeout to use for an order dispatch.
// Uses the order's configured timeout (or default), capped by maxTimeout.
func effectiveTimeout(a orders.Order, maxTimeout time.Duration) time.Duration {
	t := a.TimeoutOrDefault()
	if maxTimeout > 0 && t > maxTimeout {
		return maxTimeout
	}
	return t
}

// rigExclusiveLayers returns the suffix of rigLayers that is not in
// cityLayers. Since rig layers are built as [cityLayers..., rigTopoLayers...,
// rigLocalLayer], we strip the city prefix to avoid double-scanning city
// orders.
func rigExclusiveLayers(rigLayers, cityLayers []string) []string {
	if len(rigLayers) <= len(cityLayers) {
		return nil
	}
	return rigLayers[len(cityLayers):]
}

// qualifyPool resolves a raw pool name from an order TOML to the qualified
// form used by Agent.QualifiedName() — the same string the scaler queries
// via gc.routed_to. Three layers of qualification stack:
//
//  1. If pool already contains "/" it is rig-qualified — pass through.
//  2. If pool exactly matches a configured binding-qualified target
//     ("binding.name"), preserve that target and still stack the rig prefix
//     when present.
//  3. If the order came from an imported pack, prefer same-source agents when
//     resolving a bare pool name so pack-local orders stay pack-local even if
//     other scopes also export the same bare agent name.
//  4. Otherwise look up agents in cfg.Agents whose Dir matches rig
//     (city orders use rig=="") and Name matches pool. If exactly one target
//     resolves, swap pool for the binding-qualified form ("binding.name")
//     before any rig prefixing. This handles V2 pack imports where the
//     dispatched wisp must carry "binding.name" so the agent's default
//     scale_check matches its own qualified name.
//
// Ambiguity is a hard failure: silently stamping the bare pool string would
// recreate the exact route/scaler mismatch this helper exists to prevent.
// nil cfg preserves the rig-only behavior so call sites without a loaded
// city remain stable. Dotted values that do not match a configured bound
// target are preserved for backward compatibility.
func qualifyOrderPool(a orders.Order, cfg *config.City) (string, error) {
	return qualifyPool(a.Pool, a.Rig, cfg, orderPoolSourceDirHint(a))
}

func orderPoolSourceDirHint(a orders.Order) string {
	if a.FormulaLayer == "" {
		return ""
	}
	return filepath.Clean(filepath.Dir(a.FormulaLayer))
}

func qualifyPool(pool, rig string, cfg *config.City, sourceDirHint string) (string, error) {
	if strings.Contains(pool, "/") {
		return pool, nil
	}
	if cfg == nil {
		return qualifyUnconfiguredPool(pool, rig), nil
	}
	scope := "city order"
	if rig != "" {
		scope = fmt.Sprintf("rig %q", rig)
	}
	matches := collectPoolMatches(pool, rig, sourceDirHint, cfg.Agents)
	qualified, err := resolvePoolMatch(pool, scope, matches)
	if err != nil {
		return "", err
	}
	if rig == "" {
		return qualified, nil
	}
	return rig + "/" + qualified, nil
}

func qualifyUnconfiguredPool(pool, rig string) string {
	if rig == "" {
		return pool
	}
	return rig + "/" + pool
}

type poolMatches struct {
	exactQualified []string
	sourceScoped   []string
	localBare      []string
	bare           []string
}

func collectPoolMatches(pool, rig, sourceDirHint string, agents []config.Agent) poolMatches {
	cleanHint := ""
	if sourceDirHint != "" {
		cleanHint = filepath.Clean(sourceDirHint)
	}
	var matches poolMatches
	for i := range agents {
		a := &agents[i]
		if a.Dir != rig {
			continue
		}
		matches = appendPoolAgentMatch(matches, pool, cleanHint, a)
	}
	return matches
}

func appendPoolAgentMatch(matches poolMatches, pool, cleanHint string, a *config.Agent) poolMatches {
	switch {
	case strings.Contains(pool, ".") && a.BindingQualifiedName() == pool:
		matches.exactQualified = appendUniquePoolTarget(matches.exactQualified, a.BindingQualifiedName())
	case a.Name == pool:
		matches.bare = appendUniquePoolTarget(matches.bare, a.BindingQualifiedName())
		if a.BindingName == "" {
			matches.localBare = appendUniquePoolTarget(matches.localBare, a.BindingQualifiedName())
		}
		if cleanHint != "" && filepath.Clean(a.SourceDir) == cleanHint {
			matches.sourceScoped = appendUniquePoolTarget(matches.sourceScoped, a.BindingQualifiedName())
		}
	}
	return matches
}

func resolvePoolMatch(pool, scope string, matches poolMatches) (string, error) {
	switch {
	case len(matches.exactQualified) == 1:
		return matches.exactQualified[0], nil
	case len(matches.exactQualified) > 1:
		return "", ambiguousPoolError(pool, scope, matches.exactQualified)
	case len(matches.sourceScoped) == 1:
		return matches.sourceScoped[0], nil
	case len(matches.sourceScoped) > 1:
		return "", ambiguousPoolError(pool, scope, matches.sourceScoped)
	case len(matches.localBare) == 1:
		return matches.localBare[0], nil
	case len(matches.localBare) > 1:
		return "", ambiguousPoolError(pool, scope, matches.localBare)
	case len(matches.bare) == 1:
		return matches.bare[0], nil
	case len(matches.bare) > 1:
		return "", ambiguousPoolError(pool, scope, matches.bare)
	default:
		return pool, nil
	}
}

func ambiguousPoolError(pool, scope string, matches []string) error {
	return fmt.Errorf("ambiguous pool %q for %s: matches %s", pool, scope, strings.Join(matches, ", "))
}

func appendUniquePoolTarget(values []string, want string) []string {
	for _, value := range values {
		if value == want {
			return values
		}
	}
	return append(values, want)
}

// convertOverrides converts config.OrderOverride to orders.Override.
func convertOverrides(cfgOvs []config.OrderOverride) []orders.Override {
	out := make([]orders.Override, len(cfgOvs))
	for i, c := range cfgOvs {
		out[i] = orders.Override{
			Name:     c.Name,
			Rig:      c.Rig,
			Enabled:  c.Enabled,
			Trigger:  c.Trigger,
			Interval: c.Interval,
			Schedule: c.Schedule,
			Check:    c.Check,
			On:       c.On,
			Pool:     c.Pool,
			Timeout:  c.Timeout,
		}
	}
	return out
}
