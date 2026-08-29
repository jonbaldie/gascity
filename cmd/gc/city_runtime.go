package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionauto "github.com/gastownhall/gascity/internal/runtime/auto"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

const runtimeDemandSnapshotMaxAge = 30 * time.Second

type runtimeDemandSnapshot struct {
	createdAt          time.Time
	sessionFingerprint string
	result             DesiredStateResult
}

var (
	cityRuntimeStartBeadsLifecycle       = newHook(startBeadsLifecycle)
	cityRuntimeReloadLifecycleRetryDelay = newHook(time.Second)
)

const cityRuntimeReloadLifecycleRetryLimit = 2

// newCityRuntime creates a CityRuntime, building internal components
// (crash tracker, idle tracker, wisp GC, order dispatcher) from the
// provided parameters.
func newCityRuntime(p CityRuntimeParams) *CityRuntime {
	configName := lockedConfigName(p.Cfg, p.CityPath)
	applyRuntimeCityIdentity(p.Cfg, p.CityName)

	ct := cityRuntimeCrashTracker(p.Cfg)
	configDirty := cityRuntimeConfigDirty(p.ConfigDirty)
	it := buildIdleTracker(p.Cfg, p.CityName, p.CityPath, p.SP)
	wg := cityRuntimeWispGC(p.Cfg)
	sweepCityRuntimeOrderTracking(p.CityPath, p.Stderr)
	od := buildOrderDispatcher(p.CityPath, p.Cfg, p.Rec, p.Stderr)

	suspendedNames := computeSuspendedNames(p.Cfg, p.CityName, p.CityPath)

	logPrefix := p.LogPrefix
	if logPrefix == "" {
		logPrefix = "gc start"
	}

	cr := &CityRuntime{}
	cr.cityPath = p.CityPath
	cr.cityName = p.CityName
	cr.configName = configName
	cr.tomlPath = p.TomlPath
	cr.watchTargets = p.WatchTargets
	cr.configRev = p.ConfigRev
	cr.configDirty = configDirty
	cr.cfg = p.Cfg
	cr.sp = p.SP
	cr.publication = p.Publication
	cr.buildFn = p.BuildFn
	cr.buildFnWithSessionBeads = p.BuildFnWithSessionBeads
	cr.dops = p.Dops
	cr.ct = ct
	cr.it = it
	cr.wg = wg
	cr.od = od
	cr.trace = newSessionReconcilerTraceManager(p.CityPath, p.CityName, p.Stderr)
	cr.rec = p.Rec
	cr.poolSessions = p.PoolSessions
	cr.poolDeathHandlers = p.PoolDeathHandlers
	cr.suspendedNames = suspendedNames
	cr.asyncStartLimiter = make(chan struct{}, defaultMaxParallelStartsPerWave)
	cr.convergenceReqCh = p.ConvergenceReqCh
	cr.reloadReqCh = cityRuntimeReloadChannel(p.ReloadReqCh)
	cr.pokeCh = cityRuntimePokeChannel(p.PokeCh)
	cr.controlDispatcherCh = cityRuntimeControlChannel(p.ControlDispatcherCh)
	cr.onStarted = p.OnStarted
	cr.onStatus = p.OnStatus
	cr.logPrefix = logPrefix
	cr.stdout = p.Stdout
	cr.stderr = p.Stderr
	cr.svc = workspacesvc.NewManager(&serviceRuntime{cr: cr})
	if err := cr.svc.Reload(); err != nil {
		fmt.Fprintf(cr.stderr, "%s: service init: %v\n", cr.logPrefix, err) //nolint:errcheck // best-effort stderr
	}
	return cr
}

func cityRuntimeCrashTracker(cfg *config.City) crashTracker {
	maxRestarts := cfg.Daemon.MaxRestartsOrDefault()
	if maxRestarts <= 0 {
		return nil
	}
	return newCrashTracker(maxRestarts, cfg.Daemon.RestartWindowDuration())
}

func cityRuntimeConfigDirty(dirty *atomic.Bool) *atomic.Bool {
	if dirty != nil {
		return dirty
	}
	return &atomic.Bool{}
}

func cityRuntimeWispGC(cfg *config.City) wispGC {
	if !cfg.Daemon.WispGCEnabled() {
		return nil
	}
	return newWispGC(cfg.Daemon.WispGCIntervalDuration(), cfg.Daemon.WispTTLDuration())
}

func sweepCityRuntimeOrderTracking(cityPath string, stderr io.Writer) {
	sweepStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: order tracking sweep: %v\n", err) //nolint:errcheck // best-effort stderr
		return
	}
	closed, err := sweepOrphanedOrderTrackingRetry(sweepStore, 3, time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: order tracking sweep (closed %d): %v\n", closed, err) //nolint:errcheck // best-effort stderr
		return
	}
	if closed > 0 {
		fmt.Fprintf(stderr, "gc start: closed %d orphaned order-tracking beads\n", closed) //nolint:errcheck // best-effort stderr
	}
}

func cityRuntimeReloadChannel(ch chan reloadRequest) chan reloadRequest {
	if ch != nil {
		return ch
	}
	return make(chan reloadRequest)
}

func cityRuntimePokeChannel(ch chan struct{}) chan struct{} {
	if ch != nil {
		return ch
	}
	return make(chan struct{}, 1)
}

func cityRuntimeControlChannel(ch chan struct{}) chan struct{} {
	if ch != nil {
		return ch
	}
	return make(chan struct{}, 1)
}

// setControllerState sets the API state for this city. The controller
// state is managed by the caller (who also owns the API server), installed
// before run starts, and never replaced afterward.
func (cr *CityRuntime) setControllerState(cs *controllerState) {
	cr.cs = cs
}

// crashTracker returns the crash tracker for API server wiring.
func (cr *CityRuntime) crashTrack() crashTracker {
	return cr.ct
}

// run executes the reconciliation loop until ctx is canceled. This is
// the per-city main loop — it watches config, reconciles agents, runs
// wisp GC, and dispatches orders.
func (cr *CityRuntime) run(ctx context.Context) {
	defer cr.shutdown()

	state := cr.prepareRunState()
	if state.stopWatcher != nil {
		defer state.stopWatcher()
	}
	if ctx.Err() != nil {
		return
	}
	if !cr.runStartup(ctx, state) {
		return
	}
	cr.runRuntimeLoop(ctx, state)
}

type runtimeRunState struct {
	dirty            *atomic.Bool
	lastProviderName string
	cityRoot         string
	stopWatcher      func()
}

func (cr *CityRuntime) prepareRunState() *runtimeRunState {
	dirty := cityRuntimeConfigDirty(cr.configDirty)
	cr.configDirty = dirty
	state := &runtimeRunState{
		dirty:            dirty,
		lastProviderName: cr.cfg.Session.Provider,
		cityRoot:         cr.cityPath,
	}
	if provider := os.Getenv("GC_SESSION"); provider != "" {
		state.lastProviderName = provider
	}
	if state.cityRoot == "" && cr.tomlPath != "" {
		state.cityRoot = filepath.Dir(cr.tomlPath)
	}
	if cr.tomlPath != "" {
		cr.restartConfigWatcher()
		state.stopWatcher = cr.stopConfigWatcher
	}
	enforceGCPermissions(cr.cityPath, cr.stderr)
	cr.openStandaloneRunStores(state.cityRoot)
	telemetry.RecordBeadStoreHealth(context.Background(), cr.cityName, cr.cityBeadStore() != nil)
	if cr.cityBeadStore() != nil && cr.tomlPath != "" {
		cr.sessionDrains = newDrainTracker()
	}
	return state
}

func (cr *CityRuntime) openStandaloneRunStores(cityRoot string) {
	if cr.cs != nil || cityRoot == "" {
		return
	}
	store, err := openCityStoreAt(cityRoot)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: city bead store: %v (auto-suspend disabled)\n", cr.logPrefix, err) //nolint:errcheck // best-effort stderr
	} else {
		cr.standaloneCityStore = store
	}
	cr.standaloneRigStores = buildStandaloneRigStores(cr.cfg, cr.cityPath, cr.stderr)
}

type startupRetryConfig struct {
	delay time.Duration
	limit int
}

type startupStep struct {
	trigger  string
	complete func() bool
	run      func()
}

func (cr *CityRuntime) retryStartupStep(ctx context.Context, cfg startupRetryConfig, step startupStep) bool {
	for attempt := 1; !step.complete(); attempt++ {
		panicked := cr.safeTick(step.run, step.trigger)
		if ctx.Err() != nil {
			return false
		}
		if step.complete() {
			return true
		}
		if !panicked {
			fmt.Fprintf(cr.stderr, "%s: %s did not complete without panic; stopping city runtime\n", //nolint:errcheck
				cr.logPrefix, step.trigger)
			return false
		}
		if cfg.limit > 0 && attempt >= cfg.limit {
			fmt.Fprintf(cr.stderr, "%s: %s did not complete after %d attempt(s); stopping city runtime\n", //nolint:errcheck
				cr.logPrefix, step.trigger, attempt)
			return false
		}
		if !waitForStartupRetry(ctx, cfg.delay) {
			return false
		}
	}
	return true
}

func waitForStartupRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (cr *CityRuntime) runStartup(ctx context.Context, state *runtimeRunState) bool {
	retry := startupRetryConfig{
		delay: cr.cfg.Daemon.PatrolIntervalDuration(),
		limit: cr.cfg.Daemon.MaxRestartsOrDefault(),
	}
	if !startupContinue(ctx, cr.runAdoptionStartup(ctx, retry)) {
		return false
	}
	cr.initConvergenceHandler()
	if !startupContextOK(ctx) {
		return false
	}
	cr.applyStartupConfigReload(ctx, state.dirty, &state.lastProviderName, state.cityRoot)
	if !startupContextOK(ctx) {
		return false
	}
	if !startupContinue(ctx, cr.runInitialStartup(ctx, retry)) {
		return false
	}
	if !startupContinue(ctx, cr.runConvergenceStartup(ctx, retry)) {
		return false
	}
	return cr.markRuntimeStarted(ctx)
}

func startupContinue(ctx context.Context, completed bool) bool {
	return completed && startupContextOK(ctx)
}

func startupContextOK(ctx context.Context) bool {
	return ctx.Err() == nil
}

func (cr *CityRuntime) markRuntimeStarted(ctx context.Context) bool {
	if cr.onStatus != nil {
		cr.onStatus("starting_agents")
	}
	if cr.onStarted != nil {
		cr.onStarted()
	}
	fmt.Fprintln(cr.stdout, "City started.") //nolint:errcheck // best-effort stdout
	return ctx.Err() == nil
}

func (cr *CityRuntime) runAdoptionStartup(ctx context.Context, retry startupRetryConfig) bool {
	complete := false
	return cr.retryStartupStep(ctx, retry, startupStep{
		trigger:  "adoption-barrier",
		complete: func() bool { return complete },
		run: func() {
			if cr.onStatus != nil {
				cr.onStatus("adopting_sessions")
			}
			if cr.cityBeadStore() != nil {
				result, passed := runAdoptionBarrier(cr.cityBeadStore(), cr.sp, cr.cfg, cr.cityName, clock.Real{}, cr.stderr, false)
				if result.Adopted > 0 {
					fmt.Fprintf(cr.stdout, "Adopted %d running session(s) into bead store.\n", result.Adopted) //nolint:errcheck
				}
				if !passed {
					fmt.Fprintf(cr.stderr, "%s: adoption barrier: %d session(s) failed bead creation\n", cr.logPrefix, result.Skipped) //nolint:errcheck
				}
			}
			complete = true
		},
	})
}

func (cr *CityRuntime) runInitialStartup(ctx context.Context, retry startupRetryConfig) bool {
	complete := false
	return cr.retryStartupStep(ctx, retry, startupStep{
		trigger:  "startup",
		complete: func() bool { return complete },
		run: func() {
			sessionBeads := cr.loadSessionBeadSnapshot()
			startupTrace := cr.beginTraceCycle("startup", "initial_reconcile", sessionBeads)
			completion := TraceCompletionAborted
			defer func() {
				if startupTrace != nil {
					startupTrace.end(completion, traceRecordPayload{"phase": "startup"})
				}
			}()
			if reapStaleSessionBeads(cr.cityBeadStore(), cr.sp, cr.sessionDrains, clock.Real{}, cr.stderr) > 0 {
				sessionBeads = cr.loadSessionBeadSnapshot()
			}
			result := cr.buildDesiredState(sessionBeads, startupTrace)
			sessionBeads = cr.loadSessionBeadSnapshot()
			result = cr.refreshStartupDesiredState(result, sessionBeads)
			sessionBeads = cr.syncBeadsAndUpdateIndex(result.State, sessionBeads)
			result = cr.refreshStartupDesiredState(result, sessionBeads)
			if ctx.Err() != nil {
				return
			}
			if cr.sessionDrains != nil {
				cr.beadReconcileTick(ctx, result, sessionBeads, startupTrace)
			}
			completion = TraceCompletionCompleted
			complete = true
		},
	})
}

func (cr *CityRuntime) refreshStartupDesiredState(result DesiredStateResult, sessionBeads *sessionBeadSnapshot) DesiredStateResult {
	return refreshDesiredStateWithSessionBeads(
		result,
		cr.cityName,
		cr.cityPath,
		cr.cfg,
		cr.sp,
		cr.cityBeadStore(),
		sessionBeads,
		cr.stderr,
	)
}

func (cr *CityRuntime) runConvergenceStartup(ctx context.Context, retry startupRetryConfig) bool {
	complete := convergenceStartupComplete(cr)
	return cr.retryStartupStep(ctx, retry, startupStep{
		trigger:  "convergence-startup",
		complete: func() bool { return complete },
		run: func() {
			cr.convergenceStartupReconcile(ctx)
			complete = true
		},
	})
}

func (cr *CityRuntime) runRuntimeLoop(ctx context.Context, state *runtimeRunState) {
	var prevPoolRunning map[string]bool
	runTick := func(trigger string) {
		cr.safeTick(func() {
			cr.tick(ctx, state.dirty, &state.lastProviderName, state.cityRoot, &prevPoolRunning, trigger)
		}, trigger)
	}
	if state.dirty.Load() {
		runTick("startup-poke")
		if ctx.Err() != nil {
			return
		}
	}

	ticker := time.NewTicker(cr.cfg.Daemon.PatrolIntervalDuration())
	defer ticker.Stop()
	for {
		if !cr.waitRuntimeEvent(ctx, ticker, runTick) {
			return
		}
	}
}

func (cr *CityRuntime) waitRuntimeEvent(ctx context.Context, ticker *time.Ticker, runTick func(string)) bool {
	select {
	case <-ticker.C:
		runTick("patrol")
	case <-cr.pokeCh:
		runTick("poke")
	case <-cr.controlDispatcherCh:
		cr.runControlDispatcherTick(ctx)
	case req := <-cr.reloadReqCh:
		cr.runReloadRequestTick(&req)
	case req := <-cr.convergenceReqCh:
		cr.runConvergenceRequestTick(ctx, req)
	case <-ctx.Done():
		cr.failActiveReload("Reload canceled because the controller is shutting down.")
		return false
	}
	return true
}

func (cr *CityRuntime) runControlDispatcherTick(ctx context.Context) {
	cr.safeTick(func() {
		cr.controlDispatcherTick(ctx)
	}, "control-dispatcher")
}

func (cr *CityRuntime) runReloadRequestTick(req *reloadRequest) {
	cr.safeTick(func() {
		cr.handleReloadRequest(req)
	}, "reload-request")
}

func (cr *CityRuntime) runConvergenceRequestTick(ctx context.Context, req convergenceRequest) {
	cr.safeTick(func() {
		reply := cr.safeHandleConvergenceRequest(ctx, req)
		req.replyCh <- reply
	}, "convergence-request")
}

// safeTick runs fn with panic recovery. A panic inside fn is logged to
// stderr and swallowed so the reconciler loop can continue to the next
// tick. Without this wrapper, a panic in the reconciliation body
// propagates to cmd_supervisor.go's per-city goroutine recovery, which
// escalates to cityRuntime.shutdown() -> gracefulStopAll for every
// session in the city. Transient bead-store failures (e.g. Dolt EOF on
// a single metadata write) must not cascade into a full-city restart:
// the next tick is idempotent and will retry the failed work.
//
// This intentionally swallows ALL panics, including non-transient bugs
// (e.g. nil derefs from broken invariants). That tradeoff is explicit:
// a latent invariant bug that panics every tick will log visibly on
// each patrol interval, surfacing the bug via repetition, which is
// strictly better than the prior behavior of one panic killing every
// session in the city with no log of what triggered it. Operators
// should treat repeated "reconciler tick panicked" lines as a bug
// report, not a steady-state condition. The panic signal is intentionally
// stderr-only because recovery must not depend on event-bus availability
// during store or controller failures.
//
// Trigger identifies which tick site fired so operators can correlate
// the log with the cause.
func (cr *CityRuntime) safeTick(fn func(), trigger string) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			// Include the recovered type and a stack trace so a latent
			// invariant bug (e.g. nil deref) is diagnosable from the log
			// alone — crucial because safeTick intentionally swallows
			// the panic and the bug may only surface via repetition.
			fmt.Fprintf(cr.stderr, "%s: reconciler tick panicked (trigger=%s): %v (type=%T)\n%s\n", //nolint:errcheck // best-effort stderr
				cr.logPrefix, trigger, r, r, debug.Stack())
		}
	}()
	fn()
	return false
}

func convergenceStartupComplete(cr *CityRuntime) bool {
	return cr.convHandler == nil ||
		cr.convergenceReqCh == nil ||
		cr.convStoreAdapter == nil ||
		cr.convStoreAdapter.activeIndex != nil
}

// tick performs one reconciliation tick: pool death detection, config
// reload (if dirty), agent reconciliation, wisp GC, and order
// dispatch.
func (cr *CityRuntime) tick(
	ctx context.Context,
	dirty *atomic.Bool,
	lastProviderName *string,
	cityRoot string,
	prevPoolRunning *map[string]bool,
	trigger string,
) {
	sessionBeads := cr.loadSessionBeadSnapshot()
	trace := cr.beginTraceCycle(trigger, tickTraceDetail(cr.activeReload), sessionBeads)
	// End the trace via defer so a panic recovered by safeTick still
	// closes the cycle (aborted). completion flips to Completed at the
	// normal end of the tick body below.
	completion := TraceCompletionAborted
	defer func() {
		if trace != nil {
			trace.end(completion, traceRecordPayload{"phase": "tick", "trigger": trigger})
		}
	}()
	cr.detectPoolDeaths(prevPoolRunning)

	configChanged, reloadState := cr.beginTickReload(dirty, ctx, lastProviderName, cityRoot, trace)
	defer cr.finishTickReload(reloadState, dirty, trigger)

	// Order dispatch is intentionally before the expensive session reconcile
	// phases so due formulas are not starved by slow startup/config drift work.
	cr.dispatchOrders(ctx, cityRoot)

	cr.reconcileTickSessions(ctx, sessionBeads, trace, trigger, configChanged)

	cr.runTickMaintenance(ctx)
	cr.completeTickReload(reloadState)
	completion = TraceCompletionCompleted
	reloadState.tickCompleted = true
}

