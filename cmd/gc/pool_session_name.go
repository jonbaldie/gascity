package main

import (
	"log"
	"path"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

type releasedPoolAssignment struct {
	ID    string
	Index int
}

// PoolSessionName derives the tmux session name for a pool worker session.
// Format: {basename(template)}-{beadID} (e.g., "claude-mc-xyz").
// Named sessions with an alias use the alias instead.
func PoolSessionName(template, beadID string) string {
	base := path.Base(template)
	return agent.SanitizeQualifiedNameForSession(base) + "-" + beadID
}

// GCSweepSessionBeads closes open session beads that have no remaining
// open/in-progress work beads anywhere — primary store OR any attached
// rig store. Work-bead assignment is verified by a live cross-store
// query inside closeSessionBeadIfUnassigned, so the caller does not
// pass a work snapshot — that pattern was retired to prevent pre-close
// tick snapshots from poisoning close decisions. Returns the IDs of
// session beads that were closed.
func GCSweepSessionBeads(store beads.Store, rigStores map[string]beads.Store, sessionBeads []beads.Bead) []string {
	var closed []string
	for _, sb := range sessionBeads {
		if sb.Status == "closed" {
			continue
		}
		if !closeSessionBeadIfUnassigned(store, rigStores, sb, "gc_swept", time.Now().UTC(), nil) {
			continue
		}
		closed = append(closed, sb.ID)
	}
	return closed
}

// releaseOrphanedPoolAssignments reopens active pool-routed work whose
// assignee no longer maps to any open session bead. This also recovers
// pool-routed work left in_progress with no assignee, which cannot be claimed
// again until it is moved back to open.
func releaseOrphanedPoolAssignments(
	store beads.Store,
	cfg *config.City,
	openSessionBeads []beads.Bead,
	assignedWorkBeads []beads.Bead,
	assignedWorkStores []beads.Store,
	rigStores map[string]beads.Store,
) []releasedPoolAssignment {
	if !orphanedPoolReleaseInputsValid(store, cfg, assignedWorkBeads) {
		return nil
	}
	storeAware := len(assignedWorkStores) > 0
	logOrphanedPoolStoreMismatch(storeAware, len(assignedWorkBeads), assignedWorkStores)
	ctx := orphanedPoolReleaseContext{
		store:           store,
		cfg:             cfg,
		openIdentifiers: openPoolSessionIdentifiers(openSessionBeads),
		assignedStores:  assignedWorkStores,
		rigStores:       rigStores,
		storeAware:      storeAware,
	}
	var released []releasedPoolAssignment
	for i, wb := range assignedWorkBeads {
		if !ctx.isOrphaned(wb) || !ctx.releaseAt(i, wb) {
			continue
		}
		released = append(released, releasedPoolAssignment{ID: wb.ID, Index: i})
	}
	return released
}

func orphanedPoolReleaseInputsValid(store beads.Store, cfg *config.City, assignedWorkBeads []beads.Bead) bool {
	return store != nil && cfg != nil && len(assignedWorkBeads) > 0
}

func logOrphanedPoolStoreMismatch(storeAware bool, workCount int, assignedStores []beads.Store) {
	if storeAware && len(assignedStores) != workCount {
		log.Printf("releaseOrphanedPoolAssignments: assigned work/store length mismatch: work=%d stores=%d", workCount, len(assignedStores))
	}
}

func openPoolSessionIdentifiers(sessionBeads []beads.Bead) map[string]struct{} {
	identifiers := make(map[string]struct{}, len(sessionBeads)*3)
	for _, sb := range sessionBeads {
		if sb.Status == "closed" {
			continue
		}
		addPoolSessionIdentifier(identifiers, sb.ID)
		addPoolSessionIdentifier(identifiers, sb.Metadata["session_name"])
		addPoolSessionIdentifier(identifiers, sb.Metadata["configured_named_identity"])
	}
	return identifiers
}

func addPoolSessionIdentifier(identifiers map[string]struct{}, value string) {
	if identifier := strings.TrimSpace(value); identifier != "" {
		identifiers[identifier] = struct{}{}
	}
}

type orphanedPoolReleaseContext struct {
	store           beads.Store
	cfg             *config.City
	openIdentifiers map[string]struct{}
	assignedStores  []beads.Store
	rigStores       map[string]beads.Store
	storeAware      bool
}

func (ctx orphanedPoolReleaseContext) isOrphaned(wb beads.Bead) bool {
	if wb.Status != "open" && wb.Status != "in_progress" {
		return false
	}
	template := strings.TrimSpace(wb.Metadata["gc.routed_to"])
	if template == "" {
		return false
	}
	agentCfg := findAgentByTemplate(ctx.cfg, template)
	if agentCfg == nil || !agentCfg.SupportsGenericEphemeralSessions() {
		return false
	}
	assignee := strings.TrimSpace(wb.Assignee)
	if assignee == "" {
		return wb.Status == "in_progress"
	}
	if _, ok := ctx.openIdentifiers[assignee]; ok {
		return false
	}
	return !assigneePreservesNamedSessionRoute(ctx.cfg, template, assignee)
}

func (ctx orphanedPoolReleaseContext) releaseAt(index int, wb beads.Bead) bool {
	ownerStore := ctx.ownerStore(index, wb)
	if ownerStore == nil {
		return false
	}
	return releaseOrphanedPoolAssignment(ownerStore, wb.ID)
}

func (ctx orphanedPoolReleaseContext) ownerStore(index int, wb beads.Bead) beads.Store {
	if ctx.storeAware {
		if index >= len(ctx.assignedStores) || ctx.assignedStores[index] == nil {
			log.Printf("releaseOrphanedPoolAssignments: missing owner store for assigned work %q at index %d", wb.ID, index)
			return nil
		}
		return ctx.assignedStores[index]
	}
	return storeForPoolAssignment(ctx.cfg, ctx.store, ctx.rigStores, wb)
}

func storeForPoolAssignment(cfg *config.City, cityStore beads.Store, rigStores map[string]beads.Store, wb beads.Bead) beads.Store {
	if cfg == nil || len(rigStores) == 0 {
		return cityStore
	}
	if routed := strings.TrimSpace(wb.Metadata["gc.routed_to"]); routed != "" {
		if slash := strings.IndexByte(routed, '/'); slash > 0 {
			if store := rigStores[routed[:slash]]; store != nil {
				return store
			}
		}
	}
	idPrefix := beadIDPrefix(wb.ID)
	for _, rig := range cfg.Rigs {
		if idPrefix == rig.EffectivePrefix() {
			if store := rigStores[rig.Name]; store != nil {
				return store
			}
		}
	}
	return cityStore
}

func isRecoverableUnassignedInProgressPoolWork(cfg *config.City, wb beads.Bead) bool {
	if wb.Status != "in_progress" || strings.TrimSpace(wb.Assignee) != "" {
		return false
	}
	template := strings.TrimSpace(wb.Metadata["gc.routed_to"])
	if template == "" {
		return false
	}
	agentCfg := findAgentByTemplate(cfg, template)
	return agentCfg != nil && agentCfg.SupportsGenericEphemeralSessions()
}

func beadIDPrefix(id string) string {
	trimmed := strings.TrimSpace(id)
	if dash := strings.IndexByte(trimmed, '-'); dash > 0 {
		return trimmed[:dash]
	}
	return ""
}

func releaseOrphanedPoolAssignment(store beads.Store, id string) bool {
	if store == nil || id == "" {
		return false
	}
	opts := beads.UpdateOpts{
		Assignee: stringPtr(""),
		Status:   stringPtr("open"),
	}
	return store.Update(id, opts) == nil
}

func assigneePreservesNamedSessionRoute(cfg *config.City, template, assignee string) bool {
	if cfg == nil {
		return false
	}
	spec, ok := findNamedSessionSpecForAssignee(cfg, cfg.EffectiveCityName(), assignee)
	if !ok {
		return false
	}
	return namedSessionBackingTemplate(spec) == template
}

func stringPtr(s string) *string { return &s }
