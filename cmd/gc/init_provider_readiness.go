package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doltversion"
	"github.com/gastownhall/gascity/internal/fsys"
)

var (
	initProbeProvidersReadiness = newHook(api.ProbeProviders)
	errInitProviderPreflight    = errors.New("provider readiness preflight failed")
)

type initFinalizeOptions struct {
	skipProviderReadiness bool
	showProgress          bool
	commandName           string
}

type initProviderTarget struct {
	RefName     string
	ProbeName   string
	DisplayName string
}

func finalizeInit(cityPath string, stdout, stderr io.Writer, opts initFinalizeOptions) int {
	MaterializeBuiltinPacks(cityPath) //nolint:errcheck // best-effort; needed before dependency and provider checks

	// Check hard binary dependencies before handing off to the supervisor.
	// Without this, missing deps (tmux, git, dolt, bd) cause the supervisor
	// to fail-loop silently — the user never sees the error.
	if missing := checkHardDependencies(cityPath); len(missing) > 0 {
		printMissingInitDependencies(stderr, opts.commandName, missing)
		return 1
	}

	printInitProviderProgress(stdout, opts)
	if err := prepareInitProviderReadiness(cityPath, stdout, stderr, opts); err != nil {
		return 1
	}

	prefix, err := loadInitHQPrefix(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: loading config for prefix resolution: %v\n", opts.commandName, err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if _, err := initDirIfReady(cityPath, cityPath, prefix); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", opts.commandName, err)        //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, `hint: run "gc doctor" for diagnostics`) //nolint:errcheck // best-effort stderr
		return 1
	}
	if opts.showProgress {
		logInitProgress(stdout, 7, "Registering city with supervisor")
	}
	return registerCityWithSupervisor(cityPath, stdout, stderr, opts.commandName, opts.showProgress)
}

func prepareInitProviderReadiness(cityPath string, stdout, stderr io.Writer, opts initFinalizeOptions) error {
	if err := ensureLegacyNamedPacksCached(cityPath); err != nil {
		printInitPackError(stderr, opts.commandName, err)
		return err
	}
	if !opts.skipProviderReadiness {
		return runInitProviderPreflight(cityPath, stdout, stderr, opts.commandName)
	}
	if !opts.showProgress && stdout != nil {
		fmt.Fprintln(stdout, "Skipping provider readiness checks.") //nolint:errcheck // best-effort stdout
	}
	return nil
}

func printMissingInitDependencies(stderr io.Writer, commandName string, missing []missingDep) {
	fmt.Fprintf(stderr, "%s: missing required dependencies:\n\n", commandName) //nolint:errcheck // best-effort stderr
	for _, dep := range missing {
		fmt.Fprintf(stderr, "  - %s", dep.name) //nolint:errcheck // best-effort stderr
		if dep.installHint != "" {
			fmt.Fprintf(stderr, "\n    Install: %s", dep.installHint) //nolint:errcheck // best-effort stderr
		}
		fmt.Fprintln(stderr) //nolint:errcheck // best-effort stderr
	}
	fmt.Fprintln(stderr)                                                                            //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "%s: install the missing dependencies, then run 'gc start'\n", commandName) //nolint:errcheck // best-effort stderr
}

func printInitProviderProgress(stdout io.Writer, opts initFinalizeOptions) {
	if !opts.showProgress {
		return
	}
	message := "Checking provider readiness"
	if opts.skipProviderReadiness {
		message = "Skipping provider readiness checks"
	}
	logInitProgress(stdout, 6, message)
}

func printInitPackError(stderr io.Writer, commandName string, err error) {
	fmt.Fprintf(stderr, "%s: fetching packs: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
}

func loadInitHQPrefix(cityPath string) (string, error) {
	// Config must be loadable at this point. A silent fallback would create a
	// prefix mismatch between init and runtime.
	cfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return "", err
	}
	return config.EffectiveHQPrefix(cfg), nil
}

