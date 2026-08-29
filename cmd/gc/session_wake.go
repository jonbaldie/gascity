package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessions "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/worker"
)

// errTokenMismatch indicates the running session's instance token
// doesn't match the expected one — the session was re-woken by a
// different incarnation and this drain/stop is stale.
var errTokenMismatch = errors.New("instance token mismatch")

// preWakeCommit persists a new incarnation (generation + token) BEFORE
// starting the process. This is Phase 1 of the two-phase wake protocol.
// Returns the new generation and instance token on success.
func preWakeCommit(
	session *beads.Bead,
	store beads.Store,
	clk clock.Clock,
) (newGen int, token string, err error) {
	name := session.Metadata["session_name"]
	if !sessions.IsSessionNameSyntaxValid(name) {
		return 0, "", fmt.Errorf("invalid session_name %q", name)
	}

	gen, _ := strconv.Atoi(session.Metadata["generation"])
	newGen = gen + 1
	token = sessions.NewInstanceToken()
	continuationEpoch, _ := strconv.Atoi(session.Metadata["continuation_epoch"])
	if continuationEpoch <= 0 {
		continuationEpoch = sessions.DefaultContinuationEpoch
	}
	if shouldBumpContinuationEpoch(session.Metadata) {
		continuationEpoch++
	}

	sleepReason := ""
	if session.Metadata["sleep_reason"] == "idle-timeout" {
		// Preserve the idle-timeout wake override until the replacement
		// session has actually started. Failed starts must retry next tick.
		sleepReason = "idle-timeout"
	}

	freshWake := session.Metadata["wake_mode"] == "fresh"
	batch := sessions.PreWakePatch(sessions.PreWakePatchInput{
		Generation:        newGen,
		InstanceToken:     token,
		ContinuationEpoch: continuationEpoch,
		Now:               clk.Now(),
		SleepReason:       sleepReason,
		FreshWake:         freshWake,
	})
	if writeErr := store.SetMetadataBatch(session.ID, batch); writeErr != nil {
		return 0, "", fmt.Errorf("pre-wake metadata commit: %w", writeErr)
	}
	traceFreshWakeMetadataReset(name, session.Metadata, batch, freshWake)
	if session.Metadata == nil {
		session.Metadata = make(map[string]string, len(batch))
	}
	for k, v := range batch {
		session.Metadata[k] = v
	}

	return newGen, token, nil
}

func traceFreshWakeMetadataReset(name string, before map[string]string, batch sessions.MetadataPatch, freshWake bool) {
	if !freshWake || os.Getenv("GC_TMUX_TRACE") != "1" {
		return
	}
	cleared := make([]string, 0, len(sessions.FreshWakeConversationResetKeys()))
	for _, key := range sessions.FreshWakeConversationResetKeys() {
		if strings.TrimSpace(before[key]) == "" || batch[key] != "" {
			continue
		}
		cleared = append(cleared, key)
	}
	if len(cleared) == 0 {
		return
	}
	log.Printf(
		"[WAKE-TRACE] preWakeCommit session=%s wake_mode=fresh cleared_provider_metadata=%s",
		name,
		strings.Join(cleared, ","),
	)
}

func shouldBumpContinuationEpoch(meta map[string]string) bool {
	if meta == nil {
		return false
	}
	if meta["continuation_reset_pending"] != "" {
		return true
	}
	return meta["wake_mode"] == "fresh" && meta["last_woke_at"] != ""
}

// validateWorkDir ensures the path is safe to use as a working directory.
func validateWorkDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if abs != filepath.Clean(abs) {
		return fmt.Errorf("non-canonical path")
	}
	info, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory")
	}
	return nil
}

