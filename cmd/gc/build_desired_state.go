package main

import (
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionauto "github.com/gastownhall/gascity/internal/runtime/auto"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
)

// DesiredStateResult bundles the desired session state with the scale_check
// counts that produced it. Callers that need poolDesired for wake decisions
// can pass ScaleCheckCounts to ComputePoolDesiredStates without re-running
// scale_check commands.
type DesiredStateResult struct {
	State             map[string]TemplateParams
	BaseState         map[string]TemplateParams
	ScaleCheckCounts  map[string]int // nil when store is nil or scale_check not run
	PoolDesiredCounts map[string]int // runtime-owned demand snapshot; reused on stable patrol ticks when still fresh
	WorkSet           map[string]bool
	AssignedWorkBeads []beads.Bead // actionable assigned work, plus stranded pool work that needs release
	// AssignedWorkStores is aligned by index with AssignedWorkBeads, so later
	// mutation paths update rig-owned work in the right store even when
	// independent stores produce overlapping bead IDs.
	AssignedWorkStores []beads.Store
	// NamedSessionDemand records which named-session identities have active
	// demand — either direct assignee demand (Assignee == identity) or
	// work_query-detected ready work. The reconciler merges this into
	// poolDesired so that on-demand named sessions remain config-eligible
	// even when no gc.routed_to metadata exists for the template.
	NamedSessionDemand map[string]bool
	// StoreQueryPartial is true when one or more bead store queries failed
	// during assigned-work snapshot collection. When set, the reconciler must NOT
	// drain sessions based on the (incomplete) desired state — a transient
	// store failure would cause running sessions to be falsely orphaned
	// and interrupted via Ctrl-C.
	StoreQueryPartial bool
	BeaconTime        time.Time
}

type poolEvalWork struct {
	agentIdx  int
	sp        scaleParams
	poolDir   string
	env       map[string]string
	newDemand bool
}

type desiredStateBuildRequest struct {
	cityName     string
	cityPath     string
	beaconTime   time.Time
	cfg          *config.City
	sp           runtime.Provider
	store        beads.Store
	rigStores    map[string]beads.Store
	sessionBeads *sessionBeadSnapshot
	trace        *sessionReconcilerTraceCycle
	stderr       io.Writer
}

type desiredStateBuilder struct {
	req                desiredStateBuildRequest
	bp                 *agentBuildParams
	suspendedRigPaths  map[string]bool
	desired            map[string]TemplateParams
	pendingPools       []poolEvalWork
	scaleCheckCounts   map[string]int
	assignedWorkBeads  []beads.Bead
	assignedWorkStores []beads.Store
	storePartial       bool
	namedSpecs         map[string]namedSessionSpec
	namedWorkReady     map[string]bool
}

func evaluatePendingPools(
	cfg *config.City,
	pendingPools []poolEvalWork,
	stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) []int {
	type poolEvalResult struct {
		desired int
		err     error
	}
	evalResults := make([]poolEvalResult, len(pendingPools))
	// Bound per-pool scale_check concurrency so bd subprocess probes
	// don't stampede the shared dolt sql-server. Without this, ~40+
	// pool agents launching goroutines in parallel causes per-call
	// contention that pushes individual probes past their timeout.
	sem := make(chan struct{}, cfg.Daemon.ProbeConcurrencyOrDefault())
	var wg sync.WaitGroup
	for j, pw := range pendingPools {
		wg.Add(1)
		sp := pw.sp
		probeEnv := pw.env
		sp.Check = prefixShellEnv(controllerQueryPrefixEnv(probeEnv), sp.Check)
		template := cfg.Agents[pw.agentIdx].QualifiedName()
		agentName := cfg.Agents[pw.agentIdx].Name
		agentIndex := pw.agentIdx
		newDemand := pw.newDemand
		go func(idx int, template, agentName string, agentIndex int, sp scaleParams, dir string, newDemand bool) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			started := time.Now()
			var d int
			var err error
			if newDemand {
				d, err = evaluatePoolNewDemand(agentName, sp, dir, probeEnv, shellScaleCheck)
			} else {
				d, err = evaluatePool(agentName, sp, dir, probeEnv, shellScaleCheck)
			}
			evalResults[idx] = poolEvalResult{desired: d, err: err}
			if trace != nil {
				outcome := "success"
				if err != nil {
					outcome = "failed"
				}
				trace.recordOperation("trace.scale_check_exec", template, "", "", "scale_check", outcome, traceRecordPayload{
					"pool_dir":       dir,
					"command":        sp.Check,
					"desired":        d,
					"error":          fmt.Sprint(err),
					"duration_ms":    time.Since(started).Milliseconds(),
					"agent_template": template,
					"agent_index":    agentIndex,
				}, "")
			}
		}(j, template, agentName, agentIndex, sp, pw.poolDir, newDemand)
	}
	wg.Wait()

	counts := make([]int, len(pendingPools))
	for j, pw := range pendingPools {
		pr := evalResults[j]
		if pr.err != nil {
			if pw.newDemand {
				fmt.Fprintf(stderr, "buildDesiredState: %v (using new demand=0)\n", pr.err) //nolint:errcheck
			} else {
				fmt.Fprintf(stderr, "buildDesiredState: %v (using min=%d)\n", pr.err, pw.sp.Min) //nolint:errcheck
			}
		}
		counts[j] = pr.desired
	}
	return counts
}

// evaluatePendingPoolsMap is like evaluatePendingPools but returns a map from
// agent qualified name to scale_check count. In bead-backed reconciliation the
// count is additive new demand; legacy no-store callers still use desired
// counts.
func evaluatePendingPoolsMap(
	cfg *config.City,
	pendingPools []poolEvalWork,
	stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) map[string]int {
	counts := evaluatePendingPools(cfg, pendingPools, stderr, trace)
	m := make(map[string]int, len(counts))
	for j, pw := range pendingPools {
		m[cfg.Agents[pw.agentIdx].QualifiedName()] = counts[j]
	}
	return m
}

// buildDesiredState computes the desired session state from config,
// returning sessionName → TemplateParams. This is the canonical path
// for constructing the desired agent set — both reconcilers use it.
//
// When store is non-nil, session names are derived from bead IDs
// ("s-{beadID}") and session beads are auto-created for configured agents
// that don't have them yet. When store is nil, the legacy SessionNameFor
// function is used for backward compatibility.
//
// Performs idempotent side effects on each tick: hook installation,
// ACP route registration, and session bead auto-creation. These are safe
// to repeat because hooks are installed to stable filesystem paths,
// ACP routing is idempotent, and bead creation is deduplicated by template.
func buildDesiredState(
	cityName, cityPath string,
	beaconTime time.Time,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	stderr io.Writer,
) DesiredStateResult {
	var sessionBeads *sessionBeadSnapshot
	if store != nil {
		var err error
		sessionBeads, err = loadSessionBeadSnapshot(store)
		if err != nil {
			fmt.Fprintf(stderr, "buildDesiredState: listing session beads: %v\n", err) //nolint:errcheck
		}
	}
	return buildDesiredStateWithSessionBeads(desiredStateBuildRequest{
		cityName: cityName, cityPath: cityPath, beaconTime: beaconTime,
		cfg: cfg, sp: sp, store: store, sessionBeads: sessionBeads, stderr: stderr,
	})
}

