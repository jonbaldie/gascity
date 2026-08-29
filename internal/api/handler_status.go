package api

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
)

// statusResponse is the JSON body for GET /v0/status.
// TODO(huma): replace with StatusBody once migration is complete.
type statusResponse = StatusBody

type (
	agentCounts = StatusAgentCounts
	rigCounts   = StatusRigCounts
	workCounts  = StatusWorkCounts
	mailCounts  = StatusMailCounts
)

// StatusInput is the Huma input for GET /v0/status.
type StatusInput struct {
	CityScope
	BlockingParam
}

// humaHandleStatus is the Huma-typed handler for GET /v0/status.
func (s *Server) humaHandleStatus(ctx context.Context, input *StatusInput) (*IndexOutput[StatusBody], error) {
	bp := input.toBlockingParams()
	if isBlocking(bp) {
		waitForChange(ctx, s.state.EventProvider(), bp)
	}
	index := s.latestIndex()

	// Check typed response cache (Fix 3l).
	cacheKey := "status"
	if body, ok := cachedResponseAs[StatusBody](s, cacheKey, index); ok {
		return &IndexOutput[StatusBody]{Index: index, Body: body}, nil
	}

	resp := s.buildStatusBody()
	s.storeResponse(cacheKey, index, resp)

	return &IndexOutput[StatusBody]{Index: index, Body: resp}, nil
}

// buildStatusBody constructs the status response body.
func (s *Server) buildStatusBody() StatusBody {
	cfg := s.state.Config()
	sp := s.state.SessionProvider()
	cityName := s.state.CityName()
	sessTmpl := cfg.Workspace.SessionTemplate
	sessionSnapshot := s.statusSessionSnapshot()

	ac, rawRunning, rigAgentCounts, rigSuspendedCounts := s.statusAgentCounts(cfg.Agents, cfg.Rigs, sp, cityName, sessTmpl, sessionSnapshot)
	rc := statusRigCounts(cfg.Rigs, rigAgentCounts, rigSuspendedCounts)
	wc := s.statusWorkCounts()
	mc := s.statusMailCounts()

	uptime := int(time.Since(s.state.StartedAt()).Seconds())

	return StatusBody{
		Name:       cityName,
		Path:       s.state.CityPath(),
		Version:    s.state.Version(),
		UptimeSec:  uptime,
		Suspended:  cfg.Workspace.Suspended,
		AgentCount: ac.Total,
		RigCount:   rc.Total,
		Running:    rawRunning,
		Agents:     ac,
		Rigs:       rc,
		Work:       wc,
		Mail:       mc,
	}
}

func (s *Server) statusAgentCounts(agents []config.Agent, rigs []config.Rig, sp interface{ IsRunning(string) bool }, cityName, sessTmpl string, sessionSnapshot statusSessionSnapshot) (agentCounts, int, map[string]int, map[string]int) {
	var counts agentCounts
	rawRunning := 0
	rigAgentCounts := make(map[string]int)
	rigSuspendedCounts := make(map[string]int)
	for _, agent := range agents {
		totals := s.statusAgentTotals(agent, rigs, sp, cityName, sessTmpl, sessionSnapshot)
		counts.Total += totals.counts.Total
		counts.Suspended += totals.counts.Suspended
		counts.Quarantined += totals.counts.Quarantined
		counts.Running += totals.counts.Running
		rawRunning += totals.rawRunning
		if totals.rigName != "" {
			rigAgentCounts[totals.rigName] += totals.counts.Total
			rigSuspendedCounts[totals.rigName] += totals.suspended
		}
	}
	return counts, rawRunning, rigAgentCounts, rigSuspendedCounts
}

type statusAgentTotals struct {
	counts     agentCounts
	rawRunning int
	suspended  int
	rigName    string
}

