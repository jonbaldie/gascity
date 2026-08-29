package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// sessionBeadLabel is the label for all session beads.
const sessionBeadLabel = "gc:session"

// sessionBeadType is the bead type for session beads.
const sessionBeadType = "session"

// loadSessionBeads returns all open session beads from the store.
func loadSessionBeads(store beads.Store) ([]beads.Bead, error) {
	if store == nil {
		return nil, nil
	}
	all, err := store.List(beads.ListQuery{
		Label: sessionBeadLabel,
	})
	if err != nil {
		return nil, fmt.Errorf("listing session beads: %w", err)
	}
	var result []beads.Bead
	for _, b := range all {
		if !session.IsSessionBeadOrRepairable(b) {
			continue
		}
		if b.Status == "closed" {
			continue
		}
		result = append(result, b)
	}
	return result, nil
}

func snapshotOrLoadSessionBeads(store beads.Store, sessionBeads *sessionBeadSnapshot) ([]beads.Bead, error) {
	if sessionBeads != nil {
		return sessionBeads.Open(), nil
	}
	return loadSessionBeads(store)
}

func syncSessionCachedState(sessionName string, existing beads.Bead, exists bool, sp runtime.Provider) string {
	if exists {
		switch session.State(strings.TrimSpace(existing.Metadata["state"])) {
		case "", session.StateActive, session.StateAwake:
			return string(session.StateActive)
		case session.StateCreating:
			return string(session.StateCreating)
		case session.StateAsleep, session.StateSuspended, session.StateDraining, session.StateArchived, session.StateQuarantined:
			return strings.TrimSpace(existing.Metadata["state"])
		default:
			if state := strings.TrimSpace(existing.Metadata["state"]); state != "" {
				return state
			}
			return string(session.StateActive)
		}
	}
	if sp != nil && strings.TrimSpace(sessionName) != "" && sp.IsRunning(sessionName) {
		return string(session.StateActive)
	}
	return "stopped"
}

func stampResolvedProviderSessionMetadata(meta map[string]string, resolved *config.ResolvedProvider) {
	if meta == nil || resolved == nil {
		return
	}
	name := strings.TrimSpace(resolved.Name)
	if name != "" {
		meta["provider"] = name
	}
	if family := resolvedProviderFamilyMetadata(resolved); family != "" {
		meta["provider_kind"] = family
	}
	if ancestor := strings.TrimSpace(resolved.BuiltinAncestor); ancestor != "" && ancestor != name {
		meta["builtin_ancestor"] = ancestor
	}
}

func queueMissingResolvedProviderSessionMetadata(existing map[string]string, queue func(string, string), resolved *config.ResolvedProvider) {
	if queue == nil || resolved == nil {
		return
	}
	queueMissingResolvedProviderName(existing, queue, resolved)
	queueMissingResolvedProviderFamily(existing, queue, resolved)
	queueMissingResolvedProviderAncestor(existing, queue, resolved)
}

func queueMissingResolvedProviderName(existing map[string]string, queue func(string, string), resolved *config.ResolvedProvider) {
	name := strings.TrimSpace(resolved.Name)
	if existing["provider"] == "" && name != "" {
		queue("provider", name)
	}
}

func queueMissingResolvedProviderFamily(existing map[string]string, queue func(string, string), resolved *config.ResolvedProvider) {
	family := resolvedProviderFamilyMetadata(resolved)
	if existing["provider_kind"] == "" && family != "" {
		queue("provider_kind", family)
	}
}

func queueMissingResolvedProviderAncestor(existing map[string]string, queue func(string, string), resolved *config.ResolvedProvider) {
	name := strings.TrimSpace(resolved.Name)
	ancestor := strings.TrimSpace(resolved.BuiltinAncestor)
	if existing["builtin_ancestor"] == "" && ancestor != "" && ancestor != name {
		queue("builtin_ancestor", ancestor)
	}
}

func canRebindConfiguredNamedSession(b beads.Bead, identity, sessionName, backingTemplate string) bool {
	if identity == "" || isNamedSessionBead(b) {
		return false
	}
	// Allow rebind if the bead was previously tagged with this identity.
	if strings.TrimSpace(b.Metadata[namedSessionIdentityMetadata]) == identity {
		return true
	}
	backingTemplate = normalizeNamedSessionTarget(backingTemplate)
	if backingTemplate == "" {
		return false
	}
	template := normalizeNamedSessionTarget(strings.TrimSpace(b.Metadata["template"]))
	agentName := normalizeNamedSessionTarget(strings.TrimSpace(b.Metadata["agent_name"]))
	if template != backingTemplate && agentName != backingTemplate {
		return false
	}
	// Also allow rebind for pre-existing beads whose session_name matches
	// the canonical runtime name (or an older identity-based runtime name).
	sn := strings.TrimSpace(b.Metadata["session_name"])
	return sn == sessionName || sn == identity
}

func preserveConfiguredNamedSessionBead(b beads.Bead, cfg *config.City, cityName string) bool {
	if cfg == nil || !isNamedSessionBead(b) {
		return false
	}
	identity := namedSessionIdentity(b)
	if identity == "" {
		return false
	}
	spec, ok := findNamedSessionSpec(cfg, cityName, identity)
	if !ok {
		return false
	}
	return strings.TrimSpace(b.Metadata["session_name"]) == spec.SessionName
}

type reopenNamedSessionRequest struct {
	cityPath    string
	store       beads.Store
	cfg         *config.City
	cityName    string
	identity    string
	sessionName string
	state       string
	now         time.Time
	extraMeta   map[string]string
	stderr      io.Writer
}

func reopenClosedConfiguredNamedSessionBead(req reopenNamedSessionRequest) (beads.Bead, bool) {
	if req.store == nil || req.cfg == nil {
		return beads.Bead{}, false
	}
	if req.stderr == nil {
		req.stderr = io.Discard
	}
	bead, ok := findClosedNamedSessionForReopen(req)
	if !ok || !validNamedSessionReopenCandidate(req, bead) {
		return beads.Bead{}, false
	}
	return reopenNamedSessionUnderLock(req, bead)
}

func findClosedNamedSessionForReopen(req reopenNamedSessionRequest) (beads.Bead, bool) {
	bead, ok, err := session.FindClosedNamedSessionBeadForSessionName(req.store, req.identity, req.sessionName)
	if err != nil {
		fmt.Fprintf(req.stderr, "session beads: finding closed configured named session %q: %v\n", req.identity, err) //nolint:errcheck
		return beads.Bead{}, false
	}
	return bead, ok
}

func validNamedSessionReopenCandidate(req reopenNamedSessionRequest, bead beads.Bead) bool {
	// Explicit gc session close retires the canonical identifiers before
	// closing. In that case, mint a fresh canonical bead instead of reviving
	// a deliberately retired runtime identity.
	if strings.TrimSpace(bead.Metadata["session_name"]) == "" {
		return false
	}
	if strings.TrimSpace(bead.Metadata["session_name"]) != strings.TrimSpace(req.sessionName) {
		return false
	}
	spec, ok := findNamedSessionSpec(req.cfg, req.cityName, req.identity)
	if !ok || strings.TrimSpace(spec.SessionName) != strings.TrimSpace(req.sessionName) {
		return false
	}
	return true
}

func reopenNamedSessionUnderLock(req reopenNamedSessionRequest, bead beads.Bead) (beads.Bead, bool) {
	reopened := beads.Bead{}
	err := session.WithCitySessionIdentifierLocks(req.cityPath, []string{req.identity, req.sessionName}, func() error {
		var err error
		reopened, err = reopenNamedSessionLocked(req, bead)
		return err
	})
	if err != nil {
		fmt.Fprintf(req.stderr, "session beads: locking identifiers for %q reopen: %v\n", req.identity, err) //nolint:errcheck
	}
	if reopened.ID == "" {
		return beads.Bead{}, false
	}
	return reopened, true
}

func reopenNamedSessionLocked(req reopenNamedSessionRequest, bead beads.Bead) (beads.Bead, error) {
	if err := session.EnsureAliasAvailableWithConfigForOwner(req.store, req.cfg, req.identity, bead.ID, req.identity); err != nil {
		fmt.Fprintf(req.stderr, "session beads: alias %q for %s unavailable during reopen: %v\n", req.identity, req.identity, err) //nolint:errcheck
		return beads.Bead{}, nil
	}
	if err := session.EnsureSessionNameAvailableWithConfigForOwner(req.store, req.cfg, req.sessionName, bead.ID, req.identity); err != nil {
		fmt.Fprintf(req.stderr, "session beads: session_name %q for %s unavailable during reopen: %v\n", req.sessionName, req.identity, err) //nolint:errcheck
		return beads.Bead{}, nil
	}
	open := "open"
	if err := req.store.Update(bead.ID, beads.UpdateOpts{Status: &open}); err != nil {
		fmt.Fprintf(req.stderr, "session beads: reopening configured named session %q: %v\n", req.identity, err) //nolint:errcheck
		return beads.Bead{}, nil
	}
	bead.Status = "open"
	batch := reopenNamedSessionMetadata(req)
	if setMetaBatch(req.store, bead.ID, batch, req.stderr) == nil {
		if bead.Metadata == nil {
			bead.Metadata = make(map[string]string, len(batch))
		}
		for k, v := range batch {
			bead.Metadata[k] = v
		}
	}
	return bead, nil
}