func buildDesiredStateWithSessionBeads(req desiredStateBuildRequest) DesiredStateResult {
	if req.cfg.Workspace.Suspended {
		return DesiredStateResult{}
	}

	b := &desiredStateBuilder{
		req: req, bp: newAgentBuildParams(req.cityName, req.cityPath, req.cfg, req.sp, req.beaconTime, req.store, req.stderr),
		suspendedRigPaths: buildSuspendedRigPaths(req.cfg),
		desired:           make(map[string]TemplateParams),
	}
	b.bp.sessionBeads = req.sessionBeads
	collectPendingPools(b)
	b.scaleCheckCounts = evaluatePendingPoolsMap(req.cfg, b.pendingPools, req.stderr, req.trace)
	collectAssignedWork(b)
	realizePools(b)
	materializeNamedSessions(b)
	baseDesired := cloneDesiredState(b.desired)
	applySessionBeadDesiredOverlay(b.bp, req.cfg, b.desired, b.suspendedRigPaths, req.stderr)
	return desiredStateResult(b, baseDesired)
}

func collectPendingPools(b *desiredStateBuilder) {
	for i := range b.req.cfg.Agents {
		agentCfg := &b.req.cfg.Agents[i]
		if agentCfg.Suspended || !agentCfg.SupportsGenericEphemeralSessions() {
			continue
		}
		if builderAgentInSuspendedRig(b, agentCfg) {
			continue
		}
		sp := scaleParamsFor(agentCfg)
		sp.Check = expandAgentCommandTemplate(b.req.cityPath, b.req.cityName, agentCfg, b.req.cfg.Rigs, "scale_check", sp.Check, b.req.stderr)
		poolDir := agentCommandDir(b.req.cityPath, agentCfg, b.req.cfg.Rigs)
		pending := poolEvalWork{agentIdx: i, sp: sp, poolDir: poolDir, newDemand: b.req.store != nil}
		if !agentBacksNamedSession(b, agentCfg) {
			pending.env = controllerQueryRuntimeEnv(b.req.cityPath, b.req.cfg, agentCfg)
		}
		b.pendingPools = append(b.pendingPools, pending)
	}
}

func agentBacksNamedSession(b *desiredStateBuilder, agentCfg *config.Agent) bool {
	for i := range b.req.cfg.NamedSessions {
		if b.req.cfg.NamedSessions[i].TemplateQualifiedName() == agentCfg.QualifiedName() {
			return true
		}
	}
	return false
}

func builderAgentInSuspendedRig(b *desiredStateBuilder, agentCfg *config.Agent) bool {
	rigName := configuredRigName(b.req.cityPath, agentCfg, b.req.cfg.Rigs)
	return rigName != "" && b.suspendedRigPaths[filepath.Clean(rigRootForName(rigName, b.req.cfg.Rigs))]
}

func collectAssignedWork(b *desiredStateBuilder) {
	if b.req.store == nil {
		return
	}
	b.assignedWorkBeads, b.assignedWorkStores, b.storePartial = collectAssignedWorkBeadsWithStores(
		b.req.cfg, b.req.store, b.req.rigStores, b.suspendedRigPaths,
	)
	if b.storePartial {
		fmt.Fprintf(b.req.stderr, "assignedWorkBeads: PARTIAL — store query failed, drain decisions suppressed\n") //nolint:errcheck
	}
	if len(b.assignedWorkBeads) == 0 {
		fmt.Fprintf(b.req.stderr, "assignedWorkBeads: 0 beads (rigStores=%d)\n", len(b.req.rigStores)) //nolint:errcheck
		return
	}
	fmt.Fprintf(b.req.stderr, "assignedWorkBeads: %d beads found\n", len(b.assignedWorkBeads)) //nolint:errcheck
	for _, wb := range b.assignedWorkBeads {
		fmt.Fprintf(b.req.stderr, "  %s assignee=%s routed=%s status=%s\n", wb.ID, wb.Assignee, wb.Metadata["gc.routed_to"], wb.Status) //nolint:errcheck
	}
}

func realizePools(b *desiredStateBuilder) {
	if b.req.store == nil {
		realizeLegacyPools(b)
		return
	}
	poolDesiredStates := ComputePoolDesiredStatesTraced(
		b.req.cfg, b.assignedWorkBeads, b.req.sessionBeads.Open(), b.scaleCheckCounts, b.req.trace,
	)
	for _, poolState := range poolDesiredStates {
		cfgAgent := findAgentByTemplate(b.req.cfg, poolState.Template)
		if cfgAgent == nil {
			fmt.Fprintf(b.req.stderr, "buildDesiredState: pool %q has demand but no matching agent in config (skipping)\n", poolState.Template) //nolint:errcheck
			continue
		}
		if builderAgentInSuspendedRig(b, cfgAgent) {
			continue
		}
		realizePoolDesiredSessions(b.bp, cfgAgent, poolState, b.desired, b.req.stderr)
	}
}

func realizeLegacyPools(b *desiredStateBuilder) {
	for _, pw := range b.pendingPools {
		desiredCount := b.scaleCheckCounts[b.req.cfg.Agents[pw.agentIdx].QualifiedName()]
		for slot := 1; slot <= desiredCount; slot++ {
			realizeLegacyPoolSlot(b, pw.agentIdx, slot)
		}
	}
}

func realizeLegacyPoolSlot(b *desiredStateBuilder, agentIdx, slot int) {
	agentCfg := &b.req.cfg.Agents[agentIdx]
	name := agentCfg.Name
	if agentCfg.SupportsInstanceExpansion() {
		name = poolInstanceName(agentCfg.Name, slot, agentCfg)
	}
	qualifiedInstance := agentCfg.QualifiedInstanceName(name)
	instanceAgent := deepCopyAgent(agentCfg, name, agentCfg.Dir)
	tp, err := resolveTemplatePrepared(b.bp, &instanceAgent, qualifiedInstance, buildFingerprintExtra(&instanceAgent))
	if err != nil {
		fmt.Fprintf(b.req.stderr, "buildDesiredState: pool instance %q: %v (skipping)\n", qualifiedInstance, err) //nolint:errcheck
		return
	}
	tp.PoolSlot = slot
	setTemplateEnvIdentity(&tp, qualifiedInstance)
	installAgentSideEffects(b.bp, &instanceAgent, tp, b.req.stderr)
	b.desired[tp.SessionName] = tp
}

func materializeNamedSessions(b *desiredStateBuilder) {
	collectNamedSpecs(b)
	b.namedWorkReady = collectNamedWorkDemand(b)
	probeNamedWorkQueries(b)
	materializeNamedSpecs(b)
}

func collectNamedSpecs(b *desiredStateBuilder) {
	b.namedSpecs = make(map[string]namedSessionSpec)
	for i := range b.req.cfg.NamedSessions {
		identity := b.req.cfg.NamedSessions[i].QualifiedName()
		spec, ok := findNamedSessionSpec(b.req.cfg, b.req.cityName, identity)
		if !ok || spec.Agent.Suspended || builderAgentInSuspendedRig(b, spec.Agent) {
			continue
		}
		b.namedSpecs[identity] = spec
	}
}