func (s *Server) statusAgentTotals(agent config.Agent, rigs []config.Rig, sp interface{ IsRunning(string) bool }, cityName, sessTmpl string, sessionSnapshot statusSessionSnapshot) statusAgentTotals {
	totals := statusAgentTotals{
		rigName: workdirutil.ConfiguredRigName(s.state.CityPath(), agent, rigs),
	}
	for _, slot := range statusAgentSlots(agent, cityName, sessTmpl, sessionSnapshot) {
		totals.counts.Total++
		running := statusProviderRunning(sp, slot.sessionName)
		if running {
			totals.rawRunning++
		}
		suspended := agent.Suspended || slot.suspended
		if suspended {
			totals.suspended++
		}
		switch {
		case suspended:
			totals.counts.Suspended++
		case s.state.IsQuarantined(slot.sessionName):
			totals.counts.Quarantined++
		case running:
			totals.counts.Running++
		}
	}
	return totals
}

func statusRigCounts(rigs []config.Rig, rigAgentCounts, rigSuspendedCounts map[string]int) rigCounts {
	counts := rigCounts{Total: len(rigs)}
	for _, rig := range rigs {
		if rig.Suspended {
			counts.Suspended++
			continue
		}
		if total := rigAgentCounts[rig.Name]; total > 0 && total == rigSuspendedCounts[rig.Name] {
			counts.Suspended++
		}
	}
	return counts
}

func (s *Server) statusWorkCounts() workCounts {
	var counts workCounts
	stores := s.state.BeadStores()
	seenStores := make(map[string]bool)
	for _, rigName := range sortedRigNames(stores) {
		store := stores[rigName]
		key := fmt.Sprintf("%p", store)
		if seenStores[key] {
			continue
		}
		seenStores[key] = true
		list, err := store.List(beads.ListQuery{AllowScan: true})
		if err != nil {
			continue
		}
		for _, bead := range list {
			if isStatusWorkExcludedType(bead.Type) {
				continue
			}
			countStatusWork(&counts, bead.Status)
		}
	}
	return counts
}

func isStatusWorkExcludedType(kind string) bool {
	switch kind {
	case "message", "convoy", "convergence":
		return true
	default:
		return false
	}
}

func countStatusWork(counts *workCounts, status string) {
	switch status {
	case "in_progress":
		counts.InProgress++
	case "ready":
		counts.Ready++
	case "open":
		counts.Open++
	}
}

func (s *Server) statusMailCounts() mailCounts {
	var counts mailCounts
	seenProviders := make(map[string]bool)
	for _, provider := range s.state.MailProviders() {
		key := fmt.Sprintf("%p", provider)
		if seenProviders[key] {
			continue
		}
		seenProviders[key] = true
		if total, unread, err := provider.Count(""); err == nil {
			counts.Total += total
			counts.Unread += unread
		}
	}
	return counts
}

type statusSessionSnapshot struct {
	bySessionName map[string]statusSessionInfo
	byTemplate    map[string][]statusSessionInfo
}

type statusSessionInfo struct {
	sessionName string
	template    string
	state       session.State
}

type statusAgentSlot struct {
	sessionName string
	suspended   bool
}

func (s *Server) statusSessionSnapshot() statusSessionSnapshot {
	snapshot := statusSessionSnapshot{
		bySessionName: make(map[string]statusSessionInfo),
		byTemplate:    make(map[string][]statusSessionInfo),
	}
	store := s.state.CityBeadStore()
	if store == nil {
		return snapshot
	}

	rows, err := listSessionBeadsForReadModel(store)
	if err != nil {
		return snapshot
	}

	seenSessionName := make(map[string]bool, len(rows))
	for _, b := range rows {
		if b.Status == "closed" {
			continue
		}
		info := statusSessionInfo{
			sessionName: strings.TrimSpace(b.Metadata["session_name"]),
			template:    strings.TrimSpace(b.Metadata["template"]),
			state:       statusSessionState(b),
		}
		if info.sessionName == "" {
			continue
		}
		if info.state == session.StateArchived {
			continue
		}
		if seenSessionName[info.sessionName] {
			continue
		}
		seenSessionName[info.sessionName] = true
		snapshot.bySessionName[info.sessionName] = info
		if info.template != "" {
			snapshot.byTemplate[info.template] = append(snapshot.byTemplate[info.template], info)
		}
	}
	return snapshot
}

