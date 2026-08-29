package main

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// adoptionResult holds the outcome of an adoption barrier run.
type adoptionResult struct {
	Adopted        int
	AlreadyHadBead int
	Skipped        int // sessions that failed bead creation
	Total          int // total running sessions
	// Details records per-session info for dry-run display.
	Details []adoptionDetail
}

// adoptionDetail describes what would happen for a single session.
type adoptionDetail struct {
	SessionName string
	AgentName   string
	PoolSlot    int  // 0 if not a pool instance
	OutOfBounds bool // pool slot exceeds max
	HasBead     bool // already has an open bead
}

// poolSlotPattern extracts the numeric suffix from pool instance session names.
// e.g., "s-worker-3" -> "3"
var poolSlotPattern = regexp.MustCompile(`-(\d+)$`)

// runAdoptionBarrier ensures every running session has a corresponding open
// session bead. This is rerunnable and crash-safe: if the controller crashes
// mid-adoption, the next startup re-runs it. The per-instance dedup key
// (session_name) prevents duplicate beads.
//
// Config hashes are NOT set by the adoption barrier — the subsequent
// syncSessionBeads call populates them from the built agent objects.
//
// When dryRun is true, no beads are created — the function only reports
// what would happen. This powers the `gc migration plan` command.
//
// Returns the adoption result and whether the barrier passed (all running
// sessions have beads).
func runAdoptionBarrier(
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
	cityName string,
	clk clock.Clock,
	stderr io.Writer,
	dryRun bool,
) (adoptionResult, bool) {
	var result adoptionResult

	if store == nil {
		return result, false
	}

	running, partialList, ok := listAdoptionSessions(sp, stderr)
	if !ok {
		return result, false
	}
	result.Total = len(running)
	if len(running) == 0 {
		return result, !partialList // nothing visible to adopt
	}

	state, err := newAdoptionBarrierState(store, sp, cfg, cityName, clk, stderr, dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "adoption barrier: listing beads: %v\n", err) //nolint:errcheck
		return result, false
	}

	for _, sessionName := range running {
		adoptRunningSession(state, &result, sessionName)
	}

	passed := result.Skipped == 0 && !partialList
	return result, passed
}

type adoptionBarrierState struct {
	store           beads.Store
	sp              runtime.Provider
	cityName        string
	sessionTemplate string
	stderr          io.Writer
	dryRun          bool
	bySessionName   map[string]bool
	agentBySession  map[string]*config.Agent
	agentByQN       map[string]*config.Agent
	now             time.Time
}

func listAdoptionSessions(sp runtime.Provider, stderr io.Writer) ([]string, bool, bool) {
	running, err := sp.ListRunning("")
	partialList := runtime.IsPartialListError(err)
	if err != nil && !partialList {
		fmt.Fprintf(stderr, "adoption barrier: listing running sessions: %v\n", err) //nolint:errcheck
		return nil, false, false
	}
	if partialList {
		fmt.Fprintf(stderr, "adoption barrier: listing running sessions partially failed: %v\n", err) //nolint:errcheck
	}
	return running, partialList, true
}

func newAdoptionBarrierState(
	store beads.Store,
	sp runtime.Provider,
	cfg *config.City,
	cityName string,
	clk clock.Clock,
	stderr io.Writer,
	dryRun bool,
) (*adoptionBarrierState, error) {
	existing, err := store.List(beads.ListQuery{Label: sessionBeadLabel})
	if err != nil {
		return nil, err
	}
	bySessionName, snapshot := indexAdoptionBeads(existing)
	agentBySession, agentByQN := adoptionAgentLookups(cfg, cityName, snapshot)
	return &adoptionBarrierState{
		store:           store,
		sp:              sp,
		cityName:        cityName,
		sessionTemplate: cfg.Workspace.SessionTemplate,
		stderr:          stderr,
		dryRun:          dryRun,
		bySessionName:   bySessionName,
		agentBySession:  agentBySession,
		agentByQN:       agentByQN,
		now:             clk.Now().UTC(),
	}, nil
}

func indexAdoptionBeads(existing []beads.Bead) (map[string]bool, *sessionBeadSnapshot) {
	bySessionName := make(map[string]bool, len(existing))
	snapshot := &sessionBeadSnapshot{}
	for _, b := range existing {
		if !sessionpkg.IsSessionBeadOrRepairable(b) || b.Status == "closed" {
			continue
		}
		if sn := b.Metadata["session_name"]; sn != "" {
			bySessionName[sn] = true
		}
		snapshot.add(b)
	}
	return bySessionName, snapshot
}

func adoptionAgentLookups(cfg *config.City, cityName string, snapshot *sessionBeadSnapshot) (map[string]*config.Agent, map[string]*config.Agent) {
	agentBySession := make(map[string]*config.Agent, len(cfg.Agents))
	agentByQN := make(map[string]*config.Agent, len(cfg.Agents))
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		sn := snapshot.FindSessionNameByTemplate(a.QualifiedName())
		if sn == "" {
			sn = agent.SessionNameFor(cityName, a.QualifiedName(), cfg.Workspace.SessionTemplate)
		}
		agentBySession[sn] = a
		agentByQN[a.QualifiedName()] = a
	}
	return agentBySession, agentByQN
}

