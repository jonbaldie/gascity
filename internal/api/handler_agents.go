package api

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
)

const lookPathCacheTTL = 30 * time.Second

// AgentSessionTelemetry contains optional output and model metadata for an
// agent session.
type AgentSessionTelemetry struct {
	LastOutput    string `json:"last_output,omitempty"`
	Activity      string `json:"activity,omitempty"`
	Model         string `json:"model,omitempty"`
	ContextPct    *int   `json:"context_pct,omitempty"`
	ContextWindow *int   `json:"context_window,omitempty"`
}

type agentResponse struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Running     bool         `json:"running"`
	Suspended   bool         `json:"suspended"`
	Rig         string       `json:"rig,omitempty"`
	Pool        string       `json:"pool,omitempty"`
	Session     *sessionInfo `json:"session,omitempty"`
	ActiveBead  string       `json:"active_bead,omitempty"`

	Provider    string `json:"provider,omitempty"`
	DisplayName string `json:"display_name,omitempty"`

	State string `json:"state"`

	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`

	AgentSessionTelemetry
}

type sessionInfo struct {
	Name         string     `json:"name"`
	LastActivity *time.Time `json:"last_activity,omitempty"`
	Attached     bool       `json:"attached"`
}

// expandedAgent holds a single (possibly pool-expanded) agent identity.
type expandedAgent struct {
	qualifiedName string
	rig           string
	pool          string
	suspended     bool
	provider      string
	description   string
}

// expandAgent expands a config.Agent into its effective runtime agents.
// For bounded pool agents, this generates pool-1..pool-max members.
// For unlimited pools (max < 0), it discovers running instances via session
// provider prefix matching — the same approach as discoverPoolInstances.
func expandAgent(a config.Agent, cityName, sessTmpl string, sp sessionLister) []expandedAgent {
	maxSess := a.EffectiveMaxActiveSessions()
	isMultiSession := maxSess == nil || *maxSess != 1

	if !isMultiSession {
		return []expandedAgent{{
			qualifiedName: a.QualifiedName(),
			rig:           a.Dir,
			suspended:     a.Suspended,
			provider:      a.Provider,
			description:   a.Description,
		}}
	}

	poolName := a.QualifiedName()

	// Unlimited: discover running instances via session prefix.
	isUnlimited := maxSess == nil || *maxSess < 0
	if isUnlimited && sp != nil {
		return discoverUnlimitedPool(a, poolName, cityName, sessTmpl, sp)
	}

	// Bounded: static enumeration.
	poolMax := 1
	if maxSess != nil && *maxSess > 1 {
		poolMax = *maxSess
	}

	var result []expandedAgent
	for i := 1; i <= poolMax; i++ {
		memberName := poolInstanceNameForAPI(a.Name, i, a)
		qn := a.QualifiedInstanceName(memberName)
		result = append(result, expandedAgent{
			qualifiedName: qn,
			rig:           a.Dir,
			pool:          poolName,
			suspended:     a.Suspended,
			provider:      a.Provider,
			description:   a.Description,
		})
	}
	return result
}

// sessionLister is the subset of session.Provider needed for pool discovery.
type sessionLister interface {
	ListRunning(_ string) ([]string, error)
}

// discoverUnlimitedPool finds running instances of an unlimited pool by
// listing sessions with a matching prefix, then reverse-mapping session
// names back to qualified agent names.
func discoverUnlimitedPool(a config.Agent, poolName, cityName, sessTmpl string, sp sessionLister) []expandedAgent {
	// Build session name prefix: e.g. "city--myrig--polecat-"
	qnPrefix := a.QualifiedName() + "-"
	snPrefix := agent.SessionNameFor(cityName, qnPrefix, sessTmpl)

	running, err := sp.ListRunning(snPrefix)
	if err != nil || len(running) == 0 {
		return nil
	}

	// Reverse session names back to qualified agent names.
	templatePrefix := agent.SessionNameFor(cityName, "", sessTmpl)
	var result []expandedAgent
	for _, sn := range running {
		qnSanitized := sn
		if templatePrefix != "" && strings.HasPrefix(qnSanitized, templatePrefix) {
			qnSanitized = qnSanitized[len(templatePrefix):]
		}
		qn := agent.UnsanitizeQualifiedNameFromSession(qnSanitized)
		result = append(result, expandedAgent{
			qualifiedName: qn,
			rig:           a.Dir,
			pool:          poolName,
			suspended:     a.Suspended,
			provider:      a.Provider,
			description:   a.Description,
		})
	}
	return result
}

// agentSessionName converts a qualified agent name to a tmux session name
// using the canonical naming contract from agent.SessionNameFor.
func agentSessionName(cityName, qualifiedName, sessionTemplate string) string {
	return agent.SessionNameFor(cityName, qualifiedName, sessionTemplate)
}

// findAgent looks up an agent by qualified name in the config.
// For multi-session agents, it matches instance names.
func findAgent(cfg *config.City, name string) (config.Agent, bool) {
	dir, baseName := config.ParseQualifiedName(name)
	for _, a := range cfg.Agents {
		if config.AgentMatchesIdentity(&a, name) {
			return a, true
		}
		if findAgentPoolMember(a, dir, baseName) {
			return a, true
		}
	}
	return config.Agent{}, false
}

func findAgentPoolMember(a config.Agent, dir, baseName string) bool {
	maxSessions := a.EffectiveMaxActiveSessions()
	if a.Dir != dir || (maxSessions != nil && *maxSessions == 1) {
		return false
	}
	if maxSessions == nil || *maxSessions < 0 {
		return matchesUnlimitedAgentMember(a, baseName)
	}
	max := *maxSessions
	if max <= 0 {
		max = 1
	}
	for i := 1; i <= max; i++ {
		if poolInstanceNameForAPI(a.Name, i, a) == baseName {
			return true
		}
	}
	return false
}

func matchesUnlimitedAgentMember(a config.Agent, baseName string) bool {
	prefixes := []string{a.Name + "-"}
	if a.BindingName != "" {
		prefixes = append([]string{a.BindingName + "." + a.Name + "-"}, prefixes...)
	}
	for _, prefix := range prefixes {
		if !strings.HasPrefix(baseName, prefix) {
			continue
		}
		n, err := strconv.Atoi(baseName[len(prefix):])
		if err == nil && n >= 1 {
			return true
		}
	}
	return false
}

// findActiveBeadForAssignees returns the ID of the first in_progress bead
// assigned to the given identities using the cached active snapshot. If rig is
// non-empty, only that rig's store is searched; otherwise all stores are
// searched. Returns "" if no match.
func (s *Server) findActiveBeadForAssignees(rig string, assignees ...string) string {
	return s.findActiveBeadForAssigneesWithFreshness(rig, false, assignees...)
}

// findLiveActiveBeadForAssignees returns the ID of the first in_progress bead
// assigned to the given identities, bypassing the cache. Use this on
// lower-frequency detail views where external reassignment freshness matters.
func (s *Server) findLiveActiveBeadForAssignees(rig string, assignees ...string) string {
	return s.findActiveBeadForAssigneesWithFreshness(rig, true, assignees...)
}

// findActiveBeadForAssigneesWithFreshness uses a targeted ListQuery with
// Limit=1 instead of broad scans so active-bead lookup stays cheap even when
// bead counts are large.
func (s *Server) findActiveBeadForAssigneesWithFreshness(rig string, live bool, assignees ...string) string {
	stores := s.state.BeadStores()
	rigNames := activeBeadRigNames(stores, rig)
	unique := uniqueActiveAssignees(assignees)
	for _, assignee := range unique {
		for _, rn := range rigNames {
			if beadID, ok := findActiveBeadInStore(stores[rn], assignee, live); ok {
				return beadID
			}
		}
	}
	return ""
}

func activeBeadRigNames(stores map[string]beads.Store, rig string) []string {
	if rig != "" {
		if _, ok := stores[rig]; ok {
			return []string{rig}
		}
	}
	return sortedRigNames(stores)
}

func uniqueActiveAssignees(assignees []string) []string {
	seen := make(map[string]bool, len(assignees))
	unique := make([]string, 0, len(assignees))
	for _, assignee := range assignees {
		assignee = strings.TrimSpace(assignee)
		if assignee == "" || seen[assignee] {
			continue
		}
		seen[assignee] = true
		unique = append(unique, assignee)
	}
	return unique
}

func findActiveBeadInStore(store beads.Store, assignee string, live bool) (string, bool) {
	query := beads.ListQuery{
		Assignee: assignee,
		Status:   "in_progress",
		Live:     live,
		Limit:    1,
		Sort:     beads.SortCreatedDesc,
	}
	if !live {
		if cached, ok := store.(cachedListStore); ok {
			matches, cacheOK := cached.CachedList(query)
			if cacheOK {
				if len(matches) == 0 {
					return "", false
				}
				return matches[0].ID, true
			}
		}
	}
	matches, err := store.List(query)
	if err != nil || len(matches) == 0 {
		return "", false
	}
	return matches[0].ID, true
}

// providerPathCheck returns the binary name to check for PATH availability.
// Uses the provider's PathCheck field if set (e.g., "claude" for the sh -c wrapper),
// otherwise falls back to the provider's Command.
//
// Lookup order:
//  1. Resolved-provider cache (ResolvedProviderCached) — picks up
//     inherited Command/PathCheck for base-only descendants.
//  2. Raw city-level spec — fallback for Phase A configs without `base`.
//  3. Builtin spec — covers pure-builtin providers with no city override.
//  4. The provider name itself — last-resort sentinel so callers can
//     still exec.LookPath something readable.
func providerPathCheck(providerName string, cfg *config.City) string {
	if resolved, ok := config.ResolvedProviderCached(cfg, providerName); ok {
		// ResolvedProvider.Command is fully inherited; PathCheck is
		// on the raw spec, so check it first on the raw then fall
		// through to the resolved Command.
		if spec, ok := cfg.Providers[providerName]; ok {
			if pathCheck := pathCheckFromSpec(spec); pathCheck != "" {
				return pathCheck
			}
		}
		if resolved.Command != "" {
			return resolved.Command
		}
	}
	if spec, ok := cfg.Providers[providerName]; ok {
		if pathCheck := pathCheckFromSpec(spec); pathCheck != "" {
			return pathCheck
		}
	}
	builtins := config.BuiltinProviders()
	if spec, ok := builtins[providerName]; ok {
		if pathCheck := pathCheckFromSpec(spec); pathCheck != "" {
			return pathCheck
		}
	}
	return providerName
}

func pathCheckFromSpec(spec config.ProviderSpec) string {
	if spec.PathCheck != "" {
		return spec.PathCheck
	}
	return spec.Command
}

// resolveProviderInfo resolves the provider name and display name for an agent.
// Falls back to workspace default if the agent doesn't specify a provider.
//
// DisplayName lookup consults the resolved-provider cache first so
// base-only descendants inherit their ancestor's display name when the
// leaf didn't declare its own. Raw city spec and builtin spec are
// fallbacks for Phase A configs where the cache may not have an entry.
func resolveProviderInfo(agentProvider string, cfg *config.City) (provider, displayName string) {
	provider = configuredProviderName(agentProvider, cfg)
	if provider == "" {
		return "", ""
	}

	if displayName, ok := configuredProviderDisplayName(provider, cfg); ok {
		return provider, displayName
	}
	if displayName, ok := inheritedProviderDisplayName(provider, cfg); ok {
		return provider, displayName
	}
	if displayName, ok := builtinProviderDisplayName(provider); ok {
		return provider, displayName
	}
	// Unknown provider — title-case the name.
	return provider, strings.ToUpper(provider[:1]) + provider[1:]
}

func configuredProviderName(agentProvider string, cfg *config.City) string {
	if agentProvider != "" {
		return agentProvider
	}
	return cfg.Workspace.Provider
}

func configuredProviderDisplayName(provider string, cfg *config.City) (string, bool) {
	spec, ok := cfg.Providers[provider]
	if !ok || spec.DisplayName == "" {
		return "", false
	}
	return spec.DisplayName, true
}

func inheritedProviderDisplayName(provider string, cfg *config.City) (string, bool) {
	resolved, ok := config.ResolvedProviderCached(cfg, provider)
	if !ok || resolved.BuiltinAncestor == "" {
		return "", false
	}
	bspec, ok := config.BuiltinProviders()[resolved.BuiltinAncestor]
	if !ok || bspec.DisplayName == "" {
		return "", false
	}
	return bspec.DisplayName, true
}

func builtinProviderDisplayName(provider string) (string, bool) {
	spec, ok := config.BuiltinProviders()[provider]
	if !ok {
		return "", false
	}
	return spec.DisplayName, true
}

// computeAgentState derives the state enum from existing agent data.
func computeAgentState(suspended, quarantined, running bool, activeBead string, lastActivity *time.Time) string {
	if suspended {
		return "suspended"
	}
	if quarantined {
		return "quarantined"
	}
	if !running {
		return "stopped"
	}
	if activeBead != "" {
		if lastActivity != nil && time.Since(*lastActivity) < 10*time.Minute {
			return "working"
		}
		return "waiting"
	}
	return "idle"
}

// enrichSessionMeta populates model and context usage fields on the agent
// response by reading the tail of the agent's session JSONL file.
func (s *Server) enrichSessionMeta(resp *agentResponse, agentCfg config.Agent, qualifiedName string) {
	factory, err := s.workerFactory(s.state.CityBeadStore())
	if err != nil {
		return
	}
	transcriptState, err := s.resolveAgentTranscript(qualifiedName, agentCfg)
	if err != nil {
		return
	}
	sessionFile := transcriptState.path
	if sessionFile == "" {
		return
	}
	meta, err := factory.TailMeta(sessionFile)
	if err != nil || meta == nil {
		return
	}
	resp.Model = meta.Model
	if meta.ContextUsage != nil {
		resp.ContextPct = &meta.ContextUsage.Percentage
		resp.ContextWindow = &meta.ContextUsage.ContextWindow
	}
	resp.Activity = meta.Activity
}

// canAttributeSession reports whether session file attribution is unambiguous
// for the given agent in its rig. Returns false when multiple Claude agents
// or multi-session instances share the same rig directory, since we can't
// reliably determine which session file belongs to which agent.
func canAttributeSession(agentCfg config.Agent, qualifiedName string, cfg *config.City, cityPath string) bool {
	// Multi-session agents derive per-instance workdirs from the qualified
	// name, but the API only has the base config when attributing list rows.
	// Keep them on the safe side and skip attribution.
	if isMultiSessionAgent(agentCfg) {
		return false
	}
	cityName := workdirutil.CityName(cityPath, cfg)
	target := workdirutil.ResolveWorkDirPath(cityPath, cityName, qualifiedName, agentCfg, cfg.Rigs)
	if target == "" {
		return false
	}
	count := 0
	for _, a := range cfg.Agents {
		provider := a.Provider
		if provider == "" {
			provider = cfg.Workspace.Provider
		}
		if provider == "claude" {
			if isMultiSessionAgent(a) {
				if multiSessionSharesWorkDir(cityPath, cityName, target, a, cfg.Rigs) {
					return false
				}
				continue
			}
			if workdirutil.ResolveWorkDirPath(cityPath, cityName, a.QualifiedName(), a, cfg.Rigs) == target {
				count++
			}
		}
	}
	return count <= 1
}

func multiSessionSharesWorkDir(cityPath, cityName, target string, a config.Agent, rigs []config.Rig) bool {
	if !isMultiSessionAgent(a) {
		return false
	}

	maxSess := a.EffectiveMaxActiveSessions()
	isUnlimited := maxSess == nil || *maxSess < 0
	if !isUnlimited {
		for slot := 1; slot <= *maxSess; slot++ {
			if workdirutil.ResolveWorkDirPath(cityPath, cityName, poolQualifiedNameForSlot(a, slot), a, rigs) == target {
				return true
			}
		}
		return false
	}

	for _, qualifiedName := range []string{
		poolQualifiedNameForSlot(a, 1),
		poolQualifiedNameForSlot(a, 2),
	} {
		if workdirutil.ResolveWorkDirPath(cityPath, cityName, qualifiedName, a, rigs) == target {
			return true
		}
	}
	return false
}

func poolQualifiedNameForSlot(a config.Agent, slot int) string {
	name := poolInstanceNameForAPI(a.Name, slot, a)
	return a.QualifiedInstanceName(name)
}

// isMultiSessionAgent reports whether the agent can have more than one
// concurrent session. This is the replacement for the removed IsPool() method.
func isMultiSessionAgent(a config.Agent) bool {
	maxSess := a.EffectiveMaxActiveSessions()
	return maxSess == nil || *maxSess != 1
}

func poolInstanceNameForAPI(base string, slot int, a config.Agent) string {
	maxSess := a.EffectiveMaxActiveSessions()
	isMultiInstance := maxSess != nil && (*maxSess > 1 || *maxSess < 0)
	if !isMultiInstance {
		return base
	}
	if slot >= 1 && slot <= len(a.NamepoolNames) {
		return a.NamepoolNames[slot-1]
	}
	return fmt.Sprintf("%s-%d", base, slot)
}