// beginSessionDrain initiates an async drain. Returns immediately.
// The drainTracker stores in-memory state; advanceSessionDrains progresses it.
//
// Returns true when this call enqueued a new drain (a state transition) and
// false when a drain was already enqueued for this session (no-op). Callers
// that emit user-visible log lines or convergence events tied to the drain
// MUST gate on the return value — otherwise those emissions fire every
// reconciler tick for the life of a stuck drain.
//
// The interrupt signal (Ctrl-C) is NOT sent immediately. It is deferred to
// the next reconciler tick via advanceSessionDrains. This gives the drain
// one full tick to be canceled (e.g., if the session was falsely orphaned
// due to a transient store failure) before any signal reaches the process.
// Without this, a single bad tick can interrupt a working agent mid-tool-call.
func beginSessionDrain(
	session beads.Bead,
	_ runtime.Provider, // kept for caller compatibility; interrupt deferred to advanceSessionDrains
	dt *drainTracker,
	reason string,
	clk clock.Clock,
	timeout time.Duration,
) bool {
	name := session.Metadata["session_name"]
	if dt.get(session.ID) != nil {
		if os.Getenv("GC_TMUX_TRACE") == "1" {
			log.Printf("[DRAIN-TRACE] beginSessionDrain session=%s reason=%s noop=already-draining", name, reason)
		}
		return false
	}
	gen, _ := strconv.Atoi(session.Metadata["generation"])

	dt.set(session.ID, &drainState{
		startedAt:  clk.Now(),
		deadline:   clk.Now().Add(timeout),
		reason:     reason,
		generation: gen,
	})

	if os.Getenv("GC_TMUX_TRACE") == "1" {
		log.Printf("[DRAIN-TRACE] beginSessionDrain session=%s reason=%s", name, reason)
	}
	telemetry.RecordDrainTransition(context.Background(), name, reason, "begin")
	return true
}

func drainReasonCancelable(reason string) bool {
	return reason != "config-drift" && reason != "orphaned" && reason != "suspended"
}

func pendingDrainReasonCancelable(reason string) bool {
	return reason != "orphaned" && reason != "suspended"
}

const (
	reconcilerDrainAckSourceKey     = "GC_DRAIN_ACK_SOURCE"
	reconcilerDrainAckSourceValue   = "reconciler"
	drainAckSourceAgentValue        = "agent"
	reconcilerDrainAckReasonKey     = "GC_DRAIN_REASON"
	reconcilerDrainAckGenerationKey = "GC_DRAIN_GENERATION"
)

func setReconcilerDrainAckMetadata(sp runtime.Provider, name string, ds *drainState) error {
	if ds == nil {
		return nil
	}
	if err := sp.SetMeta(name, reconcilerDrainAckSourceKey, reconcilerDrainAckSourceValue); err != nil {
		return err
	}
	if err := sp.SetMeta(name, reconcilerDrainAckReasonKey, ds.reason); err != nil {
		clearReconcilerDrainAckMetadata(sp, name)
		return err
	}
	if err := sp.SetMeta(name, reconcilerDrainAckGenerationKey, strconv.Itoa(ds.generation)); err != nil {
		clearReconcilerDrainAckMetadata(sp, name)
		return err
	}
	if err := sp.SetMeta(name, "GC_DRAIN_ACK", "1"); err != nil {
		clearReconcilerDrainAckMetadata(sp, name)
		return err
	}
	return nil
}

func clearReconcilerDrainAckMetadata(sp runtime.Provider, name string) {
	for _, key := range []string{"GC_DRAIN_ACK", reconcilerDrainAckSourceKey, reconcilerDrainAckReasonKey, reconcilerDrainAckGenerationKey} {
		if err := sp.RemoveMeta(name, key); err != nil {
			log.Printf("session wake: clearing reconciler drain ack metadata %s for %s: %v", key, name, err)
		}
	}
}

// cancelSessionDrain removes a cancelable drain if wake reasons reappeared for
// the same generation. If GC_DRAIN_ACK was already set by the reconciler
// (deferred drain signal), it is cleared so the Phase 1 drain-ack check doesn't
// kill the session.
func cancelSessionDrain(session beads.Bead, sp runtime.Provider, dt *drainTracker) bool {
	return cancelSessionDrainIf(session, sp, dt, drainReasonCancelable)
}