func tickTraceDetail(req *reloadRequest) string {
	if req != nil {
		return "manual_reload"
	}
	return "controller_tick"
}

func (cr *CityRuntime) detectPoolDeaths(prevPoolRunning *map[string]bool) {
	if len(cr.poolDeathHandlers) == 0 {
		return
	}
	currentRunning, listErr := cr.sp.ListRunning("")
	if listErr != nil {
		cr.logPoolDeathListError(listErr)
		return
	}
	currentSet := make(map[string]bool, len(currentRunning))
	for _, name := range currentRunning {
		currentSet[name] = true
	}
	cr.runPoolDeathHooks(prevPoolRunning, currentSet)
	*prevPoolRunning = poolRunningSet(cr.poolDeathHandlers, currentSet)
}

func (cr *CityRuntime) logPoolDeathListError(err error) {
	message := "pool death check skipped while listing sessions"
	if runtime.IsPartialListError(err) {
		message = "pool death check skipped due to partial session listing"
	}
	fmt.Fprintf(cr.stderr, "%s: %s: %v\n", cr.logPrefix, message, err) //nolint:errcheck
}

func (cr *CityRuntime) runPoolDeathHooks(previous *map[string]bool, current map[string]bool) {
	if *previous == nil {
		return
	}
	for sessionName, info := range cr.poolDeathHandlers {
		if !(*previous)[sessionName] || current[sessionName] {
			continue
		}
		if _, err := shellRunHook(info.Command, info.Dir, info.Env); err != nil {
			fmt.Fprintf(cr.stderr, "on_death %s: %v\n", sessionName, err) //nolint:errcheck
		}
	}
}

func poolRunningSet(handlers map[string]poolDeathInfo, current map[string]bool) map[string]bool {
	running := make(map[string]bool)
	for sessionName := range handlers {
		if current[sessionName] {
			running[sessionName] = true
		}
	}
	return running
}

type tickReloadState struct {
	manualReload          *reloadRequest
	manualReply           reloadControlReply
	manualReloadCompleted bool
	manualReloadReplied   bool
	dirtyCleared          bool
	tickCompleted         bool
}

func (cr *CityRuntime) beginTickReload(dirty *atomic.Bool, ctx context.Context, lastProviderName *string, cityRoot string, trace *sessionReconcilerTraceCycle) (bool, *tickReloadState) {
	state := &tickReloadState{}
	configChanged := dirty.Swap(false)
	if !configChanged {
		return false, state
	}
	state.dirtyCleared = true
	source := reloadSourceWatch
	if cr.activeReload != nil {
		source = reloadSourceManual
		state.manualReload = cr.activeReload
	}
	state.manualReply = cr.reloadConfigTraced(ctx, lastProviderName, cityRoot, trace, source)
	state.manualReloadCompleted = state.manualReload != nil
	return true, state
}

func (cr *CityRuntime) finishTickReload(state *tickReloadState, dirty *atomic.Bool, trigger string) {
	if state == nil {
		return
	}
	if state.dirtyCleared && !state.tickCompleted && state.manualReload == nil {
		dirty.Store(true)
	}
	if state.manualReload == nil || state.manualReloadReplied {
		return
	}
	reply := reloadControlReply{
		Outcome: reloadOutcomeFailed,
		Error:   fmt.Sprintf("Reload failed because reconciliation tick %q panicked before completion.", trigger),
	}
	if state.manualReloadCompleted {
		reply = state.manualReply
	}
	cr.sendReloadReply(state.manualReload.doneCh, reply)
	cr.activeReload = nil
}

func (cr *CityRuntime) completeTickReload(state *tickReloadState) {
	if state == nil || state.manualReload == nil {
		return
	}
	cr.sendReloadReply(state.manualReload.doneCh, state.manualReply)
	state.manualReloadReplied = true
	cr.activeReload = nil
}

func (cr *CityRuntime) reconcileTickSessions(ctx context.Context, sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle, trigger string, configChanged bool) {
	if reapStaleSessionBeads(cr.cityBeadStore(), cr.sp, cr.sessionDrains, clock.Real{}, cr.stderr) > 0 {
		sessionBeads = cr.loadSessionBeadSnapshot()
	}
	demand := cr.loadDemandSnapshot(sessionBeads, trace, trigger, configChanged)
	result := demand.result
	sessionBeads = cr.loadSessionBeadSnapshot()
	result = cr.refreshTickDesiredState(result, sessionBeads)
	_ = cr.syncBeadsAndUpdateIndex(result.State, sessionBeads)
	// Reload after sync so the reconciler sees metadata written by the index
	// update, including configured named-session fields on adopted beads.
	sessionBeads = cr.loadSessionBeadSnapshot()
	result = cr.refreshTickDesiredState(result, sessionBeads)
	if cr.sessionDrains != nil {
		cr.beadReconcileTick(ctx, result, sessionBeads, trace)
	}
}

func (cr *CityRuntime) refreshTickDesiredState(result DesiredStateResult, sessionBeads *sessionBeadSnapshot) DesiredStateResult {
	return refreshDesiredStateWithSessionBeads(
		result,
		cr.cityName,
		cr.cityPath,
		cr.cfg,
		cr.sp,
		cr.cityBeadStore(),
		sessionBeads,
		cr.stderr,
	)
}

func (cr *CityRuntime) runTickMaintenance(ctx context.Context) {
	cr.runWispGC()
	if cr.svc != nil {
		cr.svc.Tick(ctx, time.Now())
	}
	if idleTimeout := cr.cfg.ChatSessions.IdleTimeoutDuration(); idleTimeout > 0 {
		autoSuspendChatSessions(cr.cityBeadStore(), cr.sp, idleTimeout, clock.Real{}, cr.stdout, cr.stderr)
	}
	// Drain queued convergence requests before automated progression so user
	// commands such as stop take precedence.
	cr.processConvergenceRequests(ctx)
	cr.convergenceTick(ctx)
}

func (cr *CityRuntime) runWispGC() {
	store := cr.cityBeadStore()
	if cr.wg == nil || store == nil || !cr.wg.shouldRun(time.Now()) {
		return
	}
	purged, gcErr := cr.wg.runGC(store, time.Now())
	if gcErr != nil {
		for _, line := range strings.Split(gcErr.Error(), "\n") {
			if line != "" {
				fmt.Fprintf(cr.stderr, "%s: wisp gc: %s\n", cr.logPrefix, line) //nolint:errcheck
			}
		}
	}
	if purged > 0 {
		fmt.Fprintf(cr.stdout, "Bead GC: purged %d expired bead(s)\n", purged) //nolint:errcheck
	}
}

func (cr *CityRuntime) dispatchOrders(ctx context.Context, cityRoot string) {
	if cr.od != nil {
		cr.od.dispatch(ctx, cityRoot, time.Now())
	}
}

func (cr *CityRuntime) handleReloadRequest(req *reloadRequest) {
	if req == nil {
		return
	}
	if cr.activeReload != nil {
		req.acceptedCh <- reloadControlReply{
			Outcome: reloadOutcomeBusy,
			Message: "Reload request could not be accepted because another reload is already in progress.",
		}
		return
	}
	cr.activeReload = req
	if cr.configDirty == nil {
		cr.configDirty = &atomic.Bool{}
	}
	cr.configDirty.Store(true)
	select {
	case cr.pokeCh <- struct{}{}:
	default:
	}
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}
}

func (cr *CityRuntime) failActiveReload(message string) {
	if cr.activeReload == nil {
		return
	}
	cr.sendReloadReply(cr.activeReload.doneCh, reloadControlReply{
		Outcome: reloadOutcomeFailed,
		Error:   message,
	})
	cr.activeReload = nil
}

func (cr *CityRuntime) sendReloadReply(ch chan<- reloadControlReply, reply reloadControlReply) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(cr.stderr, "%s: reload reply panicked: %v (type=%T)\n%s\n", //nolint:errcheck // best-effort stderr
				cr.logPrefix, r, r, debug.Stack())
		}
	}()
	select {
	case ch <- reply:
	default:
	}
}

// reloadConfig attempts to reload city.toml and update all internal
// components. On error, the old config is kept.
func (cr *CityRuntime) reloadConfig(
	ctx context.Context,
	lastProviderName *string,
	cityRoot string,
) {
	cr.reloadConfigTraced(ctx, lastProviderName, cityRoot, nil, reloadSourceWatch)
}

func (cr *CityRuntime) applyStartupConfigReload(
	ctx context.Context,
	dirty *atomic.Bool,
	lastProviderName *string,
	cityRoot string,
) {
	if cr.tomlPath == "" || cityRoot == "" || cr.configRev == "" || lastProviderName == nil || ctx.Err() != nil {
		return
	}
	if dirty != nil {
		dirty.Swap(false)
	}
	reply := cr.reloadConfigTraced(ctx, lastProviderName, cityRoot, nil, reloadSourceWatch)
	if reply.Outcome == reloadOutcomeFailed && dirty != nil {
		dirty.Store(true)
	}
}

