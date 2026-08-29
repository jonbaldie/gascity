// session_reconciler.go implements the bead-driven reconciliation loop.
// It uses a wake/sleep model: for each session
// bead, compute whether the session should be awake, and manage lifecycle
// transitions using the Phase 2 building blocks.
//
// This reconciler uses desiredState (map[string]TemplateParams) for config
// queries and runtime.Provider directly for lifecycle operations. There
// is no dependency on agent types.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/worker"
)

const maxIdleSleepProbesPerTick = 3

type wakeTarget struct {
	session *beads.Bead
	tp      TemplateParams
	alive   bool
}

// buildDepsMap extracts template dependency edges from config for topo ordering.
// Maps template QualifiedName -> list of dependency template QualifiedNames.
func buildDepsMap(cfg *config.City) map[string][]string {
	if cfg == nil {
		return nil
	}
	deps := make(map[string][]string)
	for _, a := range cfg.Agents {
		if len(a.DependsOn) > 0 {
			deps[a.QualifiedName()] = append([]string(nil), a.DependsOn...)
		}
	}
	return deps
}

func freshRestartSessionKey(tp TemplateParams, meta map[string]string) (string, bool) {
	if tp.ResolvedProvider != nil {
		if key, handled := restartSessionKeyFromFlags(
			tp.ResolvedProvider.SessionIDFlag,
			tp.ResolvedProvider.ResumeFlag,
			tp.ResolvedProvider.ResumeCommand,
			tp.ResolvedProvider.ResumeStyle,
		); handled {
			return key, true
		}
	}
	if key, handled := restartSessionKeyFromFlags(
		meta["session_id_flag"],
		meta["resume_flag"],
		meta["resume_command"],
		meta["resume_style"],
	); handled {
		return key, true
	}
	return generatedRestartSessionKey()
}

func restartSessionKeyFromFlags(sessionIDFlag string, resumeFlags ...string) (string, bool) {
	if strings.TrimSpace(sessionIDFlag) != "" {
		return generatedRestartSessionKey()
	}
	for _, flag := range resumeFlags {
		if strings.TrimSpace(flag) != "" {
			return "", true
		}
	}
	return "", false
}

func generatedRestartSessionKey() (string, bool) {
	newKey, err := sessionpkg.GenerateSessionKey()
	if err != nil {
		return "", false
	}
	return newKey, true
}

// allDependenciesAliveForTemplate checks that all template dependencies of a
// resolved logical template have at least one alive instance. Uses the
// runtime.Provider directly instead of agent types for liveness checks.
func allDependenciesAliveForTemplate(
	template string,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
) bool {
	return allDependenciesAliveForTemplateWithClock(template, cfg, desiredState, sp, cityName, store, clock.Real{})
}

func allDependenciesAliveForTemplateWithClock(
	template string,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
	clk clock.Clock,
) bool {
	cfgAgent := findAgentByTemplate(cfg, template)
	if cfgAgent == nil || len(cfgAgent.DependsOn) == 0 {
		return true
	}
	for _, dep := range cfgAgent.DependsOn {
		depCfg := findAgentByTemplate(cfg, dep)
		if depCfg == nil {
			continue // dependency not in config — skip
		}
		if !dependencyTemplateAlive(dep, cfg, desiredState, sp, cityName, store, clk) {
			return false
		}
	}
	return true
}

// allDependenciesAlive checks that all template dependencies of a session
// have at least one alive instance. Uses the runtime.Provider directly
// instead of agent types for liveness checks.
func allDependenciesAlive(
	session beads.Bead,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
) bool {
	return allDependenciesAliveForTemplateWithClock(normalizedSessionTemplate(session, cfg), cfg, desiredState, sp, cityName, store, clock.Real{})
}

func pendingCreateSessionStillLeased(session beads.Bead, cfg *config.City, clk clock.Clock) bool {
	if !sessionStartRequested(session, clk) {
		return false
	}
	template := normalizedSessionTemplate(session, cfg)
	if template == "" {
		template = session.Metadata["template"]
	}
	agent := findAgentByTemplate(cfg, template)
	return agent != nil && !agent.Suspended
}

func pendingCreateStartInFlight(session beads.Bead, clk clock.Clock, startupTimeout time.Duration) bool {
	if strings.TrimSpace(session.Metadata["pending_create_claim"]) != "true" {
		return false
	}
	lastWoke := strings.TrimSpace(session.Metadata["last_woke_at"])
	if lastWoke == "" {
		return false
	}
	started, err := time.Parse(time.RFC3339, lastWoke)
	if err != nil {
		return false
	}
	if startupTimeout <= 0 {
		// Disabling the provider Start() deadline must not disable stuck-bead
		// recovery forever. Use the default lease window for in-flight detection
		// while leaving the actual Start() context unwrapped.
		startupTimeout = time.Minute
	}
	now := time.Now()
	if clk != nil {
		now = clk.Now()
	}
	return now.Before(started.Add(startupTimeout + staleKeyDetectDelay + 5*time.Second))
}

type reconcileSessionInputs struct {
	ctx               context.Context
	cityPath          string
	sessions          []beads.Bead
	desiredState      map[string]TemplateParams
	configuredNames   map[string]bool
	assignedWorkBeads []beads.Bead
	rigStores         map[string]beads.Store
	readyWaitSet      map[string]bool
	poolDesired       map[string]int
	storeQueryPartial bool
	workSet           map[string]bool
	cityName          string
}

type reconcileSessionServices struct {
	cfg   *config.City
	sp    runtime.Provider
	store beads.Store
	dops  drainOps
	dt    *drainTracker
	it    idleTracker
	clk   clock.Clock
	rec   events.Recorder
}

type reconcileSessionOutput struct {
	startupTimeout    time.Duration
	driftDrainTimeout time.Duration
	stdout            io.Writer
	stderr            io.Writer
}

type reconcileSessionRequest struct {
	inputs       reconcileSessionInputs
	services     reconcileSessionServices
	output       reconcileSessionOutput
	trace        *sessionReconcilerTraceCycle
	startOptions []startExecutionOption
}

func prepareReconcilerSessions(request reconcileSessionRequest, deps map[string][]string, cityName string) ([]beads.Bead, map[string]*beads.Bead) {
	sessions := request.inputs.sessions
	clk := request.services.clk
	for i := range sessions {
		healExpiredTimers(&sessions[i], request.services.store, clk)
	}
	if request.services.cfg != nil {
		bySessionName := make(map[string]beads.Bead, len(sessions))
		indexBySessionName := make(map[string]int, len(sessions))
		for i, b := range sessions {
			if b.Status == "closed" {
				continue
			}
			if sn := strings.TrimSpace(b.Metadata["session_name"]); sn != "" {
				bySessionName[sn] = b
				indexBySessionName[sn] = i
			}
		}
		sessions = retireDuplicateConfiguredNamedSessionBeads(
			duplicateSessionRepair{
				store: request.services.store, rigStores: request.inputs.rigStores, sp: request.services.sp,
				cfg: request.services.cfg, cityName: cityName, bySessionName: bySessionName,
				indexBySessionName: indexBySessionName, now: clk.Now().UTC(), stderr: request.output.stderr,
			}, sessions,
		)
	}
	ordered := topoOrder(sessions, deps)
	beadByID := make(map[string]*beads.Bead, len(ordered))
	for i := range ordered {
		beadByID[ordered[i].ID] = &ordered[i]
	}
	return ordered, beadByID
}

func skipUnknownReconcilerSession(session beads.Bead, trace *sessionReconcilerTraceCycle, stderr io.Writer) bool {
	if isKnownState(session) {
		return false
	}
	fmt.Fprintf(stderr, "session reconciler: skipping %s with unknown state %q\n", //nolint:errcheck // best-effort stderr
		session.Metadata["session_name"], session.Metadata["state"])
	if trace != nil {
		trace.recordDecision("reconciler.session.unknown_state", session.Metadata["template"], session.Metadata["session_name"], "unknown_state_skipped", "skipped", traceRecordPayload{
			"state": session.Metadata["state"],
		}, nil, "")
	}
	return true
}