func statusSessionState(b beads.Bead) session.State {
	state := session.State(strings.TrimSpace(b.Metadata["state"]))
	switch state {
	case "awake":
		return session.StateActive
	case "drained":
		return session.StateAsleep
	default:
		return state
	}
}

func statusAgentSlots(a config.Agent, cityName, sessTmpl string, snapshot statusSessionSnapshot) []statusAgentSlot {
	maxSess := a.EffectiveMaxActiveSessions()
	switch {
	case statusAgentUsesUnlimitedSlots(maxSess):
		return statusUnlimitedAgentSlots(a, snapshot)
	case maxSess != nil && *maxSess == 1:
		return statusSingleAgentSlot(a, cityName, sessTmpl, snapshot)
	default:
		return statusPoolAgentSlots(a, cityName, sessTmpl, maxSess, snapshot)
	}
}

func statusAgentUsesUnlimitedSlots(maxSess *int) bool {
	return maxSess == nil || *maxSess < 0
}

func statusUnlimitedAgentSlots(a config.Agent, snapshot statusSessionSnapshot) []statusAgentSlot {
	sessions := snapshot.byTemplate[a.QualifiedName()]
	slots := make([]statusAgentSlot, 0, len(sessions))
	for _, info := range sessions {
		slots = append(slots, statusAgentSlot{
			sessionName: info.sessionName,
			suspended:   info.state == session.StateSuspended,
		})
	}
	return slots
}

func statusSingleAgentSlot(a config.Agent, cityName, sessTmpl string, snapshot statusSessionSnapshot) []statusAgentSlot {
	sessionName := agentSessionName(cityName, a.QualifiedName(), sessTmpl)
	info, ok := snapshot.bySessionName[sessionName]
	return []statusAgentSlot{{
		sessionName: sessionName,
		suspended:   ok && info.state == session.StateSuspended,
	}}
}

func statusPoolAgentSlots(a config.Agent, cityName, sessTmpl string, maxSess *int, snapshot statusSessionSnapshot) []statusAgentSlot {
	poolMax := 1
	if maxSess != nil && *maxSess > 1 {
		poolMax = *maxSess
	}
	slots := make([]statusAgentSlot, 0, poolMax)
	for i := 1; i <= poolMax; i++ {
		memberName := poolInstanceNameForAPI(a.Name, i, a)
		sessionName := agentSessionName(cityName, a.QualifiedInstanceName(memberName), sessTmpl)
		info, ok := snapshot.bySessionName[sessionName]
		slots = append(slots, statusAgentSlot{
			sessionName: sessionName,
			suspended:   ok && info.state == session.StateSuspended,
		})
	}
	return slots
}

func statusProviderRunning(sp interface{ IsRunning(string) bool }, sessionName string) bool {
	sessionName = strings.TrimSpace(sessionName)
	if sp == nil || sessionName == "" {
		return false
	}
	return sp.IsRunning(sessionName)
}

// HealthInput is the Huma input for GET /v0/city/{cityName}/health.
type HealthInput struct {
	CityScope
}

// humaHandleHealth is the Huma-typed handler for GET /v0/city/{cityName}/health.
func (s *Server) humaHandleHealth(_ context.Context, _ *HealthInput) (*HealthOutput, error) {
	uptime := int(time.Since(s.state.StartedAt()).Seconds())
	out := &HealthOutput{}
	out.Body.Status = "ok"
	out.Body.Version = s.state.Version()
	out.Body.City = s.state.CityName()
	out.Body.UptimeSec = uptime
	return out, nil
}