func (cr *CityRuntime) reloadConfigTraced(
	ctx context.Context,
	lastProviderName *string,
	cityRoot string,
	trace *sessionReconcilerTraceCycle,
	source reloadSource,
) reloadControlReply {
	result, warnings, err := cr.loadReloadResult(cityRoot)
	if err != nil {
		return cr.reloadFailure(ctx, source, trace, "", "", warnings, fmt.Errorf("config reload: %w", err))
	}
	if cr.configRev != "" && result.Revision == cr.configRev {
		return cr.reloadNoChange(ctx, source, trace, result.Revision, warnings)
	}

	oldAgentCount := len(cr.cfg.Agents)
	oldRigCount := len(cr.cfg.Rigs)
	oldRevision := cr.configRev
	nextCfg := result.Cfg
	applyRuntimeCityIdentity(nextCfg, cr.cityName)
	nextSp, nextDops, providerChanged, pendingProviderName := cr.prepareReloadProvider(nextCfg, lastProviderName, &warnings)

	if err := cr.prepareReloadConfig(cityRoot, nextCfg, &warnings); err != nil {
		return cr.reloadFailure(ctx, source, trace, oldRevision, result.Revision, warnings, err)
	}
	if err := cr.swapReloadProviderIfChanged(providerChanged, nextCfg, lastProviderName, pendingProviderName); err != nil {
		return cr.reloadFailure(ctx, source, trace, oldRevision, result.Revision, warnings, err)
	}

	cr.applyReloadRuntime(nextCfg, nextSp, nextDops, cityRoot, &warnings)
	return cr.finishReloadApplied(ctx, source, trace, reloadAppliedState{
		result:          result,
		cityRoot:        cityRoot,
		oldRevision:     oldRevision,
		oldAgentCount:   oldAgentCount,
		oldRigCount:     oldRigCount,
		providerChanged: providerChanged,
		warnings:        warnings,
		nextCfg:         nextCfg,
	})
}

func (cr *CityRuntime) loadReloadResult(cityRoot string) (*reloadResult, []string, error) {
	configName := cr.configName
	if configName == "" {
		configName = cr.cityName
	}
	result, err := tryReloadConfig(cr.tomlPath, configName, cityRoot)
	var warnings []string
	if err != nil {
		cr.collectReloadWarnings(result, err, &warnings)
		return result, warnings, err
	}
	for _, warning := range result.Warnings {
		cr.appendReloadWarning(&warnings, warning)
	}
	return result, warnings, nil
}

func (cr *CityRuntime) swapReloadProviderIfChanged(changed bool, nextCfg *config.City, lastProviderName *string, pendingProviderName string) error {
	if !changed {
		return nil
	}
	return cr.swapReloadProvider(nextCfg, lastProviderName, pendingProviderName)
}

type reloadAppliedState struct {
	result          *reloadResult
	cityRoot        string
	oldRevision     string
	oldAgentCount   int
	oldRigCount     int
	providerChanged bool
	warnings        []string
	nextCfg         *config.City
}

func (cr *CityRuntime) finishReloadApplied(ctx context.Context, source reloadSource, trace *sessionReconcilerTraceCycle, state reloadAppliedState) reloadControlReply {
	cr.configRev = state.result.Revision
	cr.watchTargets = config.WatchTargets(state.result.Prov, state.nextCfg, state.cityRoot)
	cr.restartConfigWatcher()
	if trace != nil {
		trace.configRevision = state.result.Revision
		trace.syncArms(time.Now().UTC(), state.nextCfg)
	}
	message := fmt.Sprintf("Config reloaded: %s (rev %s)",
		configReloadSummary(state.oldAgentCount, state.oldRigCount, len(state.nextCfg.Agents), len(state.nextCfg.Rigs)),
		shortRev(state.result.Revision))
	fmt.Fprintln(cr.stdout, message) //nolint:errcheck // best-effort stdout
	telemetry.RecordConfigReload(ctx, state.result.Revision, string(source), string(reloadOutcomeApplied), len(state.warnings), nil)
	if trace != nil {
		trace.RecordConfigReload(state.oldRevision, state.result.Revision, TraceOutcomeApplied, source, nil, nil, state.providerChanged, state.warnings, nil)
	}
	return reloadControlReply{Outcome: reloadOutcomeApplied, Message: message, Revision: state.result.Revision, Warnings: state.warnings}
}

func (cr *CityRuntime) appendReloadWarning(warnings *[]string, message string) {
	*warnings = append(*warnings, message)
	fmt.Fprintf(cr.stderr, "%s: warning: %s\n", cr.logPrefix, message) //nolint:errcheck
}

func (cr *CityRuntime) collectReloadWarnings(result *reloadResult, err error, warnings *[]string) {
	if result != nil {
		for _, warning := range result.Warnings {
			cr.appendReloadWarning(warnings, warning)
		}
		return
	}
	for _, warning := range reloadWarningsFromError(err) {
		cr.appendReloadWarning(warnings, warning)
	}
}

func (cr *CityRuntime) reloadFailure(
	ctx context.Context,
	source reloadSource,
	trace *sessionReconcilerTraceCycle,
	oldRevision, newRevision string,
	warnings []string,
	err error,
) reloadControlReply {
	fmt.Fprintf(cr.stderr, "%s: %v (keeping old config)\n", cr.logPrefix, err) //nolint:errcheck
	telemetry.RecordConfigReload(ctx, "", string(source), string(reloadOutcomeFailed), len(warnings), err)
	if trace != nil {
		trace.RecordConfigReload(oldRevision, newRevision, TraceOutcomeFailed, source, nil, nil, false, warnings, err)
	}
	return reloadControlReply{Outcome: reloadOutcomeFailed, Error: err.Error(), Warnings: warnings}
}

func (cr *CityRuntime) reloadNoChange(ctx context.Context, source reloadSource, trace *sessionReconcilerTraceCycle, revision string, warnings []string) reloadControlReply {
	if trace != nil {
		trace.RecordConfigReload(cr.configRev, revision, TraceOutcomeNoChange, source, nil, nil, false, warnings, nil)
	}
	telemetry.RecordConfigReload(ctx, revision, string(source), string(reloadOutcomeNoChange), len(warnings), nil)
	return reloadControlReply{
		Outcome:  reloadOutcomeNoChange,
		Message:  "No config changes detected.",
		Revision: revision,
		Warnings: warnings,
	}
}

func (cr *CityRuntime) prepareReloadProvider(nextCfg *config.City, lastProviderName *string, warnings *[]string) (runtime.Provider, drainOps, bool, string) {
	nextSp := cr.sp
	nextDops := cr.dops
	pendingProviderName := *lastProviderName
	newProviderName := nextCfg.Session.Provider
	if value := os.Getenv("GC_SESSION"); value != "" {
		newProviderName = value
	}
	if newProviderName == *lastProviderName {
		return nextSp, nextDops, false, pendingProviderName
	}
	newSp, err := newSessionProviderByName(newProviderName, nextCfg.Session, cr.cityName, cr.cityPath)
	if err != nil {
		cr.appendReloadWarning(warnings, fmt.Sprintf("new session provider %q: %v (keeping old provider)", newProviderName, err))
		return nextSp, nextDops, false, pendingProviderName
	}
	return newSp, newDrainOps(newSp), true, newProviderName
}

func (cr *CityRuntime) prepareReloadConfig(cityRoot string, nextCfg *config.City, warnings *[]string) error {
	if err := MaterializeBuiltinPacks(cityRoot); err != nil {
		cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: materializing builtin packs: %v", err))
	}
	if err := config.ValidateRigs(nextCfg.Rigs, config.EffectiveHQPrefix(nextCfg)); err != nil {
		cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: %v", err))
	}
	resolveRigPaths(cityRoot, nextCfg.Rigs)
	if err := cr.retryReloadLifecycle(cityRoot, nextCfg, warnings); err != nil {
		return fmt.Errorf("config reload: %w", err)
	}
	cr.resolveReloadFormulas(cityRoot, nextCfg, warnings)
	pruneLegacyConfiguredScripts(cityRoot, nextCfg, func(scope string, err error) {
		cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: pruning legacy %s scripts: %v", scope, err))
	})
	return nil
}

func (cr *CityRuntime) retryReloadLifecycle(cityRoot string, nextCfg *config.City, warnings *[]string) error {
	var lifecycleErr error
	for attempt := 1; attempt <= cityRuntimeReloadLifecycleRetryLimit; attempt++ {
		lifecycleErr = cityRuntimeStartBeadsLifecycle.v(cityRoot, cr.cityName, nextCfg, cr.stderr)
		if lifecycleErr == nil || attempt == cityRuntimeReloadLifecycleRetryLimit || !isRetryableManagedDoltLifecycleError(lifecycleErr) {
			break
		}
		cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: transient bead lifecycle failure: %v; retrying", lifecycleErr))
		if cityRuntimeReloadLifecycleRetryDelay.v > 0 {
			time.Sleep(cityRuntimeReloadLifecycleRetryDelay.v)
		}
	}
	return lifecycleErr
}

func (cr *CityRuntime) resolveReloadFormulas(cityRoot string, nextCfg *config.City, warnings *[]string) {
	if len(nextCfg.FormulaLayers.City) > 0 {
		if err := ResolveFormulas(cityRoot, nextCfg.FormulaLayers.City); err != nil {
			cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: city formulas: %v", err))
		}
	}
	for _, rig := range nextCfg.Rigs {
		layers, ok := nextCfg.FormulaLayers.Rigs[rig.Name]
		if !ok || len(layers) == 0 {
			layers = nextCfg.FormulaLayers.City
		}
		if len(layers) == 0 {
			continue
		}
		if err := ResolveFormulas(rig.Path, layers); err != nil {
			cr.appendReloadWarning(warnings, fmt.Sprintf("config reload: rig %q formulas: %v", rig.Name, err))
		}
	}
}

