package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/telemetry"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
	"github.com/gastownhall/gascity/internal/workspacesvc"
	"github.com/spf13/cobra"
)

func startupSessionName(cityName, agentName, sessionTemplate string) string {
	return agent.SessionNameFor(cityName, agentName, sessionTemplate)
}

func standaloneBuildAgentsFnWithSessionBeads(
	cityName, cityPath string,
	beaconTime time.Time,
	stderr io.Writer,
) func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult {
	return func(
		c *config.City,
		currentSP runtime.Provider,
		store beads.Store,
		rigStores map[string]beads.Store,
		sessionBeads *sessionBeadSnapshot,
		trace *sessionReconcilerTraceCycle,
	) DesiredStateResult {
		return buildDesiredStateWithSessionBeads(desiredStateBuildRequest{
			cityName: cityName, cityPath: cityPath, beaconTime: beaconTime,
			cfg: c, sp: currentSP, store: store, rigStores: rigStores,
			sessionBeads: sessionBeads, trace: trace, stderr: stderr,
		})
	}
}

// computeSuspendedNames builds a set of session names for agents marked
// suspended in the config or belonging to suspended rigs. Also includes
// all agents when the city itself is suspended (workspace.suspended).
// Used by the reconciler to distinguish suspended agents from true orphans
// during Phase 2 cleanup.
func computeSuspendedNames(cfg *config.City, cityName, cityPath string) map[string]bool {
	st := cfg.Workspace.SessionTemplate
	if cfg.Workspace.Suspended {
		return allSuspendedSessionNames(cfg.Agents, cityName, st)
	}
	names := individuallySuspendedSessionNames(cfg.Agents, cityName, st)
	addSuspendedRigSessionNames(names, cfg, cityName, cityPath, st)
	return names
}

func allSuspendedSessionNames(agents []config.Agent, cityName, sessionTemplate string) map[string]bool {
	names := make(map[string]bool, len(agents))
	for _, a := range agents {
		names[startupSessionName(cityName, a.QualifiedName(), sessionTemplate)] = true
	}
	return names
}

func individuallySuspendedSessionNames(agents []config.Agent, cityName, sessionTemplate string) map[string]bool {
	names := make(map[string]bool)
	for _, a := range agents {
		if !a.Suspended {
			continue
		}
		names[startupSessionName(cityName, a.QualifiedName(), sessionTemplate)] = true
	}
	return names
}

func addSuspendedRigSessionNames(names map[string]bool, cfg *config.City, cityName, cityPath, sessionTemplate string) {
	suspendedRigPaths := make(map[string]bool)
	for _, r := range cfg.Rigs {
		if r.Suspended {
			suspendedRigPaths[filepath.Clean(r.Path)] = true
		}
	}
	if len(suspendedRigPaths) == 0 {
		return
	}
	for _, a := range cfg.Agents {
		if a.Suspended || a.Dir == "" {
			continue // Already counted or no rig scope.
		}
		rigName := configuredRigName(cityPath, &a, cfg.Rigs)
		if rigName == "" || !suspendedRigPaths[filepath.Clean(rigRootForName(rigName, cfg.Rigs))] {
			continue
		}
		names[startupSessionName(cityName, a.QualifiedName(), sessionTemplate)] = true
	}
}

// computePoolSessions builds the set of ALL possible pool session names
// (1..max for bounded pools, currently running for unlimited) for every
// multi-instance pool agent in the config, mapped to the pool's drain
// timeout. Used to distinguish excess pool members (drain) from true orphans
// (kill) during reconciliation, and to enforce drain timeouts.
func computePoolSessions(cfg *config.City, cityName, _ string, sp runtime.Provider) map[string]time.Duration {
	ps := make(map[string]time.Duration)
	st := cfg.Workspace.SessionTemplate
	for _, a := range cfg.Agents {
		sp0 := scaleParamsFor(&a)
		if !a.SupportsInstanceExpansion() {
			continue
		}
		timeout := a.DrainTimeoutDuration()
		for _, qualifiedInstance := range discoverPoolInstances(a.Name, a.Dir, sp0, &a, cityName, st, sp) {
			ps[startupSessionName(cityName, qualifiedInstance, st)] = timeout
		}
	}
	return ps
}

// poolDeathInfo holds the pre-expanded on_death command and working
// directory for a pool instance.
type poolDeathInfo struct {
	Command string            // on_death shell command pre-expanded for the instance
	Dir     string            // working directory for bd commands
	Env     map[string]string // canonical runtime env for the agent scope
}

// computePoolDeathHandlers builds a map from session name to death handler
// for every pool instance (static for bounded pools, currently running for
// unlimited). Used to detect and handle pool deaths.
func computePoolDeathHandlers(cfg *config.City, cityName, cityPath string, sp runtime.Provider, stderr io.Writer) map[string]poolDeathInfo {
	handlers := make(map[string]poolDeathInfo)
	st := cfg.Workspace.SessionTemplate
	for _, a := range cfg.Agents {
		sp0 := scaleParamsFor(&a)
		if !a.SupportsInstanceExpansion() {
			continue
		}
		agentEnv := controllerQueryRuntimeEnv(cityPath, cfg, &a)
		for _, qualifiedInstance := range discoverPoolInstances(a.Name, a.Dir, sp0, &a, cityName, st, sp) {
			_, instanceName := config.ParseQualifiedName(qualifiedInstance)
			instance := deepCopyAgent(&a, instanceName, a.Dir)
			cmd := instance.EffectiveOnDeath()
			if cmd == "" {
				continue
			}
			cmd = expandAgentCommandTemplate(cityPath, cityName, &instance, cfg.Rigs, "on_death", cmd, stderr)
			dir := agentCommandDir(cityPath, &a, cfg.Rigs)
			sn := startupSessionName(cityName, qualifiedInstance, st)
			handlers[sn] = poolDeathInfo{Command: cmd, Dir: dir, Env: agentEnv}
		}
	}
	return handlers
}