func collectNamedWorkDemand(b *desiredStateBuilder) map[string]bool {
	ready := make(map[string]bool, len(b.namedSpecs))
	for identity, spec := range b.namedSpecs {
		for _, wb := range b.assignedWorkBeads {
			if wb.Status != "open" && wb.Status != "in_progress" {
				continue
			}
			assignee := strings.TrimSpace(wb.Assignee)
			if !namedSessionAssigneeMatchesSpec(spec, identity, assignee) {
				continue
			}
			fmt.Fprintf(b.req.stderr, "namedWorkReady: %s matched by bead %s (assignee=%s status=%s)\n", identity, wb.ID, assignee, wb.Status) //nolint:errcheck
			ready[identity] = true
			break
		}
	}
	if len(b.assignedWorkBeads) > 0 {
		fmt.Fprintf(b.req.stderr, "namedWorkReady: %d assigned beads, %d named specs, ready=%v\n", len(b.assignedWorkBeads), len(b.namedSpecs), ready) //nolint:errcheck
	}
	return ready
}

func probeNamedWorkQueries(b *desiredStateBuilder) {
	for identity, spec := range b.namedSpecs {
		if spec.Mode == "always" || b.namedWorkReady[identity] || !namedSessionAllowsControllerWorkQuery(b.req.cityPath, b.req.cfg, spec) {
			continue
		}
		wq := spec.Agent.EffectiveWorkQuery()
		if wq == "" {
			continue
		}
		wq = expandAgentCommandTemplate(b.req.cityPath, b.req.cityName, spec.Agent, b.req.cfg.Rigs, "work_query", wq, b.req.stderr)
		dir := agentCommandDir(b.req.cityPath, spec.Agent, b.req.cfg.Rigs)
		probeEnv := controllerQueryRuntimeEnv(b.req.cityPath, b.req.cfg, spec.Agent)
		out, err := shellScaleCheck(prefixShellEnv(controllerQueryPrefixEnv(probeEnv), wq), dir, probeEnv)
		if err == nil && workQueryHasReadyWork(strings.TrimSpace(out)) {
			b.namedWorkReady[identity] = true
		}
	}
}

func materializeNamedSpecs(b *desiredStateBuilder) {
	for identity, spec := range b.namedSpecs {
		canonicalBead, hasCanonical := findCanonicalNamedSessionBead(b.bp.sessionBeads, spec)
		if !hasCanonical {
			if _, conflict := findNamedSessionConflict(b.bp.sessionBeads, spec); conflict {
				continue
			}
		}
		if spec.Mode != "always" && !hasCanonical && !b.namedWorkReady[identity] {
			continue
		}
		materializeNamedSpec(b, identity, spec, canonicalBead, hasCanonical)
	}
}

func materializeNamedSpec(b *desiredStateBuilder, identity string, spec namedSessionSpec, canonicalBead beads.Bead, hasCanonical bool) {
	tp, err := resolveTemplatePrepared(b.bp, spec.Agent, identity, buildFingerprintExtra(spec.Agent))
	if err != nil {
		fmt.Fprintf(b.req.stderr, "buildDesiredState: named session %q: %v (skipping)\n", identity, err) //nolint:errcheck
		return
	}
	tp.Alias = identity
	tp.TemplateName = namedSessionBackingTemplate(spec)
	tp.InstanceName = identity
	tp.ConfiguredNamedIdentity = identity
	tp.ConfiguredNamedMode = spec.Mode
	if tp.Env == nil {
		tp.Env = make(map[string]string)
	}
	tp.Env["GC_TEMPLATE"] = namedSessionBackingTemplate(spec)
	tp.Env["GC_ALIAS"] = identity
	tp.Env["GC_AGENT"] = identity
	tp.Env["GC_SESSION_ORIGIN"] = "named"
	if hasCanonical {
		if sn := strings.TrimSpace(canonicalBead.Metadata["session_name"]); sn != "" {
			tp.SessionName = sn
		}
	}
	installAgentSideEffects(b.bp, spec.Agent, tp, b.req.stderr)
	b.desired[tp.SessionName] = tp
}

func desiredStateResult(b *desiredStateBuilder, baseDesired map[string]TemplateParams) DesiredStateResult {
	return DesiredStateResult{
		State: b.desired, BaseState: baseDesired, ScaleCheckCounts: b.scaleCheckCounts,
		AssignedWorkBeads: b.assignedWorkBeads, AssignedWorkStores: b.assignedWorkStores,
		NamedSessionDemand: b.namedWorkReady, StoreQueryPartial: b.storePartial,
		BeaconTime: b.req.beaconTime,
	}
}

func buildSuspendedRigPaths(cfg *config.City) map[string]bool {
	if cfg == nil || len(cfg.Rigs) == 0 {
		return nil
	}
	suspendedRigPaths := make(map[string]bool)
	for _, r := range cfg.Rigs {
		if r.Suspended {
			suspendedRigPaths[filepath.Clean(r.Path)] = true
		}
	}
	return suspendedRigPaths
}

func cloneDesiredState(src map[string]TemplateParams) map[string]TemplateParams {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]TemplateParams, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func applySessionBeadDesiredOverlay(
	bp *agentBuildParams,
	cfg *config.City,
	desired map[string]TemplateParams,
	suspendedRigPaths map[string]bool,
	stderr io.Writer,
) {
	realizedRoots := discoverSessionBeadsWithRoots(bp, cfg, desired, suspendedRigPaths, stderr)
	realizeDependencyFloors(bp, cfg, desired, realizedRoots, suspendedRigPaths, stderr)
}

func refreshDesiredStateWithSessionBeads(
	result DesiredStateResult,
	cityName, cityPath string,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	sessionBeads *sessionBeadSnapshot,
	stderr io.Writer,
) DesiredStateResult {
	if cfg == nil || sessionBeads == nil {
		return result
	}

	base := result.BaseState
	if len(base) == 0 {
		base = result.State
	}
	refreshed := result
	refreshed.State = cloneDesiredState(base)
	if refreshed.State == nil {
		refreshed.State = make(map[string]TemplateParams)
	}

	bp := newAgentBuildParams(cityName, cityPath, cfg, sp, result.BeaconTime, store, stderr)
	bp.sessionBeads = sessionBeads
	applySessionBeadDesiredOverlay(bp, cfg, refreshed.State, buildSuspendedRigPaths(cfg), stderr)
	return refreshed
}

// collectAssignedWorkBeads queries each store (city + rigs) for actionable
// assigned work. It includes in-progress assigned work plus open assigned
// work that is actually ready. Routed-but-unassigned pool queue work is
// intentionally excluded here, except stranded in-progress pool work with no
// assignee is included so reconciliation can reopen it for normal claiming.
func collectAssignedWorkBeads(
	cfg *config.City,
	cityStore beads.Store,
) ([]beads.Bead, bool) {
	result, _, partial := collectAssignedWorkBeadsWithStores(cfg, cityStore, nil, nil)
	return result, partial
}