func cancelSessionDrainForPending(session beads.Bead, sp runtime.Provider, dt *drainTracker) bool {
	return cancelSessionDrainIf(session, sp, dt, pendingDrainReasonCancelable)
}

func cancelSessionDrainIf(session beads.Bead, sp runtime.Provider, dt *drainTracker, canCancel func(string) bool) bool {
	ds := dt.get(session.ID)
	if ds == nil {
		return false
	}
	if !canCancel(ds.reason) {
		return false
	}
	gen, _ := strconv.Atoi(session.Metadata["generation"])
	if gen == ds.generation {
		dt.clearIdleProbe(session.ID)
		dt.remove(session.ID)
		name := session.Metadata["session_name"]
		// Clear GC_DRAIN_ACK if it was set — prevents stale ack from
		// killing the session on the next Phase 1 drain-ack check.
		if ds.ackSet {
			clearReconcilerDrainAckMetadata(sp, name)
		}
		telemetry.RecordDrainTransition(context.Background(), name, ds.reason, "cancel")
		return true
	}
	return false
}

func cancelReconcilerAckedDrain(session beads.Bead, sp runtime.Provider, dt *drainTracker) bool {
	if dt == nil {
		return false
	}
	name := strings.TrimSpace(session.Metadata["session_name"])
	reason, ok := reconcilerDrainAckMatchesSession(session, sp, name)
	if !ok || !pendingDrainReasonCancelable(reason) {
		return false
	}
	ds := dt.get(session.ID)
	if ds == nil || !ds.ackSet {
		return false
	}
	return cancelSessionDrainForPending(session, sp, dt)
}

func reconcilerDrainAckMatchesSession(session beads.Bead, sp runtime.Provider, name string) (string, bool) {
	if sp == nil || name == "" {
		return "", false
	}
	reason, expectedGeneration, ok := readReconcilerDrainAck(sp, name)
	if !ok {
		return "", false
	}
	currentGeneration := strings.TrimSpace(session.Metadata["generation"])
	if currentGeneration == "" || currentGeneration != expectedGeneration {
		return "", false
	}
	return reason, true
}

func readReconcilerDrainAck(sp runtime.Provider, name string) (string, string, bool) {
	source, err := sp.GetMeta(name, reconcilerDrainAckSourceKey)
	if err != nil || source != reconcilerDrainAckSourceValue {
		return "", "", false
	}
	reason, err := sp.GetMeta(name, reconcilerDrainAckReasonKey)
	if err != nil || reason == "" {
		return "", "", false
	}
	expectedGeneration, err := sp.GetMeta(name, reconcilerDrainAckGenerationKey)
	if err != nil || expectedGeneration == "" {
		return "", "", false
	}
	return reason, expectedGeneration, true
}

func staleReconcilerDrainAck(session beads.Bead, sp runtime.Provider, name string) bool {
	if sp == nil || name == "" {
		return false
	}
	source, err := sp.GetMeta(name, reconcilerDrainAckSourceKey)
	if err != nil || source != reconcilerDrainAckSourceValue {
		return false
	}
	expectedGeneration, err := sp.GetMeta(name, reconcilerDrainAckGenerationKey)
	if err != nil || expectedGeneration == "" {
		return true
	}
	currentGeneration := strings.TrimSpace(session.Metadata["generation"])
	return currentGeneration == "" || currentGeneration != expectedGeneration
}

func staleOrLegacyDrainAckBeforeStart(session beads.Bead, sp runtime.Provider, name string) bool {
	if sp == nil || name == "" {
		return false
	}
	source, err := sp.GetMeta(name, reconcilerDrainAckSourceKey)
	if err == nil && source == drainAckSourceAgentValue {
		return false
	}
	if err == nil && source == reconcilerDrainAckSourceValue {
		return staleReconcilerDrainAck(session, sp, name)
	}
	acked, err := sp.GetMeta(name, "GC_DRAIN_ACK")
	return err == nil && acked == "1"
}