// buildIdleTracker creates an idleTracker from the config, populating
// timeouts for agents that have idle_timeout set. Returns nil if no
// agents use idle timeout (disabled).
func buildIdleTracker(cfg *config.City, cityName, _ string, sp runtime.Provider) idleTracker {
	if !hasIdleTimeoutAgents(cfg.Agents) {
		return nil
	}
	it := newIdleTracker()
	var registeredAny bool
	for i := range cfg.Agents {
		if registerIdleTimeoutAgent(it, cfg, cityName, cfg.Workspace.SessionTemplate, sp, &cfg.Agents[i]) {
			registeredAny = true
		}
	}
	if !registeredAny {
		return nil
	}
	return it
}

func hasIdleTimeoutAgents(agents []config.Agent) bool {
	for _, a := range agents {
		if a.IdleTimeoutDuration() > 0 {
			return true
		}
	}
	return false
}

func registerIdleTimeoutAgent(it idleTracker, cfg *config.City, cityName, sessionTemplate string, sp runtime.Provider, a *config.Agent) bool {
	timeout := a.IdleTimeoutDuration()
	if timeout <= 0 {
		return false
	}
	registered := registerNamedSessionIdleTimeout(it, cfg, cityName, a, timeout)
	if named := config.FindNamedSession(cfg, a.QualifiedName()); named != nil && !a.SupportsInstanceExpansion() {
		return registered
	}
	if a.SupportsInstanceExpansion() {
		sp0 := scaleParamsFor(a)
		for _, qualifiedInstance := range discoverPoolInstances(a.Name, a.Dir, sp0, a, cityName, sessionTemplate, sp) {
			it.setTimeout(startupSessionName(cityName, qualifiedInstance, sessionTemplate), timeout)
			registered = true
		}
		return registered
	}
	it.setTimeout(startupSessionName(cityName, a.QualifiedName(), sessionTemplate), timeout)
	return true
}

func registerNamedSessionIdleTimeout(it idleTracker, cfg *config.City, cityName string, a *config.Agent, timeout time.Duration) bool {
	named := config.FindNamedSession(cfg, a.QualifiedName())
	if named == nil || named.ModeOrDefault() == "always" {
		return false
	}
	it.setTimeout(config.NamedSessionRuntimeName(cityName, cfg.Workspace, a.QualifiedName()), timeout)
	return true
}

func newStartCmd(stdout, stderr io.Writer) *cobra.Command {
	var foregroundMode bool
	cmd := &cobra.Command{
		Use:   "start [path]",
		Short: "Start the city under the machine-wide supervisor",
		Long: `Start the city under the machine-wide supervisor.

Requires an existing city bootstrapped by "gc init". Fetches remote
packs as needed, registers the city with the machine-wide supervisor,
ensures the supervisor is running, and triggers immediate reconciliation.
Use "gc supervisor run" for foreground operation.`,
		Example: `  gc start
  gc start ~/my-city
  gc start --dry-run
  gc supervisor run`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if doStart(args, foregroundMode, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&foregroundMode, "foreground", false,
		"run the legacy per-city controller loop")
	cmd.Flags().BoolVar(&foregroundMode, "controller", false,
		"alias for --foreground")
	cmd.Flags().MarkHidden("foreground") //nolint:errcheck // flag always exists
	cmd.Flags().MarkHidden("controller") //nolint:errcheck // flag always exists
	cmd.Flags().VarP(extraConfigFiles, "file", "f",
		"additional config files to layer (can be repeated)")
	bindBoolFlag(cmd.Flags(), noStrictMode, "no-strict", "",
		"disable strict config collision checking (strict is on by default)")
	cmd.Flags().MarkHidden("file")      //nolint:errcheck // flag always exists
	cmd.Flags().MarkHidden("no-strict") //nolint:errcheck // flag always exists
	bindBoolFlag(cmd.Flags(), dryRunMode, "dry-run", "n",
		"preview what agents would start without starting them")
	return cmd
}

func doStart(args []string, controllerMode bool, stdout, stderr io.Writer) int {
	return doStartWithNameOverride(args, controllerMode, stdout, stderr, "")
}

func doStartWithNameOverride(args []string, controllerMode bool, stdout, stderr io.Writer, nameOverride string) int {
	if controllerMode || dryRunMode.Get() {
		return doStartStandalone(args, controllerMode, stdout, stderr)
	}
	if startSupervisorFlagsRejected(stderr) {
		return 1
	}
	return startUnderSupervisor(args, stdout, stderr, nameOverride)
}

func startSupervisorFlagsRejected(stderr io.Writer) bool {
	if len(extraConfigFiles.Slice()) == 0 && !noStrictMode.Get() {
		return false
	}
	fmt.Fprintln(stderr, "gc start: --file and --no-strict only apply to the legacy standalone controller; use --foreground or remove those flags") //nolint:errcheck // best-effort stderr
	return true
}

func startUnderSupervisor(args []string, stdout, stderr io.Writer, nameOverride string) int {
	dir, err := resolveStartDir(args)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	cityPath, err := requireBootstrappedCity(dir)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := ensureCityScaffold(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc start: runtime scaffold: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if missing := checkHardDependencies(cityPath); len(missing) > 0 {
		fmt.Fprintf(stderr, "gc start: missing required dependencies:\n\n") //nolint:errcheck // best-effort stderr
		for _, dep := range missing {
			fmt.Fprintf(stderr, "  - %s", dep.name) //nolint:errcheck // best-effort stderr
			if dep.installHint != "" {
				fmt.Fprintf(stderr, "\n    Install: %s", dep.installHint) //nolint:errcheck // best-effort stderr
			}
			fmt.Fprintln(stderr) //nolint:errcheck // best-effort stderr
		}
		fmt.Fprintln(stderr)                                                               //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "gc start: install the missing dependencies, then try again") //nolint:errcheck // best-effort stderr
		return 1
	}
	if code := registerCityWithSupervisorNamed(cityPath, nameOverride, stdout, stderr, "gc start", true); code != 0 {
		return code
	}
	fmt.Fprintln(stdout, "City started under supervisor.") //nolint:errcheck // best-effort stdout
	return 0
}

func resolveStartDir(args []string) (string, error) {
	switch {
	case len(args) > 0:
		return filepath.Abs(args[0])
	case cityFlag.String() != "":
		return filepath.Abs(cityFlag.String())
	default:
		return os.Getwd()
	}
}

func requireBootstrappedCity(dir string) (string, error) {
	ctx, err := resolveContextFromPath(dir)
	if err != nil {
		absDir, absErr := filepath.Abs(dir)
		if absErr == nil {
			return "", fmt.Errorf("%w; run \"gc init %s\" first", err, absDir)
		}
		return "", fmt.Errorf("%w; run \"gc init\" first", err)
	}
	cityPath := ctx.CityPath
	if !citylayout.HasRuntimeRoot(cityPath) {
		return "", fmt.Errorf("city runtime not bootstrapped at %s; run \"gc init %s\" first", cityPath, cityPath)
	}
	return cityPath, nil
}

type standaloneStartContext struct {
	cityPath                    string
	cityName                    string
	cfg                         *config.City
	prov                        *config.Provenance
	sp                          runtime.Provider
	beaconTime                  time.Time
	buildAgents                 func(*config.City, runtime.Provider, beads.Store) DesiredStateResult
	buildAgentsWithSessionBeads func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult
	recorder                    events.Recorder
	eventProv                   events.Provider
}

func resolveStandaloneCity(args []string, controllerMode bool, stderr io.Writer) (string, int) {
	dir, err := resolveStartDir(args)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", 1
	}
	cityPath, err := requireBootstrappedCity(dir)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", 1
	}
	if controllerMode && standaloneCityRegistered(cityPath, stderr) {
		return "", 1
	}
	if err := ensureCityScaffold(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc start: runtime scaffold: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", 1
	}
	if err := ensureLegacyNamedPacksCached(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc start: fetching packs: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", 1
	}
	return cityPath, 0
}

