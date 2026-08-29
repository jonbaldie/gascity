package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func (h *sessionChaosHarness) createSessionIntent() {
	if h.sessionID != "" {
		return
	}
	info, err := h.manager.CreateBeadOnly(
		h.template,
		"Chaos worker",
		h.command,
		"",
		"fake",
		"",
		nil,
		sessionpkg.ProviderResume{},
	)
	if err != nil {
		h.failf("CreateBeadOnly: %v", err)
	}
	h.sessionID = info.ID
	h.sessionName = info.SessionName
	h.setDesired(true)
	h.record("create-session id=%s name=%s", h.sessionID, h.sessionName)
}

func (h *sessionChaosHarness) templateParams() TemplateParams {
	return TemplateParams{
		Command:      h.command,
		SessionName:  h.sessionName,
		TemplateName: h.template,
		InstanceName: h.template,
		ResolvedProvider: &config.ResolvedProvider{
			Command:                   h.command,
			PromptMode:                "none",
			ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "fake"},
		},
	}
}

func (h *sessionChaosHarness) setDesired(on bool) {
	if h.sessionName == "" {
		return
	}
	h.desired = on
	if on {
		h.env.desiredState[h.sessionName] = h.templateParams()
		return
	}
	delete(h.env.desiredState, h.sessionName)
}

func (h *sessionChaosHarness) reconcileTick() {
	sessions, err := loadSessionBeads(h.env.store)
	if err != nil {
		h.failf("loadSessionBeads: %v", err)
	}
	woken := h.env.reconcile(sessions)
	h.record("reconcile open=%d woken=%d", len(sessions), woken)
	h.assertPostReconcileInvariants()
}

func (h *sessionChaosHarness) reconcileTickWithIdle(it idleTracker) {
	sessions, err := loadSessionBeads(h.env.store)
	if err != nil {
		h.failf("loadSessionBeads: %v", err)
	}
	poolDesired := make(map[string]int)
	for _, tp := range h.env.desiredState {
		if tp.TemplateName != "" {
			poolDesired[tp.TemplateName]++
		}
	}
	woken := reconcileSessionBeads(reconcileSessionRequest{
		inputs:   reconcileSessionInputs{ctx: context.Background(), sessions: sessions, desiredState: h.env.desiredState, configuredNames: configuredSessionNames(h.env.cfg, "", h.env.store), assignedWorkBeads: nil, readyWaitSet: nil, poolDesired: poolDesired, storeQueryPartial: false, workSet: nil, cityName: ""},
		services: reconcileSessionServices{cfg: h.env.cfg, sp: h.env.sp, store: h.env.store, dops: nil, dt: h.env.dt, it: it, clk: h.env.clk, rec: h.env.rec},
		output:   reconcileSessionOutput{startupTimeout: 0, driftDrainTimeout: 0, stdout: &h.env.stdout, stderr: &h.env.stderr},
	})
	h.record("reconcile-with-idle open=%d woken=%d", len(sessions), woken)
	h.assertPostReconcileInvariants()
}

func (h *sessionChaosHarness) reconcileTickWithDrainOps() {
	sessions, err := loadSessionBeads(h.env.store)
	if err != nil {
		h.failf("loadSessionBeads: %v", err)
	}
	poolDesired := make(map[string]int)
	for _, tp := range h.env.desiredState {
		if tp.TemplateName != "" {
			poolDesired[tp.TemplateName]++
		}
	}
	woken := reconcileSessionBeads(reconcileSessionRequest{
		inputs:   reconcileSessionInputs{ctx: context.Background(), sessions: sessions, desiredState: h.env.desiredState, configuredNames: configuredSessionNames(h.env.cfg, "", h.env.store), assignedWorkBeads: nil, readyWaitSet: nil, poolDesired: poolDesired, storeQueryPartial: false, workSet: nil, cityName: ""},
		services: reconcileSessionServices{cfg: h.env.cfg, sp: h.env.sp, store: h.env.store, dops: newDrainOps(h.env.sp), dt: h.env.dt, it: nil, clk: h.env.clk, rec: h.env.rec},
		output:   reconcileSessionOutput{startupTimeout: 0, driftDrainTimeout: 0, stdout: &h.env.stdout, stderr: &h.env.stderr},
	})
	h.record("reconcile-with-drain-ops open=%d woken=%d", len(sessions), woken)
	h.assertPostReconcileInvariants()
}

