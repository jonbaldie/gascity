// session_reconcile.go contains pure functions for the bead-driven session
// reconciler. Functions in this file assume single-threaded execution
// within one reconciler tick, with one intentional exception:
// computeWorkSet parallelizes its per-agent scale_check runner calls
// under a bounded semaphore (see bdProbeConcurrency in pool.go) so bd
// subprocess latency doesn't serialize the whole cycle. Any ScaleCheckRunner
// passed to computeWorkSet must therefore be safe to invoke from multiple
// goroutines concurrently — shellScaleCheck (the production implementation)
// is safe because it only reads its arguments and spawns an independent
// subprocess. Map mutations on beads.Bead.Metadata are visible to callers
// by design (maps are reference types).
package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

type wakeEvaluation struct {
	Reasons          []WakeReason
	Policy           resolvedSessionSleepPolicy
	ConfigSuppressed bool
}

// Deprecated: evaluateWakeReasons and wakeReasons are legacy functions
// superseded by ComputeAwakeSet (compute_awake_set.go). The production
// reconciler at session_reconciler.go:438 uses ComputeAwakeSet →
// awakeSetToWakeEvals for all wake/drain decisions. These functions are
// only called by computeWakeEvaluations (used as a nil-guard fallback
// in advanceSessionDrains, which never fires because the reconciler
// always passes non-nil wakeEvals) and by legacy tests.
//
// DO NOT add new wake logic here — it will have NO EFFECT on production
// behavior. All wake/sleep changes must go through ComputeAwakeSet.
//
// TODO: Remove these functions and migrate remaining tests to
// ComputeAwakeSet. Tracked as tech debt.

func wakeReasons(
	session beads.Bead,
	cfg *config.City,
	sp runtime.Provider,
	poolDesired map[string]int,
	workSet map[string]bool,
	readyWaitSet map[string]bool,
	clk clock.Clock,
) []WakeReason {
	return evaluateWakeReasons(session, cfg, sp, poolDesired, workSet, readyWaitSet, clk).Reasons
}

func evaluateWakeReasons(
	session beads.Bead,
	cfg *config.City,
	sp runtime.Provider,
	poolDesired map[string]int,
	workSet map[string]bool,
	readyWaitSet map[string]bool,
	clk clock.Clock,
) wakeEvaluation {
	policy := resolveSessionSleepPolicy(session, cfg, sp)
	if wakeSuppressedByMetadata(session, clk.Now()) {
		return wakeEvaluation{Policy: policy}
	}

	reasons, waitHold := initialWakeReasons(session, readyWaitSet, clk)
	name := session.Metadata["session_name"]
	template := normalizedSessionTemplate(session, cfg)
	agent, configEligible := sessionWithinDesiredConfig(session, cfg, poolDesired)
	reasons = appendActiveSessionReason(reasons, session, policy, agent, waitHold)
	reasons, sleepSuppressed := appendConfigReason(reasons, session, policy, sp, clk, poolDesired, configEligible, template, waitHold)
	reasons = appendExternalWakeReasons(reasons, session, policy, sp, clk, workSet, template, name, waitHold)

	return wakeEvaluation{
		Reasons:          reasons,
		Policy:           policy,
		ConfigSuppressed: policy.enabled() && sleepSuppressed,
	}
}

func wakeSuppressedByMetadata(session beads.Bead, now time.Time) bool {
	return wakeUntilActive(session.Metadata["held_until"], now) || wakeUntilActive(session.Metadata["quarantined_until"], now)
}

func wakeUntilActive(value string, now time.Time) bool {
	if value == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, value)
	return err == nil && now.Before(t)
}

func initialWakeReasons(session beads.Bead, readyWaitSet map[string]bool, clk clock.Clock) ([]WakeReason, bool) {
	var reasons []WakeReason
	waitHold := session.Metadata["wait_hold"] != ""
	if readyWaitSet != nil && readyWaitSet[session.ID] {
		reasons = append(reasons, WakeWait)
	}
	if sessionStartRequested(session, clk) {
		reasons = append(reasons, WakeCreate)
	}
	return reasons, waitHold
}

func appendActiveSessionReason(reasons []WakeReason, session beads.Bead, policy resolvedSessionSleepPolicy, agent *config.Agent, waitHold bool) []WakeReason {
	if !waitHold && agent != nil && sessionMetadataState(session) == "active" && !policy.enabled() {
		return append(reasons, WakeSession)
	}
	return reasons
}

