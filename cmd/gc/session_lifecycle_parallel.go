package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
)

const (
	defaultMaxParallelStartsPerWave = 3
	defaultMaxParallelStopsPerWave  = 3
	defaultMaxParallelInterrupts    = 16

	// staleKeyDetectDelay is how long to wait after starting a session
	// before checking if it died immediately (stale resume key detection).
	// Matches the same constant in internal/session/chat.go.
	staleKeyDetectDelay = 2 * time.Second
)

type startCandidate struct {
	session *beads.Bead
	tp      TemplateParams
	order   int
}

func (c startCandidate) name() string {
	return c.session.Metadata["session_name"]
}

func (c startCandidate) logicalTemplate(cfg *config.City) string {
	if c.tp.TemplateName != "" {
		return c.tp.TemplateName
	}
	return normalizedSessionTemplate(*c.session, cfg)
}

type preparedStart struct {
	candidate     startCandidate
	cfg           runtime.Config
	coreHash      string
	coreBreakdown map[string]string
	liveHash      string
}

type startResult struct {
	prepared        preparedStart
	err             error
	outcome         string
	started         time.Time
	finished        time.Time
	rollbackPending bool
}

type startExecutionOptions struct {
	async         bool
	asyncFollowUp func()
	asyncLimiter  chan struct{}
	asyncTracker  *asyncStartTracker
}

type plannedStartEnvironment struct {
	sp       runtime.Provider
	store    beads.Store
	cityName string
	cityPath string
}

type plannedStartReporting struct {
	clk            clock.Clock
	rec            events.Recorder
	startupTimeout time.Duration
	stdout         io.Writer
	stderr         io.Writer
	trace          *sessionReconcilerTraceCycle
}

type plannedStartExecution struct {
	environment plannedStartEnvironment
	reporting   plannedStartReporting
}

type plannedStartPlan struct {
	ctx             context.Context
	candidates      []startCandidate
	cfg             *config.City
	desiredState    map[string]TemplateParams
	execution       plannedStartExecution
	startOpts       startExecutionOptions
	waveByCandidate map[int]int
	maxWakes        int
}

type plannedStartBatch struct {
	wave       int
	candidates []startCandidate
}

type startExecutionOption func(*startExecutionOptions)

func withAsyncStartExecution() startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.async = true
	}
}

func withAsyncStartFollowUp(fn func()) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.asyncFollowUp = fn
	}
}

func withAsyncStartLimiter(limiter chan struct{}) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.asyncLimiter = limiter
	}
}

func withAsyncStartTracker(tracker *asyncStartTracker) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.asyncTracker = tracker
	}
}

type asyncStartTracker struct {
	mu       sync.Mutex
	wg       sync.WaitGroup
	stopping bool
}

func (t *asyncStartTracker) start() (func(), bool) {
	if t == nil {
		return func() {}, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopping {
		return nil, false
	}
	t.wg.Add(1)
	return t.wg.Done, true
}

// Wait stops new async starts and waits for the tracked starts to finish.
func (t *asyncStartTracker) Wait(timeout time.Duration) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	t.stopping = true
	t.mu.Unlock()
	if timeout < 0 {
		t.wg.Wait()
		return true
	}
	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	if timeout == 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

type asyncPreparedStart struct {
	item    preparedStart
	release func()
	done    func()
}

type asyncStartCommitContext struct {
	sp     runtime.Provider
	store  beads.Store
	clk    clock.Clock
	rec    events.Recorder
	wave   int
	stdout io.Writer
	stderr io.Writer
	trace  *sessionReconcilerTraceCycle
}

type stopTarget struct {
	sessionID   string
	name        string
	template    string
	subject     string
	order       int
	resolved    bool
	poolManaged bool
}

type stopResult struct {
	target   stopTarget
	err      error
	outcome  string
	started  time.Time
	finished time.Time
}

func logLifecycleOutcome(
	w io.Writer,
	op string,
	wave int,
	name, template, outcome string,
	started, finished time.Time,
	err error,
) {
	if w == nil {
		return
	}
	msg := fmt.Sprintf("session lifecycle: op=%s wave=%d session=%s template=%s outcome=%s", op, wave, name, template, outcome)
	if !started.IsZero() && !finished.IsZero() {
		msg += fmt.Sprintf(" duration=%s", finished.Sub(started).Round(time.Millisecond))
	}
	if err != nil {
		msg += fmt.Sprintf(" err=%s", formatLifecycleError(err))
	}
	fmt.Fprintln(w, msg) //nolint:errcheck // best-effort diagnostics
}

func formatLifecycleError(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), "\n", "\\n")
}

func logLifecycleWave(w io.Writer, op string, wave int, started time.Time, count int) {
	if w == nil || count <= 1 {
		return
	}
	duration := time.Since(started).Round(time.Millisecond)
	fmt.Fprintf(w, "session lifecycle: op=%s wave=%d candidates=%d duration=%s\n", //nolint:errcheck // best-effort diagnostics
		op, wave, count, duration)
}

func dependencyTemplateWaveOrder(templatesInOrder []string, deps map[string][]string) (map[string]int, bool) {
	if len(templatesInOrder) == 0 {
		return map[string]int{}, true
	}
	graph := newTemplateDependencyGraph(templatesInOrder, deps)
	waveByTemplate := make(map[string]int, len(templatesInOrder))
	emittedCount := 0
	templateCount := len(templatesInOrder)
	wave := 0
	for emittedCount < templateCount {
		ready := graph.readyTemplates(templatesInOrder)
		if len(ready) == 0 {
			return nil, false
		}
		emittedCount += graph.emitReadyTemplates(ready, waveByTemplate, wave)
		wave++
	}
	return waveByTemplate, true
}

type templateDependencyGraph struct {
	present    map[string]bool
	indegree   map[string]int
	dependents map[string][]string
	emitted    map[string]bool
}

func newTemplateDependencyGraph(templatesInOrder []string, deps map[string][]string) templateDependencyGraph {
	graph := templateDependencyGraph{
		present:    make(map[string]bool, len(templatesInOrder)),
		indegree:   make(map[string]int, len(templatesInOrder)),
		dependents: make(map[string][]string, len(templatesInOrder)),
		emitted:    make(map[string]bool, len(templatesInOrder)),
	}
	for _, template := range templatesInOrder {
		graph.present[template] = true
	}
	for _, template := range templatesInOrder {
		for _, dep := range deps[template] {
			if !graph.present[dep] {
				continue
			}
			graph.indegree[template]++
			graph.dependents[dep] = append(graph.dependents[dep], template)
		}
	}
	return graph
}

func (g templateDependencyGraph) readyTemplates(templatesInOrder []string) []string {
	var ready []string
	for _, template := range templatesInOrder {
		if g.emitted[template] || g.indegree[template] != 0 {
			continue
		}
		ready = append(ready, template)
	}
	return ready
}

func (g templateDependencyGraph) emitReadyTemplates(ready []string, waveByTemplate map[string]int, wave int) int {
	for _, template := range ready {
		g.emitted[template] = true
		waveByTemplate[template] = wave
		for _, dependent := range g.dependents[template] {
			g.indegree[dependent]--
		}
	}
	return len(ready)
}

func strictSerialWaveOrder[T any](items []T) map[int]int {
	result := make(map[int]int, len(items))
	for i := range items {
		result[i] = i
	}
	return result
}

func dependencyTemplateAlive(
	template string,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
	clk clock.Clock,
) bool {
	if cfg == nil || template == "" {
		return false
	}
	cfgAgent := findAgentByTemplate(cfg, template)
	if cfgAgent == nil {
		return false
	}
	if isMultiSessionCfgAgent(cfgAgent) {
		return multiSessionDependencyTemplateAlive(template, desiredState, cfg, sp, store, clk)
	}
	return singleSessionDependencyTemplateAlive(template, desiredState, cfg, sp, cityName, store, clk)
}

func multiSessionDependencyTemplateAlive(
	template string,
	desiredState map[string]TemplateParams,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	clk clock.Clock,
) bool {
	for name, tp := range desiredState {
		if tp.TemplateName != template {
			continue
		}
		if dependencySessionStartInFlight(store, name, cfg, clk) {
			continue
		}
		if alive, err := workerSessionTargetAliveWithConfig(store, sp, cfg, name, tp.Hints.ProcessNames); err == nil && alive {
			return true
		}
	}
	return false
}

func singleSessionDependencyTemplateAlive(
	template string,
	desiredState map[string]TemplateParams,
	cfg *config.City,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
	clk clock.Clock,
) bool {
	sessionName := lookupSessionNameOrLegacy(store, cityName, template, cfg.Workspace.SessionTemplate)
	if dependencySessionStartInFlight(store, sessionName, cfg, clk) {
		return false
	}
	depTP := desiredState[sessionName]
	alive, err := workerSessionTargetAliveWithConfig(store, sp, cfg, sessionName, depTP.Hints.ProcessNames)
	return err == nil && alive
}

func dependencySessionStartInFlight(store beads.Store, sessionName string, cfg *config.City, clk clock.Clock) bool {
	sessionName = strings.TrimSpace(sessionName)
	if store == nil || sessionName == "" {
		return false
	}
	matches, err := store.ListByMetadata(map[string]string{"session_name": sessionName}, 0)
	if err != nil {
		return true
	}
	for _, session := range matches {
		if session.Status == "closed" {
			continue
		}
		if !isSessionBead(session) {
			continue
		}
		var startupTimeout time.Duration
		if cfg != nil {
			startupTimeout = cfg.Session.StartupTimeoutDuration()
		}
		if pendingCreateStartInFlight(session, clk, startupTimeout) {
			return true
		}
	}
	return false
}

func isSessionBead(session beads.Bead) bool {
	if session.Type == sessionBeadType {
		return true
	}
	for _, label := range session.Labels {
		if label == sessionBeadLabel {
			return true
		}
	}
	return false
}

func candidateWaveOrder(
	candidates []startCandidate,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
	clk clock.Clock,
) (map[int]int, bool) {
	if len(candidates) == 0 {
		return map[int]int{}, true
	}
	templatesInOrder, candidateTemplates, resolvedTemplates := startCandidateTemplateSet(candidates, cfg)
	filteredDeps := candidateDependencyMap(templatesInOrder, candidateTemplates, cfg, desiredState, sp, cityName, store, clk)
	templateWave, ok := dependencyTemplateWaveOrder(templatesInOrder, filteredDeps)
	if !ok {
		return strictSerialWaveOrder(candidates), false
	}
	return startCandidateWaveMap(candidates, resolvedTemplates, templateWave), true
}