func reconcileUndesiredSession(request reconcileSessionRequest, ordered []beads.Bead, session *beads.Bead, name string, tp TemplateParams) (TemplateParams, bool) {
	inputs := request.inputs
	services := request.services
	providerAlive, err := workerSessionTargetRunningWithConfig(inputs.cityPath, services.store, services.sp, services.cfg, session.ID)
	if err != nil {
		providerAlive = false
	}
	healState(session, providerAlive, services.store, services.clk)
	if preserveConfiguredNamedSessionBead(*session, services.cfg, inputs.cityName) {
		return reconcilePreservedConfiguredSession(request, ordered, session, name, providerAlive, tp)
	}
	if pendingCreateSessionStillLeased(*session, services.cfg, services.clk) {
		template := normalizedSessionTemplate(*session, services.cfg)
		if template == "" {
			template = session.Metadata["template"]
		}
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.pending_create_preserved", template, name, "pending_create", "kept_open", traceRecordPayload{
				"pending_create_claim": strings.TrimSpace(session.Metadata["pending_create_claim"]),
				"provider_alive":       providerAlive,
				"state":                session.Metadata["state"],
			}, nil, "")
		}
		return tp, false
	}
	if reconcileUndesiredDrainAck(request, session, name, providerAlive) {
		return tp, false
	}
	reconcileUndesiredOrphan(request, session, name, providerAlive)
	return tp, false
}

func reconcilePreservedConfiguredSession(request reconcileSessionRequest, ordered []beads.Bead, session *beads.Bead, name string, providerAlive bool, tp TemplateParams) (TemplateParams, bool) {
	inputs := request.inputs
	services := request.services
	template := normalizedSessionTemplate(*session, services.cfg)
	if template == "" {
		template = session.Metadata["template"]
	}
	preservedTP, err := resolvePreservedConfiguredNamedSessionTemplate(
		inputs.cityPath, inputs.cityName, services.cfg, services.sp, services.store, ordered, *session, services.clk, request.output.stderr,
	)
	if err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: resolve preserved named session %s: %v\n", name, err) //nolint:errcheck
	} else {
		tp = preservedTP
	}
	if request.trace != nil {
		kept := err == nil
		request.trace.recordDecision("reconciler.session.preserve_configured_named", template, name, "preserve", map[bool]string{
			true: "kept_open", false: "resolution_failed",
		}[kept], traceRecordPayload{
			"provider_alive": providerAlive,
			"degraded":       err != nil,
		}, nil, "")
	}
	return tp, err == nil
}

func reconcileUndesiredDrainAck(request reconcileSessionRequest, session *beads.Bead, name string, providerAlive bool) bool {
	services := request.services
	if services.dops == nil {
		return false
	}
	acked, _ := readDrainAck(services.dops, name)
	if !acked {
		return false
	}
	stopped := !providerAlive
	if providerAlive {
		if err := workerKillSessionTargetWithConfig("", services.store, services.sp, services.cfg, name); err != nil {
			fmt.Fprintf(request.output.stderr, "session reconciler: stopping drain-acked %s: %v\n", name, err) //nolint:errcheck
		} else {
			stopped = true
			fmt.Fprintf(request.output.stdout, "Stopped drain-acked session '%s'\n", name) //nolint:errcheck
		}
	}
	if !stopped {
		return true
	}
	template := normalizedSessionTemplate(*session, services.cfg)
	if template == "" {
		template = session.Metadata["template"]
	}
	services.rec.Record(events.Event{Type: events.SessionStopped, Actor: "gc", Subject: template, Message: "drain acknowledged by agent"})
	hasAssignedWork, assignedErr := sessionHasOpenAssignedWork(services.store, request.inputs.rigStores, *session)
	if assignedErr != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: checking assigned work for drain-acked %s: %v\n", name, assignedErr) //nolint:errcheck
		hasAssignedWork = true
	}
	if hasAssignedWork {
		batch := sessionpkg.CompleteDrainPatch(services.clk.Now().UTC(), "idle", session.Metadata["wake_mode"] == "fresh")
		_ = services.store.SetMetadataBatch(session.ID, batch)
		applyReconcilerMetadataBatch(session, batch)
		_ = services.dops.clearDrain(name)
		clearReconcilerDrainTracker(services.dt, session.ID)
		return true
	}
	_ = services.dops.clearDrain(name)
	clearReconcilerDrainTracker(services.dt, session.ID)
	closeSessionBeadIfUnassigned(services.store, request.inputs.rigStores, *session, "drained", services.clk.Now().UTC(), request.output.stderr)
	return true
}

func reconcileUndesiredOrphan(request reconcileSessionRequest, session *beads.Bead, name string, providerAlive bool) {
	inputs := request.inputs
	services := request.services
	if providerAlive {
		if inputs.storeQueryPartial {
			fmt.Fprintf(request.output.stdout, "Skipping drain for '%s': store query partial (transient failure)\n", name) //nolint:errcheck
			return
		}
		reason := undesiredSessionReason(inputs.configuredNames, name)
		if beginSessionDrain(*session, services.sp, services.dt, reason, services.clk, defaultDrainTimeout) {
			if request.trace != nil {
				template := normalizedSessionTemplate(*session, services.cfg)
				if template == "" {
					template = session.Metadata["template"]
				}
				request.trace.recordDecision("reconciler.session.orphan_or_suspended", template, name, reason, "drain", traceRecordPayload{
					"store_query_partial": inputs.storeQueryPartial,
					"provider_alive":      providerAlive,
				}, nil, "")
			}
			fmt.Fprintf(request.output.stdout, "Draining session '%s': %s\n", name, reason) //nolint:errcheck
		}
		return
	}
	template := normalizedSessionTemplate(*session, services.cfg)
	if template == "" {
		template = session.Metadata["template"]
	}
	reason := undesiredSessionReason(inputs.configuredNames, name)
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.close_orphan", template, name, reason, "closed", nil, nil, "")
	}
	if !inputs.storeQueryPartial {
		closeSessionBeadIfUnassigned(services.store, inputs.rigStores, *session, reason, services.clk.Now().UTC(), request.output.stderr)
	}
}

func undesiredSessionReason(configuredNames map[string]bool, name string) string {
	if configuredNames[name] {
		return "suspended"
	}
	return "orphaned"
}

func applyReconcilerMetadataBatch(session *beads.Bead, batch map[string]string) {
	if session.Metadata == nil {
		session.Metadata = make(map[string]string, len(batch))
	}
	for key, value := range batch {
		session.Metadata[key] = value
	}
}

func clearReconcilerDrainTracker(dt *drainTracker, sessionID string) {
	if dt != nil {
		dt.clearIdleProbe(sessionID)
		dt.remove(sessionID)
	}
}

func observeReconcilerSession(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams) (worker.LiveObservation, bool) {
	inputs := request.inputs
	services := request.services
	obs, err := workerObserveSessionTargetWithRuntimeHintsWithConfig(inputs.cityPath, services.store, services.sp, services.cfg, session.ID, tp.Hints.ProcessNames)
	if err != nil {
		obs = worker.LiveObservation{}
	}
	recordReconcilerZombie(request, session, tp, obs)
	if obs.Alive && shouldRollbackPendingCreate(session) && !runningSessionMatchesPendingCreate(session, name, services.sp) {
		reconcilePendingCreateRollback(request, session, name, tp)
		return obs, true
	}
	return obs, false
}

func recordReconcilerZombie(request reconcileSessionRequest, session *beads.Bead, tp TemplateParams, obs worker.LiveObservation) {
	if !obs.Running || obs.Alive {
		return
	}
	inputs := request.inputs
	services := request.services
	output, err := workerSessionTargetPeekWithConfig(inputs.cityPath, services.store, services.sp, services.cfg, session.ID, 50, tp.Hints.ProcessNames)
	if err != nil || output == "" {
		return
	}
	services.rec.Record(events.Event{Type: events.SessionCrashed, Actor: "gc", Subject: tp.DisplayName(), Message: output})
	telemetry.RecordAgentCrash(context.Background(), tp.DisplayName(), output)
}

func reconcilePendingCreateRollback(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams) {
	services := request.services
	fmt.Fprintf(request.output.stderr, "session reconciler: rolling back pending create %s: live runtime belongs to another session\n", name) //nolint:errcheck
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.pending_create", tp.TemplateName, name, "pending_create_rollback", "rollback", nil, nil, "")
	}
	rollbackPendingCreate(session, services.store, services.clk.Now().UTC(), request.output.stderr)
}