func reopenNamedSessionMetadata(req reopenNamedSessionRequest) map[string]string {
	pendingCreateClaim := ""
	if req.state != "active" {
		pendingCreateClaim = "true"
	}
	batch := map[string]string{
		"state":                req.state,
		"close_reason":         "",
		"closed_at":            "",
		"pending_create_claim": pendingCreateClaim,
		"synced_at":            req.now.Format("2006-01-02T15:04:05Z07:00"),
	}
	for k, v := range req.extraMeta {
		batch[k] = v
	}
	return batch
}

type duplicateSessionRepair struct {
	store              beads.Store
	rigStores          map[string]beads.Store
	sp                 runtime.Provider
	cfg                *config.City
	cityName           string
	bySessionName      map[string]beads.Bead
	indexBySessionName map[string]int
	now                time.Time
	stderr             io.Writer
}

func retireDuplicateConfiguredNamedSessionBeads(repair duplicateSessionRepair, openBeads []beads.Bead) []beads.Bead {
	if repair.store == nil || repair.cfg == nil {
		return openBeads
	}
	byIdentity := duplicateNamedSessionIndexes(repair, openBeads)
	for identity, indexes := range byIdentity {
		if len(indexes) < 2 {
			continue
		}
		openBeads = repairDuplicateNamedSessionGroup(repair, openBeads, identity, indexes)
	}
	return openBeads
}

func duplicateNamedSessionIndexes(repair duplicateSessionRepair, openBeads []beads.Bead) map[string][]int {
	byIdentity := make(map[string][]int)
	for i, b := range openBeads {
		if b.Status == "closed" || !isNamedSessionBead(b) || !namedSessionContinuityEligible(b) {
			continue
		}
		identity := namedSessionIdentity(b)
		if identity == "" {
			continue
		}
		if _, ok := findNamedSessionSpec(repair.cfg, repair.cityName, identity); !ok {
			continue
		}
		byIdentity[identity] = append(byIdentity[identity], i)
	}
	return byIdentity
}

func repairDuplicateNamedSessionGroup(repair duplicateSessionRepair, openBeads []beads.Bead, identity string, indexes []int) []beads.Bead {
	spec, _ := findNamedSessionSpec(repair.cfg, repair.cityName, identity)
	winner := selectDuplicateNamedSessionWinner(openBeads, indexes, spec.SessionName)
	winnerSessionName := strings.TrimSpace(openBeads[winner].Metadata["session_name"])
	for _, idx := range indexes {
		if idx == winner {
			continue
		}
		b, ok := retireDuplicateNamedSession(repair, openBeads[idx], openBeads[winner].ID, identity, winnerSessionName)
		if !ok {
			continue
		}
		openBeads[idx] = b
	}
	updateDuplicateSessionIndexes(repair, openBeads[winner], winner)
	return openBeads
}

func selectDuplicateNamedSessionWinner(openBeads []beads.Bead, indexes []int, canonicalSessionName string) int {
	winner := indexes[0]
	for _, idx := range indexes[1:] {
		if namedSessionBeadWinsCanonicalRepair(openBeads[idx], openBeads[winner], canonicalSessionName) {
			winner = idx
		}
	}
	return winner
}

func retireDuplicateNamedSession(repair duplicateSessionRepair, bead beads.Bead, winnerID, identity, winnerSessionName string) (beads.Bead, bool) {
	oldSessionName := strings.TrimSpace(bead.Metadata["session_name"])
	stopDuplicateNamedSession(repair, oldSessionName, winnerSessionName)
	batch := session.RetireNamedSessionPatch(repair.now, "duplicate-repair", identity)
	if setMetaBatch(repair.store, bead.ID, batch, repair.stderr) != nil {
		return beads.Bead{}, false
	}
	status := "open"
	if err := repair.store.Update(bead.ID, beads.UpdateOpts{Status: &status}); err != nil {
		fmt.Fprintf(repair.stderr, "session beads: archiving duplicate named session %s: %v\n", bead.ID, err) //nolint:errcheck
		return beads.Bead{}, false
	}
	reassignWorkAssignedToRetiredSessionBead(repair.store, repair.rigStores, bead, winnerID, repair.stderr)
	reassignStateAssignedToRetiredSessionBead(repair.store, bead.ID, winnerID, repair.now, repair.stderr)
	if bead.Metadata == nil {
		bead.Metadata = make(map[string]string, len(batch))
	}
	for k, v := range batch {
		bead.Metadata[k] = v
	}
	bead.Status = status
	if oldSessionName != "" {
		delete(repair.bySessionName, oldSessionName)
		delete(repair.indexBySessionName, oldSessionName)
	}
	return bead, true
}

func stopDuplicateNamedSession(repair duplicateSessionRepair, oldSessionName, winnerSessionName string) {
	if oldSessionName == "" || oldSessionName == winnerSessionName || repair.sp == nil {
		return
	}
	running, _ := workerSessionTargetRunningWithConfig("", repair.store, repair.sp, repair.cfg, oldSessionName)
	if !running {
		return
	}
	if err := workerKillSessionTargetWithConfig("", repair.store, repair.sp, repair.cfg, oldSessionName); err != nil {
		fmt.Fprintf(repair.stderr, "session beads: stopping duplicate named session %q: %v\n", oldSessionName, err) //nolint:errcheck
	}
}

func updateDuplicateSessionIndexes(repair duplicateSessionRepair, winner beads.Bead, winnerIndex int) {
	if sn := strings.TrimSpace(winner.Metadata["session_name"]); sn != "" {
		repair.bySessionName[sn] = winner
		repair.indexBySessionName[sn] = winnerIndex
	}
}

func namedSessionBeadWinsCanonicalRepair(candidate, incumbent beads.Bead, canonicalSessionName string) bool {
	if wins, decided := sessionGenerationWins(candidate, incumbent); decided {
		return wins
	}
	if wins, decided := canonicalSessionNameWins(candidate, incumbent, canonicalSessionName); decided {
		return wins
	}
	if !candidate.CreatedAt.Equal(incumbent.CreatedAt) {
		return candidate.CreatedAt.After(incumbent.CreatedAt)
	}
	return candidate.ID > incumbent.ID
}

func sessionGenerationWins(candidate, incumbent beads.Bead) (bool, bool) {
	cg, cErr := strconv.Atoi(strings.TrimSpace(candidate.Metadata["generation"]))
	ig, iErr := strconv.Atoi(strings.TrimSpace(incumbent.Metadata["generation"]))
	cOK := cErr == nil
	iOK := iErr == nil
	switch {
	case cOK && iOK && cg != ig:
		return cg > ig, true
	case cOK && !iOK:
		return true, true
	case !cOK && iOK:
		return false, true
	default:
		return false, false
	}
}

func canonicalSessionNameWins(candidate, incumbent beads.Bead, canonicalSessionName string) (bool, bool) {
	cCanonical := strings.TrimSpace(candidate.Metadata["session_name"]) == canonicalSessionName
	iCanonical := strings.TrimSpace(incumbent.Metadata["session_name"]) == canonicalSessionName
	if cCanonical == iCanonical {
		return false, false
	}
	return cCanonical, true
}

func retireRemovedConfiguredNamedSessionBead(
	store beads.Store,
	rigStores map[string]beads.Store,
	sp runtime.Provider,
	b beads.Bead,
	now time.Time,
	stderr io.Writer,
) bool {
	if store == nil {
		return false
	}
	oldSessionName := strings.TrimSpace(b.Metadata["session_name"])
	running := false
	if oldSessionName != "" && sp != nil {
		running, _ = workerSessionTargetRunningWithConfig("", store, sp, nil, oldSessionName)
	}
	if running {
		if err := workerKillSessionTargetWithConfig("", store, sp, nil, oldSessionName); err != nil {
			fmt.Fprintf(stderr, "session beads: stopping removed named session %q: %v\n", oldSessionName, err) //nolint:errcheck
		}
	}
	batch := session.RetireNamedSessionPatch(now, "removed-configured-named-session", namedSessionIdentity(b))
	if setMetaBatch(store, b.ID, batch, stderr) != nil {
		return false
	}
	status := "open"
	if err := store.Update(b.ID, beads.UpdateOpts{Status: &status}); err != nil {
		fmt.Fprintf(stderr, "session beads: archiving removed named session %s: %v\n", b.ID, err) //nolint:errcheck
		return false
	}
	unclaimWorkAssignedToRetiredSessionBead(store, rigStores, b, retiredSessionFallbackRoute(b), stderr)
	cancelStateAssignedToRetiredSessionBead(store, b.ID, now, stderr)
	return true
}