func startCandidateTemplateSet(candidates []startCandidate, cfg *config.City) ([]string, map[string]bool, []string) {
	var templatesInOrder []string
	templateSeen := make(map[string]bool)
	candidateTemplates := make(map[string]bool)
	resolvedTemplates := make([]string, len(candidates))
	for idx, candidate := range candidates {
		template := candidate.logicalTemplate(cfg)
		resolvedTemplates[idx] = template
		candidateTemplates[template] = true
		if !templateSeen[template] {
			templateSeen[template] = true
			templatesInOrder = append(templatesInOrder, template)
		}
	}
	return templatesInOrder, candidateTemplates, resolvedTemplates
}

func candidateDependencyMap(
	templatesInOrder []string,
	candidateTemplates map[string]bool,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	cityName string,
	store beads.Store,
	clk clock.Clock,
) map[string][]string {
	filteredDeps := make(map[string][]string)
	for _, template := range templatesInOrder {
		cfgAgent := findAgentByTemplate(cfg, template)
		if cfgAgent == nil {
			continue
		}
		for _, dep := range cfgAgent.DependsOn {
			if dependencyTemplateAlive(dep, cfg, desiredState, sp, cityName, store, clk) {
				continue
			}
			if candidateTemplates[dep] {
				filteredDeps[template] = append(filteredDeps[template], dep)
			}
		}
	}
	return filteredDeps
}

func startCandidateWaveMap(candidates []startCandidate, resolvedTemplates []string, templateWave map[string]int) map[int]int {
	candidateWave := make(map[int]int, len(candidates))
	for idx := range candidates {
		wave, ok := templateWave[resolvedTemplates[idx]]
		if !ok {
			continue
		}
		candidateWave[idx] = wave
	}
	return candidateWave
}

func prepareStartCandidate(
	candidate startCandidate,
	cfg *config.City,
	store beads.Store,
	clk clock.Clock,
) (*preparedStart, error) {
	return prepareStartCandidateForCity(candidate, "", "", cfg, nil, store, clk, io.Discard)
}

func prepareStartCandidateForCity(
	candidate startCandidate,
	cityPath string,
	cityName string,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	clk clock.Clock,
	stderr io.Writer,
) (*preparedStart, error) {
	session := candidate.session
	if _, _, err := preWakeCommit(session, store, clk); err != nil {
		return nil, err
	}
	candidate = refreshConfiguredNamedStartCandidate(candidate, cityPath, cityName, cfg, sp, store, clk, stderr)
	return buildPreparedStart(candidate, cfg, store)
}

func refreshConfiguredNamedStartCandidate(
	candidate startCandidate,
	cityPath string,
	cityName string,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	clk clock.Clock,
	stderr io.Writer,
) startCandidate {
	if candidate.session == nil || cfg == nil || store == nil || !isNamedSessionBead(*candidate.session) {
		return candidate
	}
	if cityName == "" {
		cityName = config.EffectiveCityName(cfg, "")
	}
	snapshot, err := loadSessionBeadSnapshot(store)
	if err != nil {
		logNamedStartRefreshError(stderr, candidate.name(), "listing sessions", err)
		return candidate
	}
	refreshed, err := resolvePreservedConfiguredNamedSessionTemplate(cityPath, cityName, cfg, sp, store, snapshot.Open(), *candidate.session, clk, stderr)
	if err != nil {
		logNamedStartRefreshError(stderr, candidate.name(), "", err)
		return candidate
	}
	candidate.tp = refreshed
	return candidate
}

func logNamedStartRefreshError(stderr io.Writer, name, action string, err error) {
	if stderr == nil {
		return
	}
	if action != "" {
		_, _ = fmt.Fprintf(stderr, "session reconciler: refreshing named session start %s: %s: %v\n", name, action, err)
		return
	}
	_, _ = fmt.Fprintf(stderr, "session reconciler: refreshing named session start %s: %v\n", name, err)
}

func buildPreparedStart(
	candidate startCandidate,
	cfg *config.City,
	store beads.Store,
) (*preparedStart, error) {
	session := candidate.session
	tp := candidate.tp
	agentCfg := applyTemplateOverrides(templateParamsToConfig(tp), session, tp)

	coreHash := runtime.CoreFingerprint(agentCfg)
	coreBreakdown := runtime.CoreFingerprintBreakdown(agentCfg)
	liveHash := runtime.LiveFingerprint(agentCfg)
	agentCfg = applyPreparedStartWorkDir(agentCfg, candidate, cfg, store)
	if err := ensurePreparedStartSessionKey(session, tp, store); err != nil {
		return nil, err
	}
	agentCfg = applyPreparedStartCommand(agentCfg, session, tp)
	agentCfg = applyPreparedStartInitialMessage(agentCfg, session, tp)
	agentCfg, err := applyPreparedStartRuntimeEnv(agentCfg, candidate, tp, session, store)
	if err != nil {
		return nil, err
	}
	return &preparedStart{
		candidate:     candidate,
		cfg:           agentCfg,
		coreHash:      coreHash,
		coreBreakdown: coreBreakdown,
		liveHash:      liveHash,
	}, nil
}

func applyTemplateOverrides(agentCfg runtime.Config, session *beads.Bead, tp TemplateParams) runtime.Config {
	rawOverrides := session.Metadata["template_overrides"]
	if rawOverrides == "" || tp.ResolvedProvider == nil || len(tp.ResolvedProvider.OptionsSchema) == 0 {
		return agentCfg
	}
	overrides, err := parseTemplateOverrides(rawOverrides)
	if err != nil {
		log.Printf("session %s: invalid template_overrides JSON: %v", session.ID, err)
		return agentCfg
	}
	args, ok := resolveTemplateOverrideArgs(session.ID, tp, overrides)
	if !ok || len(args) == 0 {
		return agentCfg
	}
	agentCfg.Command = replaceSchemaFlags(agentCfg.Command, tp.ResolvedProvider.OptionsSchema, args)
	return agentCfg
}

func parseTemplateOverrides(raw string) (map[string]string, error) {
	var overrides map[string]string
	if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
		return nil, err
	}
	return overrides, nil
}

func resolveTemplateOverrideArgs(sessionID string, tp TemplateParams, overrides map[string]string) ([]string, bool) {
	if len(overrides) == 0 {
		return nil, false
	}
	fullOptions := make(map[string]string, len(tp.ResolvedProvider.EffectiveDefaults)+len(overrides))
	for key, value := range tp.ResolvedProvider.EffectiveDefaults {
		fullOptions[key] = value
	}
	for key, value := range overrides {
		if key != "initial_message" {
			fullOptions[key] = value
		}
	}
	args, err := config.ResolveExplicitOptions(tp.ResolvedProvider.OptionsSchema, fullOptions)
	if err != nil {
		log.Printf("session %s: template_overrides resolution error: %v", sessionID, err)
		return nil, false
	}
	return args, true
}

func applyPreparedStartWorkDir(agentCfg runtime.Config, candidate startCandidate, cfg *config.City, store beads.Store) runtime.Config {
	session := candidate.session
	if wd := resolveTaskWorkDir(store, session.ID, candidate.name(), strings.TrimSpace(session.Metadata["alias"]), candidate.logicalTemplate(cfg)); wd != "" {
		agentCfg.WorkDir = wd
	} else if wd := session.Metadata["work_dir"]; wd != "" {
		agentCfg.WorkDir = wd
	}
	return agentCfg
}

func ensurePreparedStartSessionKey(session *beads.Bead, tp TemplateParams, store beads.Store) error {
	if session.Metadata["session_key"] != "" || tp.ResolvedProvider == nil || tp.ResolvedProvider.SessionIDFlag == "" {
		return nil
	}
	sessionKey, err := sessionpkg.GenerateSessionKey()
	if err != nil {
		return fmt.Errorf("generating session key: %w", err)
	}
	if store != nil && session.ID != "" {
		if err := store.SetMetadata(session.ID, "session_key", sessionKey); err != nil {
			return fmt.Errorf("storing session key: %w", err)
		}
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]string)
	}
	session.Metadata["session_key"] = sessionKey
	return nil
}

func applyPreparedStartCommand(agentCfg runtime.Config, session *beads.Bead, tp TemplateParams) runtime.Config {
	if sk := session.Metadata["session_key"]; sk != "" && tp.ResolvedProvider != nil {
		firstStart := session.Metadata["started_config_hash"] == ""
		forceFresh := session.Metadata["wake_mode"] == "fresh"
		agentCfg.Command = resolveSessionCommand(agentCfg.Command, sk, tp.ResolvedProvider, firstStart, forceFresh)
	}
	firstStart := session.Metadata["started_config_hash"] == ""
	forceFresh := session.Metadata["wake_mode"] == "fresh"
	if !firstStart && !forceFresh {
		agentCfg.PromptSuffix = ""
		agentCfg.PromptFlag = ""
		agentCfg.Nudge = tp.Hints.Nudge
		if agentCfg.Env != nil {
			delete(agentCfg.Env, startupPromptDeliveredEnv)
		}
	}
	return agentCfg
}

func applyPreparedStartInitialMessage(agentCfg runtime.Config, session *beads.Bead, tp TemplateParams) runtime.Config {
	msg := initialMessageOverride(session.Metadata["template_overrides"])
	if msg == "" || !preparedStartIsFresh(session) {
		return agentCfg
	}
	if tp.ResolvedProvider != nil && tp.ResolvedProvider.PromptMode == "none" {
		if agentCfg.Nudge != "" {
			agentCfg.Nudge += "\n\n---\n\nUser message:\n" + msg
		} else {
			agentCfg.Nudge = msg
		}
		return agentCfg
	}
	existing := ""
	if agentCfg.PromptSuffix != "" {
		parts := shellquote.Split(agentCfg.PromptSuffix)
		if len(parts) > 0 {
			existing = parts[0]
		}
	}
	if existing != "" {
		agentCfg.PromptSuffix = shellquote.Quote(existing + "\n\n---\n\nUser message:\n" + msg)
	} else {
		agentCfg.PromptSuffix = shellquote.Quote(msg)
	}
	return agentCfg
}