func reconcileDesiredDrainAck(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, alive bool) bool {
	services := request.services
	if services.dops == nil {
		return false
	}
	acked, _ := readDrainAck(services.dops, name)
	if !acked {
		return false
	}
	if !alive && staleOrLegacyDrainAckBeforeStart(*session, services.sp, name) {
		clearReconcilerDrainAckMetadata(services.sp, name)
		return false
	}
	if staleReconcilerDrainAck(*session, services.sp, name) {
		clearReconcilerDrainAckMetadata(services.sp, name)
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.drain_ack", tp.TemplateName, name, "stale_generation", "clear", nil, nil, "")
		}
		return true
	}
	_, reconcilerOwnedAck := reconcilerDrainAckMatchesSession(*session, services.sp, name)
	if cancelPendingReconcilerDrainAck(request, session, name, tp) {
		return true
	}
	reconcileStoppedDrainAck(request, session, name, tp, alive, reconcilerOwnedAck)
	return true
}

func cancelPendingReconcilerDrainAck(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams) bool {
	services := request.services
	if !pendingInteractionKeepsAwake(*session, services.sp, name, services.clk) {
		return false
	}
	if !cancelReconcilerAckedDrain(*session, services.sp, services.dt) && !cancelRecoveredReconcilerAckedDrain(*session, services.sp, name) {
		return false
	}
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.drain_ack", tp.TemplateName, name, "pending", "cancel_reconciler_ack", nil, nil, "")
	}
	return true
}

func reconcileStoppedDrainAck(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, alive, reconcilerOwnedAck bool) {
	services := request.services
	stopped := !alive
	if alive {
		stopped = stopReconcilerDrainAck(request, name, reconcilerOwnedAck, session.ID)
	}
	if stopped && services.store != nil && session.ID != "" {
		finalizeReconcilerDrainAck(request, session, name, tp, reconcilerOwnedAck)
	}
}

func stopReconcilerDrainAck(request reconcileSessionRequest, name string, reconcilerOwnedAck bool, sessionID string) bool {
	services := request.services
	if err := workerKillSessionTargetWithConfig("", services.store, services.sp, services.cfg, name); err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: stopping drain-acked %s: %v\n", name, err) //nolint:errcheck
		if !reconcilerOwnedAck {
			clearReconcilerDrainTracker(services.dt, sessionID)
		}
		return false
	}
	fmt.Fprintf(request.output.stdout, "Stopped drain-acked session '%s'\n", name) //nolint:errcheck
	return true
}

func finalizeReconcilerDrainAck(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, reconcilerOwnedAck bool) {
	services := request.services
	_ = services.dops.clearDrain(name)
	services.rec.Record(events.Event{Type: events.SessionStopped, Actor: "gc", Subject: tp.DisplayName(), Message: "drain acknowledged by agent"})
	hasAssignedWork, err := sessionHasOpenAssignedWork(services.store, request.inputs.rigStores, *session)
	if err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: checking assigned work for drain-acked %s: %v\n", name, err) //nolint:errcheck
		hasAssignedWork = true
	}
	batch := sessionpkg.AcknowledgeDrainPatch(session.Metadata["wake_mode"] == "fresh")
	if hasAssignedWork {
		batch = sessionpkg.CompleteDrainPatch(services.clk.Now().UTC(), "idle", session.Metadata["wake_mode"] == "fresh")
	}
	_ = services.store.SetMetadataBatch(session.ID, batch)
	applyReconcilerMetadataBatch(session, batch)
	if !reconcilerOwnedAck {
		clearReconcilerDrainTracker(services.dt, session.ID)
	}
}

func reconcileDesiredSessionHealth(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, running, alive bool, policy resolvedSessionSleepPolicy) (bool, bool) {
	services := request.services
	stateBeforeHeal := sessionpkg.State(strings.TrimSpace(session.Metadata["state"]))
	healState(session, alive, services.store, services.clk)
	if recoverPendingIdleSleep(session, services.store, running, services.clk) {
		alive = false
	}
	reconcileDetachedAt(session, services.store, policy, alive, services.sp, services.clk)
	if reconcilerSessionHealthFailure(session, services.cfg, alive, services.dt, services.store, services.clk) {
		return alive, true
	}
	clearReconcilerHealthCounters(session, alive, services.store, services.clk)
	if reconcilePendingCreateHealth(request, session, name, tp, stateBeforeHeal, alive) {
		return alive, true
	}
	return alive, false
}

func reconcilerSessionHealthFailure(session *beads.Bead, cfg *config.City, alive bool, dt *drainTracker, store beads.Store, clk clock.Clock) bool {
	return checkStability(session, cfg, alive, dt, store, clk) || checkChurn(session, cfg, alive, dt, store, clk)
}

func clearReconcilerHealthCounters(session *beads.Bead, alive bool, store beads.Store, clk clock.Clock) {
	if alive && stableLongEnough(*session, clk) {
		clearWakeFailures(session, store)
	}
	if alive && productiveLongEnough(*session, clk) {
		clearChurn(session, store)
	}
}

func reconcilePendingCreateHealth(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, stateBeforeHeal sessionpkg.State, alive bool) bool {
	if !alive || !shouldRollbackPendingCreate(session) {
		return false
	}
	services := request.services
	if stateBeforeHeal == sessionpkg.StateCreating && pendingCreateStartInFlight(*session, services.clk, request.output.startupTimeout) {
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.pending_create", tp.TemplateName, name, "pending_create_recovery_in_flight", "deferred", nil, nil, "")
		}
		return true
	}
	if !recoverRunningPendingCreate(session, tp, services.cfg, services.store, services.clk, request.trace) {
		fmt.Fprintf(request.output.stderr, "session reconciler: recovering pending create %s: metadata repair incomplete\n", name) //nolint:errcheck
	}
	return false
}

func reconcileRestartRequestedSession(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, alive bool) bool {
	services := request.services
	if !reconcilerRestartRequested(services, session, name, alive) {
		return false
	}
	if alive && services.dops != nil {
		_ = clearRuntimeRestartRequest(services.dops, name)
	}
	newSessionKey, hasCapability := freshRestartSessionKey(tp, session.Metadata)
	applyReconcilerRestartPatch(services.store, session, newSessionKey, hasCapability)
	if alive {
		stopReconcilerRestartRequested(request, name)
	}
	return true
}

func reconcilerRestartRequested(services reconcileSessionServices, session *beads.Bead, name string, alive bool) bool {
	if alive && services.dops != nil {
		requested, _ := readRestartRequested(services.dops, name)
		if requested {
			return true
		}
	}
	return session.Metadata["restart_requested"] == "true"
}

func applyReconcilerRestartPatch(store beads.Store, session *beads.Bead, newSessionKey string, hasCapability bool) {
	batch := sessionpkg.RestartRequestPatch(newSessionKey)
	if hasCapability && newSessionKey == "" {
		batch["session_key"] = ""
	}
	_ = store.SetMetadataBatch(session.ID, batch)
	applyReconcilerMetadataBatch(session, batch)
}

func stopReconcilerRestartRequested(request reconcileSessionRequest, name string) {
	services := request.services
	if err := workerKillSessionTargetWithConfig("", services.store, services.sp, services.cfg, name); err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: stopping restart-requested %s: %v\n", name, err) //nolint:errcheck
		return
	}
	fmt.Fprintf(request.output.stdout, "Stopped restart-requested session '%s'\n", name) //nolint:errcheck
}

type reconcilerSessionDriftInfo struct {
	template    string
	agentCfg    runtime.Config
	storedHash  string
	currentHash string
}

func loadReconcilerSessionDriftInfo(session beads.Bead, tp TemplateParams, cfg *config.City) (reconcilerSessionDriftInfo, bool) {
	template := tp.TemplateName
	if template == "" {
		template = normalizedSessionTemplate(session, cfg)
	}
	storedHash := session.Metadata["started_config_hash"]
	if template == "" || storedHash == "" || findAgentByTemplate(cfg, template) == nil {
		return reconcilerSessionDriftInfo{}, false
	}
	agentCfg := templateParamsToConfig(tp)
	applyReconcilerTemplateOverrides(&agentCfg, session, tp)
	return reconcilerSessionDriftInfo{
		template:    template,
		agentCfg:    agentCfg,
		storedHash:  storedHash,
		currentHash: runtime.CoreFingerprint(agentCfg),
	}, true
}