func maybePrintWizardProviderGuidance(wiz wizardConfig, stdout io.Writer) {
	if !wiz.interactive || wiz.provider == "" || stdout == nil {
		return
	}
	if !api.SupportsProviderReadiness(wiz.provider) {
		return
	}
	items, err := initProbeProvidersReadiness.v(context.Background(), []string{wiz.provider}, false)
	if err != nil {
		return
	}
	item, ok := items[wiz.provider]
	if !ok {
		return
	}
	msg := wizardProviderGuidanceMessage(item)
	if msg == "" {
		return
	}
	fmt.Fprintln(stdout, "")  //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, msg) //nolint:errcheck // best-effort stdout
}

func wizardProviderGuidanceMessage(item api.ReadinessItem) string {
	switch item.Status {
	case api.ProbeStatusConfigured:
		return ""
	case api.ProbeStatusNeedsAuth:
		return fmt.Sprintf("Note: %s is not signed in yet. gc init will stop before startup until it is configured.", item.DisplayName)
	case api.ProbeStatusNotInstalled:
		return fmt.Sprintf("Note: %s is not installed. gc init will stop before startup until it is available.", item.DisplayName)
	case api.ProbeStatusInvalidConfiguration:
		return fmt.Sprintf("Note: %s is configured in a mode Gas City cannot use. gc init will stop before startup until it is fixed.", item.DisplayName)
	case api.ProbeStatusProbeError:
		return fmt.Sprintf("Note: Gas City could not verify %s yet. gc init will check again before startup.", item.DisplayName)
	default:
		return ""
	}
}

func runInitProviderPreflight(cityPath string, stdout, stderr io.Writer, commandName string) error {
	cfg, err := loadInitPreflightConfig(cityPath, stderr, commandName)
	if err != nil {
		return err
	}
	targets, warnings, err := collectInitProviderTargets(cfg)
	if err != nil {
		printInitPreflightFailure(stderr, commandName, "provider resolution", err.Error(), "the provider issue")
		return errInitProviderPreflight
	}
	for _, warning := range warnings {
		fmt.Fprintln(stdout, warning) //nolint:errcheck // best-effort stdout
	}
	if len(targets) == 0 {
		return nil
	}

	probeNames := uniqueProbeNames(targets)
	items, err := initProbeProvidersReadiness.v(context.Background(), probeNames, true)
	if err != nil {
		printInitPreflightFailure(stderr, commandName, "provider readiness", fmt.Sprintf("checking provider readiness: %v", err), "the provider issue")
		return errInitProviderPreflight
	}

	blockers := initProviderReadinessBlockers(targets, items)
	if len(blockers) == 0 {
		return nil
	}

	printInitProviderBlockers(stderr, commandName, cityPath, blockers, items)
	return errInitProviderPreflight
}

func loadInitPreflightConfig(cityPath string, stderr io.Writer, commandName string) (*config.City, error) {
	cfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		printInitPreflightFailure(stderr, commandName, "configuration loading", fmt.Sprintf("loading config for provider readiness: %v", err), "the config issue")
		return nil, errInitProviderPreflight
	}
	ensureInitArtifacts(cityPath, stderr, commandName)
	if err := seedDeferredManagedBeadsBeforeProviderReadiness(cityPath, cfg); err != nil {
		printInitPreflightFailure(stderr, commandName, "bead store initialization", fmt.Sprintf("initializing canonical bead store files: %v", err), "the bead store issue")
		return nil, errInitProviderPreflight
	}
	return cfg, nil
}

func printInitPreflightFailure(stderr io.Writer, commandName, blocked, detail, fix string) {
	fmt.Fprintf(stderr, "%s: city created, but startup is blocked by %s\n", commandName, blocked) //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "%s: %s\n", commandName, detail)                                          //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "%s: fix %s, then run 'gc start'\n", commandName, fix)                    //nolint:errcheck // best-effort stderr
}