func appendConfigReason(
	reasons []WakeReason,
	session beads.Bead,
	policy resolvedSessionSleepPolicy,
	sp runtime.Provider,
	clk clock.Clock,
	poolDesired map[string]int,
	configEligible bool,
	template string,
	waitHold bool,
) ([]WakeReason, bool) {
	sleepSuppressed := configWakeSuppressed(session, policy, sp, clk)
	if !configEligible || waitHold {
		return reasons, sleepSuppressed
	}
	hasDemand := poolDesired[template] > 0
	isAlwaysNamed := isNamedSessionBead(session) && namedSessionMode(session) == "always"
	if !sleepSuppressed || hasDemand || isAlwaysNamed {
		reasons = append(reasons, WakeConfig)
	}
	return reasons, sleepSuppressed
}

func appendExternalWakeReasons(
	reasons []WakeReason,
	session beads.Bead,
	policy resolvedSessionSleepPolicy,
	sp runtime.Provider,
	clk clock.Clock,
	workSet map[string]bool,
	template, name string,
	waitHold bool,
) []WakeReason {
	if waitHold {
		return reasons
	}
	// WakeWork is independent of pool demand so routed work wakes its template.
	if workSet[template] {
		reasons = append(reasons, WakeWork)
	}
	if sessionKeepWarmEligible(session, policy, sp, clk) {
		reasons = append(reasons, WakeKeepWarm)
	}
	if sessionAttachedForWakeReason(sp, name) {
		reasons = append(reasons, WakeAttached)
	}
	if pendingInteractionReady(sp, name) {
		reasons = append(reasons, WakePending)
	}
	return reasons
}

func sessionWithinDesiredConfig(session beads.Bead, cfg *config.City, poolDesired map[string]int) (*config.Agent, bool) {
	template := normalizedSessionTemplate(session, cfg)
	agent := findAgentByTemplate(cfg, template)
	if agent == nil {
		return nil, false
	}
	if isDrainedSessionBead(session) {
		return agent, false
	}
	if session.Metadata["dependency_only"] == "true" {
		return agent, false
	}
	if isNamedSessionBead(session) {
		// Named sessions are config-eligible when they're "always" mode OR
		// when poolDesired > 0 (on_demand with active demand — e.g., work
		// assigned to their alias). buildDesiredState only adds on_demand
		// sessions when namedWorkReady is true.
		return agent, namedSessionMode(session) == "always" || poolDesired[template] > 0
	}
	if isManualSessionBead(session) {
		// Manual sessions on multi-session (implicit) agents are always
		// config-eligible — they were created by the user and should stay
		// alive until explicitly closed or idle-suspended.
		return agent, true
	}
	// Both pool and non-pool agents are config-eligible when demand exists.
	return agent, poolDesired[template] > 0
}

func sessionStartRequested(session beads.Bead, clk clock.Clock) bool {
	if strings.TrimSpace(session.Metadata["pending_create_claim"]) == "true" {
		return true
	}
	if strings.TrimSpace(session.Metadata["state"]) != "creating" {
		return false
	}
	return !staleCreatingState(session, clk)
}

const staleCreatingStateTimeout = time.Minute

func sessionMetadataState(session beads.Bead) string {
	switch state := strings.TrimSpace(session.Metadata["state"]); state {
	case "awake":
		return "active"
	case "drained":
		return "asleep"
	default:
		return state
	}
}

func computeWakeEvaluations(
	sessions []beads.Bead,
	cfg *config.City,
	sp runtime.Provider,
	poolDesired map[string]int,
	workSet map[string]bool,
	readyWaitSet map[string]bool,
	clk clock.Clock,
) map[string]wakeEvaluation {
	evals := make(map[string]wakeEvaluation, len(sessions))
	for _, session := range sessions {
		evals[session.ID] = evaluateWakeReasons(session, cfg, sp, poolDesired, workSet, readyWaitSet, clk)
	}
	applyDependencyWakeReasons(sessions, cfg, evals)
	capWakeConfigByDemand(sessions, cfg, evals, poolDesired)
	return evals
}

// capWakeConfigByDemand removes WakeConfig from excess sessions so that
// at most poolDesired[template] sessions get WakeConfig per template.
//
// Priority: sessions that are already alive or have resume-tier reasons
// (WakeSession, WakeAttached) keep their WakeConfig. Excess asleep
// sessions lose it. Sessions in creating/awake state that don't have
// assigned work count against the budget (they're "in-flight new"
// sessions that haven't claimed yet).
func capWakeConfigByDemand(sessions []beads.Bead, cfg *config.City, evals map[string]wakeEvaluation, poolDesired map[string]int) {
	budgets := collectWakeBudgets(sessions, cfg, evals, poolDesired)
	for _, b := range budgets {
		capWakeBudget(b, evals)
	}
}