func applyReconcilerTemplateOverrides(agentCfg *runtime.Config, session beads.Bead, tp TemplateParams) {
	provider := tp.ResolvedProvider
	if provider == nil {
		return
	}
	extra, ok := reconcilerExplicitOptions(session.Metadata["template_overrides"], provider)
	if ok {
		agentCfg.Command = replaceSchemaFlags(agentCfg.Command, provider.OptionsSchema, extra)
	}
}

func reconcilerExplicitOptions(rawOverrides string, provider *config.ResolvedProvider) ([]string, bool) {
	if rawOverrides == "" || len(provider.OptionsSchema) == 0 {
		return nil, false
	}
	var overrides map[string]string
	if err := json.Unmarshal([]byte(rawOverrides), &overrides); err != nil || len(overrides) == 0 {
		return nil, false
	}
	fullOptions := make(map[string]string)
	for key, value := range provider.EffectiveDefaults {
		fullOptions[key] = value
	}
	for key, value := range overrides {
		addReconcilerOverride(fullOptions, key, value)
	}
	extra, err := config.ResolveExplicitOptions(provider.OptionsSchema, fullOptions)
	if err != nil || len(extra) == 0 {
		return nil, false
	}
	return extra, true
}

func addReconcilerOverride(options map[string]string, key, value string) {
	if key != "initial_message" {
		options[key] = value
	}
}

func reconcileLiveSessionConfig(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams) (bool, bool) {
	services := request.services
	info, ok := loadReconcilerSessionDriftInfo(*session, tp, services.cfg)
	if !ok {
		return true, false
	}
	if info.storedHash != info.currentHash {
		return reconcileReconcilerCoreDrift(request, session, name, tp, info)
	}
	if isNamedSessionBead(*session) {
		if err := clearNamedSessionConfigDriftDeferral(*session, services.store); err != nil {
			fmt.Fprintf(request.output.stderr, "session reconciler: clearing config-drift deferral for %s: %v\n", name, err) //nolint:errcheck
		}
	}
	reconcileLiveOnlySessionConfig(request, session, name, tp, info)
	return true, false
}

func reconcileReconcilerCoreDrift(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, info reconcilerSessionDriftInfo) (bool, bool) {
	logReconcilerCoreDrift(request, session, name, info)
	if isNamedSessionBead(*session) {
		return reconcileNamedLiveCoreDrift(request, session, name, tp, info)
	}
	reconcileOrdinarySessionConfigDrift(request, session, name, tp, info)
	return true, true
}

func logReconcilerCoreDrift(request reconcileSessionRequest, session *beads.Bead, name string, info reconcilerSessionDriftInfo) {
	fmt.Fprintf(request.output.stderr, "config-drift %s: stored=%s current=%s cmd=%q\n", name, info.storedHash[:12], info.currentHash[:12], info.agentCfg.Command) //nolint:errcheck
	var storedBreakdown map[string]string
	if raw := session.Metadata["core_hash_breakdown"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &storedBreakdown)
	}
	runtime.LogCoreFingerprintDrift(request.output.stderr, name, storedBreakdown, info.agentCfg)
}

func reconcileNamedLiveCoreDrift(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, info reconcilerSessionDriftInfo) (bool, bool) {
	services := request.services
	activeReason, active, err := shouldDeferNamedSessionConfigDrift(*session, services.store, services.sp, name, services.clk, info.storedHash+":"+info.currentHash)
	if err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: recording config-drift deferral for %s: %v\n", name, err) //nolint:errcheck
	}
	if active {
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "config_drift", string(TraceOutcomeDeferredActive), traceRecordPayload{
				"stored_hash": info.storedHash, "current_hash": info.currentHash, "active_reason": activeReason,
			}, nil, "")
		}
		return true, true
	}
	resetConfiguredNamedSessionForConfigDrift(session, services.store, services.sp, name, true, "creating", request.output.stderr)
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "config_drift", "restart_in_place", traceRecordPayload{
			"stored_hash": info.storedHash, "current_hash": info.currentHash,
		}, nil, "")
	}
	services.rec.Record(events.Event{Type: events.SessionDraining, Actor: "gc", Subject: tp.DisplayName(), Message: "config drift detected"})
	return false, false
}

func reconcileOrdinarySessionConfigDrift(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, info reconcilerSessionDriftInfo) {
	services := request.services
	if pendingInteractionKeepsAwake(*session, services.sp, name, services.clk) {
		drainCancelled := false
		if services.dt != nil {
			drainCancelled = cancelSessionDrainForPending(*session, services.sp, services.dt)
		}
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "pending", "deferred_pending", traceRecordPayload{
				"stored_hash": info.storedHash, "current_hash": info.currentHash, "drain_canceled": drainCancelled,
			}, nil, "")
		}
		return
	}
	if reconcilerSessionAttached(request, session, name) {
		recordReconcilerAttachedDrift(request, name, tp, info)
		return
	}
	ddt := reconcilerDriftDrainTimeout(request.output.driftDrainTimeout)
	if beginSessionDrain(*session, services.sp, services.dt, "config-drift", services.clk, ddt) {
		fmt.Fprintf(request.output.stdout, "Draining session '%s': config-drift\n", name) //nolint:errcheck
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "config_drift", "drain", traceRecordPayload{
				"stored_hash": info.storedHash, "current_hash": info.currentHash,
			}, nil, "")
		}
		services.rec.Record(events.Event{Type: events.SessionDraining, Actor: "gc", Subject: tp.DisplayName(), Message: "config drift detected"})
	}
}

func reconcilerSessionAttached(request reconcileSessionRequest, session *beads.Bead, name string) bool {
	services := request.services
	attached, err := workerSessionTargetAttachedWithConfig(request.inputs.cityPath, services.store, services.sp, services.cfg, session.ID)
	return (err == nil && attached) || services.sp.IsAttached(name)
}

func reconcilerDriftDrainTimeout(timeout time.Duration) time.Duration {
	if timeout > 0 {
		return timeout
	}
	return defaultDrainTimeout
}

func recordReconcilerAttachedDrift(request reconcileSessionRequest, name string, tp TemplateParams, info reconcilerSessionDriftInfo) {
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "config_drift", "deferred_attached", traceRecordPayload{
			"stored_hash": info.storedHash, "current_hash": info.currentHash,
		}, nil, "")
	}
}

func reconcileLiveOnlySessionConfig(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, info reconcilerSessionDriftInfo) {
	services := request.services
	storedLive := session.Metadata["started_live_hash"]
	currentLive := runtime.LiveFingerprint(info.agentCfg)
	if storedLive == currentLive {
		return
	}
	if storedLive == "" && len(info.agentCfg.SessionLive) == 0 {
		_ = services.store.SetMetadataBatch(session.ID, map[string]string{"live_hash": currentLive, "started_live_hash": currentLive})
		return
	}
	fmt.Fprintf(request.output.stdout, "Live config changed for '%s', re-applying...\n", tp.DisplayName()) //nolint:errcheck
	if err := services.sp.RunLive(name, info.agentCfg); err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: RunLive %s: %v\n", name, err) //nolint:errcheck
		return
	}
	_ = services.store.SetMetadataBatch(session.ID, map[string]string{"live_hash": currentLive, "started_live_hash": currentLive})
	services.rec.Record(events.Event{Type: events.SessionUpdated, Actor: "gc", Subject: tp.DisplayName(), Message: "session_live re-applied"})
}

func reconcileNamedAsleepConfigDrift(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams) bool {
	if !isNamedSessionBead(*session) {
		return false
	}
	info, ok := loadReconcilerSessionDriftInfo(*session, tp, request.services.cfg)
	if !ok || info.storedHash == info.currentHash {
		return false
	}
	resetConfiguredNamedSessionForConfigDrift(session, request.services.store, request.services.sp, name, false, "asleep", request.output.stderr)
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.config_drift", tp.TemplateName, name, "config_drift", "repair_in_place", traceRecordPayload{
			"stored_hash": info.storedHash, "current_hash": info.currentHash,
		}, nil, "")
	}
	return true
}