func initialMessageOverride(raw string) string {
	if raw == "" {
		return ""
	}
	overrides, err := parseTemplateOverrides(raw)
	if err != nil {
		return ""
	}
	return overrides["initial_message"]
}

func preparedStartIsFresh(session *beads.Bead) bool {
	return session.Metadata["started_config_hash"] == "" || session.Metadata["wake_mode"] == "fresh"
}

func applyPreparedStartRuntimeEnv(
	agentCfg runtime.Config,
	candidate startCandidate,
	tp TemplateParams,
	session *beads.Bead,
	store beads.Store,
) (runtime.Config, error) {
	generation, continuationEpoch, instanceToken, err := preparedStartRuntimeIdentity(session, store)
	if err != nil {
		return runtime.Config{}, err
	}
	beadAlias := strings.TrimSpace(session.Metadata["alias"])
	runtimeEnv := sessionpkg.RuntimeEnvWithSessionContext(
		session.ID,
		candidate.name(),
		beadAlias,
		strings.TrimSpace(session.Metadata["template"]),
		strings.TrimSpace(session.Metadata["session_origin"]),
		generation,
		continuationEpoch,
		instanceToken,
	)
	if beadAlias == "" && tp.EnvIdentityStamped {
		delete(runtimeEnv, "GC_ALIAS")
		delete(runtimeEnv, "GC_AGENT")
		delete(runtimeEnv, "BEADS_ACTOR")
	}
	agentCfg.Env = mergeEnv(agentCfg.Env, runtimeEnv)
	if gcProvider := sessionProviderFamily(*session); gcProvider != "" {
		agentCfg.Env = mergeEnv(agentCfg.Env, map[string]string{"GC_PROVIDER": gcProvider})
	}
	return runtime.SyncWorkDirEnv(agentCfg), nil
}

func preparedStartRuntimeIdentity(session *beads.Bead, store beads.Store) (int, int, string, error) {
	generation, _ := strconv.Atoi(session.Metadata["generation"])
	if generation <= 0 {
		generation = sessionpkg.DefaultGeneration
	}
	continuationEpoch, _ := strconv.Atoi(session.Metadata["continuation_epoch"])
	if continuationEpoch <= 0 {
		continuationEpoch = sessionpkg.DefaultContinuationEpoch
	}
	instanceToken := session.Metadata["instance_token"]
	if instanceToken == "" {
		instanceToken = sessionpkg.NewInstanceToken()
		if err := store.SetMetadata(session.ID, "instance_token", instanceToken); err != nil {
			return 0, 0, "", err
		}
		session.Metadata["instance_token"] = instanceToken
	}
	return generation, continuationEpoch, instanceToken, nil
}

func executePreparedStartWave(
	ctx context.Context,
	prepared []preparedStart,
	sp runtime.Provider,
	store beads.Store,
	startupTimeout time.Duration,
) []startResult {
	return executePreparedStartWaveForCity(ctx, prepared, "", sp, store, nil, startupTimeout, 1)
}

func executePreparedStartWaveForCity(
	ctx context.Context,
	prepared []preparedStart,
	cityPath string,
	sp runtime.Provider,
	store beads.Store,
	cfg *config.City,
	startupTimeout time.Duration,
	maxParallel int,
) []startResult {
	if len(prepared) == 0 {
		return nil
	}
	if maxParallel <= 0 {
		maxParallel = 1
	}
	results := make([]startResult, len(prepared))
	sem := make(chan struct{}, maxParallel)
	done := make(chan int, len(prepared))
	for i, item := range prepared {
		i, item := i, item
		sem <- struct{}{}
		go func() {
			defer func() {
				<-sem
				done <- i
			}()
			results[i] = runPreparedStartCandidate(ctx, item, cityPath, sp, store, cfg, startupTimeout)
		}()
	}
	for range prepared {
		<-done
	}
	return results
}

func runPreparedStartCandidate(
	ctx context.Context,
	item preparedStart,
	cityPath string,
	sp runtime.Provider,
	store beads.Store,
	cfg *config.City,
	startupTimeout time.Duration,
) (result startResult) {
	started := time.Now()
	result = startResult{
		prepared: item,
		started:  started,
		finished: started,
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			result = startResult{
				prepared: item,
				err:      fmt.Errorf("panic during start: %v\n%s", recovered, stack),
				outcome:  "panic_recovered",
				started:  started,
				finished: time.Now(),
			}
		}
	}()

	startCtx := ctx
	cancel := func() {}
	if startupTimeout > 0 {
		startCtx, cancel = context.WithTimeout(ctx, startupTimeout)
	}
	defer cancel()
	err := executePreparedStart(startCtx, item, cityPath, store, sp, cfg)
	err = detectStalePreparedStart(err, item, cityPath, store, sp, cfg)
	finished := time.Now()
	rollbackPending := err != nil && shouldRollbackPendingCreate(item.candidate.session)
	if err != nil && rollbackPending && runningSessionMatchesPendingCreate(item.candidate.session, item.candidate.name(), sp) {
		return startResult{
			prepared:        item,
			err:             nil,
			outcome:         "start_error_converged",
			started:         started,
			finished:        finished,
			rollbackPending: false,
		}
	}
	outcome, err, rollbackPending := classifyPreparedStartOutcome(
		err,
		startCtx,
		item,
		cityPath,
		store,
		sp,
		cfg,
		rollbackPending,
	)
	return startResult{
		prepared:        item,
		err:             err,
		outcome:         outcome,
		started:         started,
		finished:        finished,
		rollbackPending: rollbackPending,
	}
}

func executePreparedStart(
	ctx context.Context,
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
) error {
	_, err := startPreparedStartCandidate(ctx, item, cityPath, store, sp, cfg)
	if err == nil || !errors.Is(err, sessionpkg.ErrStateSync) {
		return err
	}
	running, runningErr := workerSessionTargetRunningWithConfig(cityPath, store, sp, cfg, item.candidate.name())
	if runningErr == nil && running {
		return nil
	}
	return err
}

func detectStalePreparedStart(
	err error,
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
) error {
	if err != nil || item.candidate.session == nil || item.candidate.session.Metadata["session_key"] == "" {
		return err
	}
	// Stale session key detection: if the session was started with a resume
	// flag but dies immediately, report a failure so the next attempt can
	// clear the key.
	time.Sleep(staleKeyDetectDelay)
	running, alive, observeErr := observePreparedStart(item, cityPath, store, sp, cfg)
	if observeErr != nil || !running || !alive {
		return fmt.Errorf("session %q died during startup", item.candidate.name())
	}
	return nil
}

func observePreparedStart(
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
) (running, alive bool, err error) {
	name := item.candidate.name()
	if store == nil || strings.TrimSpace(item.candidate.session.ID) == "" {
		running = sp != nil && sp.IsRunning(name)
		alive = running && (sp == nil || sp.ProcessAlive(name, item.cfg.ProcessNames))
		return running, alive, nil
	}
	obs, err := workerObserveSessionTargetWithRuntimeHintsWithConfig(cityPath, store, sp, cfg, name, item.cfg.ProcessNames)
	return obs.Running, obs.Alive, err
}

func classifyPreparedStartOutcome(
	err error,
	startCtx context.Context,
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
	rollbackPending bool,
) (outcome string, normalizedErr error, normalizedRollbackPending bool) {
	normalizedErr = err
	normalizedRollbackPending = rollbackPending
	switch {
	case err == nil:
		return "success", normalizedErr, normalizedRollbackPending
	case startCtx.Err() == context.DeadlineExceeded:
		return "deadline_exceeded", normalizedErr, normalizedRollbackPending
	case startCtx.Err() == context.Canceled:
		return "canceled", normalizedErr, normalizedRollbackPending
	case errors.Is(err, runtime.ErrSessionInitializing):
		return "session_initializing", nil, normalizedRollbackPending
	case errors.Is(err, runtime.ErrSessionExists):
		return classifyExistingPreparedStart(err, item, cityPath, store, sp, cfg, normalizedRollbackPending)
	default:
		return "provider_error", normalizedErr, normalizedRollbackPending
	}
}

func classifyExistingPreparedStart(
	err error,
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
	rollbackPending bool,
) (string, error, bool) {
	running, runningErr := workerSessionTargetRunningWithConfig(cityPath, store, sp, cfg, item.candidate.name())
	if runningErr != nil || !running {
		return "provider_error", err, rollbackPending
	}
	if rollbackPending && runningSessionMatchesPendingCreate(item.candidate.session, item.candidate.name(), sp) {
		return "session_exists_converged", nil, false
	}
	return "session_exists", err, rollbackPending
}

func enqueuePreparedStartWaveForCity(
	ctx context.Context,
	prepared []asyncPreparedStart,
	cfg *config.City,
	execution plannedStartExecution,
	wave int,
	asyncFollowUp func(),
) []startResult {
	if len(prepared) == 0 {
		return nil
	}
	results := make([]startResult, len(prepared))
	for i, reserved := range prepared {
		item := clonePreparedStartForAsync(reserved.item)
		release := reserved.release
		now := time.Now()
		results[i] = startResult{
			prepared: item,
			outcome:  "start_enqueued",
			started:  now,
			finished: now,
		}
		done := reserved.done
		go func(item preparedStart, release func(), done func()) {
			if done != nil {
				defer done()
			}
			if release != nil {
				defer release()
			}
			result := runPreparedStartCandidate(
				ctx,
				item,
				execution.environment.cityPath,
				execution.environment.sp,
				execution.environment.store,
				cfg,
				execution.reporting.startupTimeout,
			)
			commitAsyncStartResultWithContext(ctx, result, asyncStartCommitContext{
				sp: execution.environment.sp, store: execution.environment.store,
				clk: execution.reporting.clk, rec: execution.reporting.rec, wave: wave,
				stdout: execution.reporting.stdout, stderr: execution.reporting.stderr,
				trace: execution.reporting.trace,
			})
			if asyncFollowUp != nil {
				asyncFollowUp()
			}
		}(item, release, done)
	}
	return results
}

func reserveAsyncStartSlot(ctx context.Context, limiter chan struct{}) (func(), bool, string) {
	if limiter == nil {
		return func() {}, true, ""
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return nil, false, "context_canceled"
		default:
		}
	}
	select {
	case limiter <- struct{}{}:
		return func() { <-limiter }, true, ""
	default:
		return nil, false, "deferred_by_async_start_limit"
	}
}