func standaloneCityRegistered(cityPath string, stderr io.Writer) bool {
	_, registered, err := registeredCityEntry(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return true
	}
	if !registered {
		return false
	}
	fmt.Fprintf(stderr, "gc start: city is registered with the supervisor; run \"gc unregister %s\" before using --foreground\n", cityPath) //nolint:errcheck // best-effort stderr
	return true
}

func loadStandaloneConfig(cityPath string, stderr io.Writer) (*config.City, *config.Provenance, string, int) {
	cfg, prov, err := loadStartCityConfig(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err)                      //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "hint: run \"gc doctor\" for diagnostics") //nolint:errcheck // best-effort stderr
		return nil, nil, "", 1
	}
	applyFeatureFlags(cfg)
	if strictStartWarnings(prov.Warnings, stderr) {
		return nil, nil, "", 1
	}
	for _, warning := range prov.Warnings {
		fmt.Fprintf(stderr, "gc start: warning: %s\n", warning) //nolint:errcheck // best-effort stderr
	}
	if err := validateStandaloneConfig(cfg); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, nil, "", 1
	}
	return cfg, prov, loadedCityName(cfg, cityPath), 0
}

func strictStartWarnings(warnings []string, stderr io.Writer) bool {
	fatalWarnings, nonFatalWarnings := splitStrictConfigWarnings(warnings)
	if !strictMode.Get() || len(fatalWarnings) == 0 {
		return false
	}
	for _, warning := range fatalWarnings {
		fmt.Fprintf(stderr, "gc start: strict: %s\n", warning) //nolint:errcheck // best-effort stderr
	}
	for _, warning := range nonFatalWarnings {
		fmt.Fprintf(stderr, "gc start: warning: %s\n", warning) //nolint:errcheck // best-effort stderr
	}
	fmt.Fprintln(stderr, "gc start: use --no-strict to disable strict checking") //nolint:errcheck // best-effort stderr
	return true
}

func validateStandaloneConfig(cfg *config.City) error {
	if err := config.ValidateRigs(cfg.Rigs, config.EffectiveHQPrefix(cfg)); err != nil {
		return err
	}
	if err := config.ValidateServices(cfg.Services); err != nil {
		return err
	}
	return workspacesvc.ValidateRuntimeSupport(cfg.Services)
}

func prepareStandaloneInfrastructure(cityPath, cityName string, cfg *config.City, stderr io.Writer) int {
	ensureInitArtifacts(cityPath, stderr, "gc start")
	resolveRigPaths(cityPath, cfg.Rigs)
	if err := startBeadsLifecycle(cityPath, cityName, cfg, stderr); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err)                      //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "hint: run \"gc doctor\" for diagnostics") //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := healthBeadsProvider(cityPath); err != nil {
		fmt.Fprintf(stderr, "gc start: beads health check: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	materializeStandaloneFormulas(cityPath, cfg, stderr)
	return 0
}

func materializeStandaloneFormulas(cityPath string, cfg *config.City, stderr io.Writer) {
	if len(cfg.FormulaLayers.City) > 0 {
		if err := ResolveFormulas(cityPath, cfg.FormulaLayers.City); err != nil {
			fmt.Fprintf(stderr, "gc start: city formulas: %v\n", err) //nolint:errcheck // best-effort stderr
		}
	}
	for _, rig := range cfg.Rigs {
		layers := cfg.FormulaLayers.Rigs[rig.Name]
		if len(layers) == 0 {
			layers = cfg.FormulaLayers.City
		}
		if len(layers) == 0 {
			continue
		}
		if err := ResolveFormulas(rig.Path, layers); err != nil {
			fmt.Fprintf(stderr, "gc start: rig %q formulas: %v\n", rig.Name, err) //nolint:errcheck // best-effort stderr
		}
	}
	pruneLegacyConfiguredScripts(cityPath, cfg, func(scope string, err error) {
		fmt.Fprintf(stderr, "gc start: pruning legacy %s scripts: %v\n", scope, err) //nolint:errcheck // best-effort stderr
	})
}

