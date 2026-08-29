package main

import (
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/runtime"
)

// agentBuildParams holds shared, per-city parameters for building agents.
// These are constant across all agents in a single buildDesiredState call.
type agentBuildParams struct {
	city      *config.City
	cityName  string
	cityPath  string
	workspace *config.Workspace
	agents    []config.Agent
	providers map[string]config.ProviderSpec
	fs        fsys.FS
	sp        runtime.Provider
	rigs      []config.Rig
	stderr    io.Writer
	// beadStore is the city-level bead store for session bead lookups.
	// When non-nil, session names are derived from bead IDs ("s-{beadID}")
	// instead of the legacy SessionNameFor function.
	beadStore beads.Store
	// sessionBeads caches the open session-bead snapshot for the current
	// desired-state build so per-agent resolution does not rescan the store.
	sessionBeads *sessionBeadSnapshot
	agentBuildState
}

type agentBuildState struct {
	lookPath              config.LookPathFunc
	sessionTemplate       string
	beaconTime            time.Time
	packDirs              []string
	packOverlayDirs       []string
	rigOverlayDirs        map[string][]string
	globalFragments       []string
	appendFragments       []string
	skillCatalog          *materialize.CityCatalog
	skillCatalogFromCache bool
	rigSkillCatalogs      map[string]*materialize.CityCatalog
	// rigSkillCatalogsFromCache reports which rig entries came from the
	// last-good cache rather than the current LoadCityCatalog result.
	rigSkillCatalogsFromCache map[string]bool
	// failedRigSkillCatalogs tracks rig scopes whose shared catalog
	// failed to load for this build. Agents in those rigs must not
	// fall back to the city catalog or they will inject stage-2 skill
	// hooks that reload the broken rig catalog and fail at runtime.
	failedRigSkillCatalogs map[string]bool
	beadNames              map[string]string
	// sessionProvider is cfg.Session.Provider (the city-level session
	// runtime selector). Used by skill materialization to decide stage-2
	// eligibility.
	sessionProvider string
}

// newAgentBuildParams constructs agentBuildParams from the common startup values.
func newAgentBuildParams(cityName, cityPath string, cfg *config.City, sp runtime.Provider, beaconTime time.Time, store beads.Store, stderr io.Writer) *agentBuildParams {
	params := baseAgentBuildParams(cityName, cityPath, cfg, sp, beaconTime, store, stderr)
	_ = params.sessionBeads
	loadAgentBuildSkillCatalogs(params, cityPath, cfg)
	return params
}

func baseAgentBuildParams(cityName, cityPath string, cfg *config.City, sp runtime.Provider, beaconTime time.Time, store beads.Store, stderr io.Writer) *agentBuildParams {
	params := &agentBuildParams{
		city:      cfg,
		cityName:  cityName,
		cityPath:  cityPath,
		workspace: &cfg.Workspace,
		agents:    append([]config.Agent(nil), cfg.Agents...),
		providers: cfg.Providers,
		fs:        fsys.OSFS{},
		sp:        sp,
		rigs:      cfg.Rigs,
		stderr:    stderr,
		beadStore: store,
		agentBuildState: agentBuildState{
			lookPath:        exec.LookPath,
			sessionTemplate: cfg.Workspace.SessionTemplate,
			beaconTime:      beaconTime,
			packDirs:        cfg.PackDirs,
			packOverlayDirs: cfg.PackOverlayDirs,
			rigOverlayDirs:  cfg.RigOverlayDirs,
			globalFragments: cfg.Workspace.GlobalFragments,
			appendFragments: mergeFragmentLists(cfg.AgentDefaults.AppendFragments, cfg.AgentsDefaults.AppendFragments),
			beadNames:       make(map[string]string),
			sessionProvider: cfg.Session.Provider,
		},
	}
	return params
}

func loadAgentBuildSkillCatalogs(params *agentBuildParams, cityPath string, cfg *config.City) {
	cityCatalog := loadSharedSkillCatalogWithFallback(cityPath, cfg, "")
	applySharedAgentCatalog(params, cityCatalog)
	for rigName := range cfg.RigPackSkills {
		loadRigAgentCatalog(params, cityPath, cfg, rigName)
	}
}