func initProviderReadinessBlockers(targets []initProviderTarget, items map[string]api.ReadinessItem) []initProviderTarget {
	var blockers []initProviderTarget
	for _, target := range targets {
		item, ok := items[target.ProbeName]
		if !ok || item.Status == api.ProbeStatusConfigured {
			continue
		}
		blockers = append(blockers, target)
	}
	return blockers
}

func printInitProviderBlockers(stderr io.Writer, commandName, cityPath string, blockers []initProviderTarget, items map[string]api.ReadinessItem) {
	fmt.Fprintf(stderr, "%s: city created, but startup is blocked by provider readiness\n", commandName) //nolint:errcheck // best-effort stderr
	fmt.Fprintln(stderr, "")                                                                             //nolint:errcheck // best-effort stderr
	fmt.Fprintln(stderr, "Referenced providers not ready:")                                              //nolint:errcheck // best-effort stderr
	for _, blocker := range blockers {
		item := items[blocker.ProbeName]
		fmt.Fprintf(stderr, "- %s: %s\n", blocker.DisplayName, providerStatusSummary(item.Status)) //nolint:errcheck // best-effort stderr
		if fix := providerStatusFixHint(blocker.ProbeName, item.Status); fix != "" {
			fmt.Fprintf(stderr, "  Fix: %s\n", fix) //nolint:errcheck // best-effort stderr
		}
	}
	fmt.Fprintln(stderr, "")                                                                          //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "Next: cd %s && gc start\n", shellQuotePath(cityPath))                        //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "Override: gc init --skip-provider-readiness %s\n", shellQuotePath(cityPath)) //nolint:errcheck // best-effort stderr
}

func collectInitProviderTargets(cfg *config.City) ([]initProviderTarget, []string, error) {
	builtins := config.BuiltinProviders()
	providerRefs := explicitProviderRefs(cfg)
	targets := make([]initProviderTarget, 0, len(providerRefs))
	var warnings []string
	seenTargets := make(map[string]struct{}, len(providerRefs))
	seenWarnings := make(map[string]struct{}, len(providerRefs))
	for _, ref := range providerRefs {
		target, warning, include, err := initProviderTargetForRef(cfg, builtins, ref)
		if err != nil {
			return nil, nil, err
		}
		if warning != "" {
			if _, ok := seenWarnings[ref]; ok {
				continue
			}
			seenWarnings[ref] = struct{}{}
			warnings = append(warnings, warning)
			continue
		}
		if !include {
			continue
		}
		key := ref + "\x00" + target.ProbeName
		if _, ok := seenTargets[key]; ok {
			continue
		}
		seenTargets[key] = struct{}{}
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].DisplayName < targets[j].DisplayName })
	sort.Strings(warnings)
	return targets, warnings, nil
}

func initProviderTargetForRef(cfg *config.City, builtins map[string]config.ProviderSpec, ref string) (initProviderTarget, string, bool, error) {
	if _, err := config.ResolveProvider(&config.Agent{Provider: ref}, &cfg.Workspace, cfg.Providers, initLookPath.v); err != nil {
		return initProviderTarget{}, "", false, fmt.Errorf("provider %q: %w", ref, err)
	}
	displayName := initProviderDisplayName(cfg, builtins, ref)
	probeName := providerReadinessProbeName(ref, cfg)
	if probeName == "" {
		warning := fmt.Sprintf("Note: %s is referenced, but Gas City cannot verify its login state automatically yet.", displayName)
		return initProviderTarget{}, warning, false, nil
	}
	return initProviderTarget{RefName: ref, ProbeName: probeName, DisplayName: displayName}, "", true, nil
}