func validateStandaloneMaterials(cityPath string, cfg *config.City, stderr io.Writer) int {
	if err := config.ValidateAgents(cfg.Agents); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := checkSkillCollisions(cfg, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	_ = runStage1SkillMaterialization(cityPath, cfg, stderr)
	if err := runStage1MCPProjection(cityPath, cfg, exec.LookPath, stderr); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return validateStandaloneHooks(cfg, stderr)
}

func validateStandaloneHooks(cfg *config.City, stderr io.Writer) int {
	if hooksList := cfg.Workspace.InstallAgentHooks; len(hooksList) > 0 {
		if err := hooks.Validate(hooksList); err != nil {
			fmt.Fprintf(stderr, "gc start: workspace: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}
	for _, agentCfg := range cfg.Agents {
		if len(agentCfg.InstallAgentHooks) == 0 {
			continue
		}
		if err := hooks.Validate(agentCfg.InstallAgentHooks); err != nil {
			fmt.Fprintf(stderr, "gc start: agent %q: %v\n", agentCfg.QualifiedName(), err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}
	return 0
}

func newStandaloneStartContext(cityPath, cityName string, cfg *config.City, prov *config.Provenance, stderr io.Writer) (*standaloneStartContext, int) {
	sp := newSessionProvider()
	beaconTime := time.Now()
	buildAgents := func(c *config.City, currentSP runtime.Provider, store beads.Store) DesiredStateResult {
		return buildDesiredState(cityName, cityPath, beaconTime, c, currentSP, store, stderr)
	}
	ctx := &standaloneStartContext{
		cityPath: cityPath, cityName: cityName, cfg: cfg, prov: prov, sp: sp,
		beaconTime: beaconTime, buildAgents: buildAgents,
		buildAgentsWithSessionBeads: standaloneBuildAgentsFnWithSessionBeads(cityName, cityPath, beaconTime, stderr),
		recorder:                    events.Discard,
	}
	if recorder, err := events.NewFileRecorder(filepath.Join(cityPath, ".gc", "events.jsonl"), stderr); err == nil {
		ctx.recorder = recorder
		ctx.eventProv = recorder
	}
	if err := checkAgentImages(sp, cfg.Agents, stderr); err != nil {
		fmt.Fprintf(stderr, "gc start: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, 1
	}
	return ctx, 0
}

// doStartStandalone boots an existing city in the legacy per-city mode.
// If a path is given, operates there; otherwise uses cwd. When controllerMode
// is true, enters a persistent reconciliation loop instead of one-shot start.
func doStartStandalone(args []string, controllerMode bool, stdout, stderr io.Writer) int {
	// Strict mode is on by default; --no-strict disables it.
	strictMode.SetBool(!noStrictMode.Get())
	cityPath, code := resolveStandaloneCity(args, controllerMode, stderr)
	if code != 0 {
		return code
	}
	cfg, prov, cityName, code := loadStandaloneConfig(cityPath, stderr)
	if code != 0 {
		return code
	}

	if code := prepareStandaloneInfrastructure(cityPath, cityName, cfg, stderr); code != 0 {
		return code
	}

	if code := validateStandaloneMaterials(cityPath, cfg, stderr); code != 0 {
		return code
	}

	startCtx, code := newStandaloneStartContext(cityPath, cityName, cfg, prov, stderr)
	if code != 0 {
		return code
	}

	// --dry-run: build agents and print preview without starting.
	if dryRunMode.Get() {
		agents := startCtx.buildAgents(cfg, startCtx.sp, nil)
		printDryRunPreview(agents.State, cfg, cityName, stdout)
		return 0
	}
	if controllerMode {
		return runStandaloneController(startCtx, stdout, stderr)
	}
	return runStandaloneOneShot(startCtx, stdout, stderr)
}

func runStandaloneController(startCtx *standaloneStartContext, stdout, stderr io.Writer) int {
	cfg := startCtx.cfg
	cityPath := startCtx.cityPath
	cityName := startCtx.cityName
	sp := startCtx.sp
	return runControllerWithParams(controllerRunParams{
		cityPath:  cityPath,
		tomlPath:  filepath.Join(cityPath, "city.toml"),
		cfg:       cfg,
		configRev: config.Revision(fsys.OSFS{}, startCtx.prov, cfg, cityPath),
		build: controllerRunBuild{
			buildFn:                 startCtx.buildAgents,
			buildFnWithSessionBeads: startCtx.buildAgentsWithSessionBeads,
		},
		runtime: controllerRunRuntime{
			sp:                sp,
			dops:              newDrainOps(sp),
			poolSessions:      computePoolSessions(cfg, cityName, cityPath, sp),
			poolDeathHandlers: computePoolDeathHandlers(cfg, cityName, cityPath, sp, stderr),
			watchTargets:      config.WatchTargets(startCtx.prov, cfg, cityPath),
			rec:               startCtx.recorder,
			eventProv:         startCtx.eventProv,
		},
		output: controllerRunOutput{stdout: stdout, stderr: stderr},
	})
}

type standaloneOneShotState struct {
	result          DesiredStateResult
	desiredState    map[string]TemplateParams
	configuredNames map[string]bool
	sessionBeads    *sessionBeadSnapshot
	open            []beads.Bead
}

func runStandaloneOneShot(startCtx *standaloneStartContext, stdout, stderr io.Writer) int {
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	enforceGCPermissions(startCtx.cityPath, stderr)
	runPoolOnBoot(startCtx.cfg, startCtx.cityPath, shellRunHook, stderr)
	store := openStandaloneStore(startCtx, stdout, stderr)
	rigStores := buildStandaloneRigStores(startCtx.cfg, startCtx.cityPath, stderr)
	state := prepareStandaloneOneShotState(startCtx, store, rigStores, stderr)
	runStandaloneReconcile(startCtx, sigCtx, store, rigStores, state, stdout, stderr)
	finishStandaloneOneShot(startCtx, store, rigStores, stdout, stderr)
	fmt.Fprintln(stdout, "City started.") //nolint:errcheck // best-effort stdout
	return 0
}

func openStandaloneStore(startCtx *standaloneStartContext, stdout, stderr io.Writer) beads.Store {
	store, err := openCityStoreAt(startCtx.cityPath)
	if err != nil {
		return beads.NewMemStore()
	}
	result, passed := runAdoptionBarrier(store, startCtx.sp, startCtx.cfg, startCtx.cityName, clock.Real{}, stderr, false)
	if result.Adopted > 0 {
		fmt.Fprintf(stdout, "Adopted %d running session(s) into bead store.\n", result.Adopted) //nolint:errcheck
	}
	if !passed && result.Skipped > 0 {
		fmt.Fprintf(stderr, "adoption barrier: %d session(s) failed bead creation\n", result.Skipped) //nolint:errcheck
	}
	return store
}

func prepareStandaloneOneShotState(startCtx *standaloneStartContext, store beads.Store, rigStores map[string]beads.Store, stderr io.Writer) standaloneOneShotState {
	state := buildAndSyncStandaloneState(startCtx, store, rigStores, loadStandaloneSessionBeads(store, stderr), stderr)
	released := releaseOrphanedPoolAssignments(store, startCtx.cfg, state.open, state.result.AssignedWorkBeads, state.result.AssignedWorkStores, rigStores)
	if len(released) == 0 {
		return state
	}
	for _, releasedBead := range released {
		fmt.Fprintf(stderr, "released orphaned pool work: %s\n", releasedBead.ID) //nolint:errcheck
	}
	return buildAndSyncStandaloneState(startCtx, store, rigStores, state.sessionBeads, stderr)
}

func loadStandaloneSessionBeads(store beads.Store, stderr io.Writer) *sessionBeadSnapshot {
	sessionBeads, err := loadSessionBeadSnapshot(store)
	if err != nil {
		fmt.Fprintf(stderr, "gc start: loading session beads: %v\n", err) //nolint:errcheck
		return nil
	}
	return sessionBeads
}

func buildAndSyncStandaloneState(startCtx *standaloneStartContext, store beads.Store, rigStores map[string]beads.Store, sessionBeads *sessionBeadSnapshot, stderr io.Writer) standaloneOneShotState {
	result := startCtx.buildAgentsWithSessionBeads(startCtx.cfg, startCtx.sp, store, rigStores, sessionBeads, nil)
	state := standaloneOneShotState{
		result:          result,
		desiredState:    result.State,
		sessionBeads:    sessionBeads,
		configuredNames: configuredSessionNamesWithSnapshot(startCtx.cfg, startCtx.cityName, sessionBeads),
	}
	_, state.sessionBeads = syncSessionBeadsWithSnapshotAndRigStores(sessionBeadSyncRequest{
		cityPath: startCtx.cityPath, store: store, rigStores: rigStores,
		desiredState: state.desiredState, sp: startCtx.sp, configuredNames: state.configuredNames,
		cfg: startCtx.cfg, clk: clock.Real{}, stderr: stderr, skipClose: true,
		sessionBeads: sessionBeads,
	})
	state.open = state.sessionBeads.Open()
	return state
}

func runStandaloneReconcile(startCtx *standaloneStartContext, sigCtx context.Context, store beads.Store, rigStores map[string]beads.Store, state standaloneOneShotState, stdout, stderr io.Writer) {
	poolDesired := PoolDesiredCounts(ComputePoolDesiredStates(startCtx.cfg, state.result.AssignedWorkBeads, state.open, state.result.ScaleCheckCounts))
	if poolDesired == nil {
		poolDesired = make(map[string]int)
	}
	mergeNamedSessionDemand(poolDesired, state.result.NamedSessionDemand, startCtx.cfg)
	runSessionReconciler(reconcileSessionRequest{
		inputs: reconcileSessionInputs{
			ctx: sigCtx, cityPath: startCtx.cityPath, sessions: state.open,
			desiredState: state.desiredState, configuredNames: state.configuredNames,
			assignedWorkBeads: state.result.AssignedWorkBeads, rigStores: rigStores,
			readyWaitSet: nil, poolDesired: poolDesired,
			storeQueryPartial: state.result.StoreQueryPartial, workSet: nil,
			cityName: startCtx.cityName,
		},
		services: reconcileSessionServices{
			cfg: startCtx.cfg, sp: startCtx.sp, store: store, dops: nil,
			dt: newDrainTracker(), it: nil, clk: clock.Real{}, rec: startCtx.recorder,
		},
		output: reconcileSessionOutput{
			startupTimeout:    startCtx.cfg.Session.StartupTimeoutDuration(),
			driftDrainTimeout: 0, stdout: stdout, stderr: stderr,
		},
	})
}

func finishStandaloneOneShot(startCtx *standaloneStartContext, store beads.Store, rigStores map[string]beads.Store, _ io.Writer, stderr io.Writer) {
	sessionBeads := loadStandaloneSessionBeads(store, stderr)
	buildAndSyncStandaloneState(startCtx, store, rigStores, sessionBeads, stderr)
}

func loadStartCityConfig(cityPath string) (*config.City, *config.Provenance, error) {
	return loadCityConfigWithBuiltinPacks(cityPath, extraConfigFiles.Slice()...)
}

// printDryRunPreview prints what agents would be started without starting them.
func printDryRunPreview(desiredState map[string]TemplateParams, cfg *config.City, cityName string, stdout io.Writer) {
	fmt.Fprintf(stdout, "Dry-run: %d agent(s) would start in city %q\n\n", len(desiredState), cityName) //nolint:errcheck // best-effort stdout

	if len(desiredState) == 0 {
		fmt.Fprintln(stdout, "  (no agents to start)") //nolint:errcheck // best-effort stdout
		return
	}

	sortedNames := make([]string, 0, len(desiredState))
	for sn := range desiredState {
		sortedNames = append(sortedNames, sn)
	}
	sort.Strings(sortedNames)
	for _, sn := range sortedNames {
		tp := desiredState[sn]
		fmt.Fprintf(stdout, "  %-30s  session=%s\n", tp.DisplayName(), sn) //nolint:errcheck // best-effort stdout
	}

	// Summary by suspension.
	var suspended int
	for _, a := range cfg.Agents {
		if a.Suspended {
			suspended++
		}
	}
	fmt.Fprintln(stdout) //nolint:errcheck // best-effort stdout
	if suspended > 0 {
		fmt.Fprintf(stdout, "  %d agent(s) suspended (not shown above)\n", suspended) //nolint:errcheck // best-effort stdout
	}
	fmt.Fprintln(stdout, "No side effects executed (--dry-run).") //nolint:errcheck // best-effort stdout
}

// settingsArgs returns "--settings <path>" to append to a Claude command
// if settings.json exists for this city. Uses the absolute city-root path so
// it resolves correctly regardless of the session's working directory. The K8s
// provider remaps city-root references to /workspace automatically.
// Returns empty string for non-Claude providers or if no settings file is present.
//
// Note: this uses Stat-level existence only. It does NOT verify the file is
// readable. Use settingsArgsIfReadable in best-effort fallback paths where
// pointing Claude at an unreadable file would be worse than no --settings.
func settingsArgs(cityPath, providerName string) string {
	if providerName != "claude" {
		return ""
	}
	settingsPath, _ := claudeSettingsSource(cityPath)
	if settingsPath == "" {
		return ""
	}
	return fmt.Sprintf("--settings %q", settingsPath)
}

// settingsArgsIfReadable is the stricter variant used by best-effort fallback
// paths (e.g. buildResumeCommand on projection failure). It returns "--settings
// <path>" only if the discovered file is actually readable — not just present.
// This prevents `gc session attach` from pointing Claude at a 0o000 or
// otherwise-unreadable .gc/settings.json that a failed projection could not
// repair this tick.
func settingsArgsIfReadable(cityPath, providerName string) string {
	if providerName != "claude" {
		return ""
	}
	settingsPath, _ := claudeSettingsSource(cityPath)
	if settingsPath == "" {
		return ""
	}
	if _, err := os.ReadFile(settingsPath); err != nil {
		return ""
	}
	return fmt.Sprintf("--settings %q", settingsPath)
}

func resolvedProviderLaunchFamily(resolved *config.ResolvedProvider) string {
	if resolved == nil {
		return ""
	}
	if family := strings.TrimSpace(resolved.BuiltinAncestor); family != "" {
		return family
	}
	return strings.TrimSpace(resolved.Name)
}

func resolvedProviderFamilyMetadata(resolved *config.ResolvedProvider) string {
	if resolved == nil {
		return ""
	}
	name := strings.TrimSpace(resolved.Name)
	if family := strings.TrimSpace(resolved.BuiltinAncestor); family != "" && family != name {
		return family
	}
	return ""
}

// ensureClaudeSettingsArgs projects managed Claude settings to
// .gc/settings.json (idempotent: no-op when bytes match) and returns the
// "--settings <path>" arg for the resolved Claude command. This is the
// single chokepoint that guarantees every Claude launch path — reconciler
// or session attach/submit — sees the projected file before settingsArgs
// probes for it. Returns empty string and nil error for non-Claude providers.
//
// Returns a non-nil error when projection fails. Strict callers
// (resolveTemplate) should propagate so that a malformed preferred override
// fails loudly at agent creation rather than silently running with stale
// bytes from a prior tick. Best-effort callers (buildResumeCommand) may
// choose to log-and-continue so a `gc session attach` still succeeds when
// projection is transiently broken.
//
// fs may be nil; in that case OSFS is used. stderr may be nil; in that
// case projection errors are only returned, not written.
func ensureClaudeSettingsArgs(fs fsys.FS, cityPath, providerName string, stderr io.Writer) (string, error) {
	if providerName != "claude" || cityPath == "" {
		return "", nil
	}
	if fs == nil {
		fs = fsys.OSFS{}
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := hooks.Install(fs, cityPath, cityPath, []string{"claude"}); err != nil {
		fmt.Fprintf(stderr, "claude hooks: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", fmt.Errorf("projecting Claude settings: %w", err)
	}
	return settingsArgs(cityPath, providerName), nil
}

func claudeSettingsSource(cityPath string) (src, rel string) {
	candidates := []struct {
		src string
		rel string
	}{
		{src: filepath.Join(cityPath, ".gc", "settings.json"), rel: path.Join(".gc", "settings.json")},
		{src: citylayout.ClaudeHookFilePath(cityPath), rel: path.Clean(strings.ReplaceAll(citylayout.ClaudeHookFile, string(filepath.Separator), "/"))},
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate.src); err == nil {
			return candidate.src, candidate.rel
		}
	}
	return "", ""
}

// stageHookFiles adds hook files to the copy_files list so container
// providers (K8s) can stage them into pods. Docker doesn't need this
// (bind-mount), but the extra entries are harmless.
//
// Claude's city-level .gc/settings.json is staged here because settingsArgs
// points --settings at the city-root path. All other provider hook files
// ship via the core pack overlay and flow through PackOverlayDirs staging,
// so they are not handled here.
func stageHookFiles(copyFiles []runtime.CopyEntry, cityPath, workDir string) []runtime.CopyEntry {
	// Compute the relative path from cityPath to workDir so that
	// container-side RelDst places files under the agent's WorkingDir
	// (/workspace/<relWorkDir>/), not always at /workspace/.
	// When workDir == cityPath, relWorkDir is "." and path.Join collapses it.
	relWorkDir := "."
	if workDir != cityPath {
		if r, err := filepath.Rel(cityPath, workDir); err == nil {
			relWorkDir = r
		}
	}

	// workDir-based hooks: gemini, codex, opencode, copilot, cursor, pi, omp.
	for _, rel := range []string{
		path.Join(".gemini", "settings.json"),
		path.Join(".codex", "hooks.json"),
		path.Join(".opencode", "plugins", "gascity.js"),
		path.Join(".github", "hooks", "gascity.json"),
		path.Join(".github", "copilot-instructions.md"),
		path.Join(".cursor", "hooks.json"),
		path.Join(".pi", "extensions", "gc-hooks.js"),
		path.Join(".omp", "hooks", "gc-hook.ts"),
	} {
		abs := filepath.Join(workDir, rel)
		if _, err := os.Stat(abs); err == nil {
			copyFiles = append(copyFiles, runtime.CopyEntry{
				Src: abs, RelDst: path.Join(relWorkDir, rel),
				Probed: true, ContentHash: runtime.HashPathContent(abs),
			})
		}
	}

	// Intentionally do not stage workDir/.claude/skills here. Stage-2 session
	// startup may materialize skills into that path after template resolve,
	// which would invalidate the pre-start CopyFiles hash and force a
	// config-drift drain loop. Skill changes are tracked via
	// FingerprintExtra["skills:*"] entries during template resolution.
	// cityDir-based hooks: claude (.gc/settings.json).
	// Skip if settingsArgs already added it.
	// These are city-root relative, so no relWorkDir prefix needed.
	settingsAbs, settingsRel := claudeSettingsSource(cityPath)
	if settingsAbs != "" {
		alreadyStaged := false
		for _, cf := range copyFiles {
			if cf.RelDst == settingsRel {
				alreadyStaged = true
				break
			}
		}
		if !alreadyStaged {
			copyFiles = append(copyFiles, runtime.CopyEntry{
				Src: settingsAbs, RelDst: settingsRel,
				Probed: true, ContentHash: runtime.HashPathContent(settingsAbs),
			})
		}
	}
	return copyFiles
}

// resolveAgentDirPath returns the absolute filesystem path for an agent dir
// spec. Empty dir defaults to cityPath. Relative paths resolve against
// cityPath. This helper is pure and does not create directories.
func resolveAgentDirPath(cityPath, dir string) string {
	if dir == "" {
		return cityPath
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cityPath, dir)
	}
	return dir
}

// resolveAgentDir returns the absolute working directory for an agent.
// Empty dir defaults to cityPath. Relative paths resolve against cityPath.
// Creates the directory if it doesn't exist.
func resolveAgentDir(cityPath, dir string) (string, error) {
	dir = resolveAgentDirPath(cityPath, dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating agent dir %q: %w", dir, err)
	}
	return dir, nil
}

func sessionSetupContextForAgent(cityPath, cityName, qualifiedName string, a *config.Agent, rigs []config.Rig) SessionSetupContext {
	ctx := workdirutil.PathContextForQualifiedName(cityPath, cityName, qualifiedName, *a, rigs)
	return SessionSetupContext{
		Agent:     qualifiedName,
		AgentBase: ctx.AgentBase,
		Rig:       ctx.Rig,
		RigRoot:   ctx.RigRoot,
		CityRoot:  cityPath,
		CityName:  cityName,
	}
}

func resolveConfiguredWorkDir(cityPath, cityName, qualifiedName string, a *config.Agent, rigs []config.Rig) (string, error) {
	if a == nil {
		return resolveAgentDir(cityPath, "")
	}
	if strings.TrimSpace(qualifiedName) == "" {
		qualifiedName = a.QualifiedName()
	}
	workDir, err := workdirutil.ResolveWorkDirPathStrict(cityPath, cityName, qualifiedName, *a, rigs)
	if err != nil {
		return "", err
	}
	return resolveAgentDir(cityPath, workDir)
}

// configuredRigName returns the rig associated with an agent, preferring the
// legacy dir-as-rig convention and falling back to path matching for inline
// configs that point directly at a rig path.
func configuredRigName(cityPath string, a *config.Agent, rigs []config.Rig) string {
	if a == nil || a.Dir == "" {
		return ""
	}
	return workdirutil.ConfiguredRigName(cityPath, *a, rigs)
}

// rigRootForName returns the configured rig root path.
func rigRootForName(rigName string, rigs []config.Rig) string {
	return workdirutil.RigRootForName(rigName, rigs)
}

// agentCommandDir returns the directory used for controller-side shell
// commands such as work_query, scale_check, on_boot, and on_death. These
// commands operate against the canonical rig repository, not an individual
// agent's isolated work_dir.
func agentCommandDir(cityPath string, a *config.Agent, rigs []config.Rig) string {
	if a == nil {
		return cityPath
	}
	if rigName := configuredRigName(cityPath, a, rigs); rigName != "" {
		if rigRoot := rigRootForName(rigName, rigs); rigRoot != "" {
			return resolveAgentDirPath(cityPath, rigRoot)
		}
	}
	if dir, err := resolveAgentDir(cityPath, a.Dir); err == nil {
		return dir
	}
	return resolveAgentDirPath(cityPath, a.Dir)
}

// passthroughEnv returns environment variables from the parent process that
// agent sessions should inherit. Agents need PATH to find tools (including gc),
// GC_BEADS/GC_DOLT so they use the same bead store as the parent,
// GC_DOLT_HOST/PORT/USER/PASSWORD so agents can connect to remote Dolt servers,
// and Claude auth/home context so managed sessions can launch reliably under
// shell and supervisor-driven flows.
func passthroughEnv() map[string]string {
	m := make(map[string]string)
	addBasePassthroughEnv(m)
	addLocalePassthroughEnv(m)
	addXDGPassthroughEnv(m)
	addCredentialPassthroughEnv(m)
	addTelemetryPassthroughEnv(m)
	clearClaudeNestingEnv(m)
	return m
}

func addBasePassthroughEnv(m map[string]string) {
	copyNonEmptyEnvKeys(m, []string{"PATH", "HOME", "USER", "LOGNAME", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN"})
}

func copyNonEmptyEnvKeys(m map[string]string, keys []string) {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			m[key] = value
		}
	}
}

func addLocalePassthroughEnv(m map[string]string) {
	copyNonEmptyEnvKeys(m, []string{"LANG", "LC_ALL", "LC_CTYPE"})
	if _, ok := m["LC_ALL"]; !ok {
		m["LC_ALL"] = ""
	}
	if _, ok := m["LC_CTYPE"]; !ok {
		m["LC_CTYPE"] = ""
	}
	if m["LANG"] == "" && m["LC_ALL"] == "" && m["LC_CTYPE"] == "" {
		m["LANG"] = "en_US.UTF-8"
	}
}

func addXDGPassthroughEnv(m map[string]string) {
	addXDGEnv(m, "XDG_CONFIG_HOME", ".config")
	addXDGEnv(m, "XDG_STATE_HOME", filepath.Join(".local", "state"))
}

func addXDGEnv(m map[string]string, key, suffix string) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		m[key] = value
		return
	}
	if home := os.Getenv("HOME"); home != "" {
		m[key] = filepath.Join(home, suffix)
	}
}

func addCredentialPassthroughEnv(m map[string]string) {
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok && value != "" && (strings.HasPrefix(key, "GC_") || isProviderCredentialEnv(key)) {
			m[key] = value
		}
	}
}

func addTelemetryPassthroughEnv(m map[string]string) {
	for key, value := range telemetry.OTELEnvMap() {
		m[key] = value
	}
}

func clearClaudeNestingEnv(m map[string]string) {
	m["CLAUDECODE"] = ""
	m["CLAUDE_CODE_ENTRYPOINT"] = ""
}

// expandEnvMap returns a copy of m with os.ExpandEnv applied to each value.
// This allows TOML-sourced env blocks to reference the controller's environment,
// e.g. DOLTHUB_TOKEN = "$DOLTHUB_TOKEN".
func expandEnvMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = os.ExpandEnv(v)
	}
	return out
}

// mergeEnv combines multiple env maps into one. Later maps override earlier
// ones for the same key. Returns nil if all inputs are empty.
func mergeEnv(maps ...map[string]string) map[string]string {
	size := 0
	for _, m := range maps {
		size += len(m)
	}
	if size == 0 {
		return nil
	}
	out := make(map[string]string, size)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// resolveRigForAgent returns the rig name for an agent based on its working
// directory. Returns empty string if the agent is not scoped to any rig.
// Paths are cleaned before comparison to handle trailing slashes and
// redundant separators.
func resolveRigForAgent(workDir string, rigs []config.Rig) string {
	cleanWork := filepath.Clean(workDir)
	for _, r := range rigs {
		if cleanWork == filepath.Clean(r.Path) {
			return r.Name
		}
	}
	return ""
}

// resolveOverlayDir resolves an overlay_dir path relative to cityPath.
// Returns the path unchanged if already absolute, or empty if not set.
func resolveOverlayDir(dir, cityPath string) string {
	if dir == "" || filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(cityPath, dir)
}

// imageChecker is implemented by session providers that support pre-checking
// container images (e.g., exec provider for Docker). Providers that don't
// support it simply don't implement this interface — checkAgentImages is a
// no-op for them.
type imageChecker interface {
	CheckImage(_ string) error
}

// checkAgentImages verifies that all unique container images referenced by
// agents exist locally. Called once before the reconcile loop to fail fast
// instead of discovering a missing image after N serial start timeouts.
// Returns nil if the provider doesn't support image checking.
func checkAgentImages(sp runtime.Provider, agents []config.Agent, _ io.Writer) error {
	ic, ok := sp.(imageChecker)
	if !ok {
		return nil
	}
	seen := make(map[string]bool)
	for _, a := range agents {
		img := a.Env["GC_DOCKER_IMAGE"]
		if img == "" || seen[img] {
			continue
		}
		seen[img] = true
		if err := ic.CheckImage(img); err != nil {
			return fmt.Errorf("image pre-check: %w", err)
		}
	}
	return nil
}

// countRunningPoolInstances counts how many pool instances are currently
// running for a given pool agent. For bounded pools, checks static names
// (1..max). For unlimited pools, discovers via prefix matching.
//
// Uses ListRunning with the city prefix for a single batch call instead
// of N individual IsRunning calls. For exec providers (K8s), this reduces
// N subprocess spawns to 1.
func countRunningPoolInstances(agentName, agentDir string, sp0 scaleParams, a *config.Agent, cityName, sessionTemplate string, sp runtime.Provider) int { //nolint:unparam // agentName varies in production use
	if sp0.Max < 0 {
		return countUnlimitedPoolInstances(agentName, agentDir, sp0, a, cityName, sessionTemplate, sp)
	}
	expected := expectedPoolSessionNames(agentName, agentDir, sp0.Max, a, cityName, sessionTemplate)
	running, err := sp.ListRunning("")
	if err != nil {
		return countExpectedPoolInstancesIndividually(expected, sp)
	}
	return countExpectedPoolInstances(running, expected)
}

func countUnlimitedPoolInstances(agentName, agentDir string, sp0 scaleParams, a *config.Agent, cityName, sessionTemplate string, sp runtime.Provider) int {
	instances := discoverPoolInstances(agentName, agentDir, sp0, a, cityName, sessionTemplate, sp)
	count := 0
	for _, qn := range instances {
		sn := sessionName(nil, cityName, qn, sessionTemplate)
		if running, err := workerSessionTargetRunningWithConfig("", nil, sp, nil, sn); err == nil && running {
			count++
		}
	}
	return count
}

func expectedPoolSessionNames(agentName, agentDir string, max int, a *config.Agent, cityName, sessionTemplate string) map[string]bool {
	expected := make(map[string]bool, max)
	for i := 1; i <= max; i++ {
		instanceName := poolInstanceName(agentName, i, a)
		qualifiedInstance := instanceName
		if agentDir != "" {
			qualifiedInstance = agentDir + "/" + instanceName
		}
		expected[sessionName(nil, cityName, qualifiedInstance, sessionTemplate)] = true
	}
	return expected
}

func countExpectedPoolInstancesIndividually(expected map[string]bool, sp runtime.Provider) int {
	count := 0
	for sn := range expected {
		if running, err := workerSessionTargetRunningWithConfig("", nil, sp, nil, sn); err == nil && running {
			count++
		}
	}
	return count
}

func countExpectedPoolInstances(running []string, expected map[string]bool) int {
	count := 0
	for _, name := range running {
		if expected[name] {
			count++
		}
	}
	return count
}

// buildFingerprintExtra builds the fpExtra map for an agent's fingerprint
// from its config. Returns nil if no extra fields are present.
//
// Note on pool.check omission: the default EffectiveScaleCheck string bakes
// the agent's QualifiedName into the shell expression. Different code paths
// in buildDesiredState resolve the same session bead with sometimes a base
// agent ("pool-name") and sometimes a deep-copied instance agent
// ("pool-name-1"), producing different pool.check strings and a different
// fingerprint for the same session bead on different ticks. The constant
// oscillation drives config-drift drain on every live pool/named session
// (minutes-into-work reaps — see gascity ga-00f). scale_check is a runtime
// probe for demand, not a behavioral-identity field; changes to ScaleCheck
// don't need to reap live sessions. pool.min / pool.max / depends_on /
// wake_mode continue to contribute since those are genuinely identity.
func buildFingerprintExtra(a *config.Agent) map[string]string {
	m := make(map[string]string)
	if a.MinActiveSessions != nil || a.MaxActiveSessions != nil || a.ScaleCheck != "" || a.DrainTimeout != "" {
		sp := scaleParamsFor(a)
		m["pool.min"] = strconv.Itoa(sp.Min)
		m["pool.max"] = strconv.Itoa(sp.Max)
	}
	if len(a.DependsOn) > 0 {
		m["depends_on"] = strings.Join(a.DependsOn, ",")
	}
	if a.WakeMode != "" && a.WakeMode != "resume" {
		m["wake_mode"] = a.WakeMode
	}
	if len(m) == 0 {
		return nil
	}
	return m
}