func (h *sessionChaosHarness) reconcileTickWithReadyWait(readyWaitSet map[string]bool) {
	sessions, err := loadSessionBeads(h.env.store)
	if err != nil {
		h.failf("loadSessionBeads: %v", err)
	}
	poolDesired := make(map[string]int)
	for _, tp := range h.env.desiredState {
		if tp.TemplateName != "" {
			poolDesired[tp.TemplateName]++
		}
	}
	woken := reconcileSessionBeads(reconcileSessionRequest{
		inputs:   reconcileSessionInputs{ctx: context.Background(), sessions: sessions, desiredState: h.env.desiredState, configuredNames: configuredSessionNames(h.env.cfg, "", h.env.store), assignedWorkBeads: nil, readyWaitSet: readyWaitSet, poolDesired: poolDesired, storeQueryPartial: false, workSet: nil, cityName: ""},
		services: reconcileSessionServices{cfg: h.env.cfg, sp: h.env.sp, store: h.env.store, dops: nil, dt: h.env.dt, it: nil, clk: h.env.clk, rec: h.env.rec},
		output:   reconcileSessionOutput{startupTimeout: 0, driftDrainTimeout: 0, stdout: &h.env.stdout, stderr: &h.env.stderr},
	})
	h.record("reconcile-with-ready-wait open=%d woken=%d", len(sessions), woken)
	h.assertPostReconcileInvariants()
}

func (h *sessionChaosHarness) assertCreatingIntent() {
	b := h.mustBead()
	if got := b.Metadata["state"]; got != string(sessionpkg.StateCreating) {
		h.failf("new intent state = %q, want creating", got)
	}
	if got := b.Metadata["pending_create_claim"]; got != "true" {
		h.failf("new intent pending_create_claim = %q, want true", got)
	}
	if h.env.sp.IsRunning(h.sessionName) {
		h.failf("CreateBeadOnly started runtime for %q before reconcile", h.sessionName)
	}
}

func (h *sessionChaosHarness) assertStarted() {
	b := h.mustBead()
	if b.Status == "closed" {
		h.failf("session closed during first reconcile")
	}
	if got := b.Metadata["state"]; got != string(sessionpkg.StateActive) {
		h.failf("state after first reconcile = %q, want active", got)
	}
	if got := strings.TrimSpace(b.Metadata["pending_create_claim"]); got != "" {
		h.failf("pending_create_claim after first reconcile = %q, want cleared", got)
	}
	if !h.env.sp.IsRunning(h.sessionName) {
		h.failf("runtime %q not running after first reconcile", h.sessionName)
	}
	h.assertLastStartConfigMatches(b)
}

func (h *sessionChaosHarness) runRandomAction() {
	actions := []sessionChaosAction{
		{name: "reconcile", run: h.reconcileTick},
		{name: "reconcile", run: h.reconcileTick},
		{name: "reconcile-with-drain-ops", run: h.reconcileTickWithDrainOps},
		{name: "advance-clock", run: h.advanceClock},
		{name: "provider-exit", run: h.injectProviderExit},
		{name: "request-restart", run: h.requestRestart},
		{name: "toggle-desired", run: h.toggleDesired},
		{name: "toggle-config-suspended", run: h.toggleConfigSuspended},
		{name: "toggle-pin", run: h.togglePin},
		{name: "toggle-attached", run: h.toggleAttached},
		{name: "toggle-pending-interaction", run: h.togglePendingInteraction},
		{name: "suspend", run: h.suspendSession},
		{name: "wake", run: h.wakeSession},
		{name: "archive-continuity", run: h.archiveContinuity},
		{name: "reactivate", run: h.reactivateSession},
		{name: "start-failure", run: h.injectStartFailure},
	}
	action := actions[h.rng.Intn(len(actions))]
	h.record("action=%s", action.name)
	action.run()
}

func (h *sessionChaosHarness) advanceClock() {
	durations := []time.Duration{
		time.Second,
		5 * time.Second,
		stabilityThreshold + time.Second,
		staleCreatingStateTimeout + time.Second,
		defaultDrainTimeout + time.Second,
		defaultQuarantineDuration + time.Second,
	}
	d := durations[h.rng.Intn(len(durations))]
	h.env.clk.Time = h.env.clk.Time.Add(d)
	h.record("clock += %s now=%s", d, h.env.clk.Now().UTC().Format(time.RFC3339))
}

func (h *sessionChaosHarness) injectProviderExit() {
	if h.sessionName == "" {
		return
	}
	if err := h.env.sp.Stop(h.sessionName); err != nil {
		h.failf("provider exit %s: %v", h.sessionName, err)
	}
	h.record("provider-exit name=%s", h.sessionName)
}