func initProviderDisplayName(cfg *config.City, builtins map[string]config.ProviderSpec, ref string) string {
	if spec, ok := cfg.Providers[ref]; ok && strings.TrimSpace(spec.DisplayName) != "" {
		return strings.TrimSpace(spec.DisplayName)
	}
	if spec, ok := builtins[ref]; ok && strings.TrimSpace(spec.DisplayName) != "" {
		return strings.TrimSpace(spec.DisplayName)
	}
	return ref
}

func explicitProviderRefs(cfg *config.City) []string {
	seen := make(map[string]struct{})
	var refs []string
	if name := strings.TrimSpace(cfg.Workspace.Provider); name != "" {
		seen[name] = struct{}{}
		refs = append(refs, name)
	}
	for _, agent := range cfg.Agents {
		if agent.StartCommand != "" {
			continue
		}
		name := strings.TrimSpace(agent.Provider)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		refs = append(refs, name)
	}
	sort.Strings(refs)
	return refs
}

func seedDeferredManagedBeadsBeforeProviderReadiness(cityPath string, cfg *config.City) error {
	if cfg == nil {
		return nil
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	if !workspaceUsesManagedBdStoreContract(cityPath, cfg.Rigs) {
		return nil
	}
	if scopeUsesManagedBdStoreContract(cityPath, cityPath) {
		if err := seedDeferredManagedBeadsErr(cityPath, cityPath, config.EffectiveHQPrefix(cfg), ""); err != nil {
			return err
		}
	}
	for _, rig := range cfg.Rigs {
		if strings.TrimSpace(rig.Path) == "" || !rigUsesManagedBdStoreContract(cityPath, rig) {
			continue
		}
		if err := seedDeferredManagedBeadsErr(cityPath, rig.Path, rig.EffectivePrefix(), ""); err != nil {
			return fmt.Errorf("rig %q: %w", rig.Name, err)
		}
	}
	return nil
}

func providerReadinessProbeName(ref string, cfg *config.City) string {
	if api.SupportsProviderReadiness(ref) {
		return ref
	}
	spec, ok := cfg.Providers[ref]
	if !ok {
		return ""
	}
	candidate := strings.TrimSpace(spec.PathCheck)
	if candidate == "" {
		command := strings.TrimSpace(spec.Command)
		if command != "" && !strings.ContainsAny(command, " \t") {
			candidate = command
		}
	}
	candidate = filepath.Base(candidate)
	if api.SupportsProviderReadiness(candidate) {
		return candidate
	}
	return ""
}

func providerStatusSummary(status string) string {
	switch status {
	case api.ProbeStatusNeedsAuth:
		return "needs authentication"
	case api.ProbeStatusNotInstalled:
		return "is not installed"
	case api.ProbeStatusInvalidConfiguration:
		return "has an unsupported configuration"
	case api.ProbeStatusProbeError:
		return "could not be verified"
	default:
		return status
	}
}

var providerStatusFixHints = map[string]map[string]string{
	"claude": {
		api.ProbeStatusNeedsAuth:            "run `claude auth login`",
		api.ProbeStatusNotInstalled:         "install Claude Code",
		api.ProbeStatusInvalidConfiguration: "use first-party Claude Code login (`claude.ai` / `firstParty`)",
		api.ProbeStatusProbeError:           "run `claude auth status --json` and fix the local Claude setup",
	},
	"codex": {
		api.ProbeStatusNeedsAuth:            "sign in to Codex CLI with ChatGPT auth",
		api.ProbeStatusNotInstalled:         "install Codex CLI",
		api.ProbeStatusInvalidConfiguration: "switch Codex CLI to ChatGPT auth; API-key mode is not supported here",
		api.ProbeStatusProbeError:           "check ~/.codex/auth.json and the local Codex installation",
	},
	"gemini": {
		api.ProbeStatusNeedsAuth:            "sign in to Gemini CLI with personal OAuth",
		api.ProbeStatusNotInstalled:         "install Gemini CLI",
		api.ProbeStatusInvalidConfiguration: "use Gemini CLI personal OAuth; API-key and ADC modes are not supported here",
		api.ProbeStatusProbeError:           "check ~/.gemini/settings.json and oauth_creds.json",
	},
}

func providerStatusFixHint(probeName, status string) string {
	return providerStatusFixHints[probeName][status]
}

func uniqueProbeNames(targets []initProviderTarget) []string {
	seen := make(map[string]struct{}, len(targets))
	var names []string
	for _, target := range targets {
		if _, ok := seen[target.ProbeName]; ok {
			continue
		}
		seen[target.ProbeName] = struct{}{}
		names = append(names, target.ProbeName)
	}
	sort.Strings(names)
	return names
}

func shellQuotePath(path string) string {
	return shellQuotePathForOS(path, runtime.GOOS)
}

func shellQuotePathForOS(path, goos string) string {
	if goos == "windows" {
		return shellQuoteWindowsPath(path)
	}
	return shellQuotePOSIXPath(path)
}

func shellQuotePOSIXPath(path string) string {
	if path == "" {
		return "''"
	}
	if !shellPathNeedsQuoting(path, shellPOSIXSafeChars) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func shellQuoteWindowsPath(path string) string {
	if path == "" {
		return `""`
	}
	if !shellPathNeedsQuoting(path, shellWindowsSafeChars) {
		return path
	}
	return `"` + strings.ReplaceAll(path, `"`, `""`) + `"`
}

const (
	shellPOSIXSafeChars   = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-"
	shellWindowsSafeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/\\:._-"
)

func shellPathNeedsQuoting(path, safeChars string) bool {
	return strings.IndexFunc(path, func(r rune) bool {
		return !strings.ContainsRune(safeChars, r)
	}) >= 0
}

// missingDep describes a hard dependency that is missing or too old.
type missingDep struct {
	name        string
	installHint string
}

type hardDependency struct {
	name        string
	installHint string
	minVersion  string
	condition   func() bool
	available   func() bool
}

// initLookPath.v is the exec.LookPath function used by checkHardDependencies.
// Tests can override this to simulate missing binaries.
var initLookPath = newHook(exec.LookPath)

var initRunVersionCommandContext = newHook(exec.CommandContext)

var initRunVersionTimeout = newHook(2 * time.Second)

// initRunVersion.v runs "<binary> version" and returns the first line.
// Tests can override this.
var initRunVersion = newHook(func(binary string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), initRunVersionTimeout.v)
	defer cancel()

	out, err := initRunVersionCommandContext.v(ctx, binary, "version").Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%s version probe timed out after %s", binary, initRunVersionTimeout.v)
	}
	if err != nil {
		return "", err
	}
	line := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	return line, nil
})