func commitAsyncStartResultWithContext(
	ctx context.Context,
	result startResult,
	commitCtx asyncStartCommitContext,
) (committed bool) {
	name := result.prepared.candidate.name()
	template := result.prepared.candidate.tp.TemplateName
	defer func() {
		flushAsyncStartTrace(commitCtx.trace)
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			recoverAsyncStartCommit(&committed, result, commitCtx, name, template, recovered)
		}
	}()

	refreshed, ok, cleanupRuntime, releaseInFlight := refreshAsyncStartResult(result, commitCtx.store, commitCtx.stderr)
	if !ok {
		return handleAsyncStartRefreshFailure(result, cleanupRuntime, releaseInFlight, commitCtx, name, template)
	}
	refreshed = convergeAsyncStartResult(refreshed, commitCtx.sp)
	if ctx != nil && ctx.Err() != nil {
		return handleCanceledAsyncStart(ctx, refreshed, commitCtx, name, template)
	}
	clearAsyncStartDrainAck(refreshed, commitCtx.sp)
	return commitStartResultTraced(refreshed, commitCtx.store, commitCtx.clk, commitCtx.rec, commitCtx.wave, commitCtx.stdout, commitCtx.stderr, commitCtx.trace)
}

func flushAsyncStartTrace(trace *sessionReconcilerTraceCycle) {
	if trace != nil {
		_ = trace.flushCurrentBatch(TraceDurabilityDurable)
	}
}

func recoverAsyncStartCommit(
	committed *bool,
	result startResult,
	commitCtx asyncStartCommitContext,
	name, template string,
	recovered any,
) {
	err := fmt.Errorf("panic during async start commit: %v\n%s", recovered, debug.Stack())
	clearPendingStartInFlightLease(result.prepared.candidate.session, commitCtx.store, commitCtx.stderr)
	fmt.Fprintf(commitCtx.stderr, "session reconciler: committing async start %s: %s\n", name, formatLifecycleError(err)) //nolint:errcheck
	logLifecycleOutcome(commitCtx.stderr, "start", commitCtx.wave, name, template, "panic_recovered", result.started, time.Now(), err)
	*committed = false
}

func handleAsyncStartRefreshFailure(
	result startResult,
	cleanupRuntime, releaseInFlight bool,
	commitCtx asyncStartCommitContext,
	name, template string,
) bool {
	if cleanupRuntime {
		stopStaleAsyncStartRuntime(result, commitCtx.sp, commitCtx.stderr)
	}
	outcome := "stale_async_start"
	if releaseInFlight {
		clearPendingStartInFlightLease(result.prepared.candidate.session, commitCtx.store, commitCtx.stderr)
		outcome = "async_start_refresh_failed"
	}
	logLifecycleOutcome(commitCtx.stderr, "start", commitCtx.wave, name, template, outcome, result.started, time.Now(), nil)
	return false
}

func convergeAsyncStartResult(result startResult, sp runtime.Provider) startResult {
	if result.err != nil && result.rollbackPending && runningSessionMatchesPendingCreate(result.prepared.candidate.session, result.prepared.candidate.name(), sp) {
		result.err = nil
		result.outcome = "session_exists_converged"
		result.rollbackPending = false
	}
	return result
}

func handleCanceledAsyncStart(
	ctx context.Context,
	result startResult,
	commitCtx asyncStartCommitContext,
	name, template string,
) bool {
	if result.err != nil && result.rollbackPending {
		return commitStartResultTraced(result, commitCtx.store, commitCtx.clk, commitCtx.rec, commitCtx.wave, commitCtx.stdout, commitCtx.stderr, commitCtx.trace)
	}
	if result.err == nil && shouldRollbackPendingCreate(result.prepared.candidate.session) {
		stopStaleAsyncStartRuntime(result, commitCtx.sp, commitCtx.stderr)
		clearPendingStartInFlightLease(result.prepared.candidate.session, commitCtx.store, commitCtx.stderr)
	}
	logLifecycleOutcome(commitCtx.stderr, "start", commitCtx.wave, name, template, "context_canceled", result.started, time.Now(), ctx.Err())
	return false
}

func clearAsyncStartDrainAck(result startResult, sp runtime.Provider) {
	if sp != nil && result.err == nil && result.outcome != "session_initializing" {
		clearReconcilerDrainAckMetadata(sp, result.prepared.candidate.name())
	}
}

func refreshAsyncStartResult(result startResult, store beads.Store, stderr io.Writer) (startResult, bool, bool, bool) {
	session := result.prepared.candidate.session
	if store == nil || session == nil || strings.TrimSpace(session.ID) == "" {
		return result, true, false, false
	}
	current, err := store.Get(session.ID)
	if err != nil {
		fmt.Fprintf(stderr, "session reconciler: refreshing async start %s: %v\n", result.prepared.candidate.name(), err) //nolint:errcheck
		return result, false, false, true
	}
	if asyncStartPreparedCommandStale(result.prepared, current) {
		fmt.Fprintf(stderr, "session reconciler: ignoring stale async start result for %s: desired command changed during startup\n", result.prepared.candidate.name()) //nolint:errcheck
		return result, false, true, true
	}
	if !asyncStartSessionStillCurrent(*session, current) {
		fmt.Fprintf(stderr, "session reconciler: ignoring stale async start result for %s\n", result.prepared.candidate.name()) //nolint:errcheck
		return result, false, asyncStartStaleRuntimeCleanupAllowed(*session, current), false
	}
	result.prepared.candidate.session = &current
	return result, true, false, false
}

func asyncStartPreparedCommandStale(prepared preparedStart, current beads.Bead) bool {
	preparedCommand := strings.TrimSpace(prepared.candidate.tp.Command)
	currentCommand := strings.TrimSpace(current.Metadata["command"])
	return preparedCommand != "" && currentCommand != "" && preparedCommand != currentCommand
}

func clearPendingStartInFlightLease(session *beads.Bead, store beads.Store, stderr io.Writer) {
	if session == nil || store == nil {
		return
	}
	if setMeta(store, session.ID, "last_woke_at", "", stderr) == nil {
		if session.Metadata == nil {
			session.Metadata = make(map[string]string)
		}
		session.Metadata["last_woke_at"] = ""
	}
}

func stopStaleAsyncStartRuntime(result startResult, sp runtime.Provider, stderr io.Writer) {
	if sp == nil || result.prepared.candidate.session == nil {
		return
	}
	name := result.prepared.candidate.name()
	if !runningSessionMatchesPendingCreate(result.prepared.candidate.session, name, sp) {
		return
	}
	if err := sp.Stop(name); err != nil && !runtime.IsSessionGone(err) {
		fmt.Fprintf(stderr, "session reconciler: stopping stale async start runtime %s: %v\n", name, err) //nolint:errcheck
	}
}

func asyncStartSessionStillCurrent(prepared, current beads.Bead) bool {
	if strings.TrimSpace(current.Status) == "closed" {
		return false
	}
	if asyncStartGenerationChanged(prepared, current) || asyncStartInstanceTokenChanged(prepared, current) {
		return false
	}
	if shouldRollbackPendingCreate(&prepared) && !shouldRollbackPendingCreate(&current) {
		return false
	}
	currentState := sessionpkg.State(strings.TrimSpace(current.Metadata["state"]))
	return confirmPendingStart(string(currentState)) || asyncStartSessionStateLive(currentState)
}

func asyncStartStaleRuntimeCleanupAllowed(prepared, current beads.Bead) bool {
	if strings.TrimSpace(current.Status) == "closed" {
		return true
	}
	currentState := sessionpkg.State(strings.TrimSpace(current.Metadata["state"]))
	if asyncStartGenerationChanged(prepared, current) || asyncStartInstanceTokenChanged(prepared, current) {
		return true
	}
	if shouldRollbackPendingCreate(&prepared) && !shouldRollbackPendingCreate(&current) {
		return !asyncStartSessionStateLive(currentState)
	}
	return !confirmPendingStart(string(currentState)) && !asyncStartSessionStateLive(currentState)
}

func asyncStartGenerationChanged(prepared, current beads.Bead) bool {
	preparedGeneration := strings.TrimSpace(prepared.Metadata["generation"])
	return preparedGeneration != "" && strings.TrimSpace(current.Metadata["generation"]) != preparedGeneration
}

func asyncStartInstanceTokenChanged(prepared, current beads.Bead) bool {
	preparedToken := strings.TrimSpace(prepared.Metadata["instance_token"])
	return preparedToken != "" && strings.TrimSpace(current.Metadata["instance_token"]) != preparedToken
}

func asyncStartSessionStateLive(state sessionpkg.State) bool {
	return state == sessionpkg.StateAwake || state == sessionpkg.StateActive
}

func clonePreparedStartForAsync(item preparedStart) preparedStart {
	if item.candidate.session == nil {
		return item
	}
	sessionCopy := *item.candidate.session
	if item.candidate.session.Labels != nil {
		sessionCopy.Labels = append([]string(nil), item.candidate.session.Labels...)
	}
	if item.candidate.session.Metadata != nil {
		sessionCopy.Metadata = make(map[string]string, len(item.candidate.session.Metadata))
		for key, value := range item.candidate.session.Metadata {
			sessionCopy.Metadata[key] = value
		}
	}
	item.candidate.session = &sessionCopy
	return item
}

func startPreparedStartCandidate(
	ctx context.Context,
	item preparedStart,
	cityPath string,
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
) (bool, error) {
	if store == nil || item.candidate.session == nil || strings.TrimSpace(item.candidate.session.ID) == "" {
		handle, err := runtimeWorkerHandleWithConfig(
			cityPath,
			store,
			sp,
			cfg,
			item.candidate.name(),
			item.candidate.name(),
			"",
			nil,
		)
		if err != nil {
			return false, err
		}
		return true, handle.StartResolved(ctx, item.cfg.Command, item.cfg)
	}
	handle, err := workerHandleForSessionWithConfig(cityPath, store, sp, cfg, item.candidate.session.ID)
	if err != nil {
		return true, err
	}
	return true, handle.StartResolved(ctx, item.cfg.Command, item.cfg)
}

func commitStartResult(
	result startResult,
	store beads.Store,
	clk clock.Clock,
	rec events.Recorder,
	wave int, //nolint:unparam // always 0 here but passed through to commitStartResultTraced which uses it
	stdout, stderr io.Writer,
) bool {
	return commitStartResultTraced(result, store, clk, rec, wave, stdout, stderr, nil)
}