func (h *sessionChaosHarness) requestRestart() {
	if h.sessionName == "" || h.currentBeadClosed() {
		h.record("request-restart skipped")
		return
	}
	all, err := h.env.store.List(beads.ListQuery{Label: sessionBeadLabel})
	if err != nil {
		h.record("request-restart skipped: %v", err)
		return
	}
	for _, bead := range all {
		if !sessionpkg.IsSessionBeadOrRepairable(bead) || bead.Status == "closed" {
			continue
		}
		if bead.Metadata["session_name"] == h.sessionName {
			if err := h.env.store.SetMetadata(bead.ID, "restart_requested", "true"); err != nil {
				h.record("request-restart skipped: %v", err)
			} else {
				h.record("request-restart name=%s", h.sessionName)
			}
			return
		}
	}
	h.record("request-restart skipped: no open session bead for %q", h.sessionName)
}

func (h *sessionChaosHarness) toggleDesired() {
	h.setDesired(!h.desired)
	h.record("desired=%t", h.desired)
}

func (h *sessionChaosHarness) toggleConfigSuspended() {
	if len(h.env.cfg.Agents) == 0 {
		return
	}
	h.env.cfg.Agents[0].Suspended = !h.env.cfg.Agents[0].Suspended
	h.setDesired(!h.env.cfg.Agents[0].Suspended)
	h.record("config-suspended=%t desired=%t", h.env.cfg.Agents[0].Suspended, h.desired)
}

func (h *sessionChaosHarness) togglePin() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	next := ""
	if b.Metadata["pin_awake"] != "true" {
		next = "true"
	}
	if err := h.env.store.SetMetadata(b.ID, "pin_awake", next); err != nil {
		h.failf("pin_awake=%q: %v", next, err)
	}
	h.record("pin_awake=%q", next)
}

func (h *sessionChaosHarness) toggleAttached() {
	if h.sessionName == "" {
		return
	}
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	next := !h.env.sp.IsAttached(h.sessionName)
	h.env.sp.SetAttached(h.sessionName, next)
	h.record("attached=%t", next)
}

func (h *sessionChaosHarness) togglePendingInteraction() {
	if h.sessionName == "" {
		return
	}
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	pending, err := h.env.sp.Pending(h.sessionName)
	if err != nil {
		h.failf("pending interaction lookup: %v", err)
	}
	if pending != nil {
		h.env.sp.SetPendingInteraction(h.sessionName, nil)
		h.record("pending-interaction=false")
		return
	}
	h.env.sp.SetPendingInteraction(h.sessionName, &runtime.PendingInteraction{
		RequestID: fmt.Sprintf("chaos-%d-%d", h.seed, h.step),
		Kind:      "question",
		Prompt:    "chaos test",
	})
	h.record("pending-interaction=true")
}

func (h *sessionChaosHarness) suspendSession() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	if strings.TrimSpace(b.Metadata["pending_create_claim"]) == "true" {
		h.record("suspend skipped: pending create")
		return
	}
	if err := h.manager.Suspend(b.ID); err != nil {
		h.record("suspend skipped: %v", err)
		return
	}
	h.record("suspend id=%s", b.ID)
}

func (h *sessionChaosHarness) wakeSession() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	if _, err := sessionpkg.WakeSession(h.env.store, b, h.env.clk.Now().UTC()); err != nil {
		h.record("wake skipped: %v", err)
		return
	}
	h.record("wake id=%s", b.ID)
}

func (h *sessionChaosHarness) archiveContinuity() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	if h.env.sp.IsRunning(h.sessionName) {
		if err := h.manager.Kill(b.ID); err != nil {
			h.record("archive kill skipped: %v", err)
		}
	}
	if err := h.manager.Archive(b.ID, "chaos-archive"); err != nil {
		h.record("archive skipped: %v", err)
		return
	}
	if h.rng.Intn(2) == 0 {
		if err := h.env.store.SetMetadata(b.ID, "continuity_eligible", "true"); err != nil {
			h.failf("mark continuity eligible: %v", err)
		}
		h.record("archive continuity=true")
		return
	}
	h.record("archive continuity=false")
}

func (h *sessionChaosHarness) reactivateSession() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	view := sessionpkg.ProjectLifecycle(sessionpkg.LifecycleInput{
		Status:   b.Status,
		Metadata: b.Metadata,
		Now:      h.env.clk.Now(),
	})
	switch view.BaseState {
	case sessionpkg.BaseStateArchived, sessionpkg.BaseStateQuarantined:
	default:
		h.record("reactivate skipped: state=%s", view.BaseState)
		return
	}
	if err := h.manager.Reactivate(b.ID); err != nil {
		h.record("reactivate skipped: %v", err)
		return
	}
	h.record("reactivate id=%s", b.ID)
}