// Minimum versions for beads-provider binaries.
const (
	doltMinVersion = doltversion.ManagedMin // sql-server features used by gc-beads-bd
	bdMinVersion   = "1.0.0"                // BdStore shell-out interface
)

// checkHardDependencies verifies that all required binaries are available
// (and meet minimum version requirements) before handing off to the supervisor.
// Returns a list of missing or outdated deps. Without this check, missing
// binaries cause the supervisor to fail-loop silently and the user never
// sees the actual error.
func checkHardDependencies(cityPath string) []missingDep {
	needsBd := initNeedsBdTooling(cityPath)
	deps := hardDependencies(needsBd)
	var missing []missingDep
	for _, dep := range deps {
		if found, ok := checkHardDependency(dep); ok {
			missing = append(missing, found)
		}
	}
	return missing
}

func hardDependencies(needsBd bool) []hardDependency {
	return []hardDependency{
		{
			name:        "tmux",
			installHint: "https://github.com/tmux/tmux/wiki/Installing",
		},
		{
			name:        "jq",
			installHint: "brew install jq (macOS) or apt install jq (Linux)",
		},
		{
			name:        "git",
			installHint: "https://git-scm.com/downloads",
		},
		{
			name:        "dolt",
			installHint: "https://github.com/dolthub/dolt/releases",
			minVersion:  doltMinVersion,
			condition:   func() bool { return needsBd },
		},
		{
			name:        "bd",
			installHint: "https://github.com/gastownhall/beads/releases",
			minVersion:  bdMinVersion,
			condition:   func() bool { return needsBd },
		},
		{
			name:        "flock",
			installHint: "brew install flock (macOS) or apt install util-linux (Linux)",
			condition:   func() bool { return needsBd },
		},
		{
			name:        "timeout/gtimeout/python3",
			installHint: "install GNU coreutils timeout/gtimeout or python3",
			condition:   func() bool { return needsBd },
			available: func() bool {
				return initAnyToolAvailable("timeout", "gtimeout", "python3")
			},
		},
		{
			name:        "pgrep",
			installHint: "brew install proctools (macOS) or apt install procps (Linux)",
		},
		{
			name:        "lsof",
			installHint: "brew install lsof (macOS) or apt install lsof (Linux)",
		},
	}
}