func reconcileIdleTimeout(request reconcileSessionRequest, session *beads.Bead, name string, tp TemplateParams, alive bool) (bool, bool) {
	services := request.services
	if services.it == nil || !alive || !services.it.checkIdle(name, services.sp, services.clk.Now()) {
		return alive, false
	}
	if pendingInteractionKeepsAwake(*session, services.sp, name, services.clk) {
		drainCancelled := false
		if services.dt != nil {
			drainCancelled = cancelSessionDrain(*session, services.sp, services.dt)
		}
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.idle_timeout", tp.TemplateName, name, "pending", "deferred_pending", traceRecordPayload{
				"drain_canceled": drainCancelled,
			}, nil, "")
		}
		return alive, true
	}
	fmt.Fprintf(request.output.stderr, "session reconciler: idle timeout for %s\n", tp.DisplayName()) //nolint:errcheck // best-effort stderr
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.idle_timeout", tp.TemplateName, name, "idle_timeout", "stop", nil, nil, "")
	}
	if err := workerKillSessionTargetWithConfig("", services.store, services.sp, services.cfg, name); err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: stopping idle %s: %v\n", name, err) //nolint:errcheck // best-effort stderr
		return alive, false
	}
	_ = services.sp.ClearScrollback(name)
	services.rec.Record(events.Event{Type: events.SessionIdleKilled, Actor: "gc", Subject: tp.DisplayName()})
	telemetry.RecordAgentIdleKill(context.Background(), tp.DisplayName())
	batch := sessionpkg.SleepPatch(services.clk.Now(), "idle-timeout")
	_ = services.store.SetMetadataBatch(session.ID, batch)
	applyReconcilerMetadataBatch(session, batch)
	return false, false
}

func prepareReconcilerSessionTarget(request reconcileSessionRequest, ordered []beads.Bead, session *beads.Bead) (wakeTarget, bool) {
	if skipUnknownReconcilerSession(*session, request.trace, request.output.stderr) {
		return wakeTarget{}, false
	}
	name := strings.TrimSpace(session.Metadata["session_name"])
	tp, desired := request.inputs.desiredState[name]
	if !desired {
		tp, desired = reconcileUndesiredSession(request, ordered, session, name, tp)
		if !desired {
			return wakeTarget{}, false
		}
	}
	obs, observationHandled := observeReconcilerSession(request, session, name, tp)
	if observationHandled || reconcileDesiredDrainAck(request, session, name, tp, obs.Alive) {
		return wakeTarget{}, false
	}
	policy := resolveSessionSleepPolicy(*session, request.services.cfg, request.services.sp)
	alive, handled := reconcileDesiredSessionHealth(request, session, name, tp, obs.Running, obs.Alive, policy)
	if handled || reconcileRestartRequestedSession(request, session, name, tp, alive) {
		return wakeTarget{}, false
	}
	return wakeTarget{session: session, tp: tp, alive: alive}, true
}

func reconcileForwardTarget(request reconcileSessionRequest, ordered []beads.Bead, session *beads.Bead) (wakeTarget, bool) {
	target, ok := prepareReconcilerSessionTarget(request, ordered, session)
	if !ok {
		return wakeTarget{}, false
	}
	name := target.session.Metadata["session_name"]
	if target.alive {
		var handled bool
		target.alive, handled = reconcileLiveSessionConfig(request, target.session, name, target.tp)
		if handled {
			return wakeTarget{}, false
		}
	}
	if !target.alive && reconcileNamedAsleepConfigDrift(request, target.session, name, target.tp) {
		return wakeTarget{}, false
	}
	target.alive, ok = reconcileIdleTimeout(request, target.session, name, target.tp, target.alive)
	if ok {
		return wakeTarget{}, false
	}
	return target, true
}

func reconcileSessionForward(request reconcileSessionRequest, ordered []beads.Bead) []wakeTarget {
	var wakeTargets []wakeTarget
	for i := range ordered {
		if target, ok := reconcileForwardTarget(request, ordered, &ordered[i]); ok {
			wakeTargets = append(wakeTargets, target)
		}
	}
	return wakeTargets
}

func evaluateReconcilerWake(request reconcileSessionRequest, ordered []beads.Bead, wakeTargets []wakeTarget) (map[string]AwakeDecision, map[string]wakeEvaluation) {
	inputs := request.inputs
	services := request.services
	awakeInput := buildAwakeInputFromReconciler(
		services.cfg, ordered, inputs.poolDesired, inputs.workSet, inputs.readyWaitSet,
		inputs.assignedWorkBeads, wakeTargets, services.sp, services.clk.Now(),
	)
	decisions := ComputeAwakeSet(awakeInput)
	evals := awakeSetToWakeEvals(decisions, awakeInput.SessionBeads)
	for _, target := range wakeTargets {
		applyReconcilerSleepPolicy(request, target, decisions, evals)
	}
	idleProbeTargets := selectIdleProbeTargets(wakeTargets, evals, services.dt)
	launchIdleProbes(inputs.ctx, idleProbeTargets, wakeTargets, services.dt, services.sp, services.clk)
	return decisions, evals
}

func applyReconcilerSleepPolicy(request reconcileSessionRequest, target wakeTarget, decisions map[string]AwakeDecision, evals map[string]wakeEvaluation) {
	services := request.services
	eval := evals[target.session.ID]
	policy := resolveSessionSleepPolicy(*target.session, services.cfg, services.sp)
	eval.Policy = policy
	name := target.session.Metadata["session_name"]
	decision := decisions[name]
	if !decision.ShouldWake || pendingInteractionReady(services.sp, name) || target.session.Metadata["pin_awake"] == "true" || !configWakeSuppressed(*target.session, policy, services.sp, services.clk) {
		evals[target.session.ID] = eval
		return
	}
	template := normalizedSessionTemplate(*target.session, services.cfg)
	hasDemand := request.inputs.poolDesired[template] > 0
	hasExplicitSleepIntent := target.session.Metadata["sleep_intent"] != ""
	demandOverrides := hasDemand && policy.Class == config.SessionSleepNonInteractive && !hasExplicitSleepIntent
	if !demandOverrides {
		eval.ConfigSuppressed = true
		eval.Reasons = nil
	}
	evals[target.session.ID] = eval
}

func reconcileWakeTargets(request reconcileSessionRequest, wakeTargets []wakeTarget, decisions map[string]AwakeDecision, evals map[string]wakeEvaluation) []startCandidate {
	var starts []startCandidate
	for _, target := range wakeTargets {
		candidate, ok := reconcileWakeTarget(request, target, decisions, evals)
		if ok {
			candidate.order = len(starts)
			starts = append(starts, candidate)
		}
	}
	return starts
}

func prepareReconcilerWakeStart(request reconcileSessionRequest, target wakeTarget, name string) (startCandidate, bool) {
	services := request.services
	if sessionIsQuarantined(*target.session, services.clk) {
		return startCandidate{}, false
	}
	if pendingCreateStartInFlight(*target.session, services.clk, request.output.startupTimeout) {
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.wake", target.tp.TemplateName, name, "wake", "start_in_flight", traceRecordPayload{
				"pending_create_claim": strings.TrimSpace(target.session.Metadata["pending_create_claim"]),
				"last_woke_at":         target.session.Metadata["last_woke_at"],
			}, nil, "")
		}
		return startCandidate{}, false
	}
	if request.trace != nil {
		request.trace.recordDecision("reconciler.session.wake", target.tp.TemplateName, name, "wake", "start_candidate", traceRecordPayload{
			"should_wake": true,
		}, nil, "")
	}
	return startCandidate{session: target.session, tp: target.tp}, true
}

func reconcileWakeTarget(request reconcileSessionRequest, target wakeTarget, decisions map[string]AwakeDecision, evals map[string]wakeEvaluation) (startCandidate, bool) {
	services := request.services
	name := target.session.Metadata["session_name"]
	decision, hasDecision := decisions[name]
	eval := evals[target.session.ID]
	shouldWake := reconcilerShouldWake(hasDecision, decision, eval)
	persistSleepPolicyMetadata(target.session, services.store, eval.Policy, eval.ConfigSuppressed)
	if shouldWake && !target.alive {
		return prepareReconcilerWakeStart(request, target, name)
	}
	if shouldWake {
		reconcileAwakeReconcilerTarget(services, target)
	}
	if !shouldWake && target.alive && reconcileWakeDrain(request, target, decision, hasDecision, eval) {
		return startCandidate{}, false
	}
	reconcileFreeablePoolSession(request, target, shouldWake)
	return startCandidate{}, false
}