func (h *sessionChaosHarness) injectStartFailure() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" || h.sessionName == "" {
		return
	}
	if state, conflict := sessionpkg.LifecycleWakeConflictState(b.Status, b.Metadata); conflict {
		h.record("start-failure skipped: wake conflict state=%s", state)
		return
	}
	view := sessionpkg.ProjectLifecycle(sessionpkg.LifecycleInput{
		Status:   b.Status,
		Metadata: b.Metadata,
		Now:      h.env.clk.Now(),
	})
	switch view.BaseState {
	case sessionpkg.BaseStateActive, sessionpkg.BaseStateAsleep, sessionpkg.BaseStateStopped:
	default:
		h.record("start-failure skipped: state=%s", view.BaseState)
		return
	}
	h.setDesired(true)
	if len(h.env.cfg.Agents) > 0 {
		h.env.cfg.Agents[0].Suspended = false
	}
	_ = h.env.sp.Stop(h.sessionName)
	if err := h.env.store.SetMetadataBatch(b.ID, map[string]string{
		"state":                string(sessionpkg.StateActive),
		"pending_create_claim": "",
		"last_woke_at":         "",
		"pin_awake":            "true",
		"quarantined_until":    "",
		"restart_requested":    "",
		"wait_hold":            "",
	}); err != nil {
		h.failf("prepare start failure: %v", err)
	}
	startsBefore := h.countRuntimeCalls("Start")
	h.env.sp.StartErrors[h.sessionName] = errors.New("chaos start failure")
	h.record("start-failure armed")
	h.reconcileTick()
	delete(h.env.sp.StartErrors, h.sessionName)
	h.assertStartFailureRecorded(startsBefore)
	h.record("start-failure cleared")
}

func (h *sessionChaosHarness) assertStartFailureRecorded(startsBefore int) {
	startsAfter := h.countRuntimeCalls("Start")
	if startsAfter <= startsBefore {
		h.failf("start failure action did not attempt a runtime start")
	}
	b := h.mustBead()
	if h.env.sp.IsRunning(h.sessionName) {
		h.failf("runtime %q running after injected start failure", h.sessionName)
	}
	if b.Status == "closed" {
		h.failf("injected non-create start failure closed bead with reason %q", b.Metadata["close_reason"])
	}
	if got := strings.TrimSpace(b.Metadata["pending_create_claim"]); got != "" {
		h.failf("start failure left pending_create_claim=%q", got)
	}
	if got := strings.TrimSpace(b.Metadata["last_woke_at"]); got != "" {
		h.failf("start failure left last_woke_at=%q", got)
	}
	attempts, _ := strconv.Atoi(b.Metadata["wake_attempts"])
	if attempts <= 0 && strings.TrimSpace(b.Metadata["quarantined_until"]) == "" {
		h.failf("start failure did not record wake_attempts or quarantine")
	}
}

func (h *sessionChaosHarness) assertInvariants() {
	b, ok := h.currentBead()
	if !ok {
		return
	}
	if b.Metadata == nil {
		h.failf("session bead metadata is nil")
	}
	state := strings.TrimSpace(b.Metadata["state"])
	if b.Status != "closed" && state == "" {
		h.failf("open session has empty state")
	}
	if b.Status != "closed" && !knownChaosLifecycleState(state) {
		h.failf("open session has invalid lifecycle state %q", state)
	}
	if b.Status != "closed" && !sessionpkg.LifecycleIdentityReleased(b.Status, b.Metadata) && strings.TrimSpace(b.Metadata["session_name"]) == "" {
		h.failf("open session with retained identity has empty session_name")
	}

	runtimeName := strings.TrimSpace(b.Metadata["session_name"])
	if runtimeName == "" {
		runtimeName = h.sessionName
	} else {
		h.sessionName = runtimeName
	}
	running := runtimeName != "" && h.env.sp.IsRunning(runtimeName)
	if b.Status == "closed" && running {
		h.failf("closed session still has running runtime %q", runtimeName)
	}
	if running {
		switch sessionpkg.State(state) {
		case sessionpkg.StateActive, sessionpkg.StateAwake, sessionpkg.StateDraining:
			// These are the only lifecycle states that may own a live
			// runtime after an action has completed.
		default:
			h.failf("runtime %q running while state=%q", runtimeName, state)
		}
		if strings.TrimSpace(b.Metadata["pending_create_claim"]) != "" {
			h.failf("running session retained pending_create_claim=%q", b.Metadata["pending_create_claim"])
		}
		h.assertLastStartConfigMatches(b)
	}
	if state == string(sessionpkg.StateArchived) && b.Metadata["continuity_eligible"] != "true" && running {
		h.failf("continuity-ineligible archive still running runtime %q", runtimeName)
	}
	if b.Status != "closed" && strings.TrimSpace(b.Metadata["pending_create_claim"]) == "true" && state != string(sessionpkg.StateCreating) {
		h.failf("pending_create_claim=true with state=%q", state)
	}
}