func (cr *CityRuntime) swapReloadProvider(nextCfg *config.City, lastProviderName *string, pendingProviderName string) error {
	running, err := cr.sp.ListRunning("")
	if err != nil {
		message := "config reload: listing sessions failed during provider swap"
		if runtime.IsPartialListError(err) {
			message = "config reload: listing sessions partially failed during provider swap"
		}
		return fmt.Errorf("%s: %w", message, err)
	}
	if len(running) > 0 {
		fmt.Fprintf(cr.stdout, "Provider changed (%s → %s), stopping %d agent(s)...\n", //nolint:errcheck
			displayProviderName(*lastProviderName), displayProviderName(pendingProviderName), len(running))
		gracefulStopAll(running, cr.sp, nextCfg.Daemon.ShutdownTimeoutDuration(), cr.rec, cr.cfg, cr.cityBeadStore(), cr.stdout, cr.stderr)
	}
	cr.rec.Record(events.Event{
		Type:    events.ProviderSwapped,
		Actor:   "gc",
		Message: fmt.Sprintf("%s → %s", displayProviderName(*lastProviderName), displayProviderName(pendingProviderName)),
	})
	fmt.Fprintf(cr.stdout, "Session provider swapped to %s.\n", displayProviderName(pendingProviderName)) //nolint:errcheck
	*lastProviderName = pendingProviderName
	return nil
}

func (cr *CityRuntime) applyReloadRuntime(nextCfg *config.City, nextSp runtime.Provider, nextDops drainOps, cityRoot string, warnings *[]string) {
	cr.poolSessions = computePoolSessions(nextCfg, cr.cityName, cr.cityPath, nextSp)
	cr.poolDeathHandlers = computePoolDeathHandlers(nextCfg, cr.cityName, cityRoot, nextSp, cr.stderr)
	cr.suspendedNames = computeSuspendedNames(nextCfg, cr.cityName, cr.cityPath)
	cr.rebuildReloadCrashTracker(nextCfg)
	cr.it = buildIdleTracker(nextCfg, cr.cityName, cr.cityPath, nextSp)
	if nextCfg.Daemon.WispGCEnabled() {
		cr.wg = newWispGC(nextCfg.Daemon.WispGCIntervalDuration(), nextCfg.Daemon.WispTTLDuration())
	} else {
		cr.wg = nil
	}
	cr.od = buildOrderDispatcher(cityRoot, nextCfg, cr.rec, cr.stderr)
	cr.serviceStateMu.Lock()
	cr.cfg = nextCfg
	cr.sp = nextSp
	cr.dops = nextDops
	cr.serviceStateMu.Unlock()
	if cr.cs != nil {
		cr.cs.updateFromRuntime(nextCfg, nextSp)
	}
	if cr.svc != nil {
		if err := cr.svc.Reload(); err != nil {
			cr.appendReloadWarning(warnings, fmt.Sprintf("service reload: %v", err))
		}
	}
	cr.refreshReloadStandaloneStore(cityRoot, nextCfg, warnings)
	if cr.cityBeadStore() != nil && cr.tomlPath != "" && cr.sessionDrains == nil {
		cr.sessionDrains = newDrainTracker()
	}
}

func (cr *CityRuntime) rebuildReloadCrashTracker(nextCfg *config.City) {
	maxRestarts := nextCfg.Daemon.MaxRestartsOrDefault()
	window := nextCfg.Daemon.RestartWindowDuration()
	switch {
	case maxRestarts <= 0:
		cr.ct = nil
	case cr.ct == nil:
		cr.ct = newCrashTracker(maxRestarts, window)
	default:
		oldMax, oldWindow := cr.ct.limits()
		if maxRestarts != oldMax || window != oldWindow {
			cr.ct = newCrashTracker(maxRestarts, window)
		} else {
			cr.ct.clearAll()
		}
	}
	if cr.cs != nil {
		cr.cs.mu.Lock()
		cr.cs.ct = cr.ct
		cr.cs.mu.Unlock()
	}
}

func (cr *CityRuntime) refreshReloadStandaloneStore(cityRoot string, nextCfg *config.City, warnings *[]string) {
	if cr.cs != nil {
		return
	}
	if store, err := openCityStoreAt(cityRoot); err != nil {
		if cr.standaloneCityStore != nil {
			cr.appendReloadWarning(warnings, fmt.Sprintf("city bead store reload: %v", err))
		}
	} else {
		cr.standaloneCityStore = store
	}
	cr.standaloneRigStores = buildStandaloneRigStores(nextCfg, cr.cityPath, cr.stderr)
}

func lockedConfigName(cfg *config.City, cityPath string) string {
	return loadedCityName(cfg, cityPath)
}

func (cr *CityRuntime) configWatcherTargets() []config.WatchTarget {
	watchTargets := append([]config.WatchTarget{}, cr.watchTargets...)
	if len(watchTargets) == 0 && cr.tomlPath != "" {
		watchTargets = []config.WatchTarget{{
			Path:                filepath.Dir(cr.tomlPath),
			DiscoverConventions: true,
		}}
	}

	var hasTomlPath bool
	for _, target := range watchTargets {
		if samePath(target.Path, cr.tomlPath) {
			hasTomlPath = true
			break
		}
	}
	if cr.tomlPath != "" && !hasTomlPath {
		watchTargets = append(watchTargets, config.WatchTarget{Path: cr.tomlPath})
	}
	return watchTargets
}

func (cr *CityRuntime) restartConfigWatcher() {
	if cr.tomlPath == "" {
		return
	}
	cr.stopConfigWatcher()

	dirty := cr.configDirty
	if dirty == nil {
		dirty = &atomic.Bool{}
		cr.configDirty = dirty
	}
	cleanup := watchConfigTargets(cr.configWatcherTargets(), dirty, cr.pokeCh, cr.stderr)

	cr.watchMu.Lock()
	cr.watchCleanup = cleanup
	cr.watchMu.Unlock()
}

func (cr *CityRuntime) stopConfigWatcher() {
	cr.watchMu.Lock()
	cleanup := cr.watchCleanup
	cr.watchCleanup = nil
	cr.watchMu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}

// beadReconcileTick runs one reconciliation tick using the bead-driven
// reconciler. It loads session beads from the store, uses the provided
// desired state, and delegates to reconcileSessionBeads.
func (cr *CityRuntime) beadReconcileTick(ctx context.Context, result DesiredStateResult, sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) {
	inputs, ok := cr.prepareBeadReconcileInputs(result, sessionBeads, trace)
	if !ok {
		return
	}
	recordBeadReconcileTrace(cr, inputs, result, trace)
	runBeadSessionReconciler(ctx, cr, inputs, trace)
	cr.requestDeferredDrainFollowUpTick()
	recordBeadReconcileResults(cr, inputs.open, trace)
	dispatchBeadWaitNudges(cr, inputs.store)
}

type beadReconcileInputs struct {
	desiredState      map[string]TemplateParams
	store             beads.Store
	rigStores         map[string]beads.Store
	assignedWorkBeads []beads.Bead
	poolDesired       map[string]int
	open              []beads.Bead
	configuredNames   map[string]bool
	readyWaitSet      map[string]bool
	workSet           map[string]bool
	storeQueryPartial bool
	cityName          string
}

func (cr *CityRuntime) prepareBeadReconcileInputs(result DesiredStateResult, sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) (beadReconcileInputs, bool) {
	inputs := beadReconcileInputs{
		desiredState:      result.State,
		store:             cr.cityBeadStore(),
		rigStores:         cr.rigBeadStores(),
		assignedWorkBeads: result.AssignedWorkBeads,
		storeQueryPartial: result.StoreQueryPartial,
		cityName:          cr.cityName,
	}
	if inputs.store == nil {
		return inputs, false
	}
	if sessionBeads == nil {
		sessionBeads = cr.loadSessionBeadSnapshot()
	}
	inputs.assignedWorkBeads = cr.releaseOrphanedReconcileWork(
		inputs.store, result, sessionBeads, inputs.assignedWorkBeads, inputs.rigStores,
	)
	inputs.poolDesired = cr.poolDesiredForReconcile(result, inputs.assignedWorkBeads, sessionBeads, trace)
	if sweepUndesiredPoolSessionBeads(
		inputs.store,
		inputs.rigStores,
		sessionBeads,
		inputs.desiredState,
		cr.cfg,
		cr.sp,
		inputs.storeQueryPartial,
	) > 0 {
		sessionBeads = cr.loadSessionBeadSnapshot()
	}
	inputs.open = sessionBeads.Open()
	inputs.configuredNames = configuredSessionNamesWithSnapshot(cr.cfg, cr.cityName, sessionBeads)
	inputs.readyWaitSet = cr.readyWaitSetForReconcile(inputs.store, sessionBeads)
	inputs.workSet = cr.workSetForReconcile(inputs.store, sessionBeads, result.WorkSet)
	return inputs, true
}

func (cr *CityRuntime) releaseOrphanedReconcileWork(store beads.Store, result DesiredStateResult, sessionBeads *sessionBeadSnapshot, assigned []beads.Bead, rigStores map[string]beads.Store) []beads.Bead {
	released := releaseOrphanedPoolAssignments(
		store, cr.cfg, sessionBeads.Open(), assigned, result.AssignedWorkStores, rigStores,
	)
	for _, assignment := range released {
		fmt.Fprintf(cr.stderr, "released orphaned pool work: %s\n", assignment.ID) //nolint:errcheck
	}
	if len(released) == 0 {
		return assigned
	}
	return filterReleasedAssignedWorkBeads(assigned, released)
}