type templateWakeBudget struct {
	desired int
	active  int
	wakeIDs []string
}

func collectWakeBudgets(sessions []beads.Bead, cfg *config.City, evals map[string]wakeEvaluation, poolDesired map[string]int) map[string]*templateWakeBudget {
	budgets := make(map[string]*templateWakeBudget)
	for _, session := range sessions {
		template, state, ok := wakeBudgetCandidate(session, cfg, evals)
		if !ok {
			continue
		}
		budget := budgets[template]
		if budget == nil {
			budget = &templateWakeBudget{desired: poolDesired[template]}
			budgets[template] = budget
		}
		if state == "active" || state == "creating" {
			budget.active++
			continue
		}
		budget.wakeIDs = append(budget.wakeIDs, session.ID)
	}
	return budgets
}

func wakeBudgetCandidate(session beads.Bead, cfg *config.City, evals map[string]wakeEvaluation) (string, string, bool) {
	eval, ok := evals[session.ID]
	if !ok || !containsWakeReason(eval.Reasons, WakeConfig) {
		return "", "", false
	}
	if isNamedSessionBead(session) && namedSessionMode(session) == "always" {
		return "", "", false
	}
	if isManualSessionBead(session) {
		return "", "", false
	}
	template := normalizedSessionTemplate(session, cfg)
	if template == "" {
		return "", "", false
	}
	return template, sessionMetadataState(session), true
}

func capWakeBudget(budget *templateWakeBudget, evals map[string]wakeEvaluation) {
	slotsAvailable := budget.desired - budget.active
	if slotsAvailable < 0 {
		slotsAvailable = 0
	}
	for i, id := range budget.wakeIDs {
		if i < slotsAvailable {
			continue
		}
		eval := evals[id]
		eval.Reasons = removeWakeReason(eval.Reasons, WakeConfig)
		evals[id] = eval
	}
}

func removeWakeReason(reasons []WakeReason, remove WakeReason) []WakeReason {
	var result []WakeReason
	for _, r := range reasons {
		if r != remove {
			result = append(result, r)
		}
	}
	return result
}

func applyDependencyWakeReasons(sessions []beads.Bead, cfg *config.City, evals map[string]wakeEvaluation) {
	if cfg == nil || len(evals) == 0 {
		return
	}
	roots := dependencyWakeRoots(sessions, cfg, evals)
	if len(roots) == 0 {
		return
	}
	preferred := preferredDependencySessions(sessions, cfg)
	visited := make(map[string]bool)
	for template := range roots {
		applyDependencyWakeTemplate(template, cfg, evals, preferred, visited)
	}
}

func dependencyWakeRoots(sessions []beads.Bead, cfg *config.City, evals map[string]wakeEvaluation) map[string]bool {
	roots := make(map[string]bool)
	for _, session := range sessions {
		eval, ok := evals[session.ID]
		if !ok || !hasDependencyWakeRoot(eval.Reasons) {
			continue
		}
		template := normalizedSessionTemplate(session, cfg)
		if template != "" {
			roots[template] = true
		}
	}
	return roots
}

func applyDependencyWakeTemplate(template string, cfg *config.City, evals map[string]wakeEvaluation, preferred map[string]beads.Bead, visited map[string]bool) {
	if template == "" || visited[template] {
		return
	}
	visited[template] = true
	agent := findAgentByTemplate(cfg, template)
	if agent == nil {
		return
	}
	for _, dep := range agent.DependsOn {
		if session, ok := preferred[dep]; ok {
			addDependencyWakeReason(session, evals)
		}
		applyDependencyWakeTemplate(dep, cfg, evals, preferred, visited)
	}
}

func addDependencyWakeReason(session beads.Bead, evals map[string]wakeEvaluation) {
	eval := evals[session.ID]
	if session.Metadata["held_until"] != "" || session.Metadata["quarantined_until"] != "" || containsWakeReason(eval.Reasons, WakeDependency) {
		return
	}
	eval.Reasons = append(eval.Reasons, WakeDependency)
	evals[session.ID] = eval
}