func reconcilerShouldWake(hasDecision bool, decision AwakeDecision, eval wakeEvaluation) bool {
	return hasDecision && decision.ShouldWake && !eval.ConfigSuppressed
}

func reconcileAwakeReconcilerTarget(services reconcileSessionServices, target wakeTarget) {
	if !target.alive {
		return
	}
	cancelSessionDrain(*target.session, services.sp, services.dt)
	clearCompletedIdleProbe(target.session.ID, services.dt)
	if target.session.Metadata["sleep_intent"] == "idle-stop-pending" {
		_ = services.store.SetMetadata(target.session.ID, "sleep_intent", "")
		target.session.Metadata["sleep_intent"] = ""
	}
}

func reconcileWakeDrain(request reconcileSessionRequest, target wakeTarget, decision AwakeDecision, hasDecision bool, eval wakeEvaluation) bool {
	services := request.services
	intent := target.session.Metadata["sleep_intent"]
	reason := wakeDrainReason(intent, decision, hasDecision, eval)
	if reason != "idle" {
		clearCompletedIdleProbe(target.session.ID, services.dt)
	}
	if reason == "idle" && services.dt.get(target.session.ID) == nil {
		if intent != "idle-stop-pending" && !shouldBeginIdleDrain(target.session, eval, services.dt, services.sp) {
			return true
		}
		if intent != "idle-stop-pending" {
			markIdleSleepPending(target.session, services.store)
		}
	}
	if beginSessionDrain(*target.session, services.sp, services.dt, reason, services.clk, defaultDrainTimeout) {
		fmt.Fprintf(request.output.stdout, "Draining session '%s': %s\n", target.session.Metadata["session_name"], reason) //nolint:errcheck
		if request.trace != nil {
			request.trace.recordDecision("reconciler.session.drain", target.tp.TemplateName, target.session.Metadata["session_name"], reason, "drain", traceRecordPayload{
				"sleep_intent": intent,
			}, nil, "")
		}
	}
	return false
}

func wakeDrainReason(intent string, decision AwakeDecision, hasDecision bool, eval wakeEvaluation) string {
	switch {
	case intent == "idle-stop-pending":
		return "idle"
	case intent != "":
		return intent
	case hasDecision && decision.Reason == "idle-sleep":
		return "idle"
	case eval.ConfigSuppressed:
		return "idle"
	default:
		return "no-wake-reason"
	}
}

func reconcileFreeablePoolSession(request reconcileSessionRequest, target wakeTarget, shouldWake bool) {
	if shouldWake || target.alive || !isPoolSessionSlotFreeable(*target.session) || !isPoolManagedSessionBead(*target.session) {
		return
	}
	services := request.services
	hasAssignedWork, err := sessionHasOpenAssignedWork(services.store, request.inputs.rigStores, *target.session)
	if err != nil {
		fmt.Fprintf(request.output.stderr, "session reconciler: checking assigned work for drained %s: %v\n", target.session.Metadata["session_name"], err) //nolint:errcheck
		return
	}
	if hasAssignedWork {
		return
	}
	closeReason := strings.TrimSpace(target.session.Metadata["sleep_reason"])
	if closeReason == "" {
		closeReason = "drained"
	}
	closeBead(services.store, target.session.ID, closeReason, services.clk.Now().UTC(), request.output.stderr)
}

func runSessionReconciler(request reconcileSessionRequest) int {
	ctx := request.inputs.ctx
	cityPath := request.inputs.cityPath
	desiredState := request.inputs.desiredState
	readyWaitSet := request.inputs.readyWaitSet
	poolDesired := request.inputs.poolDesired
	cityName := request.inputs.cityName
	cfg := request.services.cfg
	sp := request.services.sp
	store := request.services.store
	dt := request.services.dt
	clk := request.services.clk
	rec := request.services.rec
	startupTimeout := request.output.startupTimeout
	stdout := request.output.stdout
	stderr := request.output.stderr
	trace := request.trace
	startOptions := request.startOptions
	deps := buildDepsMap(cfg)
	if cityName == "" {
		cityName = config.EffectiveCityName(cfg, "")
	}

	ordered, beadByID := prepareReconcilerSessions(request, deps, cityName)

	wakeTargets := reconcileSessionForward(request, ordered)

	awakeDecisions, wakeEvals := evaluateReconcilerWake(request, ordered, wakeTargets)

	startCandidates := reconcileWakeTargets(request, wakeTargets, awakeDecisions, wakeEvals)

	plannedWakes := executePlannedStartsTraced(
		ctx, startCandidates, cfg, desiredState,
		plannedStartExecution{
			environment: plannedStartEnvironment{
				sp: sp, store: store, cityName: cityName, cityPath: cityPath,
			},
			reporting: plannedStartReporting{
				clk: clk, rec: rec, startupTimeout: startupTimeout,
				stdout: stdout, stderr: stderr, trace: trace,
			},
		},
		startOptions...,
	)

	// Phase 2: Advance all in-flight drains.
	sessionLookup := func(id string) *beads.Bead {
		return beadByID[id]
	}
	advanceSessionDrainsWithSessionsTraced(dt, sessionDrainAdvanceRequest{
		sp:            sp,
		store:         store,
		sessionLookup: sessionLookup,
		sessions:      ordered,
		wakeEvals:     wakeEvals,
		cfg:           cfg,
		poolDesired:   poolDesired,
		readyWaitSet:  readyWaitSet,
		clk:           clk,
		trace:         trace,
	})
	clearMissingIdleProbes(dt, beadByID)

	return plannedWakes
}

