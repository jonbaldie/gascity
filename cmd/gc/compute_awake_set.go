package main

import (
	"strings"
	"time"
)

// defaultOnDemandIdleTimeout is the fallback idle timeout for on-demand
// named sessions that don't configure an explicit idle_timeout. Without
// this, on-demand sessions kept alive by the "on-demand:running" override
// would stay awake indefinitely. 5 minutes is long enough to handle a
// conversation turn, short enough to not waste resources.
const defaultOnDemandIdleTimeout = 5 * time.Minute

// AwakeInput contains all pre-computed state needed to decide which sessions
// should be awake. All external I/O (shell commands, tmux checks, store
// queries) happens before this function is called.
type AwakeInput struct {
	Agents           []AwakeAgent
	NamedSessions    []AwakeNamedSession
	SessionBeads     []AwakeSessionBead
	WorkBeads        []AwakeWorkBead
	ScaleCheckCounts map[string]int  // agent template → scale_check count
	WorkSet          map[string]bool // agent template → work_query found pending work
	RunningSessions  map[string]bool // session name → tmux exists
	AttachedSessions map[string]bool // session name → user attached
	PendingSessions  map[string]bool // session name → pending interaction
	ReadyWaitSet     map[string]bool // session bead ID → durable wait is ready
	ChatIdleTimeout  time.Duration   // global idle timeout for manual/chat sessions (0 = disabled)
	Now              time.Time
}

// AwakeAgent represents an [[agent]] config entry.
type AwakeAgent struct {
	QualifiedName  string   // e.g. "hello-world/polecat"
	DependsOn      []string // template names this agent depends on
	Suspended      bool
	SleepAfterIdle time.Duration // 0 = disabled
}

// AwakeNamedSession represents a [[named_session]] config entry.
type AwakeNamedSession struct {
	Identity string // qualified name, e.g. "hello-world/refinery"
	Template string // agent template name
	Mode     string // "always" or "on_demand"
}

// AwakeSessionBead represents an open session bead from the store.
type AwakeSessionBead struct {
	ID               string
	SessionName      string
	Template         string
	State            string // "creating", "active", "asleep", "drained", "closed"
	SleepReason      string
	ManualSession    bool
	PendingCreate    bool      // controller claimed this bead for initial start
	DependencyOnly   bool      // only wakeable via dependency gate
	NamedIdentity    string    // non-empty for named session beads
	Pinned           bool      // pin_awake durable wake reason
	Drained          bool      // state=="drained" or sleep_reason=="drained"
	WaitHold         bool      // user-issued gc wait in progress
	HeldUntil        time.Time // zero = not held
	QuarantinedUntil time.Time // zero = not quarantined
	IdleSince        time.Time // zero = unknown/not idle
}

// AwakeWorkBead represents a work bead with an assignee.
type AwakeWorkBead struct {
	ID       string
	Assignee string
	Status   string // "open", "in_progress"
}

// AwakeDecision is the output for a single session.
type AwakeDecision struct {
	ShouldWake bool
	Reason     string // human-readable reason for debugging
}

// ComputeAwakeSet determines which sessions should be awake.
//
// Pure function. Algorithm:
//  1. Build desired set from config + demand signals
//  2. Any session in desired set should wake
//  3. Attached/pending/ready-wait override (wake even if not desired)
//  4. Idle sleep suppression
//  5. Hold + quarantine suppression (overrides everything)
//
// Dependency ordering is NOT enforced here — the reconciler's
// executePlannedStarts handles it via wave-based starts.
func ComputeAwakeSet(input AwakeInput) map[string]AwakeDecision {
	agentsByName := awakeAgentsByName(input.Agents)
	desired := desiredAwakeSessions(input, agentsByName)
	return awakeDecisions(input, agentsByName, desired)
}

func awakeAgentsByName(agents []AwakeAgent) map[string]AwakeAgent {
	agentsByName := make(map[string]AwakeAgent, len(agents))
	for _, a := range agents {
		agentsByName[a.QualifiedName] = a
	}
	return agentsByName
}

func desiredAwakeSessions(input AwakeInput, agentsByName map[string]AwakeAgent) map[string]string {
	desired := make(map[string]string)
	addPendingCreateDemand(desired, input.SessionBeads)
	addNamedSessionDemand(desired, input, agentsByName)
	addScaledDemand(desired, input, agentsByName)
	addWorkQueryDemand(desired, input, agentsByName)
	addManualDemand(desired, input, agentsByName)
	addAssignedWorkDemand(desired, input, agentsByName)
	return desired
}

func addPendingCreateDemand(desired map[string]string, beads []AwakeSessionBead) {
	for _, bead := range beads {
		if bead.PendingCreate {
			desired[bead.SessionName] = "pending-create"
		}
	}
}