func preferredDependencySessions(sessions []beads.Bead, cfg *config.City) map[string]beads.Bead {
	preferred := make(map[string]beads.Bead)
	for _, session := range sessions {
		if isDrainedSessionBead(session) {
			continue
		}
		template := normalizedSessionTemplate(session, cfg)
		if template == "" {
			continue
		}
		existing, ok := preferred[template]
		if !ok || compareDependencyCandidate(session, existing) < 0 {
			preferred[template] = session
		}
	}
	return preferred
}

func compareDependencyCandidate(a, b beads.Bead) int {
	return strings.Compare(a.Metadata["session_name"], b.Metadata["session_name"])
}

func containsWakeReason(reasons []WakeReason, want WakeReason) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

func hasDependencyWakeRoot(reasons []WakeReason) bool {
	return containsWakeReason(reasons, WakeConfig) ||
		containsWakeReason(reasons, WakeWork) ||
		containsWakeReason(reasons, WakeWait) ||
		containsWakeReason(reasons, WakeCreate) ||
		containsWakeReason(reasons, WakeSession) ||
		containsWakeReason(reasons, WakeAttached) ||
		containsWakeReason(reasons, WakePending) ||
		containsWakeReason(reasons, WakePin)
}

// computeWorkSet runs each agent's work_query command and returns the set
// of template names that have pending work. Called once per reconciler tick.
// Controller-side queries run from the canonical city/rig root so pack
// commands continue to operate on the real repo even when agent sessions use
// isolated work_dir sandboxes. Non-empty output means work exists. Agents
// without a work_query produce no WakeWork reason.
func computeWorkSet(cfg *config.City, runner ScaleCheckRunner, cityName, cityDir string, store beads.Store, sessionBeads *sessionBeadSnapshot, stderr io.Writer) map[string]bool { //nolint:unparam // cityName varies at runtime; tests use a fixed value
	if cfg == nil || runner == nil {
		return nil
	}
	probes := collectWorkProbes(cfg, cityName, cityDir, store, sessionBeads, stderr)
	results := runWorkProbes(probes, cfg.Daemon.ProbeConcurrencyOrDefault(), runner)
	work := make(map[string]bool)
	for i, p := range probes {
		if results[i] {
			work[p.qn] = true
		}
	}
	return work
}

type workProbe struct {
	qn  string
	wq  string
	dir string
	env map[string]string
}

func collectWorkProbes(cfg *config.City, cityName, cityDir string, store beads.Store, sessionBeads *sessionBeadSnapshot, stderr io.Writer) []workProbe {
	var probes []workProbe
	seen := make(map[string]bool)
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		qn := a.QualifiedName()
		if seen[qn] {
			continue
		}
		seen[qn] = true
		probeEnv := controllerQueryRuntimeEnv(cityDir, cfg, a)
		wq := prefixedWorkQueryForProbeWithEnv(controllerQueryPrefixEnv(probeEnv), cfg, cityDir, cityName, store, sessionBeads, a, stderr)
		if wq == "" {
			continue
		}
		probes = append(probes, workProbe{qn: qn, wq: wq, dir: agentCommandDir(cityDir, a, cfg.Rigs), env: probeEnv})
	}
	return probes
}

func runWorkProbes(probes []workProbe, concurrency int, runner ScaleCheckRunner) []bool {
	sem := make(chan struct{}, concurrency)
	results := make([]bool, len(probes))
	var wg sync.WaitGroup
	for i := range probes {
		wg.Add(1)
		go runWorkProbe(probes[i], i, sem, runner, results, &wg)
	}
	wg.Wait()
	return results
}

func runWorkProbe(probe workProbe, idx int, sem chan struct{}, runner ScaleCheckRunner, results []bool, wg *sync.WaitGroup) {
	defer wg.Done()
	sem <- struct{}{}
	defer func() { <-sem }()
	out, err := runner(probe.wq, probe.dir, probe.env)
	if err == nil && workQueryHasReadyWork(strings.TrimSpace(out)) {
		results[idx] = true
	}
}

// findAgentByTemplate looks up a config agent by template name.
// Returns nil if not found.
func findAgentByTemplate(cfg *config.City, template string) *config.Agent {
	if cfg == nil || template == "" {
		return nil
	}
	for i := range cfg.Agents {
		if cfg.Agents[i].QualifiedName() == template {
			return &cfg.Agents[i]
		}
	}
	return nil
}

