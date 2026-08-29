package main

import (
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/session"
)

type sessionModelDoctorCheck struct {
	cfg      *config.City
	cityPath string
	newStore func(string) (beads.Store, error)
}

func (c *sessionModelDoctorCheck) Name() string { return "session-model" }

func (c *sessionModelDoctorCheck) CanFix() bool { return false }

func (c *sessionModelDoctorCheck) Fix(_ *doctor.CheckContext) error { return nil }

func (c *sessionModelDoctorCheck) Run(_ *doctor.CheckContext) *doctor.CheckResult {
	r := &doctor.CheckResult{Name: c.Name(), Status: doctor.StatusOK, Message: "session ownership is consistent"}
	if c == nil || c.newStore == nil {
		return r
	}
	store, err := c.newStore(c.cityPath)
	if err != nil {
		r.Status = doctor.StatusWarning
		r.Message = fmt.Sprintf("session model diagnostics skipped: %v", err)
		return r
	}
	all, err := store.List(beads.ListQuery{AllowScan: true, IncludeClosed: true, Sort: beads.SortCreatedAsc})
	if err != nil {
		r.Status = doctor.StatusWarning
		r.Message = fmt.Sprintf("session model diagnostics skipped: %v", err)
		return r
	}

	snapshot := collectSessionModelSnapshot(all)
	findings := sessionModelWorkFindings(c, snapshot)
	findings = append(findings, sessionModelConflictFindings(c, snapshot.all)...)

	if len(findings) == 0 {
		return r
	}
	r.Status = doctor.StatusWarning
	r.Message = fmt.Sprintf("%d session model finding(s)", len(findings))
	r.Details = findings
	return r
}

type sessionModelSnapshot struct {
	all                     []beads.Bead
	sessionByID             map[string]beads.Bead
	openSessionAlias        map[string][]beads.Bead
	openSessionAliasHistory map[string][]beads.Bead
	openSessionName         map[string][]beads.Bead
}

func collectSessionModelSnapshot(all []beads.Bead) sessionModelSnapshot {
	snapshot := sessionModelSnapshot{
		all:                     all,
		sessionByID:             make(map[string]beads.Bead),
		openSessionAlias:        make(map[string][]beads.Bead),
		openSessionAliasHistory: make(map[string][]beads.Bead),
		openSessionName:         make(map[string][]beads.Bead),
	}
	for _, b := range all {
		if !session.IsSessionBeadOrRepairable(b) {
			continue
		}
		snapshot.sessionByID[b.ID] = b
		if b.Status == "closed" {
			continue
		}
		if alias := strings.TrimSpace(b.Metadata["alias"]); alias != "" {
			snapshot.openSessionAlias[alias] = append(snapshot.openSessionAlias[alias], b)
		}
		for _, alias := range session.AliasHistory(b.Metadata) {
			snapshot.openSessionAliasHistory[alias] = append(snapshot.openSessionAliasHistory[alias], b)
		}
		if sn := strings.TrimSpace(b.Metadata["session_name"]); sn != "" {
			snapshot.openSessionName[sn] = append(snapshot.openSessionName[sn], b)
		}
	}
	return snapshot
}

func sessionModelWorkFindings(c *sessionModelDoctorCheck, snapshot sessionModelSnapshot) []string {
	var findings []string
	for _, b := range snapshot.all {
		if session.IsSessionBeadOrRepairable(b) || b.Status == "closed" {
			continue
		}
		if finding := sessionModelAssigneeFinding(c, snapshot, b); finding != "" {
			findings = append(findings, finding)
		}
		if finding := sessionModelRouteFinding(c, b); finding != "" {
			findings = append(findings, finding)
		}
	}
	return findings
}