func retiredSessionFallbackRoute(b beads.Bead) string {
	if route := strings.TrimSpace(b.Metadata["template"]); route != "" {
		return route
	}
	return strings.TrimSpace(b.Metadata["agent_name"])
}

func sessionAssignmentIdentifiers(sessionBead beads.Bead) []string {
	raw := []string{
		strings.TrimSpace(sessionBead.ID),
		strings.TrimSpace(sessionBead.Metadata["session_name"]),
		strings.TrimSpace(sessionBead.Metadata[namedSessionIdentityMetadata]),
	}
	seen := make(map[string]struct{}, len(raw))
	identifiers := make([]string, 0, len(raw))
	for _, id := range raw {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		identifiers = append(identifiers, id)
	}
	return identifiers
}

func workAssignmentStores(store beads.Store, rigStores map[string]beads.Store) []beads.Store {
	if store == nil {
		return nil
	}
	stores := []beads.Store{store}
	if len(rigStores) == 0 {
		return stores
	}
	names := make([]string, 0, len(rigStores))
	for name, rs := range rigStores {
		if rs == nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		stores = append(stores, rigStores[name])
	}
	return stores
}

func unclaimWorkAssignedToRetiredSessionBead(
	store beads.Store,
	rigStores map[string]beads.Store,
	sessionBead beads.Bead,
	fallbackRoute string,
	stderr io.Writer,
) {
	if store == nil || strings.TrimSpace(sessionBead.ID) == "" {
		return
	}
	if stderr == nil {
		stderr = io.Discard
	}
	empty := ""
	open := "open"
	scanRetiredSessionWork(retiredSessionWorkScan{
		store:       store,
		rigStores:   rigStores,
		sessionID:   sessionBead.ID,
		identifiers: sessionAssignmentIdentifiers(sessionBead),
		stderr:      stderr,
		onItem: func(ownerStore beads.Store, item beads.Bead) {
			update := beads.UpdateOpts{Assignee: &empty}
			// Clearing assignee on an in_progress bead leaves it invisible to
			// the work_query: Tier 1 needs an assignee match, Tiers 2/3 only
			// match "ready" status. Reset to "open" so a fresh worker can
			// re-claim via the routed queue (gc.routed_to + --unassigned).
			if item.Status == "in_progress" {
				update.Status = &open
			}
			if fallbackRoute != "" && strings.TrimSpace(item.Metadata["gc.routed_to"]) == "" {
				update.Metadata = map[string]string{"gc.routed_to": fallbackRoute}
			}
			if err := ownerStore.Update(item.ID, update); err != nil {
				fmt.Fprintf(stderr, "session beads: unclaiming work %s assigned to retired session %s: %v\n", item.ID, sessionBead.ID, err) //nolint:errcheck
			}
		},
	})
}

func reassignWorkAssignedToRetiredSessionBead(
	store beads.Store,
	rigStores map[string]beads.Store,
	retiredSession beads.Bead,
	newSessionID string,
	stderr io.Writer,
) {
	if store == nil || strings.TrimSpace(retiredSession.ID) == "" || strings.TrimSpace(newSessionID) == "" {
		return
	}
	if stderr == nil {
		stderr = io.Discard
	}
	scanRetiredSessionWork(retiredSessionWorkScan{
		store:       store,
		rigStores:   rigStores,
		sessionID:   retiredSession.ID,
		identifiers: sessionAssignmentIdentifiers(retiredSession),
		stderr:      stderr,
		onItem: func(ownerStore beads.Store, item beads.Bead) {
			if err := ownerStore.Update(item.ID, beads.UpdateOpts{Assignee: &newSessionID}); err != nil {
				fmt.Fprintf(stderr, "session beads: reassigning work %s from retired session %s to %s: %v\n", item.ID, retiredSession.ID, newSessionID, err) //nolint:errcheck
			}
		},
	})
}

type retiredSessionWorkScan struct {
	store       beads.Store
	rigStores   map[string]beads.Store
	sessionID   string
	identifiers []string
	stderr      io.Writer
	onItem      func(beads.Store, beads.Bead)
}

func scanRetiredSessionWork(scan retiredSessionWorkScan) {
	seen := make(map[string]struct{})
	for storeIndex, ownerStore := range workAssignmentStores(scan.store, scan.rigStores) {
		for _, status := range []string{"open", "in_progress"} {
			for _, assignee := range scan.identifiers {
				items, err := ownerStore.List(beads.ListQuery{Assignee: assignee, Status: status, Live: true})
				if err != nil {
					fmt.Fprintf(scan.stderr, "session beads: listing work assigned to retired session %s via %q: %v\n", scan.sessionID, assignee, err) //nolint:errcheck
					continue
				}
				for _, item := range items {
					if session.IsSessionBeadOrRepairable(item) {
						continue
					}
					key := strconv.Itoa(storeIndex) + "\x00" + item.ID
					if _, ok := seen[key]; ok {
						continue
					}
					seen[key] = struct{}{}
					scan.onItem(ownerStore, item)
				}
			}
		}
	}
}