// healExpiredTimers clears expired held_until and quarantined_until.
// Separate from wakeReasons() to keep that function pure.
func healExpiredTimers(session *beads.Bead, store beads.Store, clk clock.Clock) {
	now := clk.Now()
	healExpiredTimer(session, store, "held_until", now, sessionpkg.ClearExpiredHoldPatch)
	healExpiredTimer(session, store, "quarantined_until", now, sessionpkg.ClearExpiredQuarantinePatch)
}

func healExpiredTimer(session *beads.Bead, store beads.Store, key string, now time.Time, patch func(string) sessionpkg.MetadataPatch) {
	value := session.Metadata[key]
	if value == "" {
		return
	}
	t, _ := time.Parse(time.RFC3339, value)
	if t.IsZero() || !now.After(t) {
		return
	}
	batch := patch(session.Metadata["sleep_reason"])
	if err := store.SetMetadataBatch(session.ID, batch); err != nil {
		return
	}
	for k, v := range batch {
		session.Metadata[k] = v
	}
}

// checkStability detects rapid exits. If a session was woken within
// stabilityThreshold and is already dead, counts as a crash.
// Returns true if a failure was recorded (caller should skip recordWakeFailure).
// Edge-triggered: clears last_woke_at after recording so the same crash
// is counted exactly once.
// Drain-aware: draining sessions died by request, not by crash.
func checkStability(session *beads.Bead, cfg *config.City, alive bool, dt *drainTracker, store beads.Store, clk clock.Clock) bool {
	if !stabilityCrashCandidate(session, cfg, alive, dt, clk) {
		return false
	}
	t, ok := parseLastWoke(session)
	if !ok || clk.Now().Sub(t) >= stabilityThreshold {
		return false
	}
	recordWakeFailure(session, store, clk)
	clearLastWoke(session, store)
	return true
}

func stabilityCrashCandidate(session *beads.Bead, cfg *config.City, alive bool, dt *drainTracker, clk clock.Clock) bool {
	if alive || isSubprocessSession(cfg) || hasDrain(dt, session.ID) {
		return false
	}
	if session.Metadata["last_woke_at"] == "" {
		return false
	}
	var startupTimeout time.Duration
	if cfg != nil {
		startupTimeout = cfg.Session.StartupTimeoutDuration()
	}
	return !pendingCreateStartInFlight(*session, clk, startupTimeout)
}

func isSubprocessSession(cfg *config.City) bool {
	return cfg != nil && cfg.Session.Provider == "subprocess"
}

func hasDrain(dt *drainTracker, sessionID string) bool {
	return dt != nil && dt.get(sessionID) != nil
}

func parseLastWoke(session *beads.Bead) (time.Time, bool) {
	when, err := time.Parse(time.RFC3339, session.Metadata["last_woke_at"])
	return when, err == nil
}

func clearLastWoke(session *beads.Bead, store beads.Store) {
	_ = store.SetMetadata(session.ID, "last_woke_at", "")
	session.Metadata["last_woke_at"] = ""
}

// recordWakeFailure increments wake_attempts and quarantines if threshold exceeded.
func recordWakeFailure(session *beads.Bead, store beads.Store, clk clock.Clock) {
	attempts, _ := strconv.Atoi(session.Metadata["wake_attempts"])
	attempts++

	if session.Metadata == nil {
		session.Metadata = make(map[string]string)
	}
	// Clear session_key and started_config_hash so the next start gets a
	// fresh conversation. Clearing session_key triggers backfill of a new
	// UUID; clearing started_config_hash ensures resolveSessionCommand
	// treats the next wake as a first start (--session-id) rather than a
	// resume (--resume) of a conversation that no longer exists.
	//
	// checkStability runs after healState, and healState may already have
	// cleared session_key for an unexpected death before recordWakeFailure
	// runs. Clear started_config_hash whenever either field is set so the
	// recovery remains correct in that call order and for any skewed state
	// left behind by older builds.
	if session.Metadata["session_key"] != "" || session.Metadata["started_config_hash"] != "" {
		_ = store.SetMetadataBatch(session.ID, map[string]string{
			"session_key":                "",
			"started_config_hash":        "",
			"continuation_reset_pending": "true",
		})
		session.Metadata["session_key"] = ""
		session.Metadata["started_config_hash"] = ""
		session.Metadata["continuation_reset_pending"] = "true"
	}
	if attempts >= defaultMaxWakeAttempts {
		qUntil := clk.Now().Add(defaultQuarantineDuration).UTC().Format(time.RFC3339)
		batch := map[string]string{
			"wake_attempts":     strconv.Itoa(attempts),
			"quarantined_until": qUntil,
			"sleep_reason":      "quarantine",
		}
		if err := store.SetMetadataBatch(session.ID, batch); err == nil {
			for k, v := range batch {
				session.Metadata[k] = v
			}
		}
	} else {
		_ = store.SetMetadata(session.ID, "wake_attempts", strconv.Itoa(attempts))
		session.Metadata["wake_attempts"] = strconv.Itoa(attempts)
	}
}

