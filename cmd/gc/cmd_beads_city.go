package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/spf13/cobra"
)

type cityEndpointOptions struct {
	External        bool
	Host            string
	Port            string
	User            string
	AdoptUnverified bool
	DryRun          bool
}

type cityRigEndpointPlan struct {
	Rig     config.Rig
	Current contract.ConfigState
	Target  contract.ConfigState
	Update  bool
}

type cityEndpointPlan struct {
	tomlCfg      config.City
	currentState contract.ConfigState
	targetState  contract.ConfigState
	rigs         []cityRigEndpointPlan
}

type managedCityEndpointStop struct {
	script string
	env    []string
}

var verifyCityExternalEndpoint = newHook(verifyExternalDoltEndpoint)

func newBeadsCityCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "city",
		Short: "Manage canonical city endpoint topology",
		Long: `Manage the canonical city endpoint topology for bd-backed beads stores.

Use use-managed to make the city GC-managed again. Use use-external to pin the
city to an external Dolt endpoint and rewrite inherited rig mirrors.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Fprintln(stderr, "gc beads city: missing subcommand (use-managed, use-external)") //nolint:errcheck
			} else {
				fmt.Fprintf(stderr, "gc beads city: unknown subcommand %q\n", args[0]) //nolint:errcheck
			}
			return errExit
		},
	}
	cmd.AddCommand(
		newBeadsCityUseManagedCmd(stdout, stderr),
		newBeadsCityUseExternalCmd(stdout, stderr),
	)
	return cmd
}

func newBeadsCityUseManagedCmd(stdout, stderr io.Writer) *cobra.Command {
	var opts cityEndpointOptions
	cmd := &cobra.Command{
		Use:   "use-managed",
		Short: "Set the city endpoint to GC-managed",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdBeadsCityUseManaged(opts, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show the canonical changes without writing files")
	return cmd
}

func newBeadsCityUseExternalCmd(stdout, stderr io.Writer) *cobra.Command {
	var opts cityEndpointOptions
	opts.External = true
	cmd := &cobra.Command{
		Use:   "use-external",
		Short: "Set the city endpoint to an external Dolt server",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdBeadsCityUseExternal(opts, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.Host, "host", "", "external Dolt host")
	cmd.Flags().StringVar(&opts.Port, "port", "", "external Dolt port")
	cmd.Flags().StringVar(&opts.User, "user", "", "external Dolt user")
	cmd.Flags().BoolVar(&opts.AdoptUnverified, "adopt-unverified", false, "record the endpoint without live validation")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show the canonical changes without writing files")
	return cmd
}

func cmdBeadsCityUseManaged(opts cityEndpointOptions, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc beads city use-managed: %v\n", err) //nolint:errcheck
		return 1
	}
	return doBeadsCityEndpoint(fsys.OSFS{}, cityPath, opts, stdout, stderr)
}

func cmdBeadsCityUseExternal(opts cityEndpointOptions, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc beads city use-external: %v\n", err) //nolint:errcheck
		return 1
	}
	return doBeadsCityEndpoint(fsys.OSFS{}, cityPath, opts, stdout, stderr)
}

//nolint:unparam // FS seam is intentional for command tests
func doBeadsCityEndpoint(fs fsys.FS, cityPath string, opts cityEndpointOptions, stdout, stderr io.Writer) int {
	name := cityEndpointCommandName(opts)
	plan, err := loadCityEndpointRequest(fs, cityPath, opts, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err) //nolint:errcheck
		return 1
	}

	if opts.DryRun {
		printCityEndpointDryRun(stdout, plan.currentState, plan.targetState, plan.rigs)
		return 0
	}

	if err := validateCityEndpointPlan(cityPath, opts, &plan); err != nil {
		fmt.Fprintf(stderr, "%s: validate external endpoint: %v\n", name, err)                                      //nolint:errcheck
		fmt.Fprintf(stderr, "%s: rerun with --adopt-unverified to record this endpoint without validation\n", name) //nolint:errcheck
		return 1
	}

	managedStop, err := prepareManagedCityEndpointStop(cityPath, plan.currentState, plan.targetState)
	if err != nil {
		fmt.Fprintf(stderr, "%s: materialize managed provider: %v\n", name, err) //nolint:errcheck
		return 1
	}

	snapshots, err := snapshotCityTopologyFiles(fs, cityPath, plan.rigs)
	if err != nil {
		fmt.Fprintf(stderr, "%s: snapshot canonical files: %v\n", name, err) //nolint:errcheck
		return 1
	}
	if action, err := applyCityEndpointFiles(fs, cityPath, plan); err != nil {
		writeCityEndpointRollbackError(fs, stderr, snapshots, name, action, err)
		return 1
	}

	if err := stopManagedCityEndpoint(cityPath, managedStop); err != nil {
		action := "stopping managed local provider"
		if managedStop.script == "" {
			action = "clearing managed runtime state"
		}
		writeCityEndpointRollbackError(fs, stderr, snapshots, name, action, err)
		return 1
	}

	printCityEndpointResult(stdout, plan.targetState, plan.rigs)
	return 0
}

func loadCityEndpointRequest(fs fsys.FS, cityPath string, opts cityEndpointOptions, stderr io.Writer) (cityEndpointPlan, error) {
	if err := validateCityEndpointRequest(cityPath, opts); err != nil {
		return cityEndpointPlan{}, err
	}
	return loadCityEndpointPlan(fs, cityPath, opts, stderr)
}

func validateCityEndpointRequest(cityPath string, opts cityEndpointOptions) error {
	if err := validateCityEndpointOptions(opts); err != nil {
		return err
	}
	if !cityUsesBdStoreContract(cityPath) {
		return fmt.Errorf("only supported for bd-backed beads providers")
	}
	return nil
}

func loadCityEndpointPlan(fs fsys.FS, cityPath string, opts cityEndpointOptions, stderr io.Writer) (cityEndpointPlan, error) {
	rawCfg, err := loadCityConfigForEditFS(fs, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return cityEndpointPlan{}, fmt.Errorf("loading config: %w", err)
	}
	cfg, err := loadCityConfigFS(fs, filepath.Join(cityPath, "city.toml"), stderr)
	if err != nil {
		return cityEndpointPlan{}, fmt.Errorf("loading expanded config: %w", err)
	}
	tomlCfg := *rawCfg
	tomlCfg.Rigs = append([]config.Rig(nil), rawCfg.Rigs...)
	resolveRigPaths(cityPath, cfg.Rigs)
	currentState, err := resolveOwnerCityConfigState(cityPath, cfg)
	if err != nil {
		return cityEndpointPlan{}, err
	}
	targetState := requestedCityEndpointState(cfg, currentState, opts)
	rigs, err := planCityRigEndpointUpdates(cityPath, cfg.Rigs, currentState, targetState)
	if err != nil {
		return cityEndpointPlan{}, err
	}
	return cityEndpointPlan{tomlCfg: tomlCfg, currentState: currentState, targetState: targetState, rigs: rigs}, nil
}

func validateCityEndpointPlan(cityPath string, opts cityEndpointOptions, plan *cityEndpointPlan) error {
	if !opts.External || opts.AdoptUnverified {
		return nil
	}
	if err := validateCityExternalEndpointChange(cityPath, plan.targetState, plan.rigs); err != nil {
		return err
	}
	plan.targetState.EndpointStatus = contract.EndpointStatusVerified
	for i := range plan.rigs {
		if plan.rigs[i].Update {
			plan.rigs[i].Target.EndpointStatus = contract.EndpointStatusVerified
		}
	}
	return nil
}

func prepareManagedCityEndpointStop(cityPath string, currentState, targetState contract.ConfigState) (managedCityEndpointStop, error) {
	if currentState.EndpointOrigin != contract.EndpointOriginManagedCity || targetState.EndpointOrigin != contract.EndpointOriginCityCanonical {
		return managedCityEndpointStop{}, nil
	}
	provider := beadsProvider(cityPath)
	if !strings.HasPrefix(provider, "exec:") || !providerUsesBdStoreContract(provider) {
		return managedCityEndpointStop{}, nil
	}
	stop := managedCityEndpointStop{script: strings.TrimPrefix(provider, "exec:")}
	configuredProvider := configuredBeadsProviderValue(cityPath)
	if (configuredProvider == "" || configuredProvider == "bd") && execProviderBase(provider) == "gc-beads-bd" {
		if err := MaterializeBuiltinPacks(cityPath); err != nil {
			return managedCityEndpointStop{}, err
		}
		stop.script = gcBeadsBdScriptPath(cityPath)
	}
	stop.env = append([]string(nil), providerLifecycleProcessEnv(cityPath, provider)...)
	return stop, nil
}

func applyCityEndpointFiles(fs fsys.FS, cityPath string, plan cityEndpointPlan) (string, error) {
	if err := ensureCanonicalScopeMetadataIfPresent(fs, cityPath); err != nil {
		return "canonicalizing metadata", err
	}
	if err := ensureCanonicalScopeConfig(fs, cityPath, plan.targetState); err != nil {
		return "writing canonical config", err
	}
	for _, rig := range plan.rigs {
		if !rig.Update {
			continue
		}
		if err := ensureCanonicalScopeMetadataIfPresent(fs, rig.Rig.Path); err != nil {
			return "canonicalizing inherited rig metadata", err
		}
		if err := ensureCanonicalScopeConfig(fs, rig.Rig.Path, rig.Target); err != nil {
			return "writing inherited rig config", err
		}
	}
	if err := syncCityEndpointCompatConfig(fs, cityPath, filepath.Join(cityPath, "city.toml"), &plan.tomlCfg, plan.targetState, plan.rigs); err != nil {
		return "writing legacy city.toml endpoint config", err
	}
	if err := syncCityManagedPortArtifacts(fs, cityPath, plan.targetState, plan.rigs); err != nil {
		return "syncing managed port artifacts", err
	}
	return "", nil
}

func stopManagedCityEndpoint(cityPath string, stop managedCityEndpointStop) error {
	if stop.script != "" {
		if err := runProviderOpWithEnv(stop.script, stop.env, "stop"); err != nil {
			return err
		}
	}
	if stop.script == "" {
		return nil
	}
	return clearManagedDoltRuntimeStateIfOwned(cityPath)
}

func cityEndpointCommandName(opts cityEndpointOptions) string {
	if opts.External {
		return "gc beads city use-external"
	}
	return "gc beads city use-managed"
}

func validateExplicitExternalHost(host string) error {
	host = strings.TrimSpace(host)
	switch strings.Trim(host, "[]") {
	case "0.0.0.0", "::":
		return fmt.Errorf("invalid --host %q: use a concrete host, not a bind address", host)
	default:
		return nil
	}
}

func validateCityEndpointOptions(opts cityEndpointOptions) error {
	if !opts.External {
		return validateManagedCityEndpointOptions(opts)
	}
	return validateExternalCityEndpointOptions(opts)
}

// validateManagedCityEndpointOptions validates use-managed flags.
func validateManagedCityEndpointOptions(opts cityEndpointOptions) error {
	if strings.TrimSpace(opts.Host) != "" || strings.TrimSpace(opts.Port) != "" || strings.TrimSpace(opts.User) != "" {
		return fmt.Errorf("use-managed does not accept --host, --port, or --user")
	}
	if opts.AdoptUnverified {
		return fmt.Errorf("--adopt-unverified is only valid with use-external")
	}
	return nil
}

// validateExternalCityEndpointOptions validates use-external flags.
func validateExternalCityEndpointOptions(opts cityEndpointOptions) error {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		return fmt.Errorf("use-external requires --host")
	}
	if err := validateExplicitExternalHost(host); err != nil {
		return err
	}
	port := strings.TrimSpace(opts.Port)
	if port == "" {
		return fmt.Errorf("use-external requires --port")
	}
	value, err := strconv.Atoi(port)
	if err != nil || value <= 0 {
		return fmt.Errorf("invalid --port %q", port)
	}
	return nil
}

func requestedCityEndpointState(cfg *config.City, currentState contract.ConfigState, opts cityEndpointOptions) contract.ConfigState {
	prefix := config.EffectiveHQPrefix(cfg)
	if !opts.External {
		return contract.ConfigState{
			IssuePrefix:    prefix,
			EndpointOrigin: contract.EndpointOriginManagedCity,
			EndpointStatus: contract.EndpointStatusVerified,
		}
	}
	user := strings.TrimSpace(opts.User)
	if user == "" && currentState.EndpointOrigin == contract.EndpointOriginCityCanonical {
		user = strings.TrimSpace(currentState.DoltUser)
	}
	state := contract.ConfigState{
		IssuePrefix:    prefix,
		EndpointOrigin: contract.EndpointOriginCityCanonical,
		EndpointStatus: contract.EndpointStatusVerified,
		DoltHost:       strings.TrimSpace(opts.Host),
		DoltPort:       strings.TrimSpace(opts.Port),
		DoltUser:       user,
	}
	if opts.AdoptUnverified {
		state.EndpointStatus = contract.EndpointStatusUnverified
	}
	return state
}

func planCityRigEndpointUpdates(cityPath string, rigs []config.Rig, currentCityState, targetCityState contract.ConfigState) ([]cityRigEndpointPlan, error) {
	plans := make([]cityRigEndpointPlan, 0, len(rigs))
	for i := range rigs {
		current, err := resolveOwnerRigConfigState(cityPath, rigs[i], currentCityState)
		if err != nil {
			return nil, err
		}
		plan := cityRigEndpointPlan{Rig: rigs[i], Current: current, Target: current}
		if current.EndpointOrigin == contract.EndpointOriginExplicit {
			plans = append(plans, plan)
			continue
		}

		plan.Current = inheritedRigDoltConfigState(rigs[i].Path, rigs[i].EffectivePrefix(), currentCityState)
		plan.Target = inheritedRigDoltConfigState(rigs[i].Path, rigs[i].EffectivePrefix(), targetCityState)
		plan.Update = true
		plans = append(plans, plan)
	}
	return plans, nil
}

func validateCityExternalEndpointChange(cityPath string, targetState contract.ConfigState, plans []cityRigEndpointPlan) error {
	if err := verifyCityExternalEndpoint.v(targetState, cityPath, cityPath); err != nil {
		return fmt.Errorf("city scope: %w", err)
	}
	for _, plan := range plans {
		if !plan.Update {
			continue
		}
		if err := verifyCityExternalEndpoint.v(plan.Target, plan.Rig.Path, cityPath); err != nil {
			return fmt.Errorf("rig %s: %w", plan.Rig.Name, err)
		}
	}
	return nil
}

func snapshotCityTopologyFiles(fs fsys.FS, cityPath string, plans []cityRigEndpointPlan) ([]fileSnapshot, error) {
	snapshots := make([]fileSnapshot, 0, len(plans)+3)
	cityToml, err := snapshotOptionalFile(fs, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, cityToml)
	siteToml, err := snapshotOptionalFile(fs, config.SiteBindingPath(cityPath))
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, siteToml)
	citySnapshots, err := snapshotRigCanonicalFiles(fs, cityPath)
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, citySnapshots...)
	for _, plan := range plans {
		if !plan.Update {
			continue
		}
		rigSnapshots, err := snapshotRigCanonicalFiles(fs, plan.Rig.Path)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, rigSnapshots...)
	}
	portSnapshots, err := snapshotCityManagedPortFiles(fs, cityPath, plans)
	if err != nil {
		return nil, err
	}
	snapshots = append(snapshots, portSnapshots...)
	return snapshots, nil
}

func snapshotCityManagedPortFiles(fs fsys.FS, cityPath string, plans []cityRigEndpointPlan) ([]fileSnapshot, error) {
	seen := map[string]struct{}{}
	paths := []string{filepath.Join(cityPath, ".beads", "dolt-server.port")}
	for _, plan := range plans {
		paths = append(paths, filepath.Join(plan.Rig.Path, ".beads", "dolt-server.port"))
	}
	snapshots := make([]fileSnapshot, 0, len(paths))
	for _, path := range paths {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		snap, err := snapshotOptionalFile(fs, path)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snap)
	}
	return snapshots, nil
}

func syncCityEndpointCompatConfig(fs fsys.FS, cityPath, tomlPath string, cfg *config.City, targetState contract.ConfigState, plans []cityRigEndpointPlan) error {
	changed, err := syncCityDoltCompat(cfg, targetState)
	if err != nil {
		return err
	}
	if syncCityRigCompat(cityPath, cfg, plans) {
		changed = true
	}
	if !changed {
		return nil
	}
	return writeCityConfigForEditFS(fs, tomlPath, cfg)
}

func syncCityDoltCompat(cfg *config.City, targetState contract.ConfigState) (bool, error) {
	if targetState.EndpointOrigin != contract.EndpointOriginCityCanonical {
		if cfg.Dolt.Host == "" && cfg.Dolt.Port == 0 {
			return false, nil
		}
		cfg.Dolt = config.DoltConfig{}
		return true, nil
	}
	host := strings.TrimSpace(targetState.DoltHost)
	port, err := strconv.Atoi(strings.TrimSpace(targetState.DoltPort))
	if err != nil {
		return false, fmt.Errorf("invalid canonical city endpoint port %q: %w", targetState.DoltPort, err)
	}
	changed := false
	if cfg.Dolt.Host != host {
		cfg.Dolt.Host = host
		changed = true
	}
	if cfg.Dolt.Port != port {
		cfg.Dolt.Port = port
		changed = true
	}
	return changed, nil
}

func syncCityRigCompat(cityPath string, cfg *config.City, plans []cityRigEndpointPlan) bool {
	changed := false
	for i := range cfg.Rigs {
		rigPath := cfg.Rigs[i].Path
		if !filepath.IsAbs(rigPath) {
			rigPath = filepath.Join(cityPath, rigPath)
		}
		if syncCityRigCompatEntry(&cfg.Rigs[i], rigPath, plans) {
			changed = true
		}
	}
	return changed
}

func syncCityRigCompatEntry(rig *config.Rig, rigPath string, plans []cityRigEndpointPlan) bool {
	for _, plan := range plans {
		if !plan.Update || !samePath(rigPath, plan.Rig.Path) {
			continue
		}
		host := strings.TrimSpace(plan.Target.DoltHost)
		port := strings.TrimSpace(plan.Target.DoltPort)
		changed := rig.DoltHost != host || rig.DoltPort != port
		rig.DoltHost = host
		rig.DoltPort = port
		return changed
	}
	return false
}

func syncCityManagedPortArtifacts(fs fsys.FS, cityPath string, cityState contract.ConfigState, plans []cityRigEndpointPlan) error {
	managedPort := managedCityEndpointPort(cityPath, cityState)
	if managedPort != "" {
		if err := writeDoltPortFileStrict(fs, cityPath, managedPort); err != nil {
			return err
		}
	} else if err := removeDoltPortFileStrict(cityPath); err != nil {
		return err
	}
	for _, plan := range plans {
		if err := syncCityRigPortArtifact(fs, plan, managedPort); err != nil {
			return err
		}
	}
	return nil
}

func managedCityEndpointPort(cityPath string, cityState contract.ConfigState) string {
	if cityState.EndpointOrigin != contract.EndpointOriginManagedCity {
		return ""
	}
	port, err := readManagedRuntimePublishedPort(cityPath)
	if err != nil {
		return ""
	}
	return port
}

func syncCityRigPortArtifact(fs fsys.FS, plan cityRigEndpointPlan, managedPort string) error {
	if managedPort != "" && plan.Update && plan.Target.EndpointOrigin == contract.EndpointOriginInheritedCity {
		return writeDoltPortFileStrict(fs, plan.Rig.Path, managedPort)
	}
	return removeDoltPortFileStrict(plan.Rig.Path)
}

func printCityEndpointDryRun(stdout io.Writer, current, target contract.ConfigState, plans []cityRigEndpointPlan) {
	fmt.Fprintln(stdout, "WOULD UPDATE: city endpoint")                                                            //nolint:errcheck
	fmt.Fprintf(stdout, "  city: %s -> %s\n", describeRigEndpointState(current), describeRigEndpointState(target)) //nolint:errcheck
	fmt.Fprintf(stdout, "  file: %s\n", filepath.Join(".beads", "config.yaml"))                                    //nolint:errcheck
	for _, plan := range plans {
		if !plan.Update {
			continue
		}
		fmt.Fprintf(stdout, "  rig %s: %s -> %s\n", plan.Rig.Name, describeRigEndpointState(plan.Current), describeRigEndpointState(plan.Target)) //nolint:errcheck
	}
}

func printCityEndpointResult(stdout io.Writer, state contract.ConfigState, plans []cityRigEndpointPlan) {
	fmt.Fprintln(stdout, "UPDATED: city endpoint")                        //nolint:errcheck
	fmt.Fprintf(stdout, "  state: %s\n", describeRigEndpointState(state)) //nolint:errcheck
	updated := 0
	for _, plan := range plans {
		if plan.Update {
			updated++
		}
	}
	fmt.Fprintf(stdout, "  inherited rigs updated: %d\n", updated) //nolint:errcheck
	next := cityEndpointFollowupCommand(state)
	if next == "" {
		fmt.Fprintln(stdout, "  next: none") //nolint:errcheck
	} else {
		fmt.Fprintf(stdout, "  next: %s\n", next) //nolint:errcheck
	}
}

func cityEndpointFollowupCommand(state contract.ConfigState) string {
	if state.EndpointOrigin != contract.EndpointOriginCityCanonical || state.EndpointStatus != contract.EndpointStatusUnverified {
		return ""
	}
	parts := []string{"gc beads city use-external", "--host", state.DoltHost, "--port", state.DoltPort}
	if user := strings.TrimSpace(state.DoltUser); user != "" {
		parts = append(parts, "--user", user)
	}
	return strings.Join(parts, " ")
}

func writeCityEndpointRollbackError(fs fsys.FS, stderr io.Writer, snapshots []fileSnapshot, name, action string, cause error) {
	if restoreErr := restoreSnapshots(fs, snapshots); restoreErr != nil {
		fmt.Fprintf(stderr, "%s: %s: %v (rollback failed: %v)\n", name, action, cause, restoreErr) //nolint:errcheck
		return
	}
	fmt.Fprintf(stderr, "%s: %s: %v\n", name, action, cause) //nolint:errcheck
}