// confirmPendingStart reports whether a session in the given metadata
// state should be transitioned to "active" after a successful runtime
// spawn. Empty, "creating", "asleep", and "drained" all indicate the
// session was pending a spawn; "awake" is treated by the reconciler as
// equivalent to "active" and is intentionally NOT restamped (a no-op
// metadata write on every spawn). Any other state ("draining",
// "archived", "quarantined", ...) is left alone.
func confirmPendingStart(currentState string) bool {
	switch sessionpkg.State(strings.TrimSpace(currentState)) {
	case "", sessionpkg.StateCreating, sessionpkg.StateAsleep, sessionpkg.State("drained"):
		return true
	}
	return false
}

func commitStartResultTraced(
	result startResult,
	store beads.Store,
	clk clock.Clock,
	rec events.Recorder,
	wave int,
	stdout, stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) bool {
	if result.outcome == "session_initializing" {
		return commitInitializingStartResult(result, store, wave, stderr)
	}
	if result.err != nil {
		return commitFailedStartResult(result, store, clk, wave, stderr, trace)
	}
	return commitSuccessfulStartResult(result, store, clk, rec, wave, stdout, stderr, trace)
}

func commitInitializingStartResult(result startResult, store beads.Store, wave int, stderr io.Writer) bool {
	// Session still starting up — back off silently without recording failure.
	// The reconciler will retry on the next patrol tick.
	clearPendingStartInFlightLease(result.prepared.candidate.session, store, stderr)
	logLifecycleOutcome(
		stderr,
		"start",
		wave,
		result.prepared.candidate.name(),
		result.prepared.candidate.tp.TemplateName,
		result.outcome,
		result.started,
		result.finished,
		nil,
	)
	return false
}

func commitFailedStartResult(
	result startResult,
	store beads.Store,
	clk clock.Clock,
	wave int,
	stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) bool {
	if result.rollbackPending {
		return rollbackFailedStartResult(result, store, clk, wave, stderr, trace)
	}
	session := result.prepared.candidate.session
	name := result.prepared.candidate.name()
	tp := result.prepared.candidate.tp
	fmt.Fprintf(stderr, "session reconciler: starting %s: %s\n", name, formatLifecycleError(result.err)) //nolint:errcheck
	if err := store.SetMetadata(session.ID, "last_woke_at", ""); err != nil {
		fmt.Fprintf(stderr, "session reconciler: clearing last_woke_at for %s: %v\n", name, err) //nolint:errcheck
	} else {
		session.Metadata["last_woke_at"] = ""
	}
	recordWakeFailure(session, store, clk)
	if trace != nil {
		trace.recordOperation("reconciler.start.failed", tp.TemplateName, name, "", "start", result.outcome, traceRecordPayload{
			"error": formatLifecycleError(result.err),
		}, "")
	}
	logLifecycleOutcome(stderr, "start", wave, name, tp.TemplateName, result.outcome, result.started, result.finished, result.err)
	return false
}

func rollbackFailedStartResult(
	result startResult,
	store beads.Store,
	clk clock.Clock,
	wave int,
	stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) bool {
	session := result.prepared.candidate.session
	name := result.prepared.candidate.name()
	tp := result.prepared.candidate.tp
	fmt.Fprintf(stderr, "session reconciler: starting %s: %s\n", name, formatLifecycleError(result.err)) //nolint:errcheck
	if trace != nil {
		trace.recordOperation("reconciler.start.rollback_pending", tp.TemplateName, name, "", "start", result.outcome, traceRecordPayload{
			"error": formatLifecycleError(result.err),
		}, "")
	}
	rollbackPendingCreate(session, store, clk.Now().UTC(), stderr)
	logLifecycleOutcome(stderr, "start", wave, name, tp.TemplateName, result.outcome, result.started, result.finished, result.err)
	return false
}

func commitSuccessfulStartResult(
	result startResult,
	store beads.Store,
	clk clock.Clock,
	rec events.Recorder,
	wave int,
	stdout, stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
) bool {
	session := result.prepared.candidate.session
	name := result.prepared.candidate.name()
	tp := result.prepared.candidate.tp
	fmt.Fprintf(stdout, "Woke session '%s'\n", tp.DisplayName()) //nolint:errcheck
	rec.Record(events.Event{
		Type:    events.SessionWoke,
		Actor:   "gc",
		Subject: tp.DisplayName(),
	})
	metadata, failureOutcome, err := prepareSuccessfulStartMetadata(result, session, clk)
	if err != nil {
		clearPendingStartInFlightLease(session, store, stderr)
		fmt.Fprintf(stderr, "session reconciler: %s for %s: %v\n", successfulStartMetadataErrorAction(failureOutcome), name, err) //nolint:errcheck
		logLifecycleOutcome(stderr, "start", wave, name, tp.TemplateName, failureOutcome, result.started, result.finished, err)
		return false
	}
	if err := store.SetMetadataBatch(session.ID, metadata); err != nil {
		return failSuccessfulStartMetadata(result, store, wave, stderr, trace, err)
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]string)
	}
	for key, value := range metadata {
		session.Metadata[key] = value
	}
	if trace != nil {
		trace.recordMutation(traceMutationRecord{
			siteCode:    "bead_metadata",
			template:    tp.TemplateName,
			targetKind:  "metadata_batch",
			targetID:    session.ID,
			writeMethod: "started_config_hash",
			before:      "",
			after:       result.prepared.coreHash,
			outcome:     "success",
			data: traceRecordPayload{
				"wave": wave,
			},
		})
	}
	logLifecycleOutcome(stderr, "start", wave, name, tp.TemplateName, result.outcome, result.started, result.finished, nil)
	return true
}

func prepareSuccessfulStartMetadata(
	result startResult,
	session *beads.Bead,
	clk clock.Clock,
) (map[string]string, string, error) {
	coreBreakdown := ""
	if bdj, err := json.Marshal(result.prepared.coreBreakdown); err == nil {
		coreBreakdown = string(bdj)
	}
	// Transition creating/asleep/drained beads to active once the runtime
	// spawn has confirmed. Folded into this metadata batch so the state
	// write is atomic with the hash writes, the pending_create_claim
	// clear, and the creation_complete_at marker.
	metadata := sessionpkg.CommitStartedPatch(sessionpkg.CommitStartedPatchInput{
		CoreHash:                result.prepared.coreHash,
		LiveHash:                result.prepared.liveHash,
		CoreBreakdown:           coreBreakdown,
		ConfirmState:            confirmPendingStart(session.Metadata["state"]),
		ClearSleepReason:        session.Metadata["sleep_reason"] != "",
		ClearPendingCreateClaim: shouldRollbackPendingCreate(session),
		Now:                     clk.Now(),
	})
	storedMCPSnapshot, err := sessionpkg.EncodeMCPServersSnapshot(result.prepared.cfg.MCPServers)
	if err != nil {
		return nil, "metadata_encode_failed", err
	}
	if storedMCPSnapshot != "" || session.Metadata[sessionpkg.MCPServersSnapshotMetadataKey] != "" {
		metadata[sessionpkg.MCPServersSnapshotMetadataKey] = storedMCPSnapshot
	}
	if err := sessionpkg.PersistRuntimeMCPServersSnapshot(result.prepared.cfg.Env["GC_CITY_PATH"], session.ID, result.prepared.cfg.MCPServers); err != nil {
		return nil, "runtime_mcp_snapshot_failed", err
	}
	addMCPIdentityMetadata(metadata, result, session)
	return metadata, "", nil
}

func addMCPIdentityMetadata(metadata map[string]string, result startResult, session *beads.Bead) {
	if !result.prepared.candidate.tp.IsACP &&
		session.Metadata[sessionpkg.MCPIdentityMetadataKey] == "" &&
		session.Metadata[sessionpkg.MCPServersSnapshotMetadataKey] == "" {
		return
	}
	storedMCPIdentity := firstNonEmptyGCString(
		session.Metadata[sessionpkg.MCPIdentityMetadataKey],
		session.Metadata[sessionpkg.NamedSessionIdentityMetadata],
		session.Metadata["agent_name"],
	)
	if storedMCPIdentity != "" || session.Metadata[sessionpkg.MCPIdentityMetadataKey] != "" {
		metadata[sessionpkg.MCPIdentityMetadataKey] = storedMCPIdentity
	}
}

func successfulStartMetadataErrorAction(outcome string) string {
	switch outcome {
	case "metadata_encode_failed":
		return "encoding MCP snapshot"
	case "runtime_mcp_snapshot_failed":
		return "storing runtime MCP snapshot"
	default:
		return "preparing start metadata"
	}
}

func failSuccessfulStartMetadata(
	result startResult,
	store beads.Store,
	wave int,
	stderr io.Writer,
	trace *sessionReconcilerTraceCycle,
	err error,
) bool {
	session := result.prepared.candidate.session
	name := result.prepared.candidate.name()
	tp := result.prepared.candidate.tp
	clearPendingStartInFlightLease(session, store, stderr)
	fmt.Fprintf(stderr, "session reconciler: storing hashes for %s: %v\n", name, err) //nolint:errcheck
	if trace != nil {
		trace.recordMutation(traceMutationRecord{
			siteCode:    "bead_metadata",
			template:    tp.TemplateName,
			targetKind:  "metadata_batch",
			targetID:    session.ID,
			writeMethod: "started_config_hash",
			before:      "",
			after:       result.prepared.coreHash,
			outcome:     "failed",
			data: traceRecordPayload{
				"wave":  wave,
				"error": err.Error(),
			},
		})
	}
	// The runtime started, but metadata persistence failed. Report failure so
	// the reconciler retries on the next tick.
	logLifecycleOutcome(stderr, "start", wave, name, tp.TemplateName, "metadata_batch_failed", result.started, result.finished, err)
	return false
}