func (h *sessionChaosHarness) assertPostReconcileInvariants() {
	b, ok := h.currentBead()
	if !ok || b.Status == "closed" {
		return
	}
	runtimeName := strings.TrimSpace(b.Metadata["session_name"])
	if runtimeName == "" {
		runtimeName = h.sessionName
	}
	if runtimeName == "" {
		return
	}
	if pendingInteractionKeepsAwake(b, h.env.sp, runtimeName, h.env.clk) {
		if ds := h.env.dt.get(b.ID); ds != nil {
			if !drainReasonCancelable(ds.reason) {
				return
			}
			h.failf("pending interaction coexists with active drain after reconcile: %+v", *ds)
		}
	}
}

func (h *sessionChaosHarness) assertLastStartConfigMatches(b beads.Bead) {
	cfg := h.env.sp.LastStartConfig(h.sessionName)
	if cfg == nil {
		h.failf("runtime %q is running without a recorded Start config", h.sessionName)
	}
	if cfg.Command == "" {
		h.failf("runtime %q started with empty command", h.sessionName)
	}
	env := cfg.Env
	if env["GC_SESSION_ID"] != b.ID {
		h.failf("GC_SESSION_ID = %q, want %q", env["GC_SESSION_ID"], b.ID)
	}
	if env["GC_SESSION_NAME"] != h.sessionName {
		h.failf("GC_SESSION_NAME = %q, want %q", env["GC_SESSION_NAME"], h.sessionName)
	}
	if env["GC_TEMPLATE"] != h.template {
		h.failf("GC_TEMPLATE = %q, want %q", env["GC_TEMPLATE"], h.template)
	}
	if env["GC_INSTANCE_TOKEN"] == "" {
		h.failf("GC_INSTANCE_TOKEN is empty")
	}
	if env["GC_RUNTIME_EPOCH"] == "" {
		h.failf("GC_RUNTIME_EPOCH is empty")
	}
	if env["GC_CONTINUATION_EPOCH"] == "" {
		h.failf("GC_CONTINUATION_EPOCH is empty")
	}
}

func (h *sessionChaosHarness) currentBead() (beads.Bead, bool) {
	if h.sessionID == "" {
		return beads.Bead{}, false
	}
	b, err := h.env.store.Get(h.sessionID)
	if err != nil {
		h.failf("session bead %q not found: %v", h.sessionID, err)
	}
	return b, true
}

func (h *sessionChaosHarness) currentBeadClosed() bool {
	b, ok := h.currentBead()
	return !ok || b.Status == "closed"
}

func (h *sessionChaosHarness) mustBead() beads.Bead {
	h.t.Helper()
	b, ok := h.currentBead()
	if !ok {
		h.failf("session bead %q not found", h.sessionID)
	}
	return b
}

func (h *sessionChaosHarness) record(format string, args ...any) {
	h.trace = append(h.trace, fmt.Sprintf("%02d: %s", h.step, fmt.Sprintf(format, args...)))
}

func (h *sessionChaosHarness) countRuntimeCalls(method string) int {
	count := 0
	for _, call := range h.env.sp.Calls {
		if call.Method == method && call.Name == h.sessionName {
			count++
		}
	}
	return count
}

func (h *sessionChaosHarness) failf(format string, args ...any) {
	h.t.Helper()
	h.t.Fatalf("%s\n%s", fmt.Sprintf(format, args...), h.debugDump())
}

func (h *sessionChaosHarness) debugDump() string {
	var sections []string
	sections = append(sections,
		fmt.Sprintf("seed=%d step=%d now=%s desired=%t", h.seed, h.step, h.env.clk.Now().UTC().Format(time.RFC3339), h.desired),
		"trace:\n"+strings.Join(h.trace, "\n"),
	)
	if h.sessionID != "" {
		if b, err := h.env.store.Get(h.sessionID); err == nil {
			sections = append(sections, "session:\n"+jsonForDebug(b))
		}
	}
	sections = append(sections,
		"provider calls:\n"+formatRuntimeCalls(h.env.sp.Calls),
		"stdout:\n"+h.env.stdout.String(),
		"stderr:\n"+h.env.stderr.String(),
	)
	return strings.Join(sections, "\n\n")
}