func collectAssignedWorkBeadsWithStores(
	cfg *config.City,
	cityStore beads.Store,
	rigStores map[string]beads.Store,
	suspendedRigPaths map[string]bool,
) ([]beads.Bead, []beads.Store, bool) {
	// Use CachingStore-wrapped stores. Creating raw bdStoreForCity per rig
	// spawns bd subprocesses on every tick, saturating dolt.
	stores := []beads.Store{cityStore}
	for _, rig := range cfg.Rigs {
		if suspendedRigPaths[filepath.Clean(rig.Path)] {
			continue
		}
		if s, ok := rigStores[rig.Name]; ok {
			stores = append(stores, s)
		}
	}

	var result []beads.Bead
	var resultStores []beads.Store
	var partial bool
	for _, s := range stores {
		seen := make(map[string]struct{})
		// In-progress beads with an assignee (active work), plus stranded
		// unassigned pool work that needs to be reopened.
		if inProgress, err := s.List(beads.ListQuery{Status: "in_progress", Live: true}); err == nil {
			appendInProgressWorkUnique(cfg, &result, &resultStores, inProgress, seen, s)
		} else {
			log.Printf("collectAssignedWorkBeads: List(in_progress) failed: %v", err)
			partial = true
		}
		// Ready beads with an assignee (queued direct handoff work that is
		// actually runnable, not merely open). This is a lifecycle gate, so
		// bypass the cache when a CachingStore wrapper is present.
		if ready, err := beads.ReadyLive(s); err == nil {
			appendAssignedUnique(&result, &resultStores, ready, seen, s)
		} else {
			log.Printf("collectAssignedWorkBeads: Ready() failed: %v", err)
			partial = true
		}
	}
	return result, resultStores, partial
}

// mergeNamedSessionDemand ensures that named-session assignee demand is
// reflected in poolDesired so downstream consumers (sessionWithinDesiredConfig,
// WakeConfig decisions) recognize the session as config-eligible. Without this,
// a bead with Assignee=identity but no gc.routed_to would materialize the
// session (via namedWorkReady) but leave poolDesired at 0, causing the
// reconciler to treat it as having no config demand.
func mergeNamedSessionDemand(poolDesired map[string]int, namedDemand map[string]bool, cfg *config.City) {
	for identity, ready := range namedDemand {
		if !ready {
			continue
		}
		// Resolve the identity to its backing agent template. cityName is
		// intentionally empty — we only need spec.Agent.QualifiedName(),
		// not spec.SessionName.
		spec, ok := findNamedSessionSpec(cfg, "", identity)
		if !ok {
			continue
		}
		template := spec.Agent.QualifiedName()
		if poolDesired[template] < 1 {
			poolDesired[template] = 1
		}
	}
}

func appendInProgressWorkUnique(cfg *config.City, dst *[]beads.Bead, stores *[]beads.Store, beadList []beads.Bead, seen map[string]struct{}, store beads.Store) {
	for _, b := range beadList {
		if strings.TrimSpace(b.Assignee) == "" && !isRecoverableUnassignedInProgressPoolWork(cfg, b) {
			continue
		}
		appendWorkUnique(dst, stores, b, seen, store)
	}
}

func appendAssignedUnique(dst *[]beads.Bead, stores *[]beads.Store, beadList []beads.Bead, seen map[string]struct{}, store beads.Store) {
	for _, b := range beadList {
		if strings.TrimSpace(b.Assignee) == "" {
			continue
		}
		appendWorkUnique(dst, stores, b, seen, store)
	}
}

func appendWorkUnique(dst *[]beads.Bead, stores *[]beads.Store, b beads.Bead, seen map[string]struct{}, store beads.Store) {
	// Session beads are not actionable work — filter them at the source
	// so all consumers see only real tasks. Message beads are NOT filtered
	// here because they represent mail that should wake/materialize sessions;
	// idle nudge filters messages locally since mail nudging is handled
	// separately by the mail system.
	if b.Type == sessionBeadType {
		return
	}
	if _, ok := seen[b.ID]; ok {
		return
	}
	seen[b.ID] = struct{}{}
	*dst = append(*dst, b)
	if stores != nil {
		*stores = append(*stores, store)
	}
}

func controlDispatcherOnlyConfig(cfg *config.City) *config.City {
	if cfg == nil {
		return nil
	}
	// Include every configured control-dispatcher so standalone mode can
	// recover rig-scoped dispatcher instances as well as the city one.
	var agents []config.Agent
	for _, agentCfg := range cfg.Agents {
		if agentCfg.Name == config.ControlDispatcherAgentName {
			agents = append(agents, agentCfg)
		}
	}
	if len(agents) == 0 {
		return nil
	}
	cfgCopy := *cfg
	cfgCopy.Agents = agents
	return &cfgCopy
}

// discoverSessionBeads queries the store for open session beads that are
// not already in the desired state and adds them. This enables "gc session
// new" to create a bead that the reconciler then starts.
func discoverSessionBeads(
	bp *agentBuildParams,
	cfg *config.City,
	desired map[string]TemplateParams,
	stderr io.Writer,
) {
	discoverSessionBeadsWithRoots(bp, cfg, desired, nil, stderr)
}

func discoverSessionBeadsWithRoots(
	bp *agentBuildParams,
	cfg *config.City,
	desired map[string]TemplateParams,
	suspendedRigPaths map[string]bool,
	stderr io.Writer,
) map[string]bool {
	sessionBeads := discoverySessionBeads(bp, stderr)
	if sessionBeads == nil {
		return nil
	}
	roots := make(map[string]bool)
	for _, b := range sessionBeads.Open() {
		candidate, ok := sessionBeadCandidate(b, bp.cityPath, cfg, desired, suspendedRigPaths)
		if !ok {
			continue
		}
		roots[candidate.template] = true
		if !sessionBeadShouldBeDesired(candidate, desired) {
			continue
		}
		tp, ok := resolveDiscoveredSessionBead(discoveredSessionBeadContext{
			bp: bp, cfg: cfg, stderr: stderr,
		}, candidate)
		if ok {
			desired[candidate.sessionName] = tp
		}
	}
	return roots
}

type discoveredSessionBead struct {
	bead        beads.Bead
	sessionName string
	template    string
	cfgAgent    *config.Agent
}

type discoveredSessionBeadContext struct {
	bp     *agentBuildParams
	cfg    *config.City
	stderr io.Writer
}

func discoverySessionBeads(bp *agentBuildParams, stderr io.Writer) *sessionBeadSnapshot {
	if bp.sessionBeads != nil || bp.beadStore == nil {
		return bp.sessionBeads
	}
	sessionBeads, err := loadSessionBeadSnapshot(bp.beadStore)
	if err != nil {
		fmt.Fprintf(stderr, "buildDesiredState: listing session beads: %v\n", err) //nolint:errcheck
		return nil
	}
	return sessionBeads
}

func sessionBeadCandidate(
	b beads.Bead,
	cityPath string,
	cfg *config.City,
	desired map[string]TemplateParams,
	suspendedRigPaths map[string]bool,
) (discoveredSessionBead, bool) {
	if b.Status == "closed" {
		return discoveredSessionBead{}, false
	}
	sn := b.Metadata["session_name"]
	if sn == "" {
		return discoveredSessionBead{}, false
	}
	if _, exists := desired[sn]; exists {
		return discoveredSessionBead{}, false
	}
	template := b.Metadata["template"]
	if template == "" {
		template = b.Metadata["common_name"]
	}
	if template == "" {
		return discoveredSessionBead{}, false
	}
	cfgAgent := findAgentByTemplate(cfg, template)
	if cfgAgent == nil || agentInSuspendedRig(cityPath, cfgAgent, cfg.Rigs, suspendedRigPaths) {
		return discoveredSessionBead{}, false
	}
	return discoveredSessionBead{bead: b, sessionName: sn, template: template, cfgAgent: cfgAgent}, true
}