func recoverRunningPendingCreate(
	session *beads.Bead,
	tp TemplateParams,
	cfg *config.City,
	store beads.Store,
	clk clock.Clock,
	trace *sessionReconcilerTraceCycle,
) bool {
	if session == nil || store == nil {
		return false
	}
	prepared, err := buildPreparedStart(startCandidate{session: session, tp: tp}, cfg, store)
	if err != nil {
		recordPendingCreateTrace(trace, tp, "pending_create_rebuild_failed", "failed", err)
		return false
	}
	metadata := sessionpkg.CommitStartedPatch(sessionpkg.CommitStartedPatchInput{
		CoreHash:         prepared.coreHash,
		LiveHash:         prepared.liveHash,
		CoreBreakdown:    coreBreakdownJSON(prepared.coreBreakdown),
		ConfirmState:     pendingCreateConfirmState(session),
		ClearSleepReason: session.Metadata["sleep_reason"] != "",
		// recoverRunningPendingCreate's caller (session_reconciler.go)
		// already gates entry on shouldRollbackPendingCreate(session), so
		// at this point the claim is guaranteed to be set — hard-code the
		// clear rather than re-evaluating the same predicate.
		ClearPendingCreateClaim: true,
		Now:                     clockNowOrWall(clk),
	})
	if err := store.SetMetadataBatch(session.ID, metadata); err != nil {
		recordPendingCreateTrace(trace, tp, "pending_create_commit_failed", "failed", err)
		return false
	}
	applyMetadataToSession(session, metadata)
	recordPendingCreateTrace(trace, tp, "pending_create_healed", "healed", nil)
	return true
}

func coreBreakdownJSON(breakdown map[string]string) string {
	bdj, err := json.Marshal(breakdown)
	if err != nil {
		return ""
	}
	return string(bdj)
}

func clockNowOrWall(clk clock.Clock) time.Time {
	if clk != nil {
		return clk.Now()
	}
	return time.Now()
}

func pendingCreateConfirmState(session *beads.Bead) bool {
	state := sessionpkg.State(strings.TrimSpace(session.Metadata["state"]))
	return confirmPendingStart(string(state)) || state == sessionpkg.StateAwake
}

func applyMetadataToSession(session *beads.Bead, metadata map[string]string) {
	if session.Metadata == nil {
		session.Metadata = make(map[string]string, len(metadata))
	}
	for key, value := range metadata {
		session.Metadata[key] = value
	}
}

func recordPendingCreateTrace(
	trace *sessionReconcilerTraceCycle,
	tp TemplateParams,
	decision string,
	outcome string,
	err error,
) {
	if trace == nil {
		return
	}
	var payload traceRecordPayload
	if err != nil {
		payload = traceRecordPayload{"error": err.Error()}
	}
	trace.recordDecision("reconciler.session.pending_create", tp.TemplateName, tp.SessionName, decision, outcome, payload, nil, "")
}

func shouldRollbackPendingCreate(session *beads.Bead) bool {
	if session == nil {
		return false
	}
	return strings.TrimSpace(session.Metadata["pending_create_claim"]) == "true"
}

func runningSessionMatchesPendingCreate(session *beads.Bead, sessionName string, sp runtime.Provider) bool {
	if session == nil || sp == nil {
		return false
	}
	live := pendingCreateRuntimeMetaForSession(sp, sessionName)
	if live.sessionID != "" && live.sessionID != session.ID {
		return false
	}
	expectedToken := strings.TrimSpace(session.Metadata["instance_token"])
	if live.instanceToken != "" && live.instanceToken != expectedToken {
		return pendingCreateTokenMismatchAllowed(live, session)
	}
	return live.sessionID != "" || expectedToken != "" && live.instanceToken == expectedToken
}

type pendingCreateRuntimeMeta struct {
	sessionID     string
	instanceToken string
	generation    string
}

func pendingCreateRuntimeMetaForSession(sp runtime.Provider, sessionName string) pendingCreateRuntimeMeta {
	var meta pendingCreateRuntimeMeta
	if value, err := sp.GetMeta(sessionName, "GC_SESSION_ID"); err == nil {
		meta.sessionID = strings.TrimSpace(value)
	}
	if value, err := sp.GetMeta(sessionName, "GC_INSTANCE_TOKEN"); err == nil {
		meta.instanceToken = strings.TrimSpace(value)
	}
	if value, err := sp.GetMeta(sessionName, "GC_RUNTIME_EPOCH"); err == nil {
		meta.generation = strings.TrimSpace(value)
	}
	return meta
}

func pendingCreateTokenMismatchAllowed(live pendingCreateRuntimeMeta, session *beads.Bead) bool {
	expectedGeneration := strings.TrimSpace(session.Metadata["generation"])
	if live.generation != "" && expectedGeneration != "" && live.generation != expectedGeneration {
		return false
	}
	return live.sessionID != ""
}

func rollbackPendingCreate(session *beads.Bead, store beads.Store, now time.Time, stderr io.Writer) {
	if session == nil || store == nil {
		return
	}
	clearPendingStartInFlightLease(session, store, stderr)
	if strings.TrimSpace(session.Metadata["session_name_explicit"]) == "true" {
		if setMeta(store, session.ID, "session_name", "", stderr) == nil {
			if session.Metadata == nil {
				session.Metadata = make(map[string]string)
			}
			session.Metadata["session_name"] = ""
		}
	}
	closeBead(store, session.ID, "failed-create", now, stderr)
}

func executePlannedStarts(
	ctx context.Context,
	candidates []startCandidate,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	execution plannedStartExecution,
) int {
	return executePlannedStartsTraced(ctx, candidates, cfg, desiredState, execution)
}

func executePlannedStartsTraced(
	ctx context.Context,
	candidates []startCandidate,
	cfg *config.City,
	desiredState map[string]TemplateParams,
	execution plannedStartExecution,
	options ...startExecutionOption,
) int {
	if len(candidates) == 0 {
		return 0
	}
	startOpts := resolveStartExecutionOptions(options)
	asyncLimiter := startOpts.asyncLimiter
	if startOpts.async && asyncLimiter == nil {
		asyncLimiter = make(chan struct{}, defaultMaxParallelStartsPerWave)
	}
	startOpts.asyncLimiter = asyncLimiter
	maxWakes := cfg.Daemon.MaxWakesPerTickOrDefault()
	waveByCandidate, ok := candidateWaveOrder(
		candidates,
		cfg,
		desiredState,
		execution.environment.sp,
		execution.environment.cityName,
		execution.environment.store,
		execution.reporting.clk,
	)
	if !ok {
		fmt.Fprintln(execution.reporting.stderr, "session reconciler: dependency graph fallback to serial start order") //nolint:errcheck
	}
	return executePlannedStartWaves(plannedStartPlan{
		ctx:             ctx,
		candidates:      candidates,
		cfg:             cfg,
		desiredState:    desiredState,
		execution:       execution,
		startOpts:       startOpts,
		waveByCandidate: waveByCandidate,
		maxWakes:        maxWakes,
	})
}

func resolveStartExecutionOptions(options []startExecutionOption) startExecutionOptions {
	var resolved startExecutionOptions
	for _, apply := range options {
		if apply != nil {
			apply(&resolved)
		}
	}
	return resolved
}

func executePlannedStartWaves(plan plannedStartPlan) int {
	maxWave := maxPlannedStartWave(plan.waveByCandidate)
	wakeCount := 0
	for wave := 0; wave <= maxWave; wave++ {
		waveCandidates := plannedStartCandidatesForWave(plan.candidates, plan.waveByCandidate, wave)
		if len(waveCandidates) == 0 {
			continue
		}
		waveStarted := time.Now()
		var asyncBatchEnqueued bool
		wakeCount, asyncBatchEnqueued = executePlannedStartWave(plan, wave, waveCandidates, wakeCount)
		logLifecycleWave(plan.execution.reporting.stderr, "start", wave, waveStarted, len(waveCandidates))
		if plan.startOpts.async && asyncBatchEnqueued {
			// Async starts intentionally enqueue one bounded batch per tick.
			// Completion pokes the controller so the next batch observes
			// committed dependency and pending-create state first.
			return wakeCount
		}
	}
	return wakeCount
}

func maxPlannedStartWave(waveByCandidate map[int]int) int {
	maxWave := -1
	for _, wave := range waveByCandidate {
		if wave > maxWave {
			maxWave = wave
		}
	}
	return maxWave
}

func plannedStartCandidatesForWave(candidates []startCandidate, waveByCandidate map[int]int, wave int) []startCandidate {
	var selected []startCandidate
	for idx, candidate := range candidates {
		if waveByCandidate[idx] == wave {
			selected = append(selected, candidate)
		}
	}
	return selected
}

func executePlannedStartWave(
	plan plannedStartPlan,
	wave int,
	waveCandidates []startCandidate,
	wakeCount int,
) (int, bool) {
	if wakeCount >= plan.maxWakes {
		logPlannedStartOutcomes(plan, wave, waveCandidates, "deferred_by_wake_budget")
		return wakeCount, false
	}
	ready := readyPlannedStartCandidates(plan, wave, waveCandidates)
	readyCount := len(ready)
	for offset := 0; offset < readyCount; {
		if wakeCount >= plan.maxWakes {
			logPlannedStartOutcomes(plan, wave, ready[offset:], "deferred_by_wake_budget")
			break
		}
		batchSize := min(defaultMaxParallelStartsPerWave, plan.maxWakes-wakeCount)
		end := min(offset+batchSize, len(ready))
		batchWakes, asyncBatchEnqueued := executePlannedStartBatch(plan, plannedStartBatch{
			wave:       wave,
			candidates: ready[offset:end],
		})
		offset = end
		wakeCount += batchWakes
		if plan.startOpts.async && asyncBatchEnqueued {
			return wakeCount, true
		}
	}
	return wakeCount, false
}

func readyPlannedStartCandidates(plan plannedStartPlan, wave int, candidates []startCandidate) []startCandidate {
	var ready []startCandidate
	for _, candidate := range candidates {
		if !allDependenciesAliveForTemplateWithClock(
			candidate.logicalTemplate(plan.cfg),
			plan.cfg,
			plan.desiredState,
			plan.execution.environment.sp,
			plan.execution.environment.cityName,
			plan.execution.environment.store,
			plan.execution.reporting.clk,
		) {
			logPlannedStartOutcome(plan, wave, candidate, "blocked_on_dependencies")
			continue
		}
		ready = append(ready, candidate)
	}
	return ready
}

func logPlannedStartOutcomes(plan plannedStartPlan, wave int, candidates []startCandidate, outcome string) {
	for _, candidate := range candidates {
		logPlannedStartOutcome(plan, wave, candidate, outcome)
	}
}

func logPlannedStartOutcome(plan plannedStartPlan, wave int, candidate startCandidate, outcome string) {
	logLifecycleOutcome(
		plan.execution.reporting.stderr,
		"start",
		wave,
		candidate.name(),
		candidate.logicalTemplate(plan.cfg),
		outcome,
		time.Time{},
		time.Time{},
		nil,
	)
}