func addNamedSessionDemand(desired map[string]string, input AwakeInput, agentsByName map[string]AwakeAgent) {
	for _, ns := range input.NamedSessions {
		if agent, ok := agentsByName[ns.Identity]; ok && agent.Suspended {
			continue
		}
		if ns.Mode != "always" {
			continue
		}
		sn := findNamedSessionName(input.SessionBeads, ns.Identity)
		if sn == "" {
			desired[ns.Identity] = "named-always"
			continue
		}
		bead := findBeadBySessionName(input.SessionBeads, sn)
		if bead != nil && !bead.DependencyOnly {
			desired[sn] = "named-always"
		}
	}
}

func addScaledDemand(desired map[string]string, input AwakeInput, agentsByName map[string]AwakeAgent) {
	for template, count := range input.ScaleCheckCounts {
		if count <= 0 {
			continue
		}
		agent, ok := agentsByName[template]
		if !ok || agent.Suspended {
			continue
		}
		active := collectActiveBeads(input.SessionBeads, template)
		for i, bead := range active {
			if i >= count {
				break
			}
			desired[bead.SessionName] = "scaled:demand"
		}
		creating := collectCreatingBeads(input.SessionBeads, template)
		filled := len(active)
		for _, bead := range creating {
			if filled >= count {
				break
			}
			desired[bead.SessionName] = "scaled:creating"
			filled++
		}
	}
}

func addWorkQueryDemand(desired map[string]string, input AwakeInput, agentsByName map[string]AwakeAgent) {
	for template, hasWork := range input.WorkSet {
		if !hasWork || input.ScaleCheckCounts[template] > 0 {
			continue
		}
		agent, ok := agentsByName[template]
		if !ok || agent.Suspended || isNamedSessionTemplate(input.NamedSessions, template) {
			continue
		}
		if active := collectActiveBeads(input.SessionBeads, template); len(active) > 0 {
			desired[active[0].SessionName] = "work-query"
			continue
		}
		if creating := collectCreatingBeads(input.SessionBeads, template); len(creating) > 0 {
			desired[creating[0].SessionName] = "work-query"
		}
	}
}

func addManualDemand(desired map[string]string, input AwakeInput, agentsByName map[string]AwakeAgent) {
	for _, bead := range input.SessionBeads {
		if !bead.ManualSession || bead.State == "closed" || bead.Drained {
			continue
		}
		if _, ok := agentsByName[bead.Template]; ok {
			desired[bead.SessionName] = "manual"
		}
	}
}

func addAssignedWorkDemand(desired map[string]string, input AwakeInput, agentsByName map[string]AwakeAgent) {
	for _, bead := range input.SessionBeads {
		if bead.State == "closed" {
			continue
		}
		if _, already := desired[bead.SessionName]; already {
			continue
		}
		if agent, ok := agentsByName[bead.Template]; ok && agent.Suspended {
			continue
		}
		if workAssignedToBead(input.WorkBeads, bead) {
			desired[bead.SessionName] = "assigned-work"
		}
	}
}

func workAssignedToBead(workBeads []AwakeWorkBead, bead AwakeSessionBead) bool {
	for _, wb := range workBeads {
		assignee := strings.TrimSpace(wb.Assignee)
		if assignee == "" || (wb.Status != "open" && wb.Status != "in_progress") {
			continue
		}
		if assignee == bead.ID || assignee == bead.SessionName || (bead.NamedIdentity != "" && assignee == bead.NamedIdentity) {
			return true
		}
	}
	return false
}

func awakeDecisions(input AwakeInput, agentsByName map[string]AwakeAgent, desired map[string]string) map[string]AwakeDecision {
	result := make(map[string]AwakeDecision)
	for _, bead := range input.SessionBeads {
		result[bead.SessionName] = awakeDecisionForBead(input, agentsByName, desired, bead)
	}
	return result
}

func awakeDecisionForBead(input AwakeInput, agentsByName map[string]AwakeAgent, desired map[string]string, bead AwakeSessionBead) AwakeDecision {
	decision := AwakeDecision{}
	applyDesiredWake(&decision, desired, bead)
	applyAttachedWake(&decision, input.AttachedSessions, bead)
	applyPendingWake(&decision, input.PendingSessions, bead)
	applyReadyWaitWake(&decision, input.ReadyWaitSet, bead)
	applyRunningOnDemandWake(&decision, input, bead)
	applyPinnedWake(&decision, agentsByName, bead)
	applyIdleSleep(&decision, input, agentsByName, bead)
	applyHoldSuppression(&decision, input.Now, bead)
	applyQuarantineSuppression(&decision, input.Now, bead)
	return decision
}

func applyDesiredWake(decision *AwakeDecision, desired map[string]string, bead AwakeSessionBead) {
	if reason, ok := desired[bead.SessionName]; ok && (!bead.WaitHold || bead.PendingCreate) {
		decision.ShouldWake = true
		decision.Reason = reason
	}
}

func applyAttachedWake(decision *AwakeDecision, attached map[string]bool, bead AwakeSessionBead) {
	if attached[bead.SessionName] && !bead.WaitHold {
		decision.ShouldWake = true
		decision.Reason = "attached"
	}
}

func applyPendingWake(decision *AwakeDecision, pending map[string]bool, bead AwakeSessionBead) {
	if pending[bead.SessionName] && !bead.WaitHold {
		decision.ShouldWake = true
		decision.Reason = "pending"
	}
}