func sessionBeadShouldBeDesired(candidate discoveredSessionBead, desired map[string]TemplateParams) bool {
	b := candidate.bead
	if discoveredSessionBeadIsLeaked(b, desired, candidate.template) {
		return false
	}
	if !isEphemeralSessionBeadForAgent(b, candidate.cfgAgent) {
		return true
	}
	return ephemeralSessionBeadShouldBeDesired(candidate, desired)
}

func discoveredSessionBeadIsLeaked(b beads.Bead, desired map[string]TemplateParams, template string) bool {
	return !isManualSessionBead(b) && !isNamedSessionBead(b) && !isPoolManagedSessionBead(b) && desiredHasConfiguredNamedTemplate(desired, template)
}

func ephemeralSessionBeadShouldBeDesired(candidate discoveredSessionBead, desired map[string]TemplateParams) bool {
	b := candidate.bead
	manualSession := isManualSessionBeadForAgent(b, candidate.cfgAgent)
	creating := b.Metadata["state"] == "creating"
	pendingCreate := isPendingPoolCreate(b)
	if isPoolManagedSessionBead(b) && !manualSession && !isNamedSessionBead(b) && !creating && !pendingCreate {
		return false
	}
	return manualSession || desiredHasTemplate(desired, candidate.template) || pendingCreate
}

func resolveDiscoveredSessionBead(ctx discoveredSessionBeadContext, candidate discoveredSessionBead) (TemplateParams, bool) {
	b := candidate.bead
	resolveAgent, sessionQualifiedName := discoveredSessionIdentity(ctx.bp, candidate)
	tp, err := resolveTemplateForSessionBead(ctx.bp, resolveAgent, sessionQualifiedName, buildFingerprintExtra(resolveAgent), b)
	if err != nil {
		fmt.Fprintf(ctx.stderr, "buildDesiredState: bead %s template %q: %v (skipping)\n", b.ID, candidate.template, err) //nolint:errcheck
		return TemplateParams{}, false
	}
	applyDiscoveredSessionMetadata(&tp, candidate, sessionQualifiedName)
	installAgentSideEffects(ctx.bp, candidate.cfgAgent, tp, ctx.stderr)
	return tp, true
}

func discoveredSessionIdentity(bp *agentBuildParams, candidate discoveredSessionBead) (*config.Agent, string) {
	if isManualSessionBeadForAgent(candidate.bead, candidate.cfgAgent) {
		name := sessionBeadQualifiedName(bp.cityPath, candidate.cfgAgent, bp.rigs, candidate.bead)
		return sessionBeadConfigAgent(candidate.cfgAgent, name), name
	}
	return canonicalSessionIdentity(candidate.cfgAgent, candidate.bead)
}

func applyDiscoveredSessionMetadata(tp *TemplateParams, candidate discoveredSessionBead, sessionQualifiedName string) {
	b := candidate.bead
	tp.ManualSession = isManualSessionBeadForAgent(b, candidate.cfgAgent)
	if tp.ManualSession {
		if manualAlias := strings.TrimSpace(b.Metadata["alias"]); manualAlias != "" {
			tp.Alias = manualAlias
		}
	}
	if !isEphemeralSessionBeadForAgent(b, candidate.cfgAgent) {
		return
	}
	if !tp.ManualSession || strings.TrimSpace(b.Metadata["alias"]) == "" {
		tp.Alias = ""
	}
	if tp.ManualSession && sessionQualifiedName != "" {
		tp.InstanceName = sessionQualifiedName
		return
	}
	tp.InstanceName = candidate.sessionName
}

func isPendingPoolCreate(b beads.Bead) bool {
	if !isPoolManagedSessionBead(b) || strings.TrimSpace(b.Metadata["pending_create_claim"]) != boolMetadata(true) {
		return false
	}
	if strings.TrimSpace(b.Metadata["state"]) != "creating" {
		return false
	}
	return true
}

func realizeDependencyFloors(
	bp *agentBuildParams,
	cfg *config.City,
	desired map[string]TemplateParams,
	roots map[string]bool,
	suspendedRigPaths map[string]bool,
	stderr io.Writer,
) {
	if cfg == nil || len(roots) == 0 {
		return
	}
	visitor := dependencyFloorVisitor{
		bp: bp, cfg: cfg, desired: desired, suspendedRigPaths: suspendedRigPaths,
		stderr: stderr, visited: make(map[string]bool),
	}
	for template := range roots {
		visitor.visit(template)
	}
}

type dependencyFloorVisitor struct {
	bp                *agentBuildParams
	cfg               *config.City
	desired           map[string]TemplateParams
	suspendedRigPaths map[string]bool
	stderr            io.Writer
	visited           map[string]bool
}

func (v *dependencyFloorVisitor) visit(template string) {
	if template == "" || v.visited[template] {
		return
	}
	v.visited[template] = true
	agent := findAgentByTemplate(v.cfg, template)
	if agent == nil {
		return
	}
	for _, dep := range agent.DependsOn {
		depAgent := findAgentByTemplate(v.cfg, dep)
		if depAgent == nil || depAgent.Suspended {
			continue
		}
		if agentInSuspendedRig(v.bp.cityPath, depAgent, v.cfg.Rigs, v.suspendedRigPaths) {
			continue
		}
		ensureDependencyOnlyTemplate(v.bp, depAgent, v.desired, v.stderr)
		v.visit(dep)
	}
}

func ensureDependencyOnlyTemplate(
	bp *agentBuildParams,
	cfgAgent *config.Agent,
	desired map[string]TemplateParams,
	stderr io.Writer,
) {
	if cfgAgent == nil || !cfgAgent.SupportsGenericEphemeralSessions() || desiredHasTemplate(desired, cfgAgent.QualifiedName()) {
		return
	}

	if bp.beadStore == nil {
		ensureDependencyOnlyTemplateWithoutStore(bp, cfgAgent, desired, stderr)
		return
	}
	ensureDependencyOnlyTemplateWithStore(bp, cfgAgent, desired, stderr)
}

func ensureDependencyOnlyTemplateWithoutStore(bp *agentBuildParams, cfgAgent *config.Agent, desired map[string]TemplateParams, stderr io.Writer) {
	name := cfgAgent.Name
	if cfgAgent.SupportsInstanceExpansion() {
		name = poolInstanceName(cfgAgent.Name, 1, cfgAgent)
	}
	qualifiedInstance := cfgAgent.QualifiedInstanceName(name)
	instanceAgent := deepCopyAgent(cfgAgent, name, cfgAgent.Dir)
	fpExtra := buildFingerprintExtra(&instanceAgent)
	tp, err := resolveTemplatePrepared(bp, &instanceAgent, qualifiedInstance, fpExtra)
	if err != nil {
		fmt.Fprintf(stderr, "buildDesiredState: dependency floor %q: %v (skipping)\n", qualifiedInstance, err) //nolint:errcheck
		return
	}
	tp.DependencyOnly = true
	setTemplateEnvIdentity(&tp, qualifiedInstance)
	installAgentSideEffects(bp, &instanceAgent, tp, stderr)
	desired[tp.SessionName] = tp
}