func executePlannedStartBatch(plan plannedStartPlan, batch plannedStartBatch) (int, bool) {
	prepared, asyncPrepared := preparePlannedStartBatch(plan, batch)
	var results []startResult
	if plan.startOpts.async {
		results = enqueuePreparedStartWaveForCity(
			plan.ctx,
			asyncPrepared,
			plan.cfg,
			plan.execution,
			batch.wave,
			plan.startOpts.asyncFollowUp,
		)
	} else {
		results = executePreparedStartWaveForCity(
			plan.ctx,
			prepared,
			plan.execution.environment.cityPath,
			plan.execution.environment.sp,
			plan.execution.environment.store,
			plan.cfg,
			plan.execution.reporting.startupTimeout,
			defaultMaxParallelStartsPerWave,
		)
	}
	return recordPlannedStartResults(plan, batch.wave, results)
}

func preparePlannedStartBatch(plan plannedStartPlan, batch plannedStartBatch) ([]preparedStart, []asyncPreparedStart) {
	var prepared []preparedStart
	var asyncPrepared []asyncPreparedStart
	for _, candidate := range batch.candidates {
		if !allDependenciesAliveForTemplateWithClock(
			candidate.logicalTemplate(plan.cfg),
			plan.cfg,
			plan.desiredState,
			plan.execution.environment.sp,
			plan.execution.environment.cityName,
			plan.execution.environment.store,
			plan.execution.reporting.clk,
		) {
			logPlannedStartOutcome(plan, batch.wave, candidate, "blocked_on_dependencies")
			continue
		}
		release, done, reserved := reservePlannedStart(plan, batch.wave, candidate)
		if !reserved {
			continue
		}
		item, err := prepareStartCandidateForCity(
			candidate,
			plan.execution.environment.cityPath,
			plan.execution.environment.cityName,
			plan.cfg,
			plan.execution.environment.sp,
			plan.execution.environment.store,
			plan.execution.reporting.clk,
			plan.execution.reporting.stderr,
		)
		if err != nil {
			clearPendingStartInFlightLease(candidate.session, plan.execution.environment.store, plan.execution.reporting.stderr)
			if release != nil {
				release()
			}
			if done != nil {
				done()
			}
			fmt.Fprintf(plan.execution.reporting.stderr, "session reconciler: pre-wake %s: %s\n", candidate.name(), formatLifecycleError(err)) //nolint:errcheck
			logLifecycleOutcome(plan.execution.reporting.stderr, "start", batch.wave, candidate.name(), candidate.logicalTemplate(plan.cfg), "failed", time.Time{}, time.Time{}, err)
			continue
		}
		if plan.startOpts.async {
			asyncPrepared = append(asyncPrepared, asyncPreparedStart{item: *item, release: release, done: done})
		} else {
			prepared = append(prepared, *item)
		}
	}
	return prepared, asyncPrepared
}

func reservePlannedStart(plan plannedStartPlan, wave int, candidate startCandidate) (func(), func(), bool) {
	if !plan.startOpts.async {
		return nil, nil, true
	}
	done, tracking := plan.startOpts.asyncTracker.start()
	if !tracking {
		logPlannedStartOutcome(plan, wave, candidate, "context_canceled")
		return nil, nil, false
	}
	release, reserved, outcome := reserveAsyncStartSlot(plan.ctx, plan.startOpts.asyncLimiter)
	if !reserved {
		done()
		logPlannedStartOutcome(plan, wave, candidate, outcome)
		return nil, nil, false
	}
	return release, done, true
}

func recordPlannedStartResults(plan plannedStartPlan, wave int, results []startResult) (int, bool) {
	wakes := 0
	asyncBatchEnqueued := false
	for _, result := range results {
		if plan.execution.reporting.trace != nil {
			plan.execution.reporting.trace.recordOperation("reconciler.start.execute", result.prepared.candidate.tp.TemplateName, result.prepared.candidate.name(), "", "start", result.outcome, traceRecordPayload{
				"rollback_pending": result.rollbackPending,
				"duration_ms":      result.finished.Sub(result.started).Milliseconds(),
			}, "")
		}
		if result.outcome == "start_enqueued" {
			logLifecycleOutcome(plan.execution.reporting.stderr, "start", wave, result.prepared.candidate.name(), result.prepared.candidate.logicalTemplate(plan.cfg), result.outcome, result.started, result.finished, nil)
			wakes++
			asyncBatchEnqueued = true
			continue
		}
		if result.err == nil && result.outcome != "session_initializing" {
			clearReconcilerDrainAckMetadata(plan.execution.environment.sp, result.prepared.candidate.name())
		}
		if commitStartResultTraced(result, plan.execution.environment.store, plan.execution.reporting.clk, plan.execution.reporting.rec, wave, plan.execution.reporting.stdout, plan.execution.reporting.stderr, plan.execution.reporting.trace) {
			wakes++
		}
	}
	return wakes, asyncBatchEnqueued
}

func stopWaveOrder(targets []stopTarget, cfg *config.City) (map[int]int, bool) {
	if len(targets) == 0 {
		return map[int]int{}, true
	}
	templatesInOrder := stopTemplatesInOrder(targets)
	deps := stopDependencyMap(templatesInOrder, cfg)
	templateWave, ok := dependencyTemplateWaveOrder(templatesInOrder, deps)
	if !ok {
		return strictSerialWaveOrder(targets), false
	}
	return reverseStopTargetWaveMap(targets, templateWave), true
}

func stopTemplatesInOrder(targets []stopTarget) []string {
	var templatesInOrder []string
	templateSeen := make(map[string]bool)
	for _, target := range targets {
		if templateSeen[target.template] {
			continue
		}
		templateSeen[target.template] = true
		templatesInOrder = append(templatesInOrder, target.template)
	}
	return templatesInOrder
}

func stopDependencyMap(templatesInOrder []string, cfg *config.City) map[string][]string {
	allDeps := buildDepsMap(cfg)
	selected := make(map[string]bool, len(templatesInOrder))
	for _, template := range templatesInOrder {
		selected[template] = true
	}
	deps := make(map[string][]string, len(templatesInOrder))
	for _, template := range templatesInOrder {
		deps[template] = reachableSelectedDependencies(template, allDeps, selected)
	}
	return deps
}

func reverseStopTargetWaveMap(targets []stopTarget, templateWave map[string]int) map[int]int {
	maxWave := 0
	for _, wave := range templateWave {
		if wave > maxWave {
			maxWave = wave
		}
	}
	targetWave := make(map[int]int, len(targets))
	for idx, target := range targets {
		targetWave[idx] = maxWave - templateWave[target.template]
	}
	return targetWave
}

func reachableSelectedDependencies(
	template string,
	deps map[string][]string,
	selected map[string]bool,
) []string {
	var reachable []string
	seen := make(map[string]bool)
	added := make(map[string]bool)
	var visit func(string)
	visit = func(current string) {
		for _, dep := range deps[current] {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			if selected[dep] && !added[dep] {
				reachable = append(reachable, dep)
				added[dep] = true
			}
			visit(dep)
		}
	}
	visit(template)
	return reachable
}

func executeTargetWave(
	targets []stopTarget,
	maxParallel int,
	run func(stopTarget) error,
) []stopResult {
	if len(targets) == 0 {
		return nil
	}
	if maxParallel <= 0 {
		maxParallel = 1
	}
	results := make([]stopResult, len(targets))
	sem := make(chan struct{}, maxParallel)
	done := make(chan int, len(targets))
	for i, target := range targets {
		i, target := i, target
		sem <- struct{}{}
		go func() {
			started := time.Now()
			defer func() {
				if recovered := recover(); recovered != nil {
					stack := debug.Stack()
					results[i] = stopResult{
						target:   target,
						err:      fmt.Errorf("panic during lifecycle op: %v\n%s", recovered, stack),
						outcome:  "panic_recovered",
						started:  started,
						finished: time.Now(),
					}
				}
				<-sem
				done <- i
			}()
			err := run(target)
			finished := time.Now()
			outcome := "success"
			if err != nil {
				outcome = "provider_error"
			}
			results[i] = stopResult{
				target:   target,
				err:      err,
				outcome:  outcome,
				started:  started,
				finished: finished,
			}
		}()
	}
	for range targets {
		<-done
	}
	return results
}

type stopTargetIndex struct {
	templates   map[string]string
	subjects    map[string]string
	poolManaged map[string]bool
	ids         map[string]string
}

func stopTargetsForNames(names []string, cfg *config.City, store beads.Store, stderr io.Writer) []stopTarget {
	index := loadStopTargetIndex(cfg, store, stderr)
	targets := make([]stopTarget, 0, len(names))
	for idx, name := range names {
		targets = append(targets, stopTargetFromIndex(index, name, idx, cfg))
	}
	return targets
}

func loadStopTargetIndex(cfg *config.City, store beads.Store, stderr io.Writer) stopTargetIndex {
	index := stopTargetIndex{
		templates:   make(map[string]string),
		subjects:    make(map[string]string),
		poolManaged: make(map[string]bool),
		ids:         make(map[string]string),
	}
	if store == nil {
		return index
	}
	sessionBeads, err := loadSessionBeads(store)
	if err != nil {
		if stderr != nil {
			fmt.Fprintf(stderr, "gc lifecycle: session bead lookup degraded to legacy session-name resolution: %v\n", err) //nolint:errcheck
		}
		return index
	}
	for _, bead := range sessionBeads {
		index.add(bead, cfg)
	}
	return index
}

func (index *stopTargetIndex) add(bead beads.Bead, cfg *config.City) {
	name := bead.Metadata["session_name"]
	if name == "" {
		return
	}
	template := normalizedSessionTemplate(bead, cfg)
	if template != "" {
		index.templates[name] = template
	}
	index.ids[name] = bead.ID
	subject := sessionBeadAgentName(bead)
	if subject == "" && template != "" && bead.Metadata["pool_slot"] != "" {
		subject = template + "-" + bead.Metadata["pool_slot"]
	}
	if subject == "" {
		subject = template
	}
	if subject == "" {
		subject = name
	}
	index.subjects[name] = subject
	if isPoolManagedSessionBead(bead) {
		index.poolManaged[name] = true
	}
}