func resolvePreservedConfiguredNamedSessionTemplate(
	cityPath, cityName string,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	openSessions []beads.Bead,
	session beads.Bead,
	clk clock.Clock,
	stderr io.Writer,
) (TemplateParams, error) {
	if cityPath == "" {
		cityPath = "."
	}
	if cityName == "" && cfg != nil {
		cityName = cfg.EffectiveCityName()
	}
	identity := namedSessionIdentity(session)
	spec, ok := findNamedSessionSpec(cfg, cityName, identity)
	if !ok || spec.Agent == nil {
		return TemplateParams{}, fmt.Errorf("configured named session %q not found", identity)
	}
	bp := newAgentBuildParams(cityName, cityPath, cfg, sp, clk.Now().UTC(), store, stderr)
	bp.sessionBeads = newSessionBeadSnapshot(openSessions)
	fpExtra := buildFingerprintExtra(spec.Agent)
	tp, err := resolveTemplateForSessionBead(bp, spec.Agent, identity, fpExtra, session)
	if err != nil {
		return TemplateParams{}, err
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
	installAgentSideEffects(bp, spec.Agent, tp, stderr)
	return tp, nil
}

// sessionHasOpenAssignedWork reports whether any open or in-progress
// work bead is assigned to the given session across the primary store
// AND any attached rig stores. This preserves cross-store ownership
// coverage that used to come from the retired ownership snapshot.
//
// A session's work bead can live in a rig store (e.g., a city-stored
// session whose work was routed to a rig), so the close gate and
// drain-ack must check every store the bead could live in before
// recycling the session's slot. Live queries are used throughout:
// any individual store failure fails the whole check closed so
// transient errors cannot cause premature close.
func sessionHasOpenAssignedWork(store beads.Store, rigStores map[string]beads.Store, session beads.Bead) (bool, error) {
	if has, err := sessionHasOpenAssignedWorkInStore(store, session); err != nil || has {
		return has, err
	}
	for _, rs := range rigStores {
		if has, err := sessionHasOpenAssignedWorkInStore(rs, session); err != nil || has {
			return has, err
		}
	}
	return false, nil
}

func sessionHasOpenAssignedWorkInStore(store beads.Store, session beads.Bead) (bool, error) {
	if store == nil {
		return false, nil
	}
	identifiers := sessionAssignmentIdentifiers(session)
	seen := make(map[string]struct{}, len(identifiers))
	for _, status := range []string{"open", "in_progress"} {
		for _, assignee := range identifiers {
			if assignee == "" {
				continue
			}
			key := status + "\x00" + assignee
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			items, err := store.List(beads.ListQuery{Assignee: assignee, Status: status, Live: true})
			if err != nil {
				return false, err
			}
			for _, item := range items {
				if sessionpkg.IsSessionBeadOrRepairable(item) {
					continue
				}
				return true, nil
			}
		}
	}
	return false, nil
}

// namedSessionActivityThreshold is the maximum age of the last reliable
// activity reference for a named session to be considered "actively in use".
//
// namedSessionRecentActivityConfigDriftDeferralLimit bounds recent-activity
// deferrals for one fixed drift episode. Recent output is only a heuristic,
// unlike an attachment or pending interaction, so it should not hide config
// drift indefinitely.
const (
	namedSessionActivityThreshold                      = 2 * time.Minute
	namedSessionRecentActivityConfigDriftDeferralLimit = 30 * time.Second
	namedSessionConfigDriftDeferredAtMetadata          = "config_drift_deferred_at"
	namedSessionConfigDriftDeferredKeyMetadata         = "config_drift_deferred_key"
)

// namedSessionActivelyInUse returns true if a named session is currently
// in active use and should not be immediately drained for config-drift.
// It checks three positive-use signals:
//  1. A pending interaction (user waiting for response)
//  2. Tmux session attachment
//  3. A recent reliable activity timestamp within the activity threshold
//
// If the provider cannot report activity, the function is conservative and
// treats the live named session as active because config-drift cannot prove the
// session is idle.
func namedSessionActivelyInUse(session beads.Bead, sp runtime.Provider, name string, clk clock.Clock) bool {
	_, active := namedSessionActiveUseReason(session, sp, name, clk)
	return active
}

func shouldDeferNamedSessionConfigDrift(session beads.Bead, store beads.Store, sp runtime.Provider, name string, clk clock.Clock, driftKey string) (string, bool, error) {
	reason, active := namedSessionActiveUseReason(session, sp, name, clk)
	if !active {
		return "", false, nil
	}
	switch reason {
	case "activity_unknown":
		return boundedNamedSessionConfigDriftDeferral(session, store, clk, driftKey, reason, namedSessionActivityThreshold)
	case "recent_activity":
		return boundedNamedSessionConfigDriftDeferral(session, store, clk, driftKey, reason, namedSessionRecentActivityConfigDriftDeferralLimit)
	}
	return reason, true, nil
}

func boundedNamedSessionConfigDriftDeferral(
	session beads.Bead,
	store beads.Store,
	clk clock.Clock,
	driftKey string,
	reason string,
	limit time.Duration,
) (string, bool, error) {
	if clk == nil {
		return reason, true, nil
	}
	now := clk.Now().UTC()
	if session.Metadata[namedSessionConfigDriftDeferredKeyMetadata] != driftKey {
		if err := recordNamedSessionConfigDriftDeferredAt(session, store, now, driftKey); err != nil {
			return "", false, err
		}
		return reason, true, nil
	}
	raw := session.Metadata[namedSessionConfigDriftDeferredAtMetadata]
	if raw == "" {
		if err := recordNamedSessionConfigDriftDeferredAt(session, store, now, driftKey); err != nil {
			return "", false, err
		}
		return reason, true, nil
	}
	deferredAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		if err := recordNamedSessionConfigDriftDeferredAt(session, store, now, driftKey); err != nil {
			return "", false, err
		}
		return reason, true, nil
	}
	if now.Sub(deferredAt) < limit {
		return reason, true, nil
	}
	return "", false, nil
}

func recordNamedSessionConfigDriftDeferredAt(session beads.Bead, store beads.Store, t time.Time, driftKey string) error {
	if store == nil || session.ID == "" {
		return nil
	}
	return store.SetMetadataBatch(session.ID, map[string]string{
		namedSessionConfigDriftDeferredAtMetadata:  t.UTC().Format(time.RFC3339),
		namedSessionConfigDriftDeferredKeyMetadata: driftKey,
	})
}

func clearNamedSessionConfigDriftDeferral(session beads.Bead, store beads.Store) error {
	if store == nil || session.ID == "" {
		return nil
	}
	if session.Metadata[namedSessionConfigDriftDeferredAtMetadata] == "" &&
		session.Metadata[namedSessionConfigDriftDeferredKeyMetadata] == "" {
		return nil
	}
	return store.SetMetadataBatch(session.ID, map[string]string{
		namedSessionConfigDriftDeferredAtMetadata:  "",
		namedSessionConfigDriftDeferredKeyMetadata: "",
	})
}

func namedSessionActiveUseReason(session beads.Bead, sp runtime.Provider, name string, clk clock.Clock) (string, bool) {
	if sp == nil || name == "" {
		return "", false
	}
	// Pending interaction means a user is actively waiting.
	if pendingInteractionKeepsAwake(session, sp, name, clk) {
		return "pending_interaction", true
	}
	// Tmux attachment means a user is watching.
	if sp.IsAttached(name) {
		return "attached", true
	}
	if namedSessionActivityUnknown(sp, name) {
		return "activity_unknown", true
	}
	if namedSessionRecentlyActive(sp, name, clk) {
		return "recent_activity", true
	}
	return "", false
}

func namedSessionActivityUnknown(sp runtime.Provider, name string) bool {
	sleepCapability := resolveSleepCapability(sp, name)
	return sleepCapability == runtime.SessionSleepCapabilityDisabled ||
		(sleepCapability == runtime.SessionSleepCapabilityTimedOnly && !sp.Capabilities().CanReportActivity)
}

func namedSessionRecentlyActive(sp runtime.Provider, name string, clk clock.Clock) bool {
	if clk == nil {
		return false
	}
	lastActivity, err := sp.GetLastActivity(name)
	return err == nil && !lastActivity.IsZero() && clk.Now().Sub(lastActivity) < namedSessionActivityThreshold
}

func resetConfiguredNamedSessionForConfigDrift(
	session *beads.Bead,
	store beads.Store,
	sp runtime.Provider,
	sessionName string,
	alive bool,
	nextState string,
	stderr io.Writer,
) {
	if session == nil || store == nil {
		return
	}
	nextState = defaultNamedSessionResetState(nextState)
	stopNamedSessionForConfigDrift(store, sp, sessionName, alive, stderr)
	batch := namedSessionConfigDriftResetBatch(nextState)
	if !recordNamedSessionConfigDriftReset(session, store, sessionName, batch, stderr) {
		return
	}
	applyNamedSessionConfigDriftReset(session, batch)
}

func defaultNamedSessionResetState(nextState string) string {
	if nextState == "" {
		return "asleep"
	}
	return nextState
}

func stopNamedSessionForConfigDrift(store beads.Store, sp runtime.Provider, sessionName string, alive bool, stderr io.Writer) {
	if !alive || sp == nil || sessionName == "" {
		return
	}
	if err := workerKillSessionTargetWithConfig("", store, sp, nil, sessionName); err != nil {
		fmt.Fprintf(stderr, "session reconciler: stopping config-drift named session %s: %v\n", sessionName, err) //nolint:errcheck
	}
}

func namedSessionConfigDriftResetBatch(nextState string) map[string]string {
	newSessionKey := ""
	if newKey, err := sessionpkg.GenerateSessionKey(); err == nil {
		newSessionKey = newKey
	}
	batch := sessionpkg.ConfigDriftResetPatch(sessionpkg.State(nextState), newSessionKey)
	batch[namedSessionConfigDriftDeferredAtMetadata] = ""
	batch[namedSessionConfigDriftDeferredKeyMetadata] = ""
	return batch
}

func recordNamedSessionConfigDriftReset(session *beads.Bead, store beads.Store, sessionName string, batch map[string]string, stderr io.Writer) bool {
	if err := store.SetMetadataBatch(session.ID, batch); err != nil {
		fmt.Fprintf(stderr, "session reconciler: recording config-drift repair for %s: %v\n", sessionName, err) //nolint:errcheck
		return false
	}
	return true
}

func applyNamedSessionConfigDriftReset(session *beads.Bead, batch map[string]string) {
	if session.Metadata == nil {
		session.Metadata = make(map[string]string, len(batch))
	}
	for key, value := range batch {
		session.Metadata[key] = value
	}
}