func checkHardDependency(dep hardDependency) (missingDep, bool) {
	if dep.condition != nil && !dep.condition() {
		return missingDep{}, false
	}
	if dep.available != nil {
		return hardDependencyAvailability(dep)
	}
	if _, err := initLookPath.v(dep.name); err != nil {
		return missingDep{name: dep.name, installHint: dep.installHint}, true
	}
	return hardDependencyVersion(dep)
}

func hardDependencyAvailability(dep hardDependency) (missingDep, bool) {
	if dep.available() {
		return missingDep{}, false
	}
	return missingDep{name: dep.name, installHint: dep.installHint}, true
}

func hardDependencyVersion(dep hardDependency) (missingDep, bool) {
	if dep.minVersion == "" {
		return missingDep{}, false
	}
	ver := parseDepVersion(dep.name)
	if ver == "" || compareVersions(ver, dep.minVersion) >= 0 {
		return missingDep{}, false
	}
	return missingDep{
		name:        fmt.Sprintf("%s (found v%s, need v%s+)", dep.name, ver, dep.minVersion),
		installHint: dep.installHint,
	}, true
}

func initAnyToolAvailable(names ...string) bool {
	for _, name := range names {
		if _, err := initLookPath.v(name); err == nil {
			return true
		}
	}
	return false
}

func initNeedsBdTooling(cityPath string) bool {
	if providerUsesBdStoreContract(rawBeadsProvider(cityPath)) {
		return true
	}

	data, err := os.ReadFile(filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return false
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return false
	}
	if _, err := config.ApplySiteBindings(fsys.OSFS{}, cityPath, cfg); err != nil {
		return false
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	return workspaceUsesManagedBdStoreContract(cityPath, cfg.Rigs)
}

// parseDepVersion runs "<binary> version" and extracts a semver-like version string.
// Returns "" if the version cannot be determined (non-fatal).
func parseDepVersion(binary string) string {
	line, err := initRunVersion.v(binary)
	if err != nil {
		return ""
	}
	// Patterns: "dolt version 1.86.1", "bd version 1.0.0 (3ac028bf: ...)"
	for _, field := range strings.Fields(line) {
		if len(field) > 0 && field[0] >= '0' && field[0] <= '9' && strings.Contains(field, ".") {
			return field
		}
	}
	return ""
}

// compareVersions compares two dot-separated version strings.
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func compareVersions(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	aPartCount := len(aParts)
	bPartCount := len(bParts)
	for i := 0; i < aPartCount || i < bPartCount; i++ {
		var ai, bi int
		if i < aPartCount {
			_, _ = fmt.Sscanf(aParts[i], "%d", &ai)
		}
		if i < bPartCount {
			_, _ = fmt.Sscanf(bParts[i], "%d", &bi)
		}
		if ai < bi {
			return -1
		}
		if ai > bi {
			return 1
		}
	}
	return 0
}