// clearWakeFailures resets crash counter and quarantine for a stable session.
func clearWakeFailures(session *beads.Bead, store beads.Store) {
	attempts := session.Metadata["wake_attempts"]
	if (attempts == "" || attempts == "0") && session.Metadata["quarantined_until"] == "" {
		return
	}
	batch := map[string]string{
		"wake_attempts":     "0",
		"quarantined_until": "",
	}
	if err := store.SetMetadataBatch(session.ID, batch); err == nil {
		if session.Metadata == nil {
			session.Metadata = make(map[string]string)
		}
		for k, v := range batch {
			session.Metadata[k] = v
		}
	}
}

// checkChurn detects repeated non-productive wake→die cycles (context
// exhaustion death spirals). Unlike checkStability which catches rapid
// crashes (< stabilityThreshold), this catches sessions that survive past
// the stability threshold but die before being productive.
//
// Returns true if a churn event was recorded (caller should skip further
// processing for this session).
func checkChurn(session *beads.Bead, cfg *config.City, alive bool, dt *drainTracker, store beads.Store, clk clock.Clock) bool {
	if !churnCandidate(session, cfg, alive, dt) {
		return false
	}
	t, ok := parseLastWoke(session)
	if !ok {
		return false
	}
	elapsed := clk.Now().Sub(t)
	// Only fires for sessions in the "churn band": survived past
	// stabilityThreshold (so checkStability didn't fire) but died
	// before churnProductivityThreshold (so not productive).
	if elapsed < stabilityThreshold {
		return false
	}
	if elapsed >= churnProductivityThreshold {
		// Session was productive — clear any stale churn count so it
		// doesn't carry over and cause premature quarantine next time.
		clearChurn(session, store)
		return false
	}

	recordChurn(session, store, clk)
	clearLastWoke(session, store)
	return true
}

func churnCandidate(session *beads.Bead, cfg *config.City, alive bool, dt *drainTracker) bool {
	if alive || isSubprocessSession(cfg) || hasDrain(dt, session.ID) {
		return false
	}
	if isDeliberateSleepReason(session.Metadata["sleep_reason"]) {
		return false
	}
	return session.Metadata["last_woke_at"] != ""
}

func isDeliberateSleepReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "idle", "idle-timeout", "no-wake-reason", "config-drift", "drained",
		sleepReasonCityStop, "user-hold", "wait-hold":
		return true
	default:
		return false
	}
}

// recordChurn increments the churn counter and clears session_key on
// every churn event to force a fresh conversation on next wake. When
// the counter reaches defaultMaxChurnCycles, the session is quarantined.
func recordChurn(session *beads.Bead, store beads.Store, clk clock.Clock) {
	count, _ := strconv.Atoi(session.Metadata["churn_count"])
	count++

	if session.Metadata == nil {
		session.Metadata = make(map[string]string)
	}

	// Always clear session_key on churn — context exhaustion means the
	// conversation itself is the problem. A fresh conversation avoids
	// re-hitting the same wall.
	clearBatch := map[string]string{
		"session_key":                "",
		"continuation_reset_pending": "true",
	}
	if session.Metadata["session_key"] != "" {
		_ = store.SetMetadataBatch(session.ID, clearBatch)
		for k, v := range clearBatch {
			session.Metadata[k] = v
		}
	}

	if count >= defaultMaxChurnCycles {
		qUntil := clk.Now().Add(defaultQuarantineDuration).UTC().Format(time.RFC3339)
		batch := map[string]string{
			"churn_count":       strconv.Itoa(count),
			"quarantined_until": qUntil,
			"sleep_reason":      "context-churn",
		}
		if err := store.SetMetadataBatch(session.ID, batch); err == nil {
			for k, v := range batch {
				session.Metadata[k] = v
			}
		}
		return
	}

	_ = store.SetMetadata(session.ID, "churn_count", strconv.Itoa(count))
	session.Metadata["churn_count"] = strconv.Itoa(count)
}