func (cr *CityRuntime) poolDesiredForReconcile(result DesiredStateResult, assigned []beads.Bead, sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) map[string]int {
	poolDesired := result.PoolDesiredCounts
	if poolDesired == nil {
		poolDesired = PoolDesiredCounts(ComputePoolDesiredStatesTraced(
			cr.cfg, assigned, sessionBeads.Open(), result.ScaleCheckCounts, trace,
		))
	}
	if poolDesired == nil {
		poolDesired = make(map[string]int)
	}
	mergeNamedSessionDemand(poolDesired, result.NamedSessionDemand, cr.cfg)
	logPoolDesired(cr.stderr, poolDesired, result.ScaleCheckCounts)
	return poolDesired
}

func logPoolDesired(stderr io.Writer, poolDesired, scaleChecks map[string]int) {
	for template, count := range poolDesired {
		if count > 0 {
			fmt.Fprintf(stderr, "poolDesired: %s = %d\n", template, count) //nolint:errcheck
		}
	}
	for template, count := range scaleChecks {
		if count > 0 {
			fmt.Fprintf(stderr, "scaleCheck: %s = %d\n", template, count) //nolint:errcheck
		}
	}
}

func (cr *CityRuntime) readyWaitSetForReconcile(store beads.Store, sessionBeads *sessionBeadSnapshot) map[string]bool {
	readyWaitSet, err := prepareWaitWakeStateForCityWithSnapshot(cr.cityPath, store, time.Now(), sessionBeads)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: preparing waits: %v\n", cr.logPrefix, err) //nolint:errcheck
		return nil
	}
	return readyWaitSet
}

func (cr *CityRuntime) workSetForReconcile(store beads.Store, sessionBeads *sessionBeadSnapshot, workSet map[string]bool) map[string]bool {
	if workSet != nil {
		return workSet
	}
	return computeWorkSet(cr.cfg, shellScaleCheck, cr.cityName, cr.cityPath, store, sessionBeads, cr.stderr)
}

func recordBeadReconcileTrace(cr *CityRuntime, inputs beadReconcileInputs, result DesiredStateResult, trace *sessionReconcilerTraceCycle) {
	if trace == nil {
		return
	}
	templateNames, openCounts := recordBeadSessionTrace(cr.cfg, inputs.open, trace)
	desiredCounts := recordBeadDesiredTrace(inputs.desiredState, templateNames)
	for template := range inputs.poolDesired {
		templateNames[template] = struct{}{}
	}
	for template := range inputs.workSet {
		templateNames[template] = struct{}{}
	}
	recordBeadTemplateSummaries(templateNames, openCounts, desiredCounts, inputs, trace)
	trace.RecordCycleInputSnapshot(map[string]any{
		"desired_session_count": len(inputs.desiredState),
		"open_session_count":    len(inputs.open),
		"scale_check_counts":    result.ScaleCheckCounts,
		"pool_desired":          inputs.poolDesired,
		"ready_wait_count":      len(inputs.readyWaitSet),
		"work_set_count":        len(inputs.workSet),
		"store_query_partial":   inputs.storeQueryPartial,
	})
	recordBeadConfigTrace(cr, trace)
}

func recordBeadSessionTrace(cfg *config.City, open []beads.Bead, trace *sessionReconcilerTraceCycle) (map[string]struct{}, map[string]int) {
	templateNames := make(map[string]struct{})
	openCounts := make(map[string]int)
	for _, bead := range open {
		template := normalizedSessionTemplate(bead, cfg)
		if template == "" {
			continue
		}
		templateNames[template] = struct{}{}
		openCounts[template]++
		trace.RecordSessionBaseline(template, bead.Metadata["session_name"], map[string]any{
			"state":        bead.Metadata["state"],
			"sleep_reason": bead.Metadata["sleep_reason"],
		})
	}
	return templateNames, openCounts
}

func recordBeadDesiredTrace(desired map[string]TemplateParams, templateNames map[string]struct{}) map[string]int {
	desiredCounts := make(map[string]int)
	for _, params := range desired {
		if params.TemplateName == "" {
			continue
		}
		templateNames[params.TemplateName] = struct{}{}
		desiredCounts[params.TemplateName]++
	}
	return desiredCounts
}

func recordBeadTemplateSummaries(templateNames map[string]struct{}, openCounts, desiredCounts map[string]int, inputs beadReconcileInputs, trace *sessionReconcilerTraceCycle) {
	for _, template := range traceSetStrings(templateNames) {
		status := TraceEvaluationEligible
		reason := TraceReasonRetained
		if desiredCounts[template] == 0 && inputs.poolDesired[template] == 0 && openCounts[template] == 0 {
			status = TraceEvaluationSkipped
			reason = TraceReasonNoDemand
		}
		trace.RecordTemplateSummary(template, "", status, reason, map[string]any{
			"desired_count":  desiredCounts[template],
			"open_count":     openCounts[template],
			"pool_desired":   inputs.poolDesired[template],
			"work_requested": inputs.workSet[template],
		})
	}
}

func recordBeadConfigTrace(cr *CityRuntime, trace *sessionReconcilerTraceCycle) {
	for _, agent := range cr.cfg.Agents {
		template := agent.QualifiedName()
		if !trace.detailEnabled(template) {
			continue
		}
		trace.RecordTemplateConfigSnapshot(template, map[string]any{
			"provider":            firstNonEmpty(agent.Provider, cr.cfg.Session.Provider),
			"session":             agent.Session,
			"work_dir":            agent.WorkDir,
			"dir":                 agent.Dir,
			"suspended":           agent.Suspended,
			"start_command":       agent.StartCommand,
			"args":                append([]string(nil), agent.Args...),
			"prompt_mode":         agent.PromptMode,
			"prompt_flag":         agent.PromptFlag,
			"depends_on":          append([]string(nil), agent.DependsOn...),
			"min_active_sessions": agent.MinActiveSessions,
			"max_active_sessions": agent.MaxActiveSessions,
			"scale_check":         agent.ScaleCheck,
			"work_query":          agent.WorkQuery,
			"sling_query":         agent.SlingQuery,
		})
	}
}

func runBeadSessionReconciler(ctx context.Context, cr *CityRuntime, inputs beadReconcileInputs, trace *sessionReconcilerTraceCycle) {
	runSessionReconciler(reconcileSessionRequest{
		inputs: reconcileSessionInputs{
			ctx: ctx, cityPath: cr.cityPath, sessions: inputs.open, desiredState: inputs.desiredState,
			configuredNames: inputs.configuredNames, assignedWorkBeads: inputs.assignedWorkBeads,
			rigStores: inputs.rigStores, readyWaitSet: inputs.readyWaitSet, poolDesired: inputs.poolDesired,
			storeQueryPartial: inputs.storeQueryPartial, workSet: inputs.workSet, cityName: inputs.cityName,
		},
		services: reconcileSessionServices{
			cfg: cr.cfg, sp: cr.sp, store: inputs.store, dops: cr.dops, dt: cr.sessionDrains,
			it: cr.it, clk: clock.Real{}, rec: cr.rec,
		},
		output: reconcileSessionOutput{
			startupTimeout:    cr.cfg.Session.StartupTimeoutDuration(),
			driftDrainTimeout: cr.cfg.Daemon.DriftDrainTimeoutDuration(),
			stdout:            cr.stdout, stderr: cr.stderr,
		},
		trace: trace,
		startOptions: []startExecutionOption{
			withAsyncStartExecution(),
			withAsyncStartFollowUp(cr.requestAsyncStartFollowUpTick),
			withAsyncStartLimiter(cr.ensureAsyncStartLimiter()),
			withAsyncStartTracker(&cr.asyncStarts),
		},
	})
}

func recordBeadReconcileResults(cr *CityRuntime, open []beads.Bead, trace *sessionReconcilerTraceCycle) {
	if trace == nil {
		return
	}
	for _, bead := range open {
		template := normalizedSessionTemplate(bead, cr.cfg)
		if template == "" {
			continue
		}
		trace.RecordSessionResult(template, bead.Metadata["session_name"], TraceOutcomeComplete, TraceCompletenessComplete, map[string]any{
			"state":        bead.Metadata["state"],
			"sleep_reason": bead.Metadata["sleep_reason"],
		})
	}
}

func dispatchBeadWaitNudges(cr *CityRuntime, store beads.Store) {
	dispatchSessionBeads, err := loadSessionBeadSnapshot(store)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: dispatching wait nudges: %v\n", cr.logPrefix, err) //nolint:errcheck
		return
	}
	if err := dispatchReadyWaitNudgesWithSnapshot(cr.cityPath, store, time.Now(), dispatchSessionBeads); err != nil {
		fmt.Fprintf(cr.stderr, "%s: dispatching wait nudges: %v\n", cr.logPrefix, err) //nolint:errcheck
	}
}

func filterReleasedAssignedWorkBeads(assignedWorkBeads []beads.Bead, released []releasedPoolAssignment) []beads.Bead {
	if len(assignedWorkBeads) == 0 || len(released) == 0 {
		return assignedWorkBeads
	}
	releasedIndexes := releasedAssignedWorkIndexes(assignedWorkBeads, released)
	if len(releasedIndexes) == 0 {
		return assignedWorkBeads
	}
	filtered := make([]beads.Bead, 0, len(assignedWorkBeads)-len(releasedIndexes))
	for i, workBead := range assignedWorkBeads {
		if _, ok := releasedIndexes[i]; ok {
			continue
		}
		filtered = append(filtered, workBead)
	}
	return filtered
}