func cancelRecoveredReconcilerAckedDrain(session beads.Bead, sp runtime.Provider, name string) bool {
	reason, ok := reconcilerDrainAckMatchesSession(session, sp, name)
	if !ok || !pendingDrainReasonCancelable(reason) {
		return false
	}
	clearReconcilerDrainAckMetadata(sp, name)
	telemetry.RecordDrainTransition(context.Background(), name, reason, "cancel")
	return true
}

// advanceSessionDrains checks all in-progress drains. Called once per tick.
//
//nolint:unparam // workSet is nil in the drain path; WakeWork flows via ComputeAwakeSet instead
func advanceSessionDrains(
	dt *drainTracker,
	sp runtime.Provider,
	store beads.Store,
	sessionLookup func(id string) *beads.Bead,
	cfg *config.City,
	poolDesired map[string]int,
	workSet map[string]bool,
	readyWaitSet map[string]bool,
	clk clock.Clock,
) {
	var sessions []beads.Bead
	for id := range dt.all() {
		if session := sessionLookup(id); session != nil {
			sessions = append(sessions, *session)
		}
	}
	advanceSessionDrainsWithSessions(dt, sessionDrainAdvanceRequest{
		sp:            sp,
		store:         store,
		sessionLookup: sessionLookup,
		sessions:      sessions,
		cfg:           cfg,
		poolDesired:   poolDesired,
		workSet:       workSet,
		readyWaitSet:  readyWaitSet,
		clk:           clk,
	})
}

func advanceSessionDrainsWithSessions(
	dt *drainTracker,
	request sessionDrainAdvanceRequest,
) {
	request.trace = nil
	advanceSessionDrainsWithSessionsTraced(dt, request)
}

func advanceSessionDrainsWithSessionsTraced(
	dt *drainTracker,
	request sessionDrainAdvanceRequest,
) {
	if request.wakeEvals == nil {
		request.wakeEvals = computeWakeEvaluations(request.sessions, request.cfg, request.sp, request.poolDesired, request.workSet, request.readyWaitSet, request.clk)
	}
	state := sessionDrainAdvanceState{
		dt:            dt,
		sp:            request.sp,
		store:         request.store,
		sessionLookup: request.sessionLookup,
		cfg:           request.cfg,
		wakeEvals:     request.wakeEvals,
		clk:           request.clk,
		trace:         request.trace,
	}
	for id := range dt.all() {
		advanceSessionDrain(state, id)
	}
}

type sessionDrainAdvanceRequest struct {
	sp            runtime.Provider
	store         beads.Store
	sessionLookup func(id string) *beads.Bead
	sessions      []beads.Bead
	wakeEvals     map[string]wakeEvaluation
	cfg           *config.City
	poolDesired   map[string]int
	workSet       map[string]bool
	readyWaitSet  map[string]bool
	clk           clock.Clock
	trace         *sessionReconcilerTraceCycle
}

type sessionDrainAdvanceState struct {
	dt            *drainTracker
	sp            runtime.Provider
	store         beads.Store
	sessionLookup func(id string) *beads.Bead
	cfg           *config.City
	wakeEvals     map[string]wakeEvaluation
	clk           clock.Clock
	trace         *sessionReconcilerTraceCycle
}

func advanceSessionDrain(state sessionDrainAdvanceState, id string) {
	ds := state.dt.get(id)
	if ds == nil {
		return
	}
	session := state.sessionLookup(id)
	if session == nil {
		state.dt.clearIdleProbe(id)
		state.dt.remove(id)
		return
	}
	name := session.Metadata["session_name"]
	if cancelStaleSessionDrain(state, id, session, ds, name) {
		return
	}
	if completeExitedSessionDrain(state, id, session, ds, name) {
		return
	}
	if cancelPendingSessionDrain(state, session, ds, name) || cancelWakeSessionDrain(state, id, session, ds, name) {
		return
	}
	setDeferredSessionDrainAck(state, session, ds, name)
	if state.clk.Now().After(ds.deadline) {
		expireSessionDrain(state, id, session, ds, name)
	}
}