func stopTargetFromIndex(index stopTargetIndex, name string, order int, cfg *config.City) stopTarget {
	template := index.templates[name]
	resolved := resolveStopTargetTemplate(&template, name, cfg)
	subject := index.subjects[name]
	if subject == "" {
		subject = template
		if subject == "" {
			subject = name
		}
	}
	return stopTarget{
		sessionID:   index.ids[name],
		name:        name,
		template:    template,
		subject:     subject,
		order:       order,
		resolved:    resolved,
		poolManaged: index.poolManaged[name],
	}
}

func resolveStopTargetTemplate(template *string, name string, cfg *config.City) bool {
	if *template == "" {
		candidate := resolveAgentTemplate(name, cfg)
		if candidate == "" || findAgentByTemplate(cfg, candidate) == nil {
			return false
		}
		*template = candidate
		return true
	}
	return findAgentByTemplate(cfg, *template) != nil
}

func shouldLogStopOutcome(target stopTarget, cfg *config.City) bool {
	if cfg != nil {
		return true
	}
	return target.template != "" || target.resolved
}

func filterStopTargets(targets []stopTarget, names []string) []stopTarget {
	if len(names) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(names))
	for _, name := range names {
		keep[name] = true
	}
	filtered := make([]stopTarget, 0, len(names))
	for _, target := range targets {
		if keep[target.name] {
			filtered = append(filtered, target)
		}
	}
	return filtered
}

func hydrateStopTargets(targets []stopTarget, cfg *config.City, store beads.Store, stderr io.Writer) []stopTarget {
	if store == nil || len(targets) == 0 {
		return targets
	}
	names := stopTargetNames(targets)
	if len(names) == 0 {
		return targets
	}
	hydrated := stopTargetsForNames(names, cfg, store, stderr)
	byName := make(map[string]stopTarget, len(hydrated))
	for _, target := range hydrated {
		byName[target.name] = target
	}
	merged := make([]stopTarget, 0, len(targets))
	for _, target := range targets {
		if hydratedTarget, ok := byName[target.name]; ok {
			target = mergeHydratedStopTarget(target, hydratedTarget)
		}
		merged = append(merged, target)
	}
	return merged
}

func stopTargetNames(targets []stopTarget) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		if strings.TrimSpace(target.name) != "" {
			names = append(names, target.name)
		}
	}
	return names
}

func mergeHydratedStopTarget(target, hydrated stopTarget) stopTarget {
	if strings.TrimSpace(target.sessionID) == "" {
		target.sessionID = hydrated.sessionID
	}
	if strings.TrimSpace(target.template) == "" {
		target.template = hydrated.template
	}
	if strings.TrimSpace(target.subject) == "" {
		target.subject = hydrated.subject
	}
	if !target.resolved {
		target.resolved = hydrated.resolved
	}
	if !target.poolManaged {
		target.poolManaged = hydrated.poolManaged
	}
	return target
}

func stopTargetThroughWorkerBoundary(target stopTarget, store beads.Store, sp runtime.Provider, cfg *config.City) error {
	targetID := strings.TrimSpace(target.sessionID)
	if targetID == "" {
		targetID = strings.TrimSpace(target.name)
	}
	if cityStopSessionMarked(store, target.sessionID) {
		if err := workerKillSessionTargetWithConfig("", store, sp, cfg, targetID); err != nil {
			return err
		}
		markCityStopSessionAsAsleep(store, target.sessionID, nil)
		return nil
	}
	return workerStopSessionTargetWithConfig("", store, sp, cfg, targetID)
}

func cityStopSessionMarked(store beads.Store, sessionID string) bool {
	if store == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	b, err := store.Get(sessionID)
	if err != nil {
		return false
	}
	return strings.TrimSpace(b.Metadata["sleep_reason"]) == sleepReasonCityStop
}

func markCityStopSessionAsAsleep(store beads.Store, sessionID string, stderr io.Writer) {
	if store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	batch := sessionpkg.SleepPatch(time.Now().UTC(), sleepReasonCityStop)
	if err := store.SetMetadataBatch(sessionID, batch); err != nil && stderr != nil {
		fmt.Fprintf(stderr, "gc stop: marking session %s asleep: %v\n", sessionID, err) //nolint:errcheck
	}
}

func interruptTargetsBounded(targets []stopTarget, cfg *config.City, store beads.Store, sp runtime.Provider, stderr io.Writer) int {
	targets = hydrateStopTargets(targets, cfg, store, stderr)
	// Pool-managed sessions have no human user, so Claude Code's
	// interactive "What should Claude do instead?" prompt would hang
	// them forever. Stop them immediately instead of interrupting —
	// no metadata to go stale if shutdown is aborted.
	interruptable := make([]stopTarget, 0, len(targets))
	for _, t := range targets {
		if t.poolManaged {
			started := time.Now()
			err := stopTargetThroughWorkerBoundary(t, store, sp, cfg)
			outcome := "stopped_pool_managed"
			if err != nil {
				outcome = "stop_failed"
			}
			logLifecycleOutcome(stderr, "interrupt", 0, t.name, t.template, outcome, started, time.Now(), err)
			continue
		}
		interruptable = append(interruptable, t)
	}

	sent := 0
	waveStarted := time.Now()
	results := executeTargetWave(interruptable, min(len(interruptable), defaultMaxParallelInterrupts), func(target stopTarget) error {
		targetID := strings.TrimSpace(target.sessionID)
		if targetID == "" {
			targetID = strings.TrimSpace(target.name)
		}
		return workerInterruptSessionTargetWithConfig("", store, sp, cfg, targetID)
	})
	for _, result := range results {
		logLifecycleOutcome(stderr, "interrupt", 0, result.target.name, result.target.template, result.outcome, result.started, result.finished, result.err)
		if result.err == nil {
			sent++
		}
	}
	logLifecycleWave(stderr, "interrupt", 0, waveStarted, len(interruptable))
	return sent
}

func interruptSessionsBounded(names []string, cfg *config.City, store beads.Store, sp runtime.Provider, stderr io.Writer) int {
	return interruptTargetsBounded(stopTargetsForNames(names, cfg, store, stderr), cfg, store, sp, stderr)
}

func stopTargetsBounded(
	targets []stopTarget,
	cfg *config.City,
	store beads.Store,
	sp runtime.Provider,
	rec events.Recorder,
	actor string,
	stdout, stderr io.Writer,
) int {
	targets = hydrateStopTargets(targets, cfg, store, stderr)
	if hasUnresolvedStopTarget(targets) {
		if cfg != nil {
			fmt.Fprintln(stderr, "session lifecycle: unresolved stop target template; falling back to serial stop order") //nolint:errcheck
		}
		return stopTargetsSerial(targets, cfg, store, sp, rec, actor, stdout, stderr)
	}
	return stopTargetsInWaves(targets, cfg, store, sp, rec, actor, stdout, stderr)
}

func hasUnresolvedStopTarget(targets []stopTarget) bool {
	for _, target := range targets {
		if !target.resolved {
			return true
		}
	}
	return false
}

func stopTargetsSerial(
	targets []stopTarget,
	cfg *config.City,
	store beads.Store,
	sp runtime.Provider,
	rec events.Recorder,
	actor string,
	stdout, stderr io.Writer,
) int {
	stopped := 0
	for wave, target := range targets {
		waveStarted := time.Now()
		results := executeTargetWave([]stopTarget{target}, 1, func(target stopTarget) error {
			return stopTargetThroughWorkerBoundary(target, store, sp, cfg)
		})
		stopped += recordStopResults(results, cfg, rec, actor, wave, stdout, stderr)
		logLifecycleWave(stderr, "stop", wave, waveStarted, 1)
	}
	return stopped
}

func stopTargetsInWaves(
	targets []stopTarget,
	cfg *config.City,
	store beads.Store,
	sp runtime.Provider,
	rec events.Recorder,
	actor string,
	stdout, stderr io.Writer,
) int {
	waveByTarget, ok := stopWaveOrder(targets, cfg)
	if !ok {
		fmt.Fprintln(stderr, "session lifecycle: dependency graph fallback to serial stop order") //nolint:errcheck
	}
	maxWave := maxStopWave(waveByTarget)
	stopped := 0
	for wave := 0; wave <= maxWave; wave++ {
		waveStarted := time.Now()
		waveTargets := stopTargetsForWave(targets, waveByTarget, wave)
		results := executeTargetWave(waveTargets, defaultMaxParallelStopsPerWave, func(target stopTarget) error {
			return stopTargetThroughWorkerBoundary(target, store, sp, cfg)
		})
		stopped += recordStopResults(results, cfg, rec, actor, wave, stdout, stderr)
		logLifecycleWave(stderr, "stop", wave, waveStarted, len(waveTargets))
	}
	return stopped
}

func maxStopWave(waveByTarget map[int]int) int {
	maxWave := -1
	for _, wave := range waveByTarget {
		if wave > maxWave {
			maxWave = wave
		}
	}
	return maxWave
}

func stopTargetsForWave(targets []stopTarget, waveByTarget map[int]int, wave int) []stopTarget {
	var waveTargets []stopTarget
	for idx, target := range targets {
		if waveByTarget[idx] == wave {
			waveTargets = append(waveTargets, target)
		}
	}
	return waveTargets
}

func recordStopResults(
	results []stopResult,
	cfg *config.City,
	rec events.Recorder,
	actor string,
	wave int,
	stdout, stderr io.Writer,
) int {
	stopped := 0
	for _, result := range results {
		if shouldLogStopOutcome(result.target, cfg) {
			logLifecycleOutcome(stderr, "stop", wave, result.target.name, result.target.template, result.outcome, result.started, result.finished, result.err)
		}
		if result.err != nil {
			fmt.Fprintf(stderr, "gc stop: stopping %s: %s\n", result.target.name, formatLifecycleError(result.err)) //nolint:errcheck
			continue
		}
		fmt.Fprintf(stdout, "Stopped agent '%s'\n", result.target.name) //nolint:errcheck
		stopped++
		rec.Record(events.Event{
			Type: events.SessionStopped, Actor: actor, Subject: result.target.subject,
		})
	}
	return stopped
}

func stopSessionsBounded(
	names []string,
	cfg *config.City,
	store beads.Store,
	sp runtime.Provider,
	rec events.Recorder,
	actor string,
	stdout, stderr io.Writer,
) int {
	return stopTargetsBounded(stopTargetsForNames(names, cfg, store, stderr), cfg, store, sp, rec, actor, stdout, stderr)
}