func ensureDependencyOnlyTemplateWithStore(bp *agentBuildParams, cfgAgent *config.Agent, desired map[string]TemplateParams, stderr io.Writer) {

	// Bead selection keys off the configured base template, not the pool-
	// instance form, because normalizedSessionTemplate reads the bead's
	// "template" metadata which is always the base.
	qualifiedName := cfgAgent.QualifiedName()
	sessionBead, err := selectOrCreateDependencyPoolSessionBead(bp, cfgAgent, qualifiedName)
	if err != nil {
		fmt.Fprintf(stderr, "buildDesiredState: dependency floor %q: %v (skipping)\n", qualifiedName, err) //nolint:errcheck
		return
	}
	// Env/fingerprint resolution, on the other hand, must use the pool-
	// instance identity so this store-backed path agrees with both the
	// no-store dependency-floor path above and realizePoolDesiredSessions.
	// Otherwise GC_ALIAS would be the base "rig/dog" here and "rig/dog-1"
	// on the realize path, oscillating across ticks and triggering the
	// reconciler's config-drift drain on the live dependency-floor session.
	resolveAgent, resolveQN := canonicalSessionIdentity(cfgAgent, sessionBead)
	// Dep-floor slot-1 fallback. The guard triggers when the helper returned
	// the BASE form — meaning no pool_slot was stamped yet. Keying off
	// resolveQN (a stable value) rather than pointer identity keeps the
	// fallback correct if the helper ever normalizes fields into a copy of
	// the base agent. The !isNamedSessionBead guard is defensive:
	// selectOrCreateDependencyPoolSessionBead already filters named beads
	// (dependency_only beads are never named), but the guard keeps intent
	// explicit so a future change that relaxes that filter can't silently
	// overwrite a named identity with "rig/<agent>-1".
	if cfgAgent.SupportsInstanceExpansion() && resolveQN == cfgAgent.QualifiedName() && !isNamedSessionBead(sessionBead) {
		// No pool_slot stamp yet on this freshly-created dep-floor bead.
		// Default to slot 1, mirroring the no-store path above.
		instanceName := poolInstanceName(cfgAgent.Name, 1, cfgAgent)
		qualifiedInstance := cfgAgent.QualifiedInstanceName(instanceName)
		instanceAgent := deepCopyAgent(cfgAgent, instanceName, cfgAgent.Dir)
		resolveAgent = &instanceAgent
		resolveQN = qualifiedInstance
	}
	fpExtra := buildFingerprintExtra(resolveAgent)
	tp, err := resolveTemplateForSessionBead(bp, resolveAgent, resolveQN, fpExtra, sessionBead)
	if err != nil {
		fmt.Fprintf(stderr, "buildDesiredState: dependency floor %q: %v (skipping)\n", qualifiedName, err) //nolint:errcheck
		return
	}
	tp.Alias = ""
	tp.InstanceName = sessionBead.Metadata["session_name"]
	tp.DependencyOnly = true
	installAgentSideEffects(bp, resolveAgent, tp, stderr)
	desired[tp.SessionName] = tp
}

func desiredHasTemplate(desired map[string]TemplateParams, template string) bool {
	for _, existing := range desired {
		if existing.TemplateName == template {
			return true
		}
	}
	return false
}

func desiredHasConfiguredNamedTemplate(desired map[string]TemplateParams, template string) bool {
	for _, existing := range desired {
		if existing.TemplateName == template && strings.TrimSpace(existing.ConfiguredNamedIdentity) != "" {
			return true
		}
	}
	return false
}

func realizePoolDesiredSessions(
	bp *agentBuildParams,
	cfgAgent *config.Agent,
	poolState PoolDesiredState,
	desired map[string]TemplateParams,
	stderr io.Writer,
) {
	qualifiedName := cfgAgent.QualifiedName()
	used := make(map[string]bool)
	usedSlots := make(map[int]bool)
	for _, request := range poolState.Requests {
		var prefer *beads.Bead
		if request.SessionBeadID != "" {
			if bead, ok := findOpenSessionBeadByID(bp.sessionBeads, request.SessionBeadID); ok {
				prefer = &bead
			}
		}
		sessionBead, err := selectOrCreatePoolSessionBead(bp, qualifiedName, prefer, used)
		if err != nil {
			fmt.Fprintf(stderr, "buildDesiredState: pool %q request: %v (skipping)\n", qualifiedName, err) //nolint:errcheck
			continue
		}
		if used[sessionBead.ID] {
			continue
		}
		used[sessionBead.ID] = true
		slot := claimPoolSlot(cfgAgent, sessionBead, usedSlots)
		instanceName := poolInstanceName(cfgAgent.Name, slot, cfgAgent)
		qualifiedInstance := cfgAgent.QualifiedInstanceName(instanceName)
		instanceAgent := deepCopyAgent(cfgAgent, instanceName, cfgAgent.Dir)
		fpExtra := buildFingerprintExtra(&instanceAgent)
		tp, err := resolveTemplateForSessionBead(bp, &instanceAgent, qualifiedInstance, fpExtra, sessionBead)
		if err != nil {
			fmt.Fprintf(stderr, "buildDesiredState: pool %q session %s: %v (skipping)\n", qualifiedName, sessionBead.ID, err) //nolint:errcheck
			continue
		}
		tp.Alias = qualifiedInstance
		tp.InstanceName = qualifiedInstance
		tp.PoolSlot = slot
		setTemplateEnvIdentity(&tp, qualifiedInstance)
		installAgentSideEffects(bp, &instanceAgent, tp, stderr)
		desired[tp.SessionName] = tp
	}
}

func setTemplateEnvIdentity(tp *TemplateParams, identity string) {
	if tp == nil || identity == "" {
		return
	}
	if tp.Env == nil {
		tp.Env = make(map[string]string)
	}
	// Stamp every agent-facing ownership channel with the same runtime identity.
	// BEADS_ACTOR is what `bd update --claim` writes into work.Assignee; leaving
	// it on the sanitized tmux session name (bd__dog-<beadID>) while GC_ALIAS
	// carries the stable pool identity (bd.dog-1) is the #5048 stranding:
	// claims land under a form later respawns no longer export.
	tp.Env["GC_AGENT"] = identity
	tp.Env["GC_ALIAS"] = identity
	tp.Env["BEADS_ACTOR"] = identity
	tp.EnvIdentityStamped = true
}

func resolveTemplateForSessionBead(
	bp *agentBuildParams,
	cfgAgent *config.Agent,
	qualifiedName string,
	fpExtra map[string]string,
	sessionBead beads.Bead,
) (TemplateParams, error) {
	local := *bp
	local.beadNames = map[string]string{qualifiedName: sessionBead.Metadata["session_name"]}
	return resolveTemplatePrepared(&local, cfgAgent, qualifiedName, fpExtra)
}

