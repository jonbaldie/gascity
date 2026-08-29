package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/spf13/cobra"
)

var (
	newDoctorDoltServerCheck    = newHook(doctor.NewDoltServerCheck)
	newDoctorRigDoltServerCheck = newHook(doctor.NewRigDoltServerCheck)
)

func newDoctorCmd(stdout, stderr io.Writer) *cobra.Command {
	var fix, verbose bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check workspace health",
		Long: `Run diagnostic health checks on the city workspace.

Checks city structure, config validity, binary dependencies (tmux, git,
bd, dolt), controller status, agent sessions, zombie/orphan sessions,
bead stores, Dolt server health, event log integrity, and per-rig
health. Use --fix to attempt automatic repairs.`,
		Example: `  gc doctor
  gc doctor --fix
  gc doctor --verbose`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if doDoctor(fix, verbose, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "attempt to fix issues automatically")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "show extra diagnostic details")
	return cmd
}

// doDoctor runs all health checks and prints results.
func doctorSkipsDoltChecks(cityPath string) bool {
	if os.Getenv("GC_DOLT") == "skip" {
		return true
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return !cityUsesBdStoreContract(cityPath)
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	return !workspaceUsesManagedBdStoreContract(cityPath, cfg.Rigs)
}

func workspaceNeedsCityDoltCheck(cityPath string, cfg *config.City) bool {
	if cfg == nil {
		return false
	}
	for _, rig := range cfg.Rigs {
		if !rigUsesManagedBdStoreContract(cityPath, rig) {
			continue
		}
		explicit, err := contract.ScopeUsesExplicitEndpoint(fsys.OSFS{}, cityPath, rig.Path)
		if err != nil || !explicit {
			return true
		}
	}
	return false
}

func managedDoltOpsCheckSkip(cityPath string, cfg *config.City, cfgErr error) bool {
	if os.Getenv("GC_DOLT") == "skip" {
		return true
	}
	return !doctor.ManagedLocalDoltChecksApplicableForConfig(cityPath, cfg, cfgErr)
}

type doltTopologyCheck struct {
	cityPath string
	cfg      *config.City
}

func newDoltTopologyCheck(cityPath string, cfg *config.City) *doltTopologyCheck {
	return &doltTopologyCheck{cityPath: cityPath, cfg: cfg}
}

func (c *doltTopologyCheck) Name() string { return "dolt-topology" }

func (c *doltTopologyCheck) Run(_ *doctor.CheckContext) *doctor.CheckResult {
	r := &doctor.CheckResult{Name: c.Name()}
	if c.cfg == nil || !workspaceUsesManagedBdStoreContract(c.cityPath, c.cfg.Rigs) {
		r.Status = doctor.StatusOK
		r.Message = "not using bd-backed Dolt topology"
		return r
	}
	if err := validateCanonicalCompatDoltDrift(c.cityPath, c.cfg); err != nil {
		r.Status = doctor.StatusError
		r.Message = fmt.Sprintf("canonical/compat Dolt drift: %v", err)
		r.FixHint = "reconcile canonical .beads config with deprecated city.toml Dolt settings"
		return r
	}
	r.Status = doctor.StatusOK
	r.Message = "canonical and deprecated Dolt endpoint config agree"
	return r
}

func (c *doltTopologyCheck) CanFix() bool { return false }

func (c *doltTopologyCheck) Fix(_ *doctor.CheckContext) error { return nil }

func doDoctor(fix, verbose bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc doctor: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	d := &doctor.Doctor{}
	ctx := &doctor.CheckContext{CityPath: cityPath, Verbose: verbose}
	registerDoctorCoreChecks(d)

	cfg, cfgErr := loadCityConfig(cityPath, stderr)
	registerDoctorConfigChecks(d, cityPath, cfg, cfgErr)
	registerDoctorPackCacheCheck(d, cityPath, cfg, cfgErr)
	registerDoctorInfrastructureChecks(d, cityPath)

	controllerRunning := doctor.IsControllerRunning(cityPath)
	d.Register(doctor.NewControllerCheck(cityPath, controllerRunning))
	registerDoctorSessionChecks(d, cityPath, cfg, cfgErr, controllerRunning)

	storeFactory := openStoreForCity(cityPath)
	registerDoctorDataChecks(d, cityPath, cfg, cfgErr, storeFactory)
	registerDoctorDoltChecks(d, cityPath, cfg, cfgErr)
	registerDoctorRigChecks(d, cityPath, cfg, cfgErr, storeFactory)
	d.Register(&doctor.WorktreeCheck{})
	registerDoctorPackChecks(d, cfg, cfgErr)

	report := d.Run(ctx, stdout, fix)
	doctor.PrintSummary(stdout, report)
	if report.Failed > 0 {
		return 1
	}
	return 0
}

func registerDoctorCoreChecks(d *doctor.Doctor) {
	// Core checks — always run.
	d.Register(&doctor.CityStructureCheck{})
	d.Register(&doctor.CityConfigCheck{})
	registerV2DeprecationChecks(d)
	d.Register(&doctor.ImplicitImportCacheCheck{})
	d.Register(&doctor.DeprecatedAttachmentFieldsCheck{})
}

func registerDoctorConfigChecks(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error) {
	// Load config for deeper checks. If it fails, core checks still report the
	// parse error.
	if cfgErr == nil {
		resolveRigPaths(cityPath, cfg.Rigs)
		if workspaceUsesManagedBdStoreContract(cityPath, cfg.Rigs) {
			d.Register(newDoltTopologyCheck(cityPath, cfg))
		}
		d.Register(doctor.NewConfigValidCheck(cfg))
		d.Register(doctor.NewConfigRefsCheck(cfg, cityPath))
		d.Register(doctor.NewBuiltinPackFamilyCheck(cfg, cityPath))
		d.Register(doctor.NewConfigSemanticsCheck(cfg, filepath.Join(cityPath, "city.toml")))
		d.Register(doctor.NewDurationRangeCheck(cfg))
		d.Register(doctor.NewSkillCollisionCheck(cfg, cityPath))
		d.Register(doctor.NewPoolWorkDirIsolationCheck(cfg, cityPath))
		d.Register(newMCPConfigDoctorCheck(cityPath, cfg, exec.LookPath))
		d.Register(newMCPSharedTargetDoctorCheck(cityPath, cfg, exec.LookPath))
	}
	if _, rawCfgErr := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(cityPath, "city.toml")); rawCfgErr == nil {
		d.Register(newImportStateDoctorCheck(cityPath))
	}
}