// clearChurn resets the churn counter for a productive session.
func clearChurn(session *beads.Bead, store beads.Store) {
	if session.Metadata["churn_count"] == "" || session.Metadata["churn_count"] == "0" {
		return
	}
	_ = store.SetMetadata(session.ID, "churn_count", "0")
	session.Metadata["churn_count"] = "0"
}

// productiveLongEnough returns true if the session has been alive past
// churnProductivityThreshold — long enough to have done useful work.
func productiveLongEnough(session beads.Bead, clk clock.Clock) bool {
	lastWoke := session.Metadata["last_woke_at"]
	if lastWoke == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, lastWoke)
	if err != nil {
		return false
	}
	return clk.Now().Sub(t) >= churnProductivityThreshold
}

// stableLongEnough returns true if the session has been alive past stabilityThreshold.
func stableLongEnough(session beads.Bead, clk clock.Clock) bool {
	lastWoke := session.Metadata["last_woke_at"]
	if lastWoke == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, lastWoke)
	if err != nil {
		return false
	}
	return clk.Now().Sub(t) >= stabilityThreshold
}

// sessionWakeAttempts returns the current wake attempt count.
func sessionWakeAttempts(session beads.Bead) int {
	n, _ := strconv.Atoi(session.Metadata["wake_attempts"])
	return n
}

// sessionIsQuarantined returns true if the session has an active quarantine.
func sessionIsQuarantined(session beads.Bead, clk clock.Clock) bool {
	q := session.Metadata["quarantined_until"]
	if q == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, q)
	if err != nil {
		return false
	}
	return clk.Now().Before(t)
}

// isPoolExcess returns true if this session is a pool instance whose slot
// exceeds the current desired count.
func isPoolExcess(session beads.Bead, cfg *config.City, poolDesired map[string]int) bool {
	template := normalizedSessionTemplate(session, cfg)
	agent := findAgentByTemplate(cfg, template)
	if agent == nil || !isEphemeralSessionBead(session) {
		return false
	}
	// A session is excess when demand is zero.
	return poolDesired[template] <= 0
}

// healState updates advisory state metadata only when changed (dirty check).
func healState(session *beads.Bead, alive bool, store beads.Store, clk clock.Clock) {
	if session == nil {
		return
	}
	batch := healStatePatch(*session, alive, clk)
	if len(batch) == 0 {
		return
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]string, len(batch))
	}
	if err := store.SetMetadataBatch(session.ID, batch); err != nil {
		fmt.Fprintf(os.Stderr, "healState: SetMetadataBatch %s: %v\n", session.ID, err) //nolint:errcheck
	}
	for k, v := range batch {
		session.Metadata[k] = v
	}
}

func healStatePatch(session beads.Bead, alive bool, clk clock.Clock) map[string]string {
	meta := session.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	view := projectHealState(session, meta, alive, clk)
	if batch, handled := drainedStatePatch(meta, alive, view); handled {
		return batch
	}
	target := healStateTarget(session, view, alive, clk)
	if target == "" {
		return nil
	}
	return buildHealStatePatch(meta, target, view)
}

func projectHealState(session beads.Bead, meta map[string]string, alive bool, clk clock.Clock) sessionpkg.LifecycleView {
	var now time.Time
	var staleCreatingAfter time.Duration
	if clk != nil {
		now = clk.Now()
		staleCreatingAfter = staleCreatingStateTimeout
	}
	return sessionpkg.ProjectLifecycle(sessionpkg.LifecycleInput{
		Status:             session.Status,
		Metadata:           meta,
		Runtime:            sessionpkg.RuntimeFacts{Observed: true, Alive: alive},
		CreatedAt:          session.CreatedAt,
		StaleCreatingAfter: staleCreatingAfter,
		Now:                now,
	})
}

func drainedStatePatch(meta map[string]string, alive bool, view sessionpkg.LifecycleView) (map[string]string, bool) {
	if alive || view.BaseState != sessionpkg.BaseStateDrained {
		return nil, false
	}
	batch := make(map[string]string)
	if strings.TrimSpace(meta["state"]) != string(sessionpkg.StateAsleep) {
		batch["state"] = string(sessionpkg.StateAsleep)
	}
	if strings.TrimSpace(meta["sleep_reason"]) == "" {
		batch["sleep_reason"] = "drained"
	}
	return emptyNil(batch), true
}