// canonicalSessionIdentity returns the agent and qualified name to use when
// resolving a pool-managed session bead through resolveTemplate /
// resolveTemplateForSessionBead. Scoped to the pool case on purpose:
// realizePoolDesiredSessions uses a deep-copied instance agent +
// qualifiedInstance, and this helper is what makes the other pool-backed
// paths (rediscovery, store-backed dependency-floor) agree. GC_ALIAS and
// FingerprintExtra are part of CoreFingerprint, so divergent shapes across
// ticks trip the reconciler's config-drift drain.
//
// Named beads are deliberately NOT canonicalized here. The named-session
// TemplateParams contract (ConfiguredNamedIdentity/Mode, GC_SESSION_ORIGIN,
// canonical session_name, ...) is authored by the main named-session loop
// and reconstructNamedSessionTemplateParams; rewriting only the (agent,
// qualifiedName) pair in rediscovery while leaving the rest of the shape
// as plain ephemeral would produce a partially-named TemplateParams that
// downstream consumers don't expect. The Env-side drift that named beads
// can still exhibit across rediscovery vs. the named-session loop is a
// separate fix — the accompanying PR explicitly scopes it out.
//
// Rules:
//   - Named bead → (cfgAgent, cfgAgent.QualifiedName()). Identical to the
//     pre-change rediscovery shape so named-bead handling is unchanged.
//   - Non-expanding agent → (cfgAgent, cfgAgent.QualifiedName()).
//   - Instance-expanding agent with a stamped pool_slot → (deepCopyAgent
//     at that slot, qualifiedInstance). Matches realizePoolDesiredSessions.
//   - Instance-expanding agent without a slot stamp → (cfgAgent,
//     cfgAgent.QualifiedName()); realize will claim and stamp later.
func canonicalSessionIdentity(cfgAgent *config.Agent, bead beads.Bead) (*config.Agent, string) {
	if cfgAgent == nil {
		return nil, ""
	}
	if isNamedSessionBead(bead) {
		return cfgAgent, cfgAgent.QualifiedName()
	}
	if !cfgAgent.SupportsInstanceExpansion() {
		return cfgAgent, cfgAgent.QualifiedName()
	}
	slot := existingPoolSlot(cfgAgent, bead)
	if slot <= 0 {
		return cfgAgent, cfgAgent.QualifiedName()
	}
	instanceName := poolInstanceName(cfgAgent.Name, slot, cfgAgent)
	qualifiedInstance := cfgAgent.QualifiedInstanceName(instanceName)
	instanceAgent := deepCopyAgent(cfgAgent, instanceName, cfgAgent.Dir)
	return &instanceAgent, qualifiedInstance
}

func sessionBeadQualifiedName(cityPath string, cfgAgent *config.Agent, rigs []config.Rig, sessionBead beads.Bead) string {
	if cfgAgent == nil {
		return ""
	}
	persistedAgentName := normalizeSessionBeadQualifiedName(cfgAgent, sessionBeadAgentName(sessionBead))
	if persistedAgentName != "" {
		if !cfgAgent.SupportsMultipleSessions() || persistedAgentName != cfgAgent.QualifiedName() {
			return persistedAgentName
		}
	}
	explicitName := sessionBeadExplicitName(cfgAgent, sessionBead, persistedAgentName)
	qualifiedName := workdirutil.SessionQualifiedName(
		cityPath,
		*cfgAgent,
		rigs,
		strings.TrimSpace(sessionBead.Metadata["alias"]),
		explicitName,
	)
	if qualifiedName != "" {
		return qualifiedName
	}
	return cfgAgent.QualifiedName()
}

func sessionBeadExplicitName(cfgAgent *config.Agent, sessionBead beads.Bead, persistedAgentName string) string {
	if strings.TrimSpace(sessionBead.Metadata["session_name_explicit"]) == boolMetadata(true) {
		return strings.TrimSpace(sessionBead.Metadata["session_name"])
	}
	if strings.TrimSpace(sessionBead.Metadata["alias"]) != "" || !cfgAgent.SupportsMultipleSessions() {
		return ""
	}
	if persistedAgentName == cfgAgent.QualifiedName() || persistedAgentName == "" {
		return strings.TrimSpace(sessionBead.Metadata["session_name"])
	}
	return ""
}

func normalizeSessionBeadQualifiedName(cfgAgent *config.Agent, identity string) string {
	if cfgAgent == nil {
		return strings.TrimSpace(identity)
	}
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return ""
	}
	if identity == cfgAgent.QualifiedName() || strings.Contains(identity, "/") {
		return identity
	}
	if cfgAgent.BindingName != "" && strings.HasPrefix(identity, cfgAgent.BindingName+".") {
		return identity
	}
	return cfgAgent.QualifiedInstanceName(identity)
}

func sessionBeadConfigAgent(cfgAgent *config.Agent, qualifiedName string) *config.Agent {
	if cfgAgent == nil || !cfgAgent.SupportsMultipleSessions() || strings.TrimSpace(qualifiedName) == "" || qualifiedName == cfgAgent.QualifiedName() {
		return cfgAgent
	}
	localName := strings.TrimSpace(qualifiedName)
	if cfgAgent.Dir != "" {
		localName = strings.TrimPrefix(localName, cfgAgent.Dir+"/")
	}
	if cfgAgent.BindingName != "" {
		localName = strings.TrimPrefix(localName, cfgAgent.BindingName+".")
	}
	instanceAgent := deepCopyAgent(cfgAgent, localName, cfgAgent.Dir)
	return &instanceAgent
}

func claimPoolSlot(cfgAgent *config.Agent, sessionBead beads.Bead, used map[int]bool) int {
	if slot := existingPoolSlot(cfgAgent, sessionBead); slot > 0 && !used[slot] {
		used[slot] = true
		return slot
	}
	for slot := 1; ; slot++ {
		if used[slot] {
			continue
		}
		used[slot] = true
		return slot
	}
}

func existingPoolSlot(cfgAgent *config.Agent, sessionBead beads.Bead) int {
	if slot := poolSlotFromMetadata(sessionBead); slot > 0 {
		return slot
	}
	agentName := strings.TrimSpace(sessionBeadAgentName(sessionBead))
	if agentName == "" || cfgAgent == nil {
		return 0
	}
	return poolSlotFromAgentName(cfgAgent, agentName)
}

func poolSlotFromMetadata(sessionBead beads.Bead) int {
	if sessionBead.Metadata["pool_slot"] == "" {
		return 0
	}
	slot, err := strconv.Atoi(strings.TrimSpace(sessionBead.Metadata["pool_slot"]))
	if err != nil || slot <= 0 {
		return 0
	}
	return slot
}

func poolSlotFromAgentName(cfgAgent *config.Agent, agentName string) int {
	if slot := resolvePoolSlot(agentName, cfgAgent.QualifiedName()); slot > 0 {
		return slot
	}
	if slot := resolvePoolSlot(agentName, cfgAgent.Name); slot > 0 {
		return slot
	}
	for idx, themed := range cfgAgent.NamepoolNames {
		if strings.TrimSpace(themed) == agentName {
			return idx + 1
		}
		if cfgAgent.Dir != "" && strings.TrimSpace(cfgAgent.QualifiedInstanceName(themed)) == agentName {
			return idx + 1
		}
	}
	return 0
}

func findOpenSessionBeadByID(sessionBeads *sessionBeadSnapshot, id string) (beads.Bead, bool) {
	if sessionBeads == nil || id == "" {
		return beads.Bead{}, false
	}
	for _, bead := range sessionBeads.Open() {
		if bead.ID == id {
			return bead, true
		}
	}
	return beads.Bead{}, false
}

func selectOrCreatePoolSessionBead(
	bp *agentBuildParams,
	template string,
	preferred *beads.Bead,
	used map[string]bool,
) (beads.Bead, error) {
	cfgAgent := findAgentByTemplate(&config.City{Agents: bp.agents}, template)
	// Resume tier: reuse the session that has in-progress work assigned.
	if preferred != nil && preferred.ID != "" && !used[preferred.ID] {
		return *preferred, nil
	}
	// Reuse an existing active/creating session bead. Skip drained, closed,
	// and asleep — asleep ephemerals are not restarted; a fresh session is
	// created instead. The reconciler closes orphaned asleep beads.
	for _, bead := range bp.sessionBeads.Open() {
		if poolSessionBeadMatches(bead, cfgAgent, template, bp, used) {
			return bead, nil
		}
	}
	return createPoolSessionBead(bp.beadStore, template, bp.sessionBeads)
}