func adoptRunningSession(state *adoptionBarrierState, result *adoptionResult, sessionName string) {
	cfgAgent, isConfigAgent, isPoolInstance := resolveAdoptionAgent(state, sessionName)
	alive, err := workerSessionTargetAliveWithConfig(nil, state.sp, nil, sessionName, processHints(cfgAgent))
	if err != nil || !alive {
		result.Total--
		return
	}
	if state.bySessionName[sessionName] {
		result.AlreadyHadBead++
		result.Details = append(result.Details, adoptionDetail{SessionName: sessionName, HasBead: true})
		return
	}
	detail, meta := newAdoptionDetail(state, sessionName, cfgAgent, isConfigAgent, isPoolInstance)
	if state.dryRun {
		result.Adopted++
		result.Details = append(result.Details, detail)
		return
	}
	if _, err := state.store.Create(beads.Bead{
		Title:    detail.AgentName,
		Type:     sessionBeadType,
		Labels:   []string{sessionBeadLabel, "agent:" + detail.AgentName},
		Metadata: meta,
	}); err != nil {
		fmt.Fprintf(state.stderr, "adoption barrier: creating bead for %s: %v\n", sessionName, err) //nolint:errcheck
		result.Skipped++
		return
	}
	result.Adopted++
	result.Details = append(result.Details, detail)
}

func resolveAdoptionAgent(state *adoptionBarrierState, sessionName string) (*config.Agent, bool, bool) {
	cfgAgent, isConfigAgent := state.agentBySession[sessionName]
	isPoolInstance := false
	if !isConfigAgent {
		if base := resolvePoolBase(sessionName, state.store, state.cityName, state.sessionTemplate, state.agentByQN); base != nil {
			cfgAgent = base
			isConfigAgent = true
			isPoolInstance = true
		}
	}
	return cfgAgent, isConfigAgent, isPoolInstance
}

func newAdoptionDetail(state *adoptionBarrierState, sessionName string, cfgAgent *config.Agent, isConfigAgent, isPoolInstance bool) (adoptionDetail, map[string]string) {
	meta := map[string]string{
		"session_name":       sessionName,
		"state":              "active",
		"generation":         strconv.Itoa(sessionpkg.DefaultGeneration),
		"continuation_epoch": strconv.Itoa(sessionpkg.DefaultContinuationEpoch),
		"instance_token":     sessionpkg.NewInstanceToken(),
		"synced_at":          state.now.Format("2006-01-02T15:04:05Z07:00"),
	}
	detail := adoptionDetail{SessionName: sessionName}
	switch {
	case !isConfigAgent:
		detail.AgentName = sessionName
	case isPoolInstance:
		slot := parsePoolSlot(sessionName)
		detail.AgentName = fmt.Sprintf("%s-%d", cfgAgent.QualifiedName(), slot)
	default:
		detail.AgentName = cfgAgent.QualifiedName()
	}
	meta["agent_name"] = detail.AgentName
	addAdoptionPoolMetadata(state, sessionName, cfgAgent, isConfigAgent, &detail, meta)
	return detail, meta
}

func addAdoptionPoolMetadata(state *adoptionBarrierState, sessionName string, cfgAgent *config.Agent, isConfigAgent bool, detail *adoptionDetail, meta map[string]string) {
	if !isConfigAgent || !cfgAgent.SupportsInstanceExpansion() {
		return
	}
	slot := parsePoolSlot(sessionName)
	if slot <= 0 {
		return
	}
	detail.PoolSlot = slot
	meta["pool_slot"] = strconv.Itoa(slot)
	maxSess := cfgAgent.EffectiveMaxActiveSessions()
	if maxSess == nil || *maxSess < 0 || slot <= *maxSess {
		return
	}
	detail.OutOfBounds = true
	fmt.Fprintf(state.stderr, "adoption barrier: %s pool slot %d exceeds max %d (adopt-then-drain)\n", sessionName, slot, *maxSess) //nolint:errcheck
}

// resolvePoolBase attempts to match a pool instance session name back to its
// base template agent. It strips the numeric suffix (e.g., "worker-3" -> "worker")
// and checks whether the resulting base name corresponds to a configured agent.
// Returns nil if no match is found.
func resolvePoolBase(sessionName string, store beads.Store, cityName, sessionTemplate string, agentByQN map[string]*config.Agent) *config.Agent {
	slot := parsePoolSlot(sessionName)
	if slot == 0 {
		return nil
	}
	// Strip the "-N" suffix from the session name to get the base session name.
	suffix := fmt.Sprintf("-%d", slot)
	baseSessName := sessionName[:len(sessionName)-len(suffix)]
	// Check each config agent to see if its session name matches the base.
	for _, a := range agentByQN {
		if !a.SupportsInstanceExpansion() {
			continue
		}
		sn := lookupSessionNameOrLegacy(store, cityName, a.QualifiedName(), sessionTemplate)
		if sn == baseSessName {
			return a
		}
	}
	return nil
}

// parsePoolSlot extracts the numeric pool slot from a session name suffix.
// Returns 0 if no slot suffix is found.
func parsePoolSlot(sessionName string) int {
	matches := poolSlotPattern.FindStringSubmatch(sessionName)
	if len(matches) < 2 {
		return 0
	}
	slot, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0
	}
	return slot
}

func processHints(a *config.Agent) []string {
	if a == nil {
		return nil
	}
	return a.ProcessNames
}