func reassignStateAssignedToRetiredSessionBead(store beads.Store, oldSessionID, newSessionID string, now time.Time, stderr io.Writer) {
	if store == nil || strings.TrimSpace(oldSessionID) == "" || strings.TrimSpace(newSessionID) == "" {
		return
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := session.ReassignWaits(store, oldSessionID, newSessionID); err != nil {
		fmt.Fprintf(stderr, "session beads: reassigning waits from retired session %s to %s: %v\n", oldSessionID, newSessionID, err) //nolint:errcheck
	}
	if err := extmsg.ReassignSessionBindings(context.Background(), store, oldSessionID, newSessionID, now); err != nil {
		fmt.Fprintf(stderr, "session beads: reassigning external message bindings from retired session %s to %s: %v\n", oldSessionID, newSessionID, err) //nolint:errcheck
	}
}

func cancelStateAssignedToRetiredSessionBead(store beads.Store, sessionID string, now time.Time, stderr io.Writer) {
	if store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := session.CancelWaits(store, sessionID, now); err != nil {
		fmt.Fprintf(stderr, "session beads: canceling waits for retired session %s: %v\n", sessionID, err) //nolint:errcheck
	}
	if err := extmsg.CloseSessionBindings(context.Background(), store, sessionID, now); err != nil {
		fmt.Fprintf(stderr, "session beads: closing external message bindings for retired session %s: %v\n", sessionID, err) //nolint:errcheck
	}
}

// syncSessionBeads ensures every desired session has a corresponding session
// bead. Accepts desiredState (sessionName → TemplateParams) instead of
// map[string]TemplateParams, and uses runtime.Provider for liveness checks.
//
// configuredNames is the set of ALL configured agent session names (including
// suspended agents). Beads for names not in this set are marked "orphaned".
// Beads for names in configuredNames but not in desiredState are marked
// "suspended" (the agent exists in config but isn't currently runnable).
//
// When skipClose is true, orphan/suspended beads are NOT closed. This is
// used when the bead-driven reconciler is active — it handles drain/stop
// for orphan sessions before closing their beads.
//
// Returns a map of session_name → bead_id for all open session beads after
// sync. Callers that don't need the index can ignore the return value.
//
//nolint:unparam // cityPath and skipClose are passed through to syncSessionBeadsWithSnapshot
func syncSessionBeads(
	cityPath string,
	store beads.Store,
	desiredState map[string]TemplateParams,
	sp runtime.Provider,
	configuredNames map[string]bool,
	cfg *config.City,
	clk clock.Clock,
	stderr io.Writer,
	skipClose bool,
) map[string]string {
	openIndex, _ := syncSessionBeadsWithSnapshotAndRigStores(sessionBeadSyncRequest{
		cityPath: cityPath, store: store, desiredState: desiredState, sp: sp,
		configuredNames: configuredNames, cfg: cfg, clk: clk, stderr: stderr,
		skipClose: skipClose,
	})
	return openIndex
}

type sessionBeadSyncRequest struct {
	cityPath        string
	store           beads.Store
	rigStores       map[string]beads.Store
	desiredState    map[string]TemplateParams
	sp              runtime.Provider
	configuredNames map[string]bool
	cfg             *config.City
	clk             clock.Clock
	stderr          io.Writer
	skipClose       bool
	sessionBeads    *sessionBeadSnapshot
}

type sessionBeadSyncState struct {
	sessionBeadSyncRequest
	existing           []beads.Bead
	openBeads          []beads.Bead
	bySessionName      map[string]beads.Bead
	indexBySessionName map[string]int
	openIndex          map[string]string
	now                time.Time
	cityName           string
}

func syncSessionBeadsWithSnapshot(req sessionBeadSyncRequest) (map[string]string, *sessionBeadSnapshot) {
	return syncSessionBeadsWithSnapshotAndRigStores(req)
}

func syncSessionBeadsWithSnapshotAndRigStores(req sessionBeadSyncRequest) (map[string]string, *sessionBeadSnapshot) {
	if req.store == nil {
		return nil, nil
	}
	if req.stderr == nil {
		req.stderr = io.Discard
	}

	existing, err := snapshotOrLoadSessionBeads(req.store, req.sessionBeads)
	if err != nil {
		fmt.Fprintf(req.stderr, "session beads: listing existing: %v\n", err) //nolint:errcheck
		return nil, req.sessionBeads
	}
	state := newSessionBeadSyncState(req, existing)
	repairEmptySessionBeadTypes(state)
	indexSessionBeads(state)
	closeDuplicateSessionBeads(state)
	reconcileConfiguredNamedSessionBeads(state)
	syncDesiredSessionBeads(state)
	state.openBeads = syncDesiredPoolSlots(state.store, state.desiredState, state.openBeads, state.indexBySessionName, state.cfg, state.now, state.stderr)
	closeUndesiredSessionBeads(state)
	return state.openIndex, newSessionBeadSnapshot(state.openBeads)
}

func newSessionBeadSyncState(req sessionBeadSyncRequest, existing []beads.Bead) *sessionBeadSyncState {
	return &sessionBeadSyncState{
		sessionBeadSyncRequest: req,
		existing:               existing,
		openIndex:              make(map[string]string, len(req.desiredState)),
		now:                    req.clk.Now().UTC(),
		cityName:               config.EffectiveCityName(req.cfg, filepath.Base(req.cityPath)),
	}
}

func repairEmptySessionBeadTypes(state *sessionBeadSyncState) {

	// Repair session beads with empty types. The gc:session label (used by
	// ListByLabel) is authoritative — if a bead has the label, it's a
	// session bead. Empty types can occur after bd schema migrations or
	// crashes that leave partially-written records.
	for i, b := range state.existing {
		if b.Type != "" || b.Status == "closed" {
			continue
		}
		t := sessionBeadType
		if err := state.store.Update(b.ID, beads.UpdateOpts{Type: &t}); err != nil {
			fmt.Fprintf(state.stderr, "session beads: repairing type for %s: %v\n", b.ID, err) //nolint:errcheck
		} else {
			state.existing[i].Type = sessionBeadType
		}
	}
}

func indexSessionBeads(state *sessionBeadSyncState) {
	// Index by session_name for O(1) lookup. Skip closed beads — a closed
	// bead is a completed lifecycle record, not a live session. If an agent
	// restarts after its bead was closed, we create a fresh bead.
	state.bySessionName = make(map[string]beads.Bead, len(state.existing))
	state.indexBySessionName = make(map[string]int, len(state.existing))
	state.openBeads = make([]beads.Bead, len(state.existing))
	copy(state.openBeads, state.existing)
	for _, b := range state.existing {
		if b.Status == "closed" {
			continue
		}
		if sn := b.Metadata["session_name"]; sn != "" {
			state.bySessionName[sn] = b
		}
	}
	for i, b := range state.openBeads {
		if b.Status == "closed" {
			continue
		}
		if sn := b.Metadata["session_name"]; sn != "" {
			state.indexBySessionName[sn] = i
		}
	}
}

func closeDuplicateSessionBeads(state *sessionBeadSyncState) {
	// Close duplicate open beads: only the last bead per session_name
	// (the one in bySessionName) should remain open. This prevents bead
	// accumulation when multiple beads are created for the same session
	// across restarts or config-drift cycles.
	for i, bead := range state.openBeads {
		if bead.Status == "closed" {
			continue
		}
		sessionName := bead.Metadata["session_name"]
		if sessionName == "" {
			continue
		}
		canonical, ok := state.bySessionName[sessionName]
		if ok && canonical.ID != bead.ID && closeSessionBeadIfUnassigned(state.store, state.rigStores, bead, "duplicate", state.now, state.stderr) {
			state.openBeads[i].Status = "closed"
		}
	}
}

func reconcileConfiguredNamedSessionBeads(state *sessionBeadSyncState) {
	if state.cfg == nil {
		return
	}
	for i, bead := range state.openBeads {
		if bead.Status == "closed" || !isNamedSessionBead(bead) {
			continue
		}
		identity := namedSessionIdentity(bead)
		spec, ok := findNamedSessionSpec(state.cfg, state.cityName, identity)
		if !ok || strings.TrimSpace(bead.Metadata["session_name"]) == spec.SessionName {
			continue
		}
		if !closeSessionBeadIfUnassigned(state.store, state.rigStores, bead, "reconfigured", state.now, state.stderr) {
			continue
		}
		stopDriftedNamedSession(state, bead)
		state.existing[i].Status = "closed"
		state.openBeads[i].Status = "closed"
	}
	state.openBeads = retireDuplicateConfiguredNamedSessionBeads(
		duplicateSessionRepair{
			store: state.store, rigStores: state.rigStores, sp: state.sp, cfg: state.cfg, cityName: state.cityName,
			bySessionName: state.bySessionName, indexBySessionName: state.indexBySessionName,
			now: state.now, stderr: state.stderr,
		}, state.openBeads,
	)
}

func stopDriftedNamedSession(state *sessionBeadSyncState, bead beads.Bead) {
	sessionName := strings.TrimSpace(bead.Metadata["session_name"])
	if sessionName == "" {
		return
	}
	running, _ := workerSessionTargetRunningWithConfig("", state.store, state.sp, state.cfg, sessionName)
	if !running {
		return
	}
	if err := workerKillSessionTargetWithConfig("", state.store, state.sp, state.cfg, sessionName); err != nil {
		fmt.Fprintf(state.stderr, "session beads: stopping drifted named session %q: %v\n", sessionName, err) //nolint:errcheck
	}
}

type desiredSessionSyncContext struct {
	state           *sessionBeadSyncState
	sessionName     string
	params          TemplateParams
	agentName       string
	lifecycleState  string
	origin          string
	liveHash        string
	managedAlias    string
	configuredNamed bool
	managedPool     bool
}

type desiredSessionCreation struct {
	bead     beads.Bead
	metadata map[string]string
	err      error
}

func newDesiredSessionSyncContext(state *sessionBeadSyncState, sessionName string, params TemplateParams) desiredSessionSyncContext {
	origin := templateParamsSessionOrigin(params)
	return desiredSessionSyncContext{
		state: state, sessionName: sessionName, params: params,
		agentName: desiredSessionAgentName(params),
		origin:    origin, liveHash: runtime.LiveFingerprint(templateParamsToConfig(params)),
		managedAlias:    strings.TrimSpace(params.Alias),
		configuredNamed: strings.TrimSpace(params.ConfiguredNamedIdentity) != "",
		managedPool:     origin == "ephemeral",
	}
}

func desiredSessionAgentName(params TemplateParams) string {
	if slot := resolvePoolSlot(params.InstanceName, params.TemplateName); slot > 0 {
		return params.InstanceName
	}
	if params.InstanceName != "" && params.InstanceName != params.TemplateName {
		return params.InstanceName
	}
	return params.TemplateName
}

func desiredSessionMetadata(ctx desiredSessionSyncContext) map[string]string {
	metadata := map[string]string{
		"session_name":       ctx.sessionName,
		"agent_name":         ctx.agentName,
		"live_hash":          ctx.liveHash,
		"session_origin":     ctx.origin,
		"generation":         strconv.Itoa(session.DefaultGeneration),
		"continuation_epoch": strconv.Itoa(session.DefaultContinuationEpoch),
		"instance_token":     session.NewInstanceToken(),
		"state":              ctx.lifecycleState,
		"synced_at":          ctx.state.now.Format("2006-01-02T15:04:05Z07:00"),
	}
	addDesiredLifecycleMetadata(metadata, ctx)
	addDesiredSessionConfigMetadata(metadata, ctx)
	addDesiredProviderSessionMetadata(metadata, ctx.params.ResolvedProvider)
	return metadata
}

func addDesiredLifecycleMetadata(metadata map[string]string, ctx desiredSessionSyncContext) {
	if ctx.lifecycleState != "active" {
		metadata["pending_create_claim"] = "true"
	}
	if ctx.params.DependencyOnly {
		metadata["dependency_only"] = boolMetadata(true)
	}
	if ctx.managedPool {
		metadata[poolManagedMetadataKey] = boolMetadata(true)
	}
}

func addDesiredSessionConfigMetadata(metadata map[string]string, ctx desiredSessionSyncContext) {
	params := ctx.params
	if params.WorkDir != "" {
		metadata["work_dir"] = params.WorkDir
	}
	if params.WakeMode != "" && params.WakeMode != "resume" {
		metadata["wake_mode"] = params.WakeMode
	}
	if ctx.configuredNamed {
		metadata[namedSessionMetadataKey] = boolMetadata(true)
		metadata[namedSessionIdentityMetadata] = params.ConfiguredNamedIdentity
		metadata[namedSessionModeMetadata] = params.ConfiguredNamedMode
	}
	metadata["template"] = desiredSessionTemplateName(params)
	addDesiredPoolSlot(metadata, params)
	if params.Command != "" {
		metadata["command"] = params.Command
	}
}

func addDesiredPoolSlot(metadata map[string]string, params TemplateParams) {
	if params.PoolSlot > 0 {
		metadata["pool_slot"] = strconv.Itoa(params.PoolSlot)
		return
	}
	if slot := resolvePoolSlot(params.InstanceName, params.TemplateName); slot > 0 {
		metadata["pool_slot"] = strconv.Itoa(slot)
	}
}

func addDesiredProviderSessionMetadata(metadata map[string]string, provider *config.ResolvedProvider) {
	if provider == nil {
		return
	}
	stampResolvedProviderSessionMetadata(metadata, provider)
	if provider.ResumeFlag != "" {
		metadata["resume_flag"] = provider.ResumeFlag
	}
	if provider.ResumeStyle != "" {
		metadata["resume_style"] = provider.ResumeStyle
	}
	if provider.ResumeCommand != "" {
		metadata["resume_command"] = provider.ResumeCommand
	}
	if provider.SessionIDFlag != "" {
		if key, err := session.GenerateSessionKey(); err == nil {
			metadata["session_key"] = key
		}
	}
}

func desiredSessionTemplateName(params TemplateParams) string {
	if params.RigName != "" && !strings.Contains(params.TemplateName, "/") {
		return params.RigName + "/" + params.TemplateName
	}
	return params.TemplateName
}

func syncExistingDesiredSessionBead(ctx desiredSessionSyncContext, bead beads.Bead) beads.Bead {
	batch := make(map[string]string)
	queueDesiredTemplateMetadata(ctx, bead, batch)
	queueDesiredIdentityMetadata(ctx, bead, batch)
	queueDesiredNamedMetadata(ctx, bead, batch)
	queueDesiredRuntimeMetadata(ctx, bead, batch)
	if hasClosedSessionMetadata(bead) {
		batch["close_reason"] = ""
		batch["closed_at"] = ""
	}
	applyBatch := func() {
		applyDesiredSessionMetadata(ctx, &bead, batch)
	}
	if bead.Metadata["alias"] != ctx.managedAlias {
		if applyDesiredAliasWithLock(ctx, &bead, batch, applyBatch) {
			return bead
		}
	}
	applyBatch()
	return bead
}

func queueDesiredTemplateMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string) {
	params := ctx.params
	qualifiedTemplate := desiredSessionTemplateName(params)
	queueDesiredTemplateIdentity(ctx, bead, batch, qualifiedTemplate)
	if !ctx.configuredNamed {
		queueDesiredPoolSlotMetadata(ctx, bead, batch)
		return
	}
	queueDesiredNamedPoolCleanup(bead, batch)
}