func poolSessionBeadMatches(bead beads.Bead, cfgAgent *config.Agent, template string, bp *agentBuildParams, used map[string]bool) bool {
	if bead.Status == "closed" || isDrainedSessionBead(bead) || bead.Metadata["state"] == "asleep" {
		return false
	}
	if isManualSessionBeadForAgent(bead, cfgAgent) || isNamedSessionBead(bead) || used[bead.ID] {
		return false
	}
	if normalizedSessionTemplate(bead, &config.City{Agents: bp.agents}) != template {
		return false
	}
	return strings.TrimSpace(bead.Metadata["session_name"]) != ""
}

func selectOrCreateDependencyPoolSessionBead(
	bp *agentBuildParams,
	_ *config.Agent,
	template string,
) (beads.Bead, error) {
	for _, bead := range bp.sessionBeads.Open() {
		if bead.Status == "closed" || isManualSessionBead(bead) {
			continue
		}
		if isDrainedSessionBead(bead) {
			continue
		}
		if isNamedSessionBead(bead) {
			continue
		}
		if bead.Metadata["dependency_only"] != boolMetadata(true) {
			continue
		}
		if normalizedSessionTemplate(bead, &config.City{Agents: bp.agents}) != template {
			continue
		}
		if desiredName := strings.TrimSpace(bead.Metadata["session_name"]); desiredName != "" {
			return bead, nil
		}
	}
	return createPoolSessionBead(bp.beadStore, template, bp.sessionBeads)
}

func agentInSuspendedRig(
	cityPath string,
	cfgAgent *config.Agent,
	rigs []config.Rig,
	suspendedRigPaths map[string]bool,
) bool {
	rigName := configuredRigName(cityPath, cfgAgent, rigs)
	if rigName == "" {
		return false
	}
	return suspendedRigPaths[filepath.Clean(rigRootForName(rigName, rigs))]
}

func namedSessionAllowsControllerWorkQuery(cityPath string, cfg *config.City, spec namedSessionSpec) bool {
	if cfg == nil || spec.Agent == nil {
		return false
	}
	if spec.Named != nil && strings.TrimSpace(spec.Named.Dir) != "" {
		return true
	}
	return configuredRigName(cityPath, spec.Agent, cfg.Rigs) != ""
}

// prepareTemplateResolution installs any hook-backed files that must exist
// before resolveTemplate fingerprints CopyFiles. This keeps generated hook
// files from looking like config drift on the next reconcile tick.
func prepareTemplateResolution(bp *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, stderr io.Writer) {
	if bp == nil || cfgAgent == nil {
		return
	}
	if ih := config.ResolveInstallHooks(cfgAgent, bp.workspace); len(ih) > 0 {
		workDir, err := workdirutil.ResolveWorkDirPathStrict(bp.cityPath, bp.cityName, qualifiedName, *cfgAgent, bp.rigs)
		if err != nil {
			return
		}
		workDir, err = resolveAgentDir(bp.cityPath, workDir)
		if err != nil {
			fmt.Fprintf(stderr, "agent %q: workdir: %v\n", qualifiedName, err) //nolint:errcheck
			return
		}
		resolver := func(name string) string { return config.BuiltinFamily(name, bp.providers) }
		if hErr := hooks.InstallWithResolver(bp.fs, bp.cityPath, workDir, ih, resolver); hErr != nil {
			fmt.Fprintf(stderr, "agent %q: hooks: %v\n", qualifiedName, hErr) //nolint:errcheck
		}
	}
}

func resolveTemplatePrepared(bp *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, fpExtra map[string]string) (TemplateParams, error) {
	prepareTemplateResolution(bp, cfgAgent, qualifiedName, bp.stderr)
	return resolveTemplate(bp, cfgAgent, qualifiedName, fpExtra)
}

// installAgentSideEffects performs idempotent side effects for a resolved
// agent: hook installation and ACP route registration. Called from
// buildDesiredState on every tick; safe to repeat.
//
// When the resolved provider is Claude, resolveTemplate has already projected
// managed Claude settings via ensureClaudeSettingsArgs (required so the
// --settings path exists before runtime fingerprinting). In that case the
// "claude" entry in install_agent_hooks is filtered out here to avoid
// duplicating filesystem I/O for every pool instance on every tick. Agents
// whose resolved provider is not Claude but which opt in explicitly via
// install_agent_hooks = ["claude"] still flow through hooks.Install here.
func installAgentSideEffects(bp *agentBuildParams, cfgAgent *config.Agent, tp TemplateParams, stderr io.Writer) {
	// Install provider hooks (idempotent filesystem side effect). Route
	// through the family resolver so wrapped custom aliases (e.g.
	// [providers.my-fast-claude] base = "builtin:claude") install their
	// ancestor's hook format rather than erroring with
	// "unsupported hook provider". Keep the "claude" dedup from main: if
	// the resolved provider family IS claude, ensureClaudeSettingsArgs
	// already projected the settings upstream in resolveTemplate, so
	// drop the explicit "claude" entry here to avoid duplicating the
	// filesystem write on every reconciler tick.
	ih := config.ResolveInstallHooks(cfgAgent, bp.workspace)
	if tp.ResolvedProvider != nil {
		family := resolvedProviderLaunchFamily(tp.ResolvedProvider)
		if family == "claude" || tp.ResolvedProvider.Name == "claude" {
			ih = hooksWithoutClaude(ih)
		}
	}
	if len(ih) > 0 {
		resolver := func(name string) string { return config.BuiltinFamily(name, bp.providers) }
		if hErr := hooks.InstallWithResolver(bp.fs, bp.cityPath, tp.WorkDir, ih, resolver); hErr != nil {
			fmt.Fprintf(stderr, "agent %q: hooks: %v\n", tp.DisplayName(), hErr) //nolint:errcheck
		}
	}
	// Register ACP route on the auto provider for dynamic sessions.
	if tp.IsACP {
		if autoSP, ok := bp.sp.(*sessionauto.Provider); ok {
			autoSP.RouteACP(tp.SessionName)
		}
	}
}

// hooksWithoutClaude returns ih with any "claude" entries filtered out.
// Used by installAgentSideEffects when the resolved provider is Claude —
// in that case resolveTemplate → ensureClaudeSettingsArgs already projected
// the settings, and running hooks.Install("claude") again would duplicate
// filesystem I/O on every reconciler tick.
func hooksWithoutClaude(ih []string) []string {
	if len(ih) == 0 {
		return ih
	}
	out := make([]string, 0, len(ih))
	for _, p := range ih {
		if p == "claude" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// poolInstanceName returns the name for pool slot N.
// If the agent has namepool names and the slot is in range, uses the themed
// name. Otherwise falls back to "{base}-{slot}".
func poolInstanceName(base string, slot int, a *config.Agent) string {
	if a != nil && slot >= 1 && slot <= len(a.NamepoolNames) {
		return a.NamepoolNames[slot-1]
	}
	return fmt.Sprintf("%s-%d", base, slot)
}