func registerDoctorPackCacheCheck(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error) {
	if cfgErr == nil && len(cfg.Packs) > 0 {
		d.Register(doctor.NewPackCacheCheck(cfg.Packs, cityPath))
	}
}

func registerDoctorInfrastructureChecks(d *doctor.Doctor, cityPath string) {
	// Infrastructure checks — universal dependencies. dolt/bd/flock are
	// checked by pack doctor scripts, which also verify versions and health.
	d.Register(doctor.NewBinaryCheck("tmux", "", exec.LookPath))
	d.Register(doctor.NewBinaryCheck("git", "", exec.LookPath))
	d.Register(doctor.NewBinaryCheck("jq", "", exec.LookPath))
	d.Register(doctor.NewBinaryCheck("pgrep", "", exec.LookPath))
	d.Register(doctor.NewBinaryCheck("lsof", "", exec.LookPath))
	if initNeedsBdTooling(cityPath) {
		d.Register(&doctor.BeadsRoleCheck{})
	}
}

func registerDoctorSessionChecks(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error, controllerRunning bool) {
	if cfgErr != nil || controllerRunning {
		return
	}
	cityName := loadedCityName(cfg, cityPath)
	st := cfg.Workspace.SessionTemplate
	sp := newSessionProvider()
	d.Register(doctor.NewAgentSessionsCheck(cfg, cityName, st, sp))
	d.Register(doctor.NewZombieSessionsCheck(cfg, cityName, st, sp))
	d.Register(doctor.NewOrphanSessionsCheck(cfg, cityName, st, sp))
}