func queueDesiredTemplateIdentity(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string, qualifiedTemplate string) {
	if bead.Metadata["template"] == "" || (ctx.params.RigName != "" && !strings.Contains(bead.Metadata["template"], "/")) {
		batch["template"] = qualifiedTemplate
	}
	if bead.Metadata["session_origin"] != ctx.origin {
		batch["session_origin"] = ctx.origin
	}
	if ctx.managedPool && bead.Metadata[poolManagedMetadataKey] != boolMetadata(true) {
		batch[poolManagedMetadataKey] = boolMetadata(true)
	}
}

func queueDesiredNamedPoolCleanup(bead beads.Bead, batch map[string]string) {
	if bead.Metadata[poolManagedMetadataKey] != "" {
		batch[poolManagedMetadataKey] = ""
	}
	if bead.Metadata["pool_slot"] != "" {
		batch["pool_slot"] = ""
	}
}

func queueDesiredPoolSlotMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string) {
	if bead.Metadata["pool_slot"] != "" {
		return
	}
	if ctx.params.PoolSlot > 0 {
		batch["pool_slot"] = strconv.Itoa(ctx.params.PoolSlot)
		return
	}
	if slot := resolvePoolSlot(ctx.params.InstanceName, ctx.params.TemplateName); slot > 0 {
		batch["pool_slot"] = strconv.Itoa(slot)
	}
}

func queueDesiredIdentityMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string) {
	params := ctx.params
	existingAgentName := strings.TrimSpace(bead.Metadata["agent_name"])
	legacyTemplateIdentity := ctx.agentName != "" && ctx.agentName != params.TemplateName &&
		(existingAgentName == params.TemplateName || existingAgentName == targetBasename(params.TemplateName))
	legacyNeedsConcreteIdentity := existingAgentName == "" || legacyTemplateIdentity
	if params.WorkDir != "" {
		queueDesiredWorkDirMetadata(ctx, bead, batch, legacyNeedsConcreteIdentity)
	}
	if legacyNeedsConcreteIdentity && ctx.agentName != "" {
		batch["agent_name"] = ctx.agentName
	}
	if bead.Metadata["dependency_only"] != boolMetadata(params.DependencyOnly) {
		batch["dependency_only"] = boolMetadata(params.DependencyOnly)
	}
}

func queueDesiredWorkDirMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string, legacyNeedsConcreteIdentity bool) {
	if bead.Metadata["work_dir"] == "" {
		if !legacyNeedsConcreteIdentity || ctx.lifecycleState != "active" {
			batch["work_dir"] = ctx.params.WorkDir
		}
		return
	}
	if legacyNeedsConcreteIdentity && bead.Metadata["work_dir"] != ctx.params.WorkDir && ctx.lifecycleState != "active" {
		batch["work_dir"] = ctx.params.WorkDir
	}
}

func queueDesiredNamedMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string) {
	if ctx.configuredNamed {
		if bead.Metadata[namedSessionMetadataKey] != boolMetadata(true) {
			batch[namedSessionMetadataKey] = boolMetadata(true)
		}
		if bead.Metadata[namedSessionIdentityMetadata] != ctx.params.ConfiguredNamedIdentity {
			batch[namedSessionIdentityMetadata] = ctx.params.ConfiguredNamedIdentity
		}
		if bead.Metadata[namedSessionModeMetadata] != ctx.params.ConfiguredNamedMode {
			batch[namedSessionModeMetadata] = ctx.params.ConfiguredNamedMode
		}
		return
	}
	for _, key := range []string{namedSessionMetadataKey, namedSessionIdentityMetadata, namedSessionModeMetadata} {
		if bead.Metadata[key] != "" {
			batch[key] = ""
		}
	}
}

func queueDesiredRuntimeMetadata(ctx desiredSessionSyncContext, bead beads.Bead, batch map[string]string) {
	params := ctx.params
	if bead.Metadata["wake_mode"] != params.WakeMode {
		batch["wake_mode"] = params.WakeMode
	}
	if bead.Metadata["session_key"] == "" && params.ResolvedProvider != nil && params.ResolvedProvider.SessionIDFlag != "" {
		if key, err := session.GenerateSessionKey(); err == nil {
			batch["session_key"] = key
		}
	}
	if bead.Metadata["continuation_epoch"] == "" {
		batch["continuation_epoch"] = strconv.Itoa(session.DefaultContinuationEpoch)
	}
	if params.Command != "" && bead.Metadata["command"] != params.Command {
		batch["command"] = params.Command
	}
	queueExistingProviderMetadata(bead, batch, params.ResolvedProvider)
}

func queueExistingProviderMetadata(bead beads.Bead, batch map[string]string, provider *config.ResolvedProvider) {
	if provider == nil {
		return
	}
	queueMissingResolvedProviderSessionMetadata(bead.Metadata, func(key, value string) { batch[key] = value }, provider)
	if bead.Metadata["resume_flag"] == "" && provider.ResumeFlag != "" {
		batch["resume_flag"] = provider.ResumeFlag
	}
	if bead.Metadata["resume_style"] == "" && provider.ResumeStyle != "" {
		batch["resume_style"] = provider.ResumeStyle
	}
	if bead.Metadata["resume_command"] == "" && provider.ResumeCommand != "" {
		batch["resume_command"] = provider.ResumeCommand
	}
}