func shouldBeginIdleDrain(
	session *beads.Bead,
	eval wakeEvaluation,
	dt *drainTracker,
	sp runtime.Provider,
) bool {
	if session == nil {
		return false
	}
	if eval.Policy.Class == config.SessionSleepNonInteractive {
		return true
	}
	if !supportsIdleDrainProbe(eval, sp) {
		return false
	}
	probe, ok := dt.idleProbe(session.ID)
	if !ok || !probe.ready {
		return false
	}
	defer dt.clearIdleProbe(session.ID)
	if !probe.success {
		return false
	}
	return idleDrainProbeCompleted(session, probe, sp)
}

func supportsIdleDrainProbe(eval wakeEvaluation, sp runtime.Provider) bool {
	return sp != nil && eval.Policy.Capability == runtime.SessionSleepCapabilityFull
}

func idleDrainProbeCompleted(session *beads.Bead, probe idleProbeState, sp runtime.Provider) bool {
	lastActivity, err := workerSessionTargetLastActivityWithConfig("", nil, sp, nil, session.Metadata["session_name"])
	return err == nil && (lastActivity.IsZero() || !lastActivity.After(probe.completedAt))
}

func selectIdleProbeTargets(
	wakeTargets []wakeTarget,
	wakeEvals map[string]wakeEvaluation,
	dt *drainTracker,
) map[string]bool {
	targets := make(map[string]bool)
	if dt == nil {
		return targets
	}
	dt.mu.Lock()
	defer dt.mu.Unlock()
	activeProbes := activeIdleProbeCount(dt)
	limit := maxIdleSleepProbesPerTick - activeProbes
	if limit <= 0 {
		return targets
	}
	candidates := idleProbeCandidatesLocked(wakeTargets, wakeEvals, dt)
	if len(candidates) == 0 {
		if activeProbes == 0 {
			dt.IdleProbeCursor = 0
		}
		return targets
	}
	if limit > len(candidates) {
		limit = len(candidates)
	}
	start := dt.IdleProbeCursor % len(candidates)
	for i := 0; i < limit; i++ {
		targets[candidates[(start+i)%len(candidates)]] = true
	}
	dt.IdleProbeCursor = (start + limit) % len(candidates)
	return targets
}

func activeIdleProbeCount(dt *drainTracker) int {
	active := 0
	for _, probe := range dt.idleProbes {
		if probe != nil && !probe.ready {
			active++
		}
	}
	return active
}

func idleProbeCandidatesLocked(
	wakeTargets []wakeTarget,
	wakeEvals map[string]wakeEvaluation,
	dt *drainTracker,
) []string {
	var candidates []string
	for _, target := range wakeTargets {
		if idleProbeCandidate(target, wakeEvals, dt) {
			candidates = append(candidates, target.session.ID)
		}
	}
	return candidates
}

func idleProbeCandidate(target wakeTarget, wakeEvals map[string]wakeEvaluation, dt *drainTracker) bool {
	if !idleProbeTargetAvailable(target, dt) {
		return false
	}
	beadID := target.session.ID
	eval, ok := wakeEvals[beadID]
	if !ok || !idleProbeEvaluationEligible(eval) {
		return false
	}
	return eval.Policy.Class != config.SessionSleepNonInteractive
}

func idleProbeTargetAvailable(target wakeTarget, dt *drainTracker) bool {
	if target.session == nil || !target.alive {
		return false
	}
	beadID := target.session.ID
	return target.session.Metadata["sleep_intent"] == "" && dt.drains[beadID] == nil && dt.idleProbes[beadID] == nil
}

func idleProbeEvaluationEligible(eval wakeEvaluation) bool {
	return len(eval.Reasons) == 0 && eval.ConfigSuppressed && eval.Policy.enabled()
}

func launchIdleProbes(
	ctx context.Context,
	idleProbeTargets map[string]bool,
	wakeTargets []wakeTarget,
	dt *drainTracker,
	sp runtime.Provider,
	clk clock.Clock,
) {
	if len(idleProbeTargets) == 0 || dt == nil || sp == nil {
		return
	}
	wp, ok := sp.(runtime.IdleWaitProvider)
	if !ok {
		return
	}
	for _, target := range wakeTargets {
		launchIdleProbe(ctx, target, idleProbeTargets, dt, wp, clk)
	}
}

func launchIdleProbe(
	ctx context.Context,
	target wakeTarget,
	idleProbeTargets map[string]bool,
	dt *drainTracker,
	wp runtime.IdleWaitProvider,
	clk clock.Clock,
) {
	if target.session == nil || !idleProbeTargets[target.session.ID] {
		return
	}
	name := target.session.Metadata["session_name"]
	probe := dt.startIdleProbe(target.session.ID)
	if name == "" || probe == nil {
		return
	}
	go func(beadID, sessionName string, probe *idleProbeState) {
		err := wp.WaitForIdle(ctx, sessionName, idleSleepProbeTimeout)
		dt.finishIdleProbe(beadID, probe, err == nil, clk.Now().UTC())
	}(target.session.ID, name, probe)
}

func clearCompletedIdleProbe(beadID string, dt *drainTracker) {
	if dt == nil {
		return
	}
	probe, ok := dt.idleProbe(beadID)
	if ok && probe.ready {
		dt.clearIdleProbe(beadID)
	}
}

func clearMissingIdleProbes(dt *drainTracker, beadByID map[string]*beads.Bead) {
	if dt == nil {
		return
	}
	dt.mu.Lock()
	var stale []string
	for id := range dt.idleProbes {
		if beadByID[id] == nil {
			stale = append(stale, id)
		}
	}
	dt.mu.Unlock()
	for _, id := range stale {
		dt.clearIdleProbe(id)
	}
}

// resolveTaskWorkDir checks the agent's assigned task beads for a work_dir
// metadata field. If a task bead has work_dir set and the directory exists
// on disk, that path is returned. This lets the reconciler start the agent
// in the worktree that the previous session (or this session's prior run)
// created, without any prompt-side logic.
func resolveTaskWorkDir(store beads.Store, assignees ...string) string {
	seen := make(map[string]bool, len(assignees))
	for _, assignee := range assignees {
		assignee = strings.TrimSpace(assignee)
		if assignee == "" || seen[assignee] {
			continue
		}
		seen[assignee] = true
		assigned, err := store.List(beads.ListQuery{
			Assignee: assignee,
			Status:   "in_progress",
			Live:     true,
			Sort:     beads.SortCreatedDesc,
		})
		if err != nil {
			continue
		}
		for _, b := range assigned {
			wd := b.Metadata["work_dir"]
			if wd != "" {
				if info, err := os.Stat(wd); err == nil && info.IsDir() {
					return wd
				}
			}
		}
	}
	return ""
}

// resolveSessionCommand returns the command to use when starting a session.
// On a fresh provider start (first boot or wake_mode=fresh), it uses
// SessionIDFlag to create a new provider conversation with the given key as
// its ID. Otherwise it resumes the existing conversation.
func resolveSessionCommand(command, sessionKey string, rp *config.ResolvedProvider, firstStart, forceFresh bool) string {
	if (firstStart || forceFresh) && rp.SessionIDFlag != "" {
		return command + " " + rp.SessionIDFlag + " " + sessionKey
	}
	return resolveResumeCommand(command, sessionKey, rp)
}

// resolveResumeCommand returns the command to use when resuming a session.
// Priority: explicit resume_command (with {{.SessionKey}} expansion) >
// ResumeFlag/ResumeStyle auto-construction > original command unchanged.
func resolveResumeCommand(command, sessionKey string, rp *config.ResolvedProvider) string {
	// Explicit resume_command takes precedence.
	if rp.ResumeCommand != "" {
		return strings.ReplaceAll(rp.ResumeCommand, "{{.SessionKey}}", sessionKey)
	}
	// Fall back to ResumeFlag/ResumeStyle auto-construction.
	if rp.ResumeFlag == "" {
		return command
	}
	switch rp.ResumeStyle {
	case "subcommand":
		parts := strings.SplitN(command, " ", 2)
		if len(parts) == 2 {
			return parts[0] + " " + rp.ResumeFlag + " " + sessionKey + " " + parts[1]
		}
		return command + " " + rp.ResumeFlag + " " + sessionKey
	default: // "flag"
		return command + " " + rp.ResumeFlag + " " + sessionKey
	}
}