func applyReadyWaitWake(decision *AwakeDecision, readyWaitSet map[string]bool, bead AwakeSessionBead) {
	if readyWaitSet[bead.ID] {
		decision.ShouldWake = true
		decision.Reason = "wait-ready"
	}
}

func applyRunningOnDemandWake(decision *AwakeDecision, input AwakeInput, bead AwakeSessionBead) {
	if decision.ShouldWake || bead.Drained || bead.WaitHold || bead.SleepReason == "idle-timeout" {
		return
	}
	if input.RunningSessions[bead.SessionName] && isOnDemandSession(input.NamedSessions, bead) {
		decision.ShouldWake = true
		decision.Reason = "on-demand:running"
	}
}

func applyPinnedWake(decision *AwakeDecision, agentsByName map[string]AwakeAgent, bead AwakeSessionBead) {
	if decision.ShouldWake || !bead.Pinned || pinWakeBlocked(bead) {
		return
	}
	if agent, ok := agentsByName[bead.Template]; ok && !agent.Suspended {
		decision.ShouldWake = true
		decision.Reason = "pin"
	}
}

func pinWakeBlocked(bead AwakeSessionBead) bool {
	return bead.State == "suspended" || bead.State == "closed" || bead.Drained || bead.DependencyOnly || bead.WaitHold
}

func applyIdleSleep(decision *AwakeDecision, input AwakeInput, agentsByName map[string]AwakeAgent, bead AwakeSessionBead) {
	if !decision.ShouldWake || input.AttachedSessions[bead.SessionName] || input.PendingSessions[bead.SessionName] || bead.Pinned || bead.IdleSince.IsZero() || isAlwaysNamedSession(input.NamedSessions, bead) {
		return
	}
	idleTimeout := awakeIdleTimeout(input, agentsByName, bead)
	if idleTimeout > 0 && input.Now.Sub(bead.IdleSince) >= idleTimeout {
		decision.ShouldWake = false
		decision.Reason = "idle-sleep"
	}
}

func awakeIdleTimeout(input AwakeInput, agentsByName map[string]AwakeAgent, bead AwakeSessionBead) time.Duration {
	agent, hasAgent := agentsByName[bead.Template]
	switch {
	case bead.ManualSession && input.ChatIdleTimeout > 0:
		return input.ChatIdleTimeout
	case hasAgent && agent.SleepAfterIdle > 0:
		return agent.SleepAfterIdle
	case isOnDemandSession(input.NamedSessions, bead):
		return defaultOnDemandIdleTimeout
	default:
		return 0
	}
}

func applyHoldSuppression(decision *AwakeDecision, now time.Time, bead AwakeSessionBead) {
	if !bead.HeldUntil.IsZero() && now.Before(bead.HeldUntil) {
		decision.ShouldWake = false
		decision.Reason = "held"
	}
}

func applyQuarantineSuppression(decision *AwakeDecision, now time.Time, bead AwakeSessionBead) {
	if !bead.QuarantinedUntil.IsZero() && now.Before(bead.QuarantinedUntil) {
		decision.ShouldWake = false
		decision.Reason = "quarantined"
	}
}

func findNamedSessionName(beads []AwakeSessionBead, identity string) string {
	for _, b := range beads {
		if b.NamedIdentity == identity {
			return b.SessionName
		}
	}
	return ""
}

func findBeadBySessionName(beads []AwakeSessionBead, name string) *AwakeSessionBead {
	for i := range beads {
		if beads[i].SessionName == name {
			return &beads[i]
		}
	}
	return nil
}

func isNamedSessionTemplate(named []AwakeNamedSession, template string) bool {
	for _, ns := range named {
		if ns.Template == template {
			return true
		}
	}
	return false
}

func collectActiveBeads(beads []AwakeSessionBead, template string) []AwakeSessionBead {
	var result []AwakeSessionBead
	for _, b := range beads {
		if b.Template == template && b.State == "active" && b.NamedIdentity == "" && !b.ManualSession && !b.Drained && !b.DependencyOnly {
			result = append(result, b)
		}
	}
	return result
}

func isOnDemandSession(named []AwakeNamedSession, bead AwakeSessionBead) bool {
	if bead.NamedIdentity == "" {
		return false
	}
	for _, ns := range named {
		if ns.Identity == bead.NamedIdentity && ns.Mode == "on_demand" {
			return true
		}
	}
	return false
}

func isAlwaysNamedSession(named []AwakeNamedSession, bead AwakeSessionBead) bool {
	if bead.NamedIdentity == "" {
		return false
	}
	for _, ns := range named {
		if ns.Identity == bead.NamedIdentity && ns.Mode == "always" {
			return true
		}
	}
	return false
}

func collectCreatingBeads(beads []AwakeSessionBead, template string) []AwakeSessionBead {
	var result []AwakeSessionBead
	for _, b := range beads {
		if b.Template == template && b.State == "creating" && b.NamedIdentity == "" && !b.ManualSession && !b.Drained && !b.DependencyOnly {
			result = append(result, b)
		}
	}
	return result
}