func hasClosedSessionMetadata(bead beads.Bead) bool {
	return bead.Metadata["close_reason"] != "" || bead.Metadata["closed_at"] != ""
}

func applyDesiredSessionMetadata(ctx desiredSessionSyncContext, bead *beads.Bead, batch map[string]string) {
	if len(batch) == 0 {
		return
	}
	batch["synced_at"] = ctx.state.now.Format("2006-01-02T15:04:05Z07:00")
	if setMetaBatch(ctx.state.store, bead.ID, batch, ctx.state.stderr) != nil {
		return
	}
	if bead.Metadata == nil {
		bead.Metadata = make(map[string]string, len(batch))
	}
	for key, value := range batch {
		bead.Metadata[key] = value
	}
	if aliasValue, ok := batch["alias"]; ok && ctx.lifecycleState == "active" {
		if err := session.SyncRuntimeAlias(ctx.state.sp, ctx.sessionName, aliasValue); err != nil {
			fmt.Fprintf(ctx.state.stderr, "session beads: syncing runtime alias %q for %s: %v\n", aliasValue, ctx.agentName, err) //nolint:errcheck
		}
	}
}

func applyDesiredAliasWithLock(ctx desiredSessionSyncContext, bead *beads.Bead, batch map[string]string, apply func()) bool {
	lockAlias := ctx.managedAlias
	if lockAlias == "" {
		lockAlias = strings.TrimSpace(bead.Metadata["alias"])
	}
	lockErr := session.WithCitySessionAliasLock(ctx.state.cityPath, lockAlias, func() error {
		var err error
		if ctx.configuredNamed {
			err = session.EnsureAliasAvailableWithConfigForOwner(ctx.state.store, ctx.state.cfg, ctx.managedAlias, bead.ID, ctx.params.ConfiguredNamedIdentity)
		} else {
			err = session.EnsureAliasAvailableWithConfig(ctx.state.store, ctx.state.cfg, ctx.managedAlias, bead.ID)
		}
		if err != nil {
			fmt.Fprintf(ctx.state.stderr, "session beads: alias %q for %s unavailable: %v\n", ctx.managedAlias, ctx.agentName, err) //nolint:errcheck
		} else {
			for key, value := range session.UpdatedAliasMetadata(bead.Metadata, ctx.managedAlias) {
				batch[key] = value
			}
		}
		apply()
		return nil
	})
	if lockErr != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: locking alias %q for %s: %v\n", lockAlias, ctx.agentName, lockErr) //nolint:errcheck
		return false
	}
	return true
}

func createDesiredSessionBead(ctx desiredSessionSyncContext) desiredSessionCreation {
	metadata := desiredSessionMetadata(ctx)
	create := func() (beads.Bead, error) {
		return ctx.state.store.Create(beads.Bead{
			Title:    ctx.agentName,
			Type:     sessionBeadType,
			Labels:   []string{sessionBeadLabel, "agent:" + ctx.agentName},
			Metadata: metadata,
		})
	}
	if ctx.managedAlias == "" {
		bead, err := create()
		return desiredSessionCreation{bead: bead, metadata: metadata, err: err}
	}
	return createDesiredSessionBeadWithAlias(ctx, metadata, create)
}

func createDesiredSessionBeadWithAlias(ctx desiredSessionSyncContext, metadata map[string]string, create func() (beads.Bead, error)) desiredSessionCreation {
	var (
		bead      beads.Bead
		createErr error
		created   bool
		blocked   bool
	)
	lockFn := func() error {
		if err := prepareDesiredSessionAlias(ctx, metadata); err != nil {
			createErr = err
			blocked = true
			return nil
		}
		bead, createErr = create()
		created = true
		return nil
	}
	var lockErr error
	if ctx.configuredNamed {
		lockErr = session.WithCitySessionIdentifierLocks(ctx.state.cityPath, []string{ctx.managedAlias, ctx.sessionName}, lockFn)
	} else {
		lockErr = session.WithCitySessionAliasLock(ctx.state.cityPath, ctx.managedAlias, lockFn)
	}
	if lockErr != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: locking alias %q for %s: %v\n", ctx.managedAlias, ctx.agentName, lockErr) //nolint:errcheck
	}
	if !created && !blocked {
		bead, createErr = create()
	}
	return desiredSessionCreation{bead: bead, metadata: metadata, err: createErr}
}

func prepareDesiredSessionAlias(ctx desiredSessionSyncContext, metadata map[string]string) error {
	err := session.EnsureAliasAvailableWithConfigForOwner(ctx.state.store, ctx.state.cfg, ctx.managedAlias, "", ctx.managedAlias)
	if err != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: alias %q for %s unavailable: %v\n", ctx.managedAlias, ctx.agentName, err) //nolint:errcheck
		if ctx.configuredNamed {
			return err
		}
	} else {
		metadata["alias"] = ctx.managedAlias
	}
	if !ctx.configuredNamed {
		return nil
	}
	if err := session.EnsureSessionNameAvailableWithConfigForOwner(ctx.state.store, ctx.state.cfg, ctx.sessionName, "", ctx.managedAlias); err != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: session_name %q for %s unavailable: %v\n", ctx.sessionName, ctx.agentName, err) //nolint:errcheck
		return err
	}
	return nil
}

func syncDesiredSessionBead(state *sessionBeadSyncState, sessionName string, params TemplateParams) {
	ctx := newDesiredSessionSyncContext(state, sessionName, params)
	bead, exists := state.bySessionName[sessionName]
	ctx.lifecycleState = syncSessionCachedState(sessionName, bead, exists, state.sp)
	bead, exists = reopenDesiredNamedSession(&ctx, bead, exists)
	if !exists {
		createAndRecordDesiredSession(&ctx)
		return
	}
	if desiredSessionConflict(ctx, bead) {
		fmt.Fprintf(state.stderr, "session beads: configured named session %q conflicts with live bead %s\n", params.ConfiguredNamedIdentity, bead.ID) //nolint:errcheck
		return
	}
	state.openIndex[sessionName] = bead.ID
	updated := syncExistingDesiredSessionBead(ctx, bead)
	if idx, ok := state.indexBySessionName[sessionName]; ok {
		state.openBeads[idx] = updated
	}
}

func reopenDesiredNamedSession(ctx *desiredSessionSyncContext, bead beads.Bead, exists bool) (beads.Bead, bool) {
	if exists || !ctx.configuredNamed {
		return bead, exists
	}
	params := ctx.params
	reopened, ok := reopenClosedConfiguredNamedSessionBead(reopenNamedSessionRequest{
		cityPath: ctx.state.cityPath, store: ctx.state.store, cfg: ctx.state.cfg, cityName: ctx.state.cityName,
		identity: params.ConfiguredNamedIdentity, sessionName: ctx.sessionName, state: ctx.lifecycleState,
		now: ctx.state.now, stderr: ctx.state.stderr,
	})
	if !ok {
		return bead, false
	}
	ctx.lifecycleState = syncSessionCachedState(ctx.sessionName, reopened, true, ctx.state.sp)
	ctx.state.bySessionName[ctx.sessionName] = reopened
	ctx.state.openBeads = append(ctx.state.openBeads, reopened)
	ctx.state.indexBySessionName[ctx.sessionName] = len(ctx.state.openBeads) - 1
	return reopened, true
}

func createAndRecordDesiredSession(ctx *desiredSessionSyncContext) {
	creation := createDesiredSessionBead(*ctx)
	if creation.err != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: creating bead for %s: %v\n", ctx.agentName, creation.err) //nolint:errcheck
		return
	}
	ctx.state.openIndex[ctx.sessionName] = creation.bead.ID
	ctx.state.openBeads = append(ctx.state.openBeads, creation.bead)
	ctx.state.indexBySessionName[ctx.sessionName] = len(ctx.state.openBeads) - 1
	syncCreatedSessionAlias(*ctx, creation.metadata)
}

func syncCreatedSessionAlias(ctx desiredSessionSyncContext, metadata map[string]string) {
	if ctx.lifecycleState != "active" {
		return
	}
	liveAlias := strings.TrimSpace(metadata["alias"])
	if liveAlias == "" {
		return
	}
	if err := session.SyncRuntimeAlias(ctx.state.sp, ctx.sessionName, liveAlias); err != nil {
		fmt.Fprintf(ctx.state.stderr, "session beads: syncing runtime alias %q for %s: %v\n", liveAlias, ctx.agentName, err) //nolint:errcheck
	}
}

func desiredSessionConflict(ctx desiredSessionSyncContext, bead beads.Bead) bool {
	if !ctx.configuredNamed || isNamedSessionBead(bead) && namedSessionIdentity(bead) == ctx.params.ConfiguredNamedIdentity {
		return false
	}
	return !canRebindConfiguredNamedSession(bead, ctx.params.ConfiguredNamedIdentity, ctx.sessionName, ctx.params.TemplateName)
}