func registerDoctorDataChecks(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error, storeFactory func(string) (beads.Store, error)) {
	if cfgErr != nil {
		return
	}
	d.Register(doctor.NewBDSplitStoreCheck(cityPath))
	d.Register(doctor.NewBeadsStoreCheck(cityPath, storeFactory))
	d.Register(&sessionModelDoctorCheck{cfg: cfg, cityPath: cityPath, newStore: storeFactory})
}

func registerDoctorDoltChecks(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error) {
	skipCityDoltCheck := os.Getenv("GC_DOLT") == "skip" || (!scopeUsesManagedBdStoreContract(cityPath, cityPath) && !workspaceNeedsCityDoltCheck(cityPath, cfg))
	d.Register(newDoctorDoltServerCheck.v(cityPath, skipCityDoltCheck))
	skipManagedDoltCheck := managedDoltOpsCheckSkip(cityPath, cfg, cfgErr)
	d.Register(doctor.NewDoltNomsSizeCheckForConfig(cityPath, skipManagedDoltCheck, cfg, cfgErr))
	d.Register(doctor.NewDoltConfigCheckForConfig(cityPath, skipManagedDoltCheck, cfg, cfgErr))
	d.Register(doctor.NewScopedDoltVersionCheckForConfig(cityPath, skipManagedDoltCheck, cfg, cfgErr))
	d.Register(&doctor.EventsLogCheck{})
	d.Register(doctor.NewEventLogSizeCheck())
	d.Register(doctor.NewCustomTypesCheck(cityPath, "city"))
	d.Register(doctor.NewIssuePrefixCheck(cityPath, "city"))
}

func registerDoctorRigChecks(d *doctor.Doctor, cityPath string, cfg *config.City, cfgErr error, storeFactory func(string) (beads.Store, error)) {
	if cfgErr != nil {
		return
	}
	for _, rig := range cfg.Rigs {
		if rig.Suspended || strings.TrimSpace(rig.Path) == "" {
			continue
		}
		d.Register(doctor.NewRigPathCheck(rig))
		d.Register(doctor.NewRigGitCheck(rig))
		d.Register(doctor.NewRigBDSplitStoreCheck(cityPath, rig))
		d.Register(doctor.NewRigBeadsCheck(cityPath, rig, storeFactory))
		d.Register(newDoctorRigDoltServerCheck.v(cityPath, rig, !rigUsesManagedBdStoreContract(cityPath, rig) || os.Getenv("GC_DOLT") == "skip"))
		d.Register(doctor.NewCustomTypesCheck(rig.Path, rig.Name))
		d.Register(doctor.NewIssuePrefixCheck(rig.Path, rig.Name))
	}
}

func registerDoctorPackChecks(d *doctor.Doctor, cfg *config.City, cfgErr error) {
	if cfgErr != nil {
		return
	}
	for _, entry := range cfg.PackDoctors {
		d.Register(&doctor.PackScriptCheck{
			CheckName: entry.PackName + ":" + entry.Name,
			Script:    entry.RunScript,
			FixScript: entry.FixScript,
			PackDir:   entry.PackDir,
			PackName:  entry.PackName,
		})
	}
}

// collectPackDirs returns all unique pack directories from the city
// config (both city-level and per-rig). Used to discover pack doctor checks.
func collectPackDirs(cfg *config.City) []string {
	seen := make(map[string]bool)
	var result []string
	for _, dir := range cfg.PackDirs {
		if !seen[dir] {
			seen[dir] = true
			result = append(result, dir)
		}
	}
	for _, dirs := range cfg.RigPackDirs {
		for _, dir := range dirs {
			if !seen[dir] {
				seen[dir] = true
				result = append(result, dir)
			}
		}
	}
	return result
}

// openStoreForCity creates a beads.Store factory rooted in the given city.
// Doctor uses this so rig stores outside the city tree still inherit the
// canonical city topology instead of guessing from the rig path.
func openStoreForCity(cityPath string) func(string) (beads.Store, error) {
	return func(dirPath string) (beads.Store, error) {
		return openStoreAtForCity(dirPath, cityPath)
	}
}