func cancelStaleSessionDrain(state sessionDrainAdvanceState, id string, session *beads.Bead, ds *drainState, name string) bool {
	gen, _ := strconv.Atoi(session.Metadata["generation"])
	if gen == ds.generation {
		return false
	}
	state.dt.clearIdleProbe(id)
	if ds.ackSet {
		clearReconcilerDrainAckMetadata(state.sp, name)
	}
	state.dt.remove(id)
	if state.trace != nil {
		state.trace.recordDecision("reconciler.drain.stale", normalizedSessionTemplate(*session, state.cfg), name, "stale_generation", "cancel", traceRecordPayload{
			"drain_reason":       ds.reason,
			"drain_generation":   ds.generation,
			"session_generation": gen,
		}, nil, "")
	}
	return true
}

func completeExitedSessionDrain(state sessionDrainAdvanceState, id string, session *beads.Bead, ds *drainState, name string) bool {
	running, err := workerSessionTargetRunningWithConfig("", state.store, state.sp, state.cfg, session.ID)
	if err != nil {
		running = false
	}
	if running {
		return false
	}
	completeDrain(session, state.store, ds, state.clk)
	state.dt.clearIdleProbe(id)
	state.dt.remove(id)
	telemetry.RecordDrainTransition(context.Background(), name, ds.reason, "complete")
	if state.trace != nil {
		state.trace.recordDecision("reconciler.drain.complete", normalizedSessionTemplate(*session, state.cfg), name, ds.reason, "complete", traceRecordPayload{
			"drain_started_at": ds.startedAt,
		}, nil, "")
	}
	return true
}

func cancelPendingSessionDrain(state sessionDrainAdvanceState, session *beads.Bead, ds *drainState, name string) bool {
	eval, ok := state.wakeEvals[session.ID]
	if !ok || !containsWakeReason(eval.Reasons, WakePending) || !pendingDrainReasonCancelable(ds.reason) {
		return false
	}
	if !cancelSessionDrainForPending(*session, state.sp, state.dt) {
		return false
	}
	if state.trace != nil {
		state.trace.recordDecision("reconciler.drain.cancel", normalizedSessionTemplate(*session, state.cfg), name, ds.reason, "cancel_pending", nil, nil, "")
	}
	return true
}

func cancelWakeSessionDrain(state sessionDrainAdvanceState, id string, session *beads.Bead, ds *drainState, name string) bool {
	if !drainReasonCancelable(ds.reason) {
		return false
	}
	eval, ok := state.wakeEvals[session.ID]
	if !ok || len(eval.Reasons) == 0 {
		return false
	}
	state.dt.clearIdleProbe(id)
	if ds.ackSet {
		clearReconcilerDrainAckMetadata(state.sp, name)
	}
	state.dt.remove(id)
	if state.trace != nil {
		state.trace.recordDecision("reconciler.drain.cancel", normalizedSessionTemplate(*session, state.cfg), name, ds.reason, "cancel", nil, nil, "")
	}
	return true
}

func setDeferredSessionDrainAck(state sessionDrainAdvanceState, session *beads.Bead, ds *drainState, name string) {
	if ds.ackSet {
		return
	}
	if os.Getenv("GC_TMUX_TRACE") == "1" {
		log.Printf("[DRAIN-TRACE] advanceSessionDrains: setting GC_DRAIN_ACK session=%s reason=%s", name, ds.reason)
	}
	err := setReconcilerDrainAckMetadata(state.sp, name, ds)
	if err == nil {
		ds.ackSet = true
		ds.followUp = true
	}
	if state.trace == nil {
		return
	}
	outcome := "success"
	fields := traceRecordPayload{"reason": ds.reason, "deferred_signal": true}
	if err != nil {
		outcome = "failed"
		fields["error"] = err.Error()
	}
	state.trace.recordMutation(traceMutationRecord{
		siteCode:    "runtime_meta",
		template:    normalizedSessionTemplate(*session, state.cfg),
		targetKind:  "provider_meta",
		targetID:    name,
		writeMethod: "GC_DRAIN_ACK",
		before:      "",
		after:       "1",
		outcome:     outcome,
		data:        fields,
	})
}