func syncDesiredSessionBeads(state *sessionBeadSyncState) {
	for sessionName, params := range state.desiredState {
		syncDesiredSessionBead(state, sessionName, params)
	}
}
func closeUndesiredSessionBeads(state *sessionBeadSyncState) {
	if state.skipClose {
		return
	}
	for _, bead := range state.openBeads {
		if skipUndesiredSessionBead(state, bead) {
			continue
		}
		closeUndesiredSessionBead(state, bead)
	}
}

func skipUndesiredSessionBead(state *sessionBeadSyncState, bead beads.Bead) bool {
	sessionName := bead.Metadata["session_name"]
	return sessionName == "" || hasDesiredSession(state.desiredState, sessionName) || bead.Status == "closed"
}

func closeUndesiredSessionBead(state *sessionBeadSyncState, bead beads.Bead) {
	sessionName := bead.Metadata["session_name"]
	if retireRemovedNamedSessionIfNeeded(state, bead, sessionName) {
		return
	}
	if preserveConfiguredNamedSessionBead(bead, state.cfg, state.cityName) || namedSessionConflictBlocksClose(state, bead) {
		return
	}
	if state.configuredNames[sessionName] {
		closeSuspendedSessionBead(state, bead, sessionName)
		return
	}
	warnAboutUnmanagedTemplate(state, bead)
	closeOrphanedSessionBead(state, bead, sessionName)
}

func hasDesiredSession(desiredState map[string]TemplateParams, sessionName string) bool {
	_, ok := desiredState[sessionName]
	return ok
}

func retireRemovedNamedSessionIfNeeded(state *sessionBeadSyncState, bead beads.Bead, sessionName string) bool {
	if !isNamedSessionBead(bead) {
		return false
	}
	identity := namedSessionIdentity(bead)
	if identity == "" || (state.cfg != nil && config.FindNamedSession(state.cfg, identity) != nil) {
		return false
	}
	if !retireRemovedConfiguredNamedSessionBead(state.store, state.rigStores, state.sp, bead, state.now, state.stderr) {
		return true
	}
	if idx, ok := state.indexBySessionName[sessionName]; ok {
		state.openBeads[idx].Status = "open"
		if state.openBeads[idx].Metadata == nil {
			state.openBeads[idx].Metadata = map[string]string{}
		}
		for key, value := range session.RetireNamedSessionPatch(state.now, "removed-configured-named-session", identity) {
			state.openBeads[idx].Metadata[key] = value
		}
	}
	return true
}

func namedSessionConflictBlocksClose(state *sessionBeadSyncState, bead beads.Bead) bool {
	spec, conflict, err := findConflictingNamedSessionSpecForBead(state.cfg, state.cityName, bead)
	if err != nil {
		fmt.Fprintf(state.stderr, "session beads: checking named-session conflict for %s: %v\n", bead.ID, err) //nolint:errcheck
		return false
	}
	if conflict {
		fmt.Fprintf(state.stderr, "session beads: live bead %s blocks configured named session %q; leaving it open\n", bead.ID, spec.Identity) //nolint:errcheck
	}
	return conflict
}

func closeSuspendedSessionBead(state *sessionBeadSyncState, bead beads.Bead, sessionName string) {
	if !closeSessionBeadIfUnassigned(state.store, state.rigStores, bead, "suspended", state.now, state.stderr) {
		return
	}
	if idx, ok := state.indexBySessionName[sessionName]; ok {
		state.openBeads[idx].Status = "closed"
	}
}

func warnAboutUnmanagedTemplate(state *sessionBeadSyncState, bead beads.Bead) {
	if state.cfg == nil {
		return
	}
	template := strings.TrimSpace(bead.Metadata["template"])
	if template == "" {
		return
	}
	if agentCfg := config.FindAgent(state.cfg, template); agentCfg != nil && !isEphemeralSessionBead(bead) && config.FindNamedSession(state.cfg, template) == nil {
		fmt.Fprintf(state.stderr, "session beads: plain template session %s (%s) is no longer controller-managed; declare [[named_session]] to keep a canonical alias-backed session\n", bead.ID, template) //nolint:errcheck
	}
}

func closeOrphanedSessionBead(state *sessionBeadSyncState, bead beads.Bead, sessionName string) {
	if !closeSessionBeadIfUnassigned(state.store, state.rigStores, bead, "orphaned", state.now, state.stderr) {
		return
	}
	if idx, ok := state.indexBySessionName[sessionName]; ok {
		state.openBeads[idx].Status = "closed"
	}
}

func syncDesiredPoolSlots(
	store beads.Store,
	desiredState map[string]TemplateParams,
	openBeads []beads.Bead,
	indexBySessionName map[string]int,
	cfg *config.City,
	now time.Time,
	stderr io.Writer,
) []beads.Bead {
	if store == nil || cfg == nil {
		return openBeads
	}

	for _, names := range desiredPoolTemplateNames(desiredState, cfg) {
		slotByName := assignDesiredPoolSlots(names, openBeads, indexBySessionName)
		openBeads = syncDesiredPoolTemplateSlots(store, names, slotByName, openBeads, indexBySessionName, now, stderr)
	}

	return openBeads
}

func desiredPoolTemplateNames(desiredState map[string]TemplateParams, cfg *config.City) map[string][]string {
	desiredByTemplate := make(map[string][]string)
	for sn, tp := range desiredState {
		if tp.ManualSession || strings.TrimSpace(tp.ConfiguredNamedIdentity) != "" {
			continue
		}
		agentCfg := findAgentByTemplate(cfg, tp.TemplateName)
		if agentCfg == nil || !agentCfg.SupportsInstanceExpansion() {
			continue
		}
		desiredByTemplate[tp.TemplateName] = append(desiredByTemplate[tp.TemplateName], sn)
	}
	return desiredByTemplate
}

func assignDesiredPoolSlots(names []string, openBeads []beads.Bead, indexBySessionName map[string]int) map[string]int {
	sort.Strings(names)
	usedSlots := make(map[int]string)
	slotByName := make(map[string]int, len(names))
	for _, sn := range names {
		assignExistingPoolSlot(sn, len(names), openBeads, indexBySessionName, usedSlots, slotByName)
	}
	nextSlot := 1
	for _, sn := range names {
		if slotByName[sn] != 0 {
			continue
		}
		nextSlot = nextAvailablePoolSlot(nextSlot, usedSlots)
		usedSlots[nextSlot] = sn
		slotByName[sn] = nextSlot
	}
	return slotByName
}

func assignExistingPoolSlot(
	sessionName string,
	poolSize int,
	openBeads []beads.Bead,
	indexBySessionName map[string]int,
	usedSlots map[int]string,
	slotByName map[string]int,
) {
	idx, ok := indexBySessionName[sessionName]
	if !ok || idx < 0 || idx >= len(openBeads) {
		return
	}
	slot, _ := strconv.Atoi(openBeads[idx].Metadata["pool_slot"])
	if slot <= 0 || slot > poolSize || usedSlots[slot] != "" {
		return
	}
	usedSlots[slot] = sessionName
	slotByName[sessionName] = slot
}

func nextAvailablePoolSlot(nextSlot int, usedSlots map[int]string) int {
	for usedSlots[nextSlot] != "" {
		nextSlot++
	}
	return nextSlot
}

func syncDesiredPoolTemplateSlots(
	store beads.Store,
	names []string,
	slotByName map[string]int,
	openBeads []beads.Bead,
	indexBySessionName map[string]int,
	now time.Time,
	stderr io.Writer,
) []beads.Bead {
	for _, sn := range names {
		idx, ok := indexBySessionName[sn]
		if !ok || idx < 0 || idx >= len(openBeads) {
			continue
		}
		bead, changed := syncDesiredPoolSlotBead(store, openBeads[idx], strconv.Itoa(slotByName[sn]), now, stderr)
		if changed {
			openBeads[idx] = bead
		}
	}
	return openBeads
}

func syncDesiredPoolSlotBead(store beads.Store, bead beads.Bead, wantSlot string, now time.Time, stderr io.Writer) (beads.Bead, bool) {
	batch := desiredPoolSlotMetadata(bead, wantSlot)
	if len(batch) == 0 {
		return bead, false
	}
	batch["synced_at"] = now.Format("2006-01-02T15:04:05Z07:00")
	if setMetaBatch(store, bead.ID, batch, stderr) != nil {
		return bead, false
	}
	if bead.Metadata == nil {
		bead.Metadata = make(map[string]string, len(batch))
	}
	for key, value := range batch {
		bead.Metadata[key] = value
	}
	return bead, true
}