func healStateTarget(session beads.Bead, view sessionpkg.LifecycleView, alive bool, clk clock.Clock) string {
	target := string(view.ReconciledState)
	if target != "" || view.BaseState != sessionpkg.BaseStateNone {
		return target
	}
	target = string(sessionpkg.StateAsleep)
	if alive {
		return string(sessionpkg.StateAwake)
	}
	if sessionStartRequested(session, clk) {
		return string(sessionpkg.StateCreating)
	}
	return target
}

func buildHealStatePatch(meta map[string]string, target string, view sessionpkg.LifecycleView) map[string]string {
	batch := make(map[string]string)
	if meta["state"] != target {
		batch["state"] = target
	}
	if target == string(sessionpkg.StateAsleep) && view.ResetContinuation {
		batch["session_key"] = ""
		batch["started_config_hash"] = ""
		batch["continuation_reset_pending"] = "true"
	}
	return emptyNil(batch)
}

func emptyNil(batch map[string]string) map[string]string {
	if len(batch) == 0 {
		return nil
	}
	return batch
}

func staleCreatingState(session beads.Bead, clk clock.Clock) bool {
	if clk == nil {
		return false
	}
	if session.CreatedAt.IsZero() {
		return true
	}
	return !clk.Now().Before(session.CreatedAt.Add(staleCreatingStateTimeout))
}

// topoOrder returns session beads in dependency order (dependencies first).
// deps maps template name -> list of dependency template names.
// If a cycle is detected (should not happen — validated at config load),
// falls back to original order.
func topoOrder(sessions []beads.Bead, deps map[string][]string) []beads.Bead {
	if len(deps) == 0 {
		return sessions
	}
	graph := newSessionTopoGraph(sessions, deps)
	graph.visitAll()
	if graph.hasCycle {
		return sessions
	}
	return graph.result()
}

type sessionTopoGraph struct {
	deps             map[string][]string
	templateSessions map[string][]beads.Bead
	templates        []string
	present          map[string]bool
	color            map[string]int
	order            []string
	hasCycle         bool
}

func newSessionTopoGraph(sessions []beads.Bead, deps map[string][]string) *sessionTopoGraph {
	graph := &sessionTopoGraph{
		deps:             deps,
		templateSessions: make(map[string][]beads.Bead),
		present:          make(map[string]bool),
		color:            make(map[string]int),
	}
	for _, session := range sessions {
		template := session.Metadata["template"]
		graph.templateSessions[template] = append(graph.templateSessions[template], session)
		if !graph.present[template] {
			graph.present[template] = true
			graph.templates = append(graph.templates, template)
		}
	}
	return graph
}

func (g *sessionTopoGraph) visitAll() {
	for _, template := range g.templates {
		if g.color[template] == 0 {
			g.visit(template)
		}
	}
}

func (g *sessionTopoGraph) visit(template string) {
	if g.hasCycle {
		return
	}
	g.color[template] = 1
	for _, dependency := range g.deps[template] {
		if g.visitDependency(dependency) {
			return
		}
	}
	g.color[template] = 2
	g.order = append(g.order, template)
}

func (g *sessionTopoGraph) visitDependency(dependency string) bool {
	switch g.color[dependency] {
	case 1:
		g.hasCycle = true
		return true
	case 0:
		if g.present[dependency] {
			g.visit(dependency)
		}
	}
	return g.hasCycle
}

func (g *sessionTopoGraph) result() []beads.Bead {
	var result []beads.Bead
	for _, template := range g.order {
		result = append(result, g.templateSessions[template]...)
	}
	return result
}

// knownSessionStates is the set of bead metadata "state" values that the
// current reconciler understands. Beads with unrecognized states are skipped
// during reconciliation to allow forward-compatible rollback from newer
// versions that add states like "draining" or "archived".
var knownSessionStates = map[string]bool{
	"active":      true,
	"asleep":      true,
	"awake":       true,
	"stopped":     true,
	"suspended":   true,
	"orphaned":    true,
	"closed":      true,
	"quarantined": true,
	"creating":    true,
	"drained":     true,
	"":            true, // empty state is valid (legacy beads)
}

// isKnownState returns true if the bead's metadata state is recognized by
// the current reconciler. Unknown states (from a newer version) are skipped
// to prevent panics during rollback.
func isKnownState(session beads.Bead) bool {
	return knownSessionStates[session.Metadata["state"]]
}

// reverseBeads returns a reversed copy of the bead slice.
func reverseBeads(beadSlice []beads.Bead) []beads.Bead {
	n := len(beadSlice)
	result := make([]beads.Bead, n)
	for i, b := range beadSlice {
		result[n-1-i] = b
	}
	return result
}