func expireSessionDrain(state sessionDrainAdvanceState, id string, session *beads.Bead, ds *drainState, name string) {
	err := verifiedStop(*session, state.store, state.sp, state.cfg)
	if err != nil {
		if errors.Is(err, errTokenMismatch) {
			state.dt.clearIdleProbe(id)
			state.dt.remove(id)
		}
		if state.trace != nil {
			state.trace.recordDecision("reconciler.drain.timeout", normalizedSessionTemplate(*session, state.cfg), name, ds.reason, "retry", traceRecordPayload{"error": err.Error()}, nil, "")
		}
		return
	}
	running, err := workerSessionTargetRunningWithConfig("", state.store, state.sp, state.cfg, session.ID)
	if err != nil {
		running = false
	}
	if running {
		return
	}
	completeDrain(session, state.store, ds, state.clk)
	state.dt.clearIdleProbe(id)
	state.dt.remove(id)
	telemetry.RecordDrainTransition(context.Background(), name, ds.reason, "timeout")
	if state.trace != nil {
		state.trace.recordDecision("reconciler.drain.timeout", normalizedSessionTemplate(*session, state.cfg), name, ds.reason, "complete", nil, nil, "")
	}
}

// completeDrain writes drain-complete metadata to the bead.
func completeDrain(session *beads.Bead, store beads.Store, ds *drainState, clk clock.Clock) {
	batch := sessions.CompleteDrainPatch(clk.Now(), ds.reason, session.Metadata["wake_mode"] == "fresh")
	if store != nil {
		if err := store.SetMetadataBatch(session.ID, batch); err != nil {
			return
		}
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]string)
	}
	for k, v := range batch {
		session.Metadata[k] = v
	}
}

// verifiedStop stops a session after verifying the instance_token matches.
// Prevents stale drain operations from targeting a re-woken session.
// Returns errTokenMismatch if the running process has a different token.
//
// NOTE: On composite providers (auto/hybrid), GetMeta and Stop may route
// to different backends if the route table is stale. This is a pre-existing
// routing limitation — when the reconciler is wired in, consider a
// provider-level VerifiedStop that atomically verifies+stops on the same backend.
func verifiedStop(session beads.Bead, store beads.Store, sp runtime.Provider, cfg *config.City) error {
	name := session.Metadata["session_name"]
	expectedToken := session.Metadata["instance_token"]
	if expectedToken != "" {
		actualToken, _ := sp.GetMeta(name, "GC_INSTANCE_TOKEN")
		if actualToken != "" && actualToken != expectedToken {
			return fmt.Errorf("%w for session %s", errTokenMismatch, session.ID)
		}
	}
	handle, err := workerHandleForSessionWithConfig("", store, sp, cfg, session.ID)
	if err != nil {
		return err
	}
	return handle.Kill(context.Background())
}

// verifiedInterrupt sends an interrupt signal after verifying instance_token.
func verifiedInterrupt(session beads.Bead, store beads.Store, sp runtime.Provider, cfg *config.City) error {
	name := session.Metadata["session_name"]
	expectedToken := session.Metadata["instance_token"]
	if expectedToken != "" {
		actualToken, _ := sp.GetMeta(name, "GC_INSTANCE_TOKEN")
		if actualToken != "" && actualToken != expectedToken {
			return fmt.Errorf("%w for session %s", errTokenMismatch, session.ID)
		}
	}
	handle, err := workerHandleForSessionWithConfig("", store, sp, cfg, session.ID)
	if err != nil {
		return err
	}
	return handle.Interrupt(context.Background(), worker.InterruptRequest{})
}