func desiredPoolSlotMetadata(bead beads.Bead, wantSlot string) map[string]string {
	batch := make(map[string]string, 2)
	if bead.Metadata[poolManagedMetadataKey] != boolMetadata(true) {
		batch[poolManagedMetadataKey] = boolMetadata(true)
	}
	if bead.Metadata["pool_slot"] != wantSlot {
		batch["pool_slot"] = wantSlot
	}
	return batch
}

// configuredSessionNames builds the set of controller-owned configured session
// names from the config, including suspended entries. Used to distinguish
// "orphaned" (no longer controller-owned) from "suspended" (still configured,
// just not currently runnable).
//
// Dynamic pool instances are controller-owned only when present in desired
// state. We intentionally do not treat legacy base-template pool session names
// as configured, or stale beads from the pre-slot naming scheme can keep a
// qualified alias pinned and block real pool workers from waking.
//
// Non-pool chat sessions are only controller-owned when declared via
// [[named_session]]. Plain templates are not included here.
func configuredSessionNames(cfg *config.City, cityName string, store beads.Store) map[string]bool {
	sessionBeads, err := loadSessionBeadSnapshot(store)
	if err != nil {
		sessionBeads = nil
	}
	return configuredSessionNamesWithSnapshot(cfg, cityName, sessionBeads)
}

func configuredSessionNamesWithSnapshot(cfg *config.City, cityName string, sessionBeads *sessionBeadSnapshot) map[string]bool {
	names := make(map[string]bool, len(cfg.Agents)+len(cfg.NamedSessions))

	for i := range cfg.NamedSessions {
		identity := cfg.NamedSessions[i].QualifiedName()
		if identity == "" {
			continue
		}
		runtimeName := config.NamedSessionRuntimeName(cityName, cfg.Workspace, identity)
		if sessionBeads != nil {
			if spec, ok := findNamedSessionSpec(cfg, cityName, identity); ok {
				if b, ok := findCanonicalNamedSessionBead(sessionBeads, spec); ok {
					if sn := strings.TrimSpace(b.Metadata["session_name"]); sn != "" {
						names[sn] = true
					}
				}
			}
		}
		names[runtimeName] = true
	}

	return names
}

// setMeta wraps store.SetMetadata with error logging. Returns the error
// so callers can abort dependent writes (e.g., skip config_hash on failure).
func setMeta(store beads.Store, id, key, value string, stderr io.Writer) error {
	if err := store.SetMetadata(id, key, value); err != nil {
		fmt.Fprintf(stderr, "session beads: setting %s on %s: %v\n", key, id, err) //nolint:errcheck
		return err
	}
	return nil
}

func setMetaBatch(store beads.Store, id string, batch map[string]string, stderr io.Writer) error {
	if len(batch) == 0 {
		return nil
	}
	if err := store.SetMetadataBatch(id, batch); err != nil {
		fmt.Fprintf(stderr, "session beads: setting metadata on %s: %v\n", id, err) //nolint:errcheck
		return err
	}
	return nil
}

// reapStaleSessionBeads closes session beads that are stuck in the creating
// state past the startup grace period — sessions whose tmux process never
// completed startup, so they are guaranteed not to hold work claims (claim
// is the first thing a worker does after startup).
//
// Sessions that completed startup (state=active, awake, etc.) are NEVER reaped
// here even if their tmux session has died: they may hold in_progress claims,
// and reaping would orphan that work without a way for the reconciler to
// recover via the assignee-keyed wake path. The session lifecycle reconciler
// is responsible for restarting completed-but-dead session beads so the
// original assignee resumes its work.
//
// This prevents infinite retry loops for stuck-creating sessions while
// preserving claim continuity across tmux death+restart for active ones.
//
// Returns the number of beads reaped.
func reapStaleSessionBeads(
	store beads.Store,
	sp runtime.Provider,
	dt *drainTracker,
	clk clock.Clock,
	stderr io.Writer,
) int {
	if store == nil || sp == nil {
		return 0
	}
	open, err := loadSessionBeads(store)
	if err != nil {
		fmt.Fprintf(stderr, "reapStaleSessionBeads: %v\n", err) //nolint:errcheck
		return 0
	}
	now := clk.Now()
	reaped := 0
	for _, b := range open {
		sn, ok := staleSessionBeadName(b, dt, sp, now)
		if !ok {
			continue
		}
		if closeBead(store, b.ID, "stale-session", now.UTC(), stderr) {
			fmt.Fprintf(stderr, "WARN: reconciler: reaped stuck-creating session bead %s — tmux session %q not found\n", b.ID, sn) //nolint:errcheck
			reaped++
		}
	}
	return reaped
}

func staleSessionBeadName(b beads.Bead, dt *drainTracker, sp runtime.Provider, now time.Time) (string, bool) {
	sn := b.Metadata["session_name"]
	if sn == "" {
		return "", false
	}
	// Only reap beads stuck in the creating state after their one-shot
	// pending_create_claim has already been cleared. The pending create
	// claim is authoritative across the lifecycle model: it keeps an
	// in-flight or partially-healed start eligible for retry even when
	// the bead's cached state has already moved past creating.
	state := strings.TrimSpace(b.Metadata["state"])
	pendingCreate := strings.TrimSpace(b.Metadata["pending_create_claim"]) == "true"
	if state != "creating" || pendingCreate {
		return "", false
	}
	// Don't reap beads with an active drain — the drainTracker is managing
	// their lifecycle and the tmux session may have just died as part of
	// the drain sequence.
	if staleSessionBeadBlocked(b, dt, sp, sn) {
		return "", false
	}
	// Startup grace: don't reap beads younger than the creating-state
	// timeout. Zero CreatedAt means unknown age — skip conservatively.
	if b.CreatedAt.IsZero() || now.Sub(b.CreatedAt) < staleCreatingStateTimeout {
		return "", false
	}
	return sn, true
}

func staleSessionBeadBlocked(b beads.Bead, dt *drainTracker, sp runtime.Provider, sessionName string) bool {
	// Don't reap beads with an active drain. Configured named-session beads
	// are also controller-owned identities, and a live runtime session is
	// never stale.
	if dt != nil && dt.get(b.ID) != nil {
		return true
	}
	return isNamedSessionBead(b) || sp.IsRunning(sessionName)
}

// closeBead sets final metadata on a session bead and closes it.
// This completes the bead's lifecycle record. The close_reason distinguishes
// why the bead was closed (e.g., "orphaned", "suspended").
//
// Follows the commit-signal pattern: metadata is written first, and Close
// is only called if all writes succeed. If any write fails, the bead stays
// open so the next tick retries the entire sequence.
//
// Ownership checks live in closeSessionBeadIfUnassigned, which can see the
// full cross-store, multi-identifier assignment picture. closeBead remains
// the low-level metadata+close helper used once a caller has already decided
// the bead is safe to retire (or the close reason is unrelated to work
// ownership, such as failed-create cleanup).
func closeBead(store beads.Store, id, reason string, now time.Time, stderr io.Writer) bool {
	if setMetaBatch(store, id, session.ClosePatch(now, reason), stderr) != nil {
		return false
	}
	if err := store.Close(id); err != nil {
		fmt.Fprintf(stderr, "session beads: closing %s: %v\n", id, err) //nolint:errcheck
		return false
	}
	return true
}

// resolveAgentTemplate returns the config agent template name for a given
// agent name. For non-pool agents, this is the agent's QualifiedName.
// For pool instances like "worker-3", this is the template "worker".
func resolveAgentTemplate(agentName string, cfg *config.City) string {
	if cfg == nil {
		return agentName
	}
	// Direct match: template identity without an instance suffix.
	for _, a := range cfg.Agents {
		if a.QualifiedName() == agentName {
			return a.QualifiedName()
		}
	}
	// Pool instance: name matches "{template}-{slot}".
	for _, a := range cfg.Agents {
		qn := a.QualifiedName()
		if a.SupportsInstanceExpansion() && strings.HasPrefix(agentName, qn+"-") {
			suffix := agentName[len(qn)+1:]
			if _, err := strconv.Atoi(suffix); err == nil {
				return qn
			}
		}
	}
	return agentName // fallback: treat agent name as template
}

// resolvePoolSlot extracts the pool slot number from a pool instance name.
// Handles both current "<template>-<n>" and legacy "<template>-gc-<n>" naming.
// Returns 0 for non-pool agents or if template doesn't match.
func resolvePoolSlot(agentName, template string) int {
	if !strings.HasPrefix(agentName, template+"-") {
		return 0
	}
	suffix := agentName[len(template)+1:]
	if slot, err := strconv.Atoi(suffix); err == nil {
		return slot
	}
	// Legacy pool naming: <template>-gc-<n>
	if strings.HasPrefix(suffix, "gc-") {
		slot, _ := strconv.Atoi(suffix[3:])
		return slot
	}
	return 0
}