// releasedAssignedWorkIndexes returns verified indexes from released assignments.
func releasedAssignedWorkIndexes(assignedWorkBeads []beads.Bead, released []releasedPoolAssignment) map[int]struct{} {
	releasedIndexes := make(map[int]struct{}, len(released))
	for _, releasedAssignment := range released {
		if releasedAssignment.Index >= 0 && releasedAssignment.Index < len(assignedWorkBeads) {
			if assignedWorkBeads[releasedAssignment.Index].ID != releasedAssignment.ID {
				log.Printf("filterReleasedAssignedWorkBeads: released index %d points at bead %q, want %q", releasedAssignment.Index, assignedWorkBeads[releasedAssignment.Index].ID, releasedAssignment.ID)
				continue
			}
			releasedIndexes[releasedAssignment.Index] = struct{}{}
		}
	}
	return releasedIndexes
}

func (cr *CityRuntime) requestDeferredDrainFollowUpTick() {
	if cr == nil || cr.sessionDrains == nil {
		return
	}
	if !cr.sessionDrains.consumeFollowUpTick() {
		return
	}
	select {
	case cr.pokeCh <- struct{}{}:
	default:
	}
}

func (cr *CityRuntime) ensureAsyncStartLimiter() chan struct{} {
	if cr.asyncStartLimiter == nil {
		cr.asyncStartLimiter = make(chan struct{}, defaultMaxParallelStartsPerWave)
	}
	return cr.asyncStartLimiter
}

func (cr *CityRuntime) requestAsyncStartFollowUpTick() {
	if cr == nil {
		return
	}
	// Async completion can commit, rollback, or reject stale work; each case
	// should prompt one cheap reconciliation pass to observe the new reality.
	select {
	case cr.pokeCh <- struct{}{}:
	default:
	}
}