func sessionModelAssigneeFinding(c *sessionModelDoctorCheck, snapshot sessionModelSnapshot, b beads.Bead) string {
	assignee := strings.TrimSpace(b.Assignee)
	if assignee == "" {
		return ""
	}
	if owner, ok := snapshot.sessionByID[assignee]; ok {
		return sessionModelOwnerFinding(owner, b.ID, assignee)
	}
	if looksLikeSessionBeadID(assignee) {
		return fmt.Sprintf("missing-bead-owner: %s is assigned to missing session bead %s", b.ID, assignee)
	}
	return sessionModelLegacyAssigneeFinding(c, snapshot, b.ID, assignee)
}

func sessionModelOwnerFinding(owner beads.Bead, beadID, assignee string) string {
	if owner.Status == "closed" {
		return fmt.Sprintf("closed-bead-owner: %s is assigned to closed session bead %s", beadID, assignee)
	}
	if isRetiredSessionModelOwner(owner) {
		return fmt.Sprintf("retired-bead-owner: %s is assigned to retired session bead %s", beadID, assignee)
	}
	return ""
}

func sessionModelLegacyAssigneeFinding(c *sessionModelDoctorCheck, snapshot sessionModelSnapshot, beadID, assignee string) string {
	matches := legacySessionTokenMatches(assignee, snapshot.openSessionAlias, snapshot.openSessionName)
	if len(matches) > 1 {
		return fmt.Sprintf("ambiguous-legacy-session-token: %s assignee %q matches %d open sessions", beadID, assignee, len(matches))
	}
	if len(matches) == 0 && config.FindAgent(c.cfg, assignee) != nil {
		return fmt.Sprintf("legacy-token-matches-config-only: %s assignee %q matches config but no session", beadID, assignee)
	}
	if len(matches) == 0 {
		historical := legacySessionTokenMatches(assignee, snapshot.openSessionAliasHistory, nil)
		if len(historical) > 0 {
			return fmt.Sprintf("historical-alias-owner: %s assignee %q matches retired session alias on %s; update to bead ID/current alias", beadID, assignee, historical[0].ID)
		}
	}
	return ""
}

func sessionModelRouteFinding(c *sessionModelDoctorCheck, b beads.Bead) string {
	routedTo := strings.TrimSpace(b.Metadata["gc.routed_to"])
	if routedTo == "" || config.FindAgent(c.cfg, routedTo) != nil {
		return ""
	}
	cityName := config.EffectiveCityName(c.cfg, "")
	if _, ok, _ := resolveNamedSessionSpecForConfigTarget(c.cfg, cityName, routedTo, currentRigContext(c.cfg)); ok {
		return ""
	}
	return fmt.Sprintf("stale-routed-config: %s routes to missing config target %q", b.ID, routedTo)
}

func sessionModelConflictFindings(c *sessionModelDoctorCheck, all []beads.Bead) []string {
	cityName := config.EffectiveCityName(c.cfg, "")
	var findings []string
	for _, b := range all {
		if b.Status == "closed" || !session.IsSessionBeadOrRepairable(b) {
			continue
		}
		if spec, found, err := findConflictingNamedSessionSpecForBead(c.cfg, cityName, b); err == nil && found {
			findings = append(findings, fmt.Sprintf("configured-named-conflict: session bead %s blocks named session %q", b.ID, spec.Identity))
		}
	}
	return findings
}

func isRetiredSessionModelOwner(b beads.Bead) bool {
	return session.LifecycleIdentityReleased(b.Status, b.Metadata)
}

func looksLikeSessionBeadID(s string) bool {
	return strings.HasPrefix(s, "gc-") || strings.HasPrefix(s, "bd-") || strings.HasPrefix(s, "mc-")
}

func legacySessionTokenMatches(token string, byAlias, bySessionName map[string][]beads.Bead) []beads.Bead {
	seen := make(map[string]bool)
	var out []beads.Bead
	for _, b := range byAlias[token] {
		if !seen[b.ID] {
			out = append(out, b)
			seen[b.ID] = true
		}
	}
	for _, b := range bySessionName[token] {
		if !seen[b.ID] {
			out = append(out, b)
			seen[b.ID] = true
		}
	}
	return out
}