func applySharedAgentCatalog(params *agentBuildParams, cityCatalog sharedCatalogLoadResult) {
	if cityCatalog.Err != nil {
		if cityCatalog.Mode == sharedCatalogLoadCachedOnError {
			catCopy := cityCatalog.Catalog
			params.skillCatalog = &catCopy
			params.skillCatalogFromCache = true
			if params.stderr != nil {
				fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog %v (using cached catalog to avoid drift)\n", cityCatalog.Err) //nolint:errcheck // best-effort stderr
			}
			return
		}
		if params.stderr != nil {
			fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog %v (no cached catalog; skills will not contribute to fingerprints this tick)\n", cityCatalog.Err) //nolint:errcheck // best-effort stderr
		}
		return
	}
	catCopy := cityCatalog.Catalog
	params.skillCatalog = &catCopy
	if cityCatalog.Mode != sharedCatalogLoadCachedOnEmptyGrace {
		return
	}
	params.skillCatalogFromCache = true
	if params.stderr != nil {
		fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog returned empty while bootstrap skills were unavailable (using cached catalog to avoid drift)\n") //nolint:errcheck // best-effort stderr
	}
}

func loadRigAgentCatalog(params *agentBuildParams, cityPath string, cfg *config.City, rigName string) {
	rigCatalog := loadSharedSkillCatalogWithFallback(cityPath, cfg, rigName)
	if rigCatalog.Err != nil {
		applyRigCatalogError(params, rigName, rigCatalog)
		return
	}
	if params.rigSkillCatalogs == nil {
		params.rigSkillCatalogs = make(map[string]*materialize.CityCatalog)
	}
	catCopy := rigCatalog.Catalog
	params.rigSkillCatalogs[rigName] = &catCopy
	if rigCatalog.Mode != sharedCatalogLoadCachedOnEmptyGrace {
		return
	}
	if params.rigSkillCatalogsFromCache == nil {
		params.rigSkillCatalogsFromCache = make(map[string]bool)
	}
	params.rigSkillCatalogsFromCache[rigName] = true
	if params.stderr != nil {
		fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog rig %q returned empty while bootstrap skills were unavailable (using cached catalog to avoid drift)\n", rigName) //nolint:errcheck // best-effort stderr
	}
}

func applyRigCatalogError(params *agentBuildParams, rigName string, rigCatalog sharedCatalogLoadResult) {
	if rigCatalog.Mode == sharedCatalogLoadCachedOnError {
		if params.rigSkillCatalogs == nil {
			params.rigSkillCatalogs = make(map[string]*materialize.CityCatalog)
		}
		if params.rigSkillCatalogsFromCache == nil {
			params.rigSkillCatalogsFromCache = make(map[string]bool)
		}
		catCopy := rigCatalog.Catalog
		params.rigSkillCatalogs[rigName] = &catCopy
		params.rigSkillCatalogsFromCache[rigName] = true
		if params.stderr != nil {
			fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog rig %q %v (using cached catalog to avoid drift)\n", rigName, rigCatalog.Err) //nolint:errcheck // best-effort stderr
		}
		return
	}
	if params.failedRigSkillCatalogs == nil {
		params.failedRigSkillCatalogs = make(map[string]bool)
	}
	params.failedRigSkillCatalogs[rigName] = true
	if params.stderr != nil {
		fmt.Fprintf(params.stderr, "buildDesiredState: LoadCityCatalog rig %q %v (no cached catalog; skills will not contribute to fingerprints this tick)\n", rigName, rigCatalog.Err) //nolint:errcheck // best-effort stderr
	}
}

// effectiveOverlayDirs merges city-level and rig-level pack overlay dirs.
// City dirs come first (lower priority), then rig-specific dirs.
func effectiveOverlayDirs(cityDirs []string, rigDirs map[string][]string, rigName string) []string {
	rigSpecific := rigDirs[rigName]
	if len(rigSpecific) == 0 {
		return cityDirs
	}
	if len(cityDirs) == 0 {
		return rigSpecific
	}
	merged := make([]string, 0, len(cityDirs)+len(rigSpecific))
	merged = append(merged, cityDirs...)
	merged = append(merged, rigSpecific...)
	return merged
}

// templateNameFor returns the configuration template name for an agent.
// For pool instances, this is the original template name (PoolName).
// For regular agents, it's the qualified name.
func templateNameFor(cfgAgent *config.Agent, qualifiedName string) string {
	if cfgAgent.PoolName != "" {
		return cfgAgent.PoolName
	}
	return qualifiedName
}