func (cr *CityRuntime) waitForAsyncStarts() {
	if cr == nil {
		return
	}
	timeout := time.Duration(0)
	if cr.cfg != nil {
		timeout = cr.cfg.Daemon.ShutdownTimeoutDuration()
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if !cr.asyncStarts.Wait(timeout) && cr.stderr != nil {
		fmt.Fprintf(cr.stderr, "%s: async session starts still running after %s; continuing shutdown\n", cr.logPrefix, timeout) //nolint:errcheck // best-effort stderr
	}
}

func sweepUndesiredPoolSessionBeads(
	store beads.Store,
	rigStores map[string]beads.Store,
	sessionBeads *sessionBeadSnapshot,
	desiredState map[string]TemplateParams,
	cfg *config.City,
	sp runtime.Provider,
	storeQueryPartial bool,
) int {
	if store == nil || sessionBeads == nil || cfg == nil || storeQueryPartial {
		return 0
	}
	candidates := undesiredPoolSessionCandidates(sessionBeads.Open(), desiredState, cfg, sp, store)
	return len(GCSweepSessionBeads(store, rigStores, candidates))
}

func undesiredPoolSessionCandidates(
	openBeads []beads.Bead,
	desiredState map[string]TemplateParams,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
) []beads.Bead {
	var candidates []beads.Bead
	for _, bead := range openBeads {
		if shouldSweepUndesiredPoolSessionBead(bead, desiredState, cfg, sp, store) {
			candidates = append(candidates, bead)
		}
	}
	return candidates
}

func shouldSweepUndesiredPoolSessionBead(
	bead beads.Bead,
	desiredState map[string]TemplateParams,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
) bool {
	if poolSessionClosedOrDesired(bead, desiredState) {
		return false
	}
	if isManualSessionBead(bead) || isNamedSessionBead(bead) {
		return false
	}
	if poolSessionRunning(bead, cfg, sp, store) {
		return false
	}
	// Keep beads protected while the reconciler still owns their start
	// request. This prevents a create, sweep, and recreate loop.
	if poolSessionStartPending(bead) {
		return false
	}
	if recentPoolSessionCreation(bead) {
		return false
	}
	return hasEphemeralPoolTemplate(bead, cfg)
}

func poolSessionClosedOrDesired(bead beads.Bead, desiredState map[string]TemplateParams) bool {
	if bead.Status == "closed" {
		return true
	}
	_, desired := desiredState[bead.Metadata["session_name"]]
	return desired
}

func poolSessionRunning(bead beads.Bead, cfg *config.City, sp runtime.Provider, store beads.Store) bool {
	running, err := workerSessionTargetRunningWithConfig("", store, sp, cfg, bead.ID)
	return err == nil && running
}

func poolSessionStartPending(bead beads.Bead) bool {
	if strings.TrimSpace(bead.Metadata["pending_create_claim"]) == "true" {
		return true
	}
	return strings.TrimSpace(bead.Metadata["state"]) == "creating" && !isStaleCreating(bead.CreatedAt)
}

func hasEphemeralPoolTemplate(bead beads.Bead, cfg *config.City) bool {
	template := normalizedSessionTemplate(bead, cfg)
	agentCfg := findAgentByTemplate(cfg, template)
	return agentCfg != nil && isEphemeralSessionBead(bead)
}

func recentPoolSessionCreation(bead beads.Bead) bool {
	state := strings.TrimSpace(bead.Metadata["state"])
	if (state != "active" && state != "awake") || strings.TrimSpace(bead.Metadata["last_woke_at"]) != "" ||
		strings.TrimSpace(bead.Metadata["state_reason"]) != "creation_complete" {
		return false
	}
	creationCompleteAt, ok := parseRFC3339Metadata(bead.Metadata["creation_complete_at"])
	return ok && time.Since(creationCompleteAt) < staleCreatingStateTimeout
}

// isStaleCreating mirrors staleCreatingState in session_reconcile.go without
// requiring a clock.Clock dependency: a zero CreatedAt is treated as stale,
// and otherwise the bead is stale once staleCreatingStateTimeout has elapsed.
// Keeping this shape identical to the reconciler's predicate means the sweep
// and the reconciler agree about which in-flight create beads are still alive.
func isStaleCreating(createdAt time.Time) bool {
	if createdAt.IsZero() {
		return true
	}
	return time.Since(createdAt) >= staleCreatingStateTimeout
}

// parseRFC3339Metadata parses an RFC3339 timestamp metadata value. A missing
// or unparseable value returns ok=false; the caller treats that as "no per-
// start marker present" so older beads (pre-creation_complete_at rollout)
// fall through to the default sweepable path rather than being protected
// indefinitely.
func parseRFC3339Metadata(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func (cr *CityRuntime) controlDispatcherTick(ctx context.Context) {
	store := cr.cityBeadStore()
	if store == nil || cr.sessionDrains == nil {
		return
	}

	filteredCfg := controlDispatcherOnlyConfig(cr.cfg)
	if filteredCfg == nil {
		return
	}

	sessionBeads := cr.loadSessionBeadSnapshot()
	wfcResult := buildDesiredStateWithSessionBeads(desiredStateBuildRequest{
		cityName: cr.cityName, cityPath: cr.cityPath, beaconTime: time.Now(),
		cfg: filteredCfg, sp: cr.sp, store: store, rigStores: cr.rigBeadStores(),
		sessionBeads: sessionBeads, stderr: cr.stderr,
	})
	desiredState := wfcResult.State
	cfgNames := configuredSessionNamesWithSnapshot(filteredCfg, cr.cityName, sessionBeads)
	_, updated := syncSessionBeadsWithSnapshotAndRigStores(sessionBeadSyncRequest{
		cityPath: cr.cityPath, store: store, rigStores: cr.rigBeadStores(),
		desiredState: desiredState, sp: cr.sp, configuredNames: cfgNames,
		cfg: filteredCfg, clk: clock.Real{}, stderr: cr.stderr,
		skipClose: true, sessionBeads: sessionBeads,
	})
	open := filterSessionBeadsByName(updated, cfgNames)
	poolDesired := PoolDesiredCounts(ComputePoolDesiredStates(
		filteredCfg, wfcResult.AssignedWorkBeads, open, wfcResult.ScaleCheckCounts))
	if poolDesired == nil {
		poolDesired = make(map[string]int)
	}
	mergeNamedSessionDemand(poolDesired, wfcResult.NamedSessionDemand, filteredCfg)
	runSessionReconciler(reconcileSessionRequest{
		inputs: reconcileSessionInputs{
			ctx: ctx, cityPath: cr.cityPath, sessions: open, desiredState: desiredState,
			configuredNames: cfgNames, assignedWorkBeads: nil, rigStores: cr.rigBeadStores(),
			readyWaitSet: nil, poolDesired: poolDesired, storeQueryPartial: false,
			workSet: nil, cityName: cr.cityName,
		},
		services: reconcileSessionServices{
			cfg: filteredCfg, sp: cr.sp, store: store, dops: cr.dops, dt: cr.sessionDrains,
			it: cr.it, clk: clock.Real{}, rec: cr.rec,
		},
		output: reconcileSessionOutput{
			startupTimeout:    cr.cfg.Session.StartupTimeoutDuration(),
			driftDrainTimeout: cr.cfg.Daemon.DriftDrainTimeoutDuration(),
			stdout:            cr.stdout, stderr: cr.stderr,
		},
	})
	cr.requestDeferredDrainFollowUpTick()
}

// syncBeadsAndUpdateIndex runs syncSessionBeads.
func (cr *CityRuntime) syncBeadsAndUpdateIndex(desiredState map[string]TemplateParams, sessionBeads *sessionBeadSnapshot) *sessionBeadSnapshot {
	store := cr.cityBeadStore()
	cfgNames := configuredSessionNamesWithSnapshot(cr.cfg, cr.cityName, sessionBeads)
	_, updated := syncSessionBeadsWithSnapshotAndRigStores(sessionBeadSyncRequest{
		cityPath: cr.cityPath, store: store, rigStores: cr.rigBeadStores(),
		desiredState: desiredState, sp: cr.sp, configuredNames: cfgNames,
		cfg: cr.cfg, clk: clock.Real{}, stderr: cr.stderr,
		skipClose: cr.sessionDrains != nil, sessionBeads: sessionBeads,
	})
	return updated
}

// cityBeadStore returns the bead store for this city, preferring the
// controllerState store over the standalone store.
func (cr *CityRuntime) cityBeadStore() beads.Store {
	if cr.cs != nil {
		return cr.cs.CityBeadStore()
	}
	return cr.standaloneCityStore
}

func (cr *CityRuntime) rigBeadStores() map[string]beads.Store {
	if cr.cs != nil {
		stores := cr.cs.BeadStores()
		delete(stores, cr.cityName)
		return stores
	}
	return cr.standaloneRigStores
}

func (cr *CityRuntime) loadSessionBeadSnapshot() *sessionBeadSnapshot {
	store := cr.cityBeadStore()
	if store == nil {
		return nil
	}
	sessionBeads, err := loadSessionBeadSnapshot(store)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: loading session beads: %v\n", cr.logPrefix, err) //nolint:errcheck
		return nil
	}
	return sessionBeads
}

func filterSessionBeadsByName(snapshot *sessionBeadSnapshot, names map[string]bool) []beads.Bead {
	if snapshot == nil || len(names) == 0 {
		return nil
	}
	var filtered []beads.Bead
	for _, bead := range snapshot.Open() {
		if names[bead.Metadata["session_name"]] {
			filtered = append(filtered, bead)
		}
	}
	return filtered
}

func (cr *CityRuntime) buildDesiredState(sessionBeads *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) DesiredStateResult {
	store := cr.cityBeadStore()
	rigStores := cr.rigBeadStores()
	if cr.buildFnWithSessionBeads != nil {
		return cr.buildFnWithSessionBeads(cr.cfg, cr.sp, store, rigStores, sessionBeads, trace)
	}
	return cr.buildFn(cr.cfg, cr.sp, store)
}

func (cr *CityRuntime) loadDemandSnapshot(
	sessionBeads *sessionBeadSnapshot,
	trace *sessionReconcilerTraceCycle,
	trigger string,
	configChanged bool,
) runtimeDemandSnapshot {
	sessionFingerprint := sessionBeadSnapshotFingerprint(sessionBeads)
	if cr.shouldRefreshDemandSnapshot(trigger, configChanged, sessionFingerprint) {
		result := cr.buildDesiredState(sessionBeads, trace)
		var openSessionBeads []beads.Bead
		if sessionBeads != nil {
			openSessionBeads = sessionBeads.Open()
		}
		result.PoolDesiredCounts = PoolDesiredCounts(ComputePoolDesiredStatesTraced(
			cr.cfg, result.AssignedWorkBeads, openSessionBeads, result.ScaleCheckCounts, trace))
		if result.PoolDesiredCounts == nil {
			result.PoolDesiredCounts = make(map[string]int)
		}
		mergeNamedSessionDemand(result.PoolDesiredCounts, result.NamedSessionDemand, cr.cfg)
		result.WorkSet = computeWorkSet(cr.cfg, shellScaleCheck, cr.cityName, cr.cityPath, cr.cityBeadStore(), sessionBeads, cr.stderr)
		cr.demandSnapshot = &runtimeDemandSnapshot{
			createdAt:          time.Now(),
			sessionFingerprint: sessionFingerprint,
			result:             result,
		}
	}
	if cr.demandSnapshot == nil {
		return runtimeDemandSnapshot{}
	}
	snapshot := *cr.demandSnapshot
	cr.installDemandSnapshotSideEffects(snapshot.result)
	return snapshot
}

func (cr *CityRuntime) shouldRefreshDemandSnapshot(
	trigger string,
	configChanged bool,
	sessionFingerprint string,
) bool {
	if !cr.demandSnapshotsEnabled() {
		return true
	}
	if configChanged || trigger != "patrol" {
		return true
	}
	if cr.demandSnapshot == nil {
		return true
	}
	if cr.demandSnapshot.sessionFingerprint != sessionFingerprint {
		return true
	}
	return time.Since(cr.demandSnapshot.createdAt) >= runtimeDemandSnapshotMaxAge
}

func (cr *CityRuntime) demandSnapshotsEnabled() bool {
	return cr.cs != nil && cr.cs.EventProvider() != nil && demandSnapshotDemandSourcesEventBacked(cr.cfg)
}

func demandSnapshotDemandSourcesEventBacked(cfg *config.City) bool {
	if cfg == nil {
		return false
	}
	for i := range cfg.Agents {
		if strings.TrimSpace(cfg.Agents[i].ScaleCheck) != "" || strings.TrimSpace(cfg.Agents[i].WorkQuery) != "" {
			return false
		}
	}
	return true
}

func (cr *CityRuntime) installDemandSnapshotSideEffects(result DesiredStateResult) {
	autoSP, ok := cr.sp.(*sessionauto.Provider)
	if !ok {
		return
	}
	for _, tp := range result.State {
		if !tp.IsACP || strings.TrimSpace(tp.SessionName) == "" {
			continue
		}
		autoSP.RouteACP(tp.SessionName)
	}
}

func sessionBeadSnapshotFingerprint(snapshot *sessionBeadSnapshot) string {
	if snapshot == nil {
		return ""
	}
	open := snapshot.Open()
	sort.Slice(open, func(i, j int) bool {
		return open[i].ID < open[j].ID
	})
	h := fnv.New64a()
	for _, bead := range open {
		_, _ = io.WriteString(h, bead.ID)
		_, _ = io.WriteString(h, "\x00")
		_, _ = io.WriteString(h, bead.Status)
		_, _ = io.WriteString(h, "\x00")
		_, _ = io.WriteString(h, bead.Assignee)
		_, _ = io.WriteString(h, "\x00")
		keys := make([]string, 0, len(bead.Metadata))
		for key := range bead.Metadata {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			_, _ = io.WriteString(h, key)
			_, _ = io.WriteString(h, "\x00")
			_, _ = io.WriteString(h, bead.Metadata[key])
			_, _ = io.WriteString(h, "\x00")
		}
	}
	return fmt.Sprintf("%x", h.Sum64())
}

func buildStandaloneRigStores(cfg *config.City, cityPath string, stderr io.Writer) map[string]beads.Store {
	if cfg == nil || len(cfg.Rigs) == 0 {
		return nil
	}
	stores := make(map[string]beads.Store, len(cfg.Rigs))
	for _, rig := range cfg.Rigs {
		// Unbound rigs (declared in city.toml but missing a
		// .gc/site.toml binding) have an empty rig.Path;
		// openStoreAtForCity would silently fall back to the city
		// scope, aliasing the rig store to the city store. Skip them
		// so supervisor-mode store maps match api_state.buildStores.
		if strings.TrimSpace(rig.Path) == "" {
			continue
		}
		store, err := openStoreAtForCity(rig.Path, cityPath)
		if err != nil {
			fmt.Fprintf(stderr, "gc supervisor: rig bead store %q: %v\n", rig.Name, err) //nolint:errcheck // best-effort stderr
			continue
		}
		stores[rig.Name] = store
	}
	if len(stores) == 0 {
		return nil
	}
	return stores
}

func (cr *CityRuntime) beginTraceCycle(trigger, detail string, sessionBeads *sessionBeadSnapshot) *sessionReconcilerTraceCycle {
	if cr.trace == nil {
		return nil
	}
	info := sessionReconcilerTraceCycleInfo{}
	info.TickTrigger = trigger
	info.TriggerDetail = detail
	info.ConfigRevision = cr.configRev
	return cr.trace.beginCycle(info, cr.cfg, sessionBeads)
}

// shutdown performs graceful two-pass agent shutdown for this city.
// Safe to call multiple times (e.g., from both panic recovery and
// normal shutdown) — only the first call takes effect.
func (cr *CityRuntime) shutdown() {
	cr.shutdownOnce.Do(func() {
		cr.waitForAsyncStarts()
		if cr.trace != nil {
			_ = cr.trace.Close()
		}
		if cr.svc != nil {
			if err := cr.svc.Close(); err != nil {
				fmt.Fprintf(cr.stderr, "%s: service shutdown: %v\n", cr.logPrefix, err) //nolint:errcheck // best-effort stderr
			}
		}
		timeout := cr.cfg.Daemon.ShutdownTimeoutDuration()
		running, listErr := cr.sp.ListRunning("")
		if listErr != nil {
			if runtime.IsPartialListError(listErr) {
				fmt.Fprintf(cr.stderr, "%s: shutdown session listing partially failed; stopping %d visible agent(s): %v\n", cr.logPrefix, len(running), listErr) //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(cr.stderr, "%s: shutdown session listing failed: %v\n", cr.logPrefix, listErr) //nolint:errcheck // best-effort stderr
			}
		}
		store := cr.cityBeadStore()
		markCityStopSessionSleepReason(store, cr.stderr)
		gracefulStopAll(running, cr.sp, timeout, cr.rec, cr.cfg, store, cr.stdout, cr.stderr)
	})
}

// forceShutdownAsync starts or joins CityRuntime.shutdown on a goroutine and
// returns a channel closed when that call returns. Calling shutdown
// synchronously from stopManagedCity can hang forever when an in-flight
// shutdown is already wedged inside shutdownOnce (e.g. a blocking ListRunning
// or bd list against an unresponsive Dolt); the async path lets the forced-
// stop timeout fire while that work continues in the background.
func (cr *CityRuntime) forceShutdownAsync() <-chan struct{} {
	done := make(chan struct{})
	if cr == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		defer func() { recover() }() //nolint:errcheck
		cr.shutdown()
	}()
	return done
}
