package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/packman"
	"github.com/spf13/cobra"
)

var (
	syncImports             = newHook(packman.SyncLock)
	syncImportsSelective    = newHook(packman.SyncLockSelectiveUpgrade)
	installLockedImports    = newHook(packman.InstallLocked)
	checkInstalledImports   = newHook(packman.CheckInstalled)
	readImportLockfile      = packman.ReadLockfile
	writeImportLockfile     = packman.WriteLockfile
	resolveImportVersion    = newHook(packman.ResolveVersion)
	defaultImportConstraint = newHook(packman.DefaultConstraint)
	resolveImportHeadCommit = newHook(defaultImportHeadCommit)
)

const cityPackSchema = 1

type cityPackManifest struct {
	CityPackManifestBody
	Defaults              cityPackDefaults `toml:"defaults,omitempty"`
	DefaultRigImportOrder []string         `toml:"-"`
}

type cityPackDefaults struct {
	Rig cityPackRigDefaults `toml:"rig,omitempty"`
}

type cityPackRigDefaults struct {
	Imports map[string]config.Import `toml:"imports,omitempty"`
}

// CityPackManifestBody contains the persisted pack manifest fields.
type CityPackManifestBody struct {
	Pack          config.PackMeta                `toml:"pack"`
	Imports       map[string]config.Import       `toml:"imports,omitempty"`
	AgentDefaults config.AgentDefaults           `toml:"agent_defaults,omitempty"`
	Agents        []config.Agent                 `toml:"agent,omitempty"`
	NamedSessions []config.NamedSession          `toml:"named_session,omitempty"`
	Services      []config.Service               `toml:"service,omitempty"`
	Providers     map[string]config.ProviderSpec `toml:"providers,omitempty"`
	Formulas      config.FormulasConfig          `toml:"formulas,omitempty"`
	Patches       config.Patches                 `toml:"patches,omitempty"`
	Doctor        []config.PackDoctorEntry       `toml:"doctor,omitempty"`
	Commands      []config.PackCommandEntry      `toml:"commands,omitempty"`
	Global        config.PackGlobal              `toml:"global,omitempty"`
}

func newImportCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Manage pack imports",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newImportAddCmd(stdout, stderr),
		newImportRemoveCmd(stdout, stderr),
		newImportCheckCmd(stdout, stderr),
		newImportInstallCmd(stdout, stderr),
		newImportUpgradeCmd(stdout, stderr),
		newImportListCmd(stdout, stderr),
		newImportWhyCmd(stdout, stderr),
		newImportMigrateCmd(stdout, stderr),
	)
	return cmd
}

func newImportAddCmd(stdout, stderr io.Writer) *cobra.Command {
	var version, name string
	cmd := &cobra.Command{
		Use:   "add <source>",
		Short: "Add a pack import",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import add: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportAdd(fsys.OSFS{}, cityPath, args[0], name, version, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "Version constraint for git-backed imports")
	cmd.Flags().StringVar(&name, "name", "", "Local binding name override")
	return cmd
}

func newImportRemoveCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a pack import",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import remove: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportRemove(fsys.OSFS{}, cityPath, args[0], stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newImportCheckCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Validate installed pack import state",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import check: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportCheck(cityPath, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newImportInstallCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install imports from pack.toml and packs.lock",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import install: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportInstall(cityPath, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newImportUpgradeCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade [name]",
		Short: "Upgrade imported packs within their constraints",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import upgrade: %v\n", err) //nolint:errcheck
				return errExit
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			if doImportUpgrade(cityPath, name, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newImportListCmd(stdout, stderr io.Writer) *cobra.Command {
	var tree bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List imported packs",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import list: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportList(cityPath, tree, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&tree, "tree", false, "Show the import dependency tree")
	return cmd
}

func newImportWhyCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "why <name-or-source>",
		Short: "Explain why an import is present",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cityPath, err := resolveImportRoot()
			if err != nil {
				fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
				return errExit
			}
			if doImportWhy(cityPath, args[0], stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func resolveImportRoot() (string, error) {
	if raw := strings.TrimSpace(cityFlag.String()); raw != "" {
		return validateImportRootPath(raw)
	}
	if raw, ok := resolveExplicitImportPathEnv(); ok {
		return validateImportRootPath(raw)
	}
	if cityPath, err := resolveCity(); err == nil {
		return cityPath, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return findPackRoot(cwd)
}

func resolveExplicitImportPathEnv() (string, bool) {
	for _, key := range []string{"GC_CITY", "GC_CITY_PATH", "GC_CITY_ROOT"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			return raw, true
		}
	}
	return "", false
}

func validateImportRootPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if cityPath, err := validateCityPath(abs); err == nil {
		return cityPath, nil
	}
	if packExists(abs) {
		return abs, nil
	}
	return "", fmt.Errorf("not a city or pack directory: %s (no city.toml, .gc/, or pack.toml found)", abs)
}

func findPackRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if packExists(abs) {
			return abs, nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			break
		}
		abs = parent
	}
	return "", fmt.Errorf("could not find city or pack root from %s", dir)
}

type importScopeState struct {
	imports      map[string]config.Import
	syntheticTag string
	save         func() error
}

func (s *importScopeState) syntheticKey(name string) string {
	return s.syntheticTag + name
}

func (s *importScopeState) isRootPackScope() bool {
	return s != nil && s.syntheticTag == "pack:"
}

func loadImportScopeFS(fs fsys.FS, cityPath string) (*importScopeState, error) {
	targetRig := strings.TrimSpace(rigFlag.String())
	if targetRig == "" {
		manifest, err := loadCityPackManifestFS(fs, cityPath)
		if err != nil {
			return nil, err
		}
		if manifest.Imports == nil {
			manifest.Imports = make(map[string]config.Import)
		}
		return &importScopeState{
			imports:      manifest.Imports,
			syntheticTag: "pack:",
			save: func() error {
				return writeCityPackManifest(fs, cityPath, manifest)
			},
		}, nil
	}

	if _, err := fs.Stat(filepath.Join(cityPath, "city.toml")); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("rig-scoped imports require a city directory: %s", cityPath)
		}
		return nil, err
	}

	cfg, err := loadCityImportManifestFS(fs, cityPath)
	if err != nil {
		return nil, err
	}
	rigIndex, rigName, err := findImportRigIndex(cityPath, cfg.Rigs, targetRig)
	if err != nil {
		return nil, err
	}
	if cfg.Rigs[rigIndex].Imports == nil {
		cfg.Rigs[rigIndex].Imports = make(map[string]config.Import)
	}
	return &importScopeState{
		imports:      cfg.Rigs[rigIndex].Imports,
		syntheticTag: "rig:" + rigName + ":",
		save: func() error {
			return writeCityImportManifestFS(fs, cityPath, cfg)
		},
	}, nil
}

func collectAllImportsFS(fs fsys.FS, cityPath string) (map[string]config.Import, error) {
	all := make(map[string]config.Import)

	packManifest, err := loadCityPackManifestFS(fs, cityPath)
	if err != nil {
		return nil, err
	}
	addNamedImports(all, "pack:", packManifest.Imports)
	if err := addDefaultRigImports(fs, cityPath, packManifest, all); err != nil {
		return nil, err
	}

	cityExists, err := cityImportManifestExists(fs, cityPath)
	if err != nil {
		return nil, err
	}
	if !cityExists {
		return all, nil
	}

	cfg, err := loadCityImportManifestFS(fs, cityPath)
	if err != nil {
		return nil, err
	}
	for _, rig := range cfg.Rigs {
		addNamedImports(all, "rig:"+rig.Name+":", rig.Imports)
	}
	return all, nil
}

func addNamedImports(all map[string]config.Import, prefix string, imports map[string]config.Import) {
	for name, imp := range imports {
		all[prefix+name] = imp
	}
}

func addDefaultRigImports(fs fsys.FS, cityPath string, packManifest *cityPackManifest, all map[string]config.Import) error {
	if len(packManifest.Defaults.Rig.Imports) == 0 {
		return nil
	}
	defaults, err := config.LoadRootPackDefaultRigImports(fs, cityPath)
	if err != nil {
		return err
	}
	for _, bound := range defaults {
		all["default-rig:"+bound.Binding] = bound.Import
	}
	return nil
}

func cityImportManifestExists(fs fsys.FS, cityPath string) (bool, error) {
	_, err := fs.Stat(filepath.Join(cityPath, "city.toml"))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func collectInspectableImportsFS(fs fsys.FS, cityPath string, scope *importScopeState) (map[string]config.Import, error) {
	imports := make(map[string]config.Import, len(scope.imports))
	for name, imp := range scope.imports {
		imports[name] = imp
	}
	if !scope.isRootPackScope() {
		return imports, nil
	}
	defaults, err := config.LoadRootPackDefaultRigImports(fs, cityPath)
	if err != nil {
		return nil, err
	}
	for _, bound := range defaults {
		key := "default-rig:" + bound.Binding
		if _, exists := imports[key]; exists {
			return nil, fmt.Errorf("import %q conflicts with reserved default-rig inspection key", key)
		}
		imports[key] = bound.Import
	}
	return imports, nil
}

func lookupInspectableImport(target string, imports map[string]config.Import) (config.Import, bool) {
	if imp, ok := imports[target]; ok {
		return imp, true
	}
	if !strings.Contains(target, ":") {
		imp, ok := imports["default-rig:"+target]
		return imp, ok
	}
	return config.Import{}, false
}

func loadCityImportManifestFS(fs fsys.FS, cityPath string) (*config.City, error) {
	return loadCityConfigForEditFS(fs, filepath.Join(cityPath, "city.toml"))
}

func writeCityImportManifestFS(fs fsys.FS, cityPath string, cfg *config.City) error {
	if cfg == nil {
		cfg = &config.City{}
	}
	return writeCityConfigForEditFS(fs, filepath.Join(cityPath, "city.toml"), cfg)
}

func findImportRigIndex(cityPath string, rigs []config.Rig, target string) (int, string, error) {
	for i, rig := range rigs {
		if rig.Name == target {
			return i, rig.Name, nil
		}
	}

	resolvedRigs := append([]config.Rig(nil), rigs...)
	resolveRigPaths(cityPath, resolvedRigs)

	targetPath := target
	if !filepath.IsAbs(targetPath) {
		abs, err := filepath.Abs(filepath.Join(cityPath, targetPath))
		if err == nil {
			targetPath = abs
		}
	}
	for i, rig := range resolvedRigs {
		if samePath(rig.Path, targetPath) {
			return i, rigs[i].Name, nil
		}
	}

	return -1, "", fmt.Errorf("rig %q not found", target)
}

//nolint:unparam // keep fs injectable for parity with the other import helpers and direct tests.
func doImportAdd(fs fsys.FS, cityPath, source, nameOverride, versionFlag string, stdout, stderr io.Writer) int {
	plan, err := prepareImportAdd(fs, cityPath, source, nameOverride, versionFlag)
	if err != nil {
		fmt.Fprintf(stderr, "gc import add: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := persistImportAdd(fs, cityPath, plan); err != nil {
		fmt.Fprintf(stderr, "gc import add %q: %v\n", plan.source, err) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stdout, "Added import %q from %s\n", plan.name, plan.source) //nolint:errcheck
	return 0
}

type importAddPlan struct {
	scope   *importScopeState
	name    string
	source  string
	version string
}

func prepareImportAdd(fs fsys.FS, cityPath, source, nameOverride, versionFlag string) (importAddPlan, error) {
	scope, err := loadImportScopeFS(fs, cityPath)
	if err != nil {
		return importAddPlan{}, err
	}
	normalizedSource, gitBacked, err := normalizeImportAddSource(fs, cityPath, source)
	if err != nil {
		return importAddPlan{}, fmt.Errorf("%q: %w", source, err)
	}
	name, err := validateImportAddName(scope, normalizedSource, nameOverride)
	if err != nil {
		return importAddPlan{}, err
	}
	version, err := resolveImportAddVersion(normalizedSource, gitBacked, versionFlag)
	if err != nil {
		return importAddPlan{}, err
	}
	return importAddPlan{scope: scope, name: name, source: normalizedSource, version: version}, nil
}

func validateImportAddName(scope *importScopeState, source, nameOverride string) (string, error) {
	name := nameOverride
	if name == "" {
		name = deriveImportName(source)
	}
	if name == "" {
		return "", fmt.Errorf("could not derive import name; use --name")
	}
	if strings.HasPrefix(name, "default-rig:") {
		return "", fmt.Errorf("import name %q uses reserved prefix \"default-rig:\"", name)
	}
	if _, exists := scope.imports[name]; exists {
		return "", fmt.Errorf("import %q already exists", name)
	}
	return name, nil
}

func resolveImportAddVersion(source string, gitBacked bool, versionFlag string) (string, error) {
	if !gitBacked {
		if versionFlag != "" {
			return "", fmt.Errorf("import %q: --version is only valid for git-backed imports", source)
		}
		return "", nil
	}
	if hasRepositoryRefInSource(source) {
		return "", fmt.Errorf("import %q: embed refs in --version, not in the source URL", source)
	}
	if versionFlag != "" {
		return versionFlag, nil
	}
	version, err := defaultImportVersionForSource(source)
	if err != nil {
		return "", fmt.Errorf("import %q: %w", source, err)
	}
	return version, nil
}

func persistImportAdd(fs fsys.FS, cityPath string, plan importAddPlan) error {
	plan.scope.imports[plan.name] = config.Import{Source: plan.source, Version: plan.version}
	allImports, err := collectAllImportsFS(fs, cityPath)
	if err != nil {
		return err
	}
	allImports[plan.scope.syntheticKey(plan.name)] = plan.scope.imports[plan.name]
	lock, err := syncImports.v(cityPath, allImports, packman.InstallResolveIfNeeded)
	if err != nil {
		return err
	}
	if err := plan.scope.save(); err != nil {
		return err
	}
	return writeImportLockfile(fs, cityPath, lock)
}

//nolint:unparam // FS seam is intentional for command tests and symmetry with doImportAdd.
func doImportRemove(fs fsys.FS, cityPath, name string, stdout, stderr io.Writer) int {
	scope, err := loadImportScopeFS(fs, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import remove: %v\n", err) //nolint:errcheck
		return 1
	}
	if _, exists := scope.imports[name]; !exists {
		removed, err := removeRootDefaultRigImportFS(fs, cityPath, scope, name)
		if err != nil {
			fmt.Fprintf(stderr, "gc import remove: %v\n", err) //nolint:errcheck
			return 1
		}
		if !removed {
			fmt.Fprintf(stderr, "gc import remove: import %q not found\n", name) //nolint:errcheck
			return 1
		}
	} else {
		delete(scope.imports, name)
	}

	allImports, err := collectAllImportsFS(fs, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import remove %q: %v\n", name, err) //nolint:errcheck
		return 1
	}
	delete(allImports, scope.syntheticKey(name))
	delete(allImports, "default-rig:"+strings.TrimPrefix(name, "default-rig:"))
	lock, err := syncImports.v(cityPath, allImports, packman.InstallResolveIfNeeded)
	if err != nil {
		fmt.Fprintf(stderr, "gc import remove %q: %v\n", name, err) //nolint:errcheck
		return 1
	}
	if err := scope.save(); err != nil {
		fmt.Fprintf(stderr, "gc import remove %q: %v\n", name, err) //nolint:errcheck
		return 1
	}
	if err := writeImportLockfile(fs, cityPath, lock); err != nil {
		fmt.Fprintf(stderr, "gc import remove %q: %v\n", name, err) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stdout, "Removed import %q\n", name) //nolint:errcheck
	return 0
}

func removeRootDefaultRigImportFS(fs fsys.FS, cityPath string, scope *importScopeState, name string) (bool, error) {
	if !scope.isRootPackScope() {
		return false, nil
	}
	defaultName := strings.TrimPrefix(name, "default-rig:")
	manifest, err := loadCityPackManifestFS(fs, cityPath)
	if err != nil {
		return false, err
	}
	if _, ok := manifest.Defaults.Rig.Imports[defaultName]; !ok {
		return false, nil
	}
	delete(manifest.Defaults.Rig.Imports, defaultName)
	scope.save = func() error {
		return writeCityPackManifest(fs, cityPath, manifest)
	}
	return true, nil
}

func doImportInstall(cityPath string, stdout, stderr io.Writer) int {
	allImports, err := collectAllImportsFS(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import install: %v\n", err) //nolint:errcheck
		return 1
	}
	lock, err := syncImports.v(cityPath, allImports, packman.InstallResolveIfNeeded)
	if err != nil {
		fmt.Fprintf(stderr, "gc import install: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := writeImportLockfile(fsys.OSFS{}, cityPath, lock); err != nil {
		fmt.Fprintf(stderr, "gc import install: %v\n", err) //nolint:errcheck
		return 1
	}

	lock, err = installLockedImports.v(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import install: %v\n", err) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stdout, "Installed %d remote import(s)\n", len(lock.Packs)) //nolint:errcheck
	return 0
}

func doImportCheck(cityPath string, stdout, stderr io.Writer) int {
	allImports, err := collectAllImportsFS(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import check: %v\n", err) //nolint:errcheck
		return 1
	}
	report, err := checkInstalledImports.v(cityPath, allImports)
	if err != nil {
		fmt.Fprintf(stderr, "gc import check: %v\n", err) //nolint:errcheck
		return 1
	}
	if !report.HasIssues() {
		fmt.Fprintf(stdout, "Import state OK: %d remote import(s) checked\n", report.CheckedSources) //nolint:errcheck
		return 0
	}

	fmt.Fprintf(stdout, "Import state has %d issue(s):\n", len(report.Issues)) //nolint:errcheck
	writeImportCheckIssues(stdout, report.Issues)
	return 1
}

func writeImportCheckIssues(w io.Writer, issues []packman.CheckIssue) {
	for _, issue := range issues {
		fmt.Fprintf(w, "  [%s] %s", issue.Severity, issue.Code) //nolint:errcheck
		if issue.ImportName != "" {
			fmt.Fprintf(w, " %s", issue.ImportName) //nolint:errcheck
		}
		if issue.Source != "" {
			fmt.Fprintf(w, " (%s)", issue.Source) //nolint:errcheck
		}
		fmt.Fprintf(w, "\n") //nolint:errcheck
		if issue.Message != "" {
			fmt.Fprintf(w, "      issue: %s\n", issue.Message) //nolint:errcheck
		}
		if issue.Commit != "" {
			fmt.Fprintf(w, "      commit: %s\n", issue.Commit) //nolint:errcheck
		}
		if issue.Path != "" {
			fmt.Fprintf(w, "      path: %s\n", issue.Path) //nolint:errcheck
		}
		if issue.RepairHint != "" {
			fmt.Fprintf(w, "      repair: %s\n", issue.RepairHint) //nolint:errcheck
		}
	}
}

func doImportUpgrade(cityPath, target string, stdout, stderr io.Writer) int {
	scope, err := loadImportScopeFS(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import upgrade: %v\n", err) //nolint:errcheck
		return 1
	}

	allImports, collectErr := collectAllImportsFS(fsys.OSFS{}, cityPath)
	if collectErr != nil {
		fmt.Fprintf(stderr, "gc import upgrade: %v\n", collectErr) //nolint:errcheck
		return 1
	}

	lock, err := resolveImportUpgrade(cityPath, target, scope, allImports)
	if err != nil {
		fmt.Fprintf(stderr, "gc import upgrade: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := writeImportLockfile(fsys.OSFS{}, cityPath, lock); err != nil {
		fmt.Fprintf(stderr, "gc import upgrade: %v\n", err) //nolint:errcheck
		return 1
	}
	if target == "" {
		fmt.Fprintf(stdout, "Upgraded %d remote import(s)\n", len(lock.Packs)) //nolint:errcheck
	} else {
		fmt.Fprintf(stdout, "Upgraded import %q\n", target) //nolint:errcheck
	}
	return 0
}

func resolveImportUpgrade(cityPath, target string, scope *importScopeState, allImports map[string]config.Import) (*packman.Lockfile, error) {
	if target == "" {
		return syncImports.v(cityPath, allImports, packman.InstallUpgrade)
	}
	inspectImports, err := collectInspectableImportsFS(fsys.OSFS{}, cityPath, scope)
	if err != nil {
		return nil, err
	}
	targetImp, ok := lookupInspectableImport(target, inspectImports)
	if !ok {
		return nil, fmt.Errorf("import %q not found", target)
	}
	if !isRemoteImportSource(targetImp.Source) {
		return nil, fmt.Errorf("import %q is a path import and cannot be upgraded", target)
	}
	lock, err := syncImportsSelective.v(cityPath, allImports, map[string]struct{}{targetImp.Source: {}})
	if err != nil {
		return nil, fmt.Errorf("import %q: %w", target, err)
	}
	return lock, nil
}

func doImportList(cityPath string, tree bool, stdout, stderr io.Writer) int {
	list, err := loadImportListData(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import list: %v\n", err) //nolint:errcheck
		return 1
	}
	if tree {
		if err := writeImportTree(stdout, list.inspectImports, list.lock); err != nil {
			fmt.Fprintf(stderr, "gc import list: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}

	allImports, err := collectAllImportsFS(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import list: %v\n", err) //nolint:errcheck
		return 1
	}
	allowLockOnlyFallback := len(allImports) == len(list.inspectImports)

	graph, graphErr := buildImportGraph(list.inspectImports, list.lock)
	if graphErr != nil && !allowLockOnlyFallback {
		fmt.Fprintf(stderr, "gc import list: %v\n", graphErr) //nolint:errcheck
		return 1
	}

	directSources := writeImportListDirect(stdout, list.directNames, list.inspectImports, list.lock)
	writeImportListTransitive(stdout, graph, list.lock, directSources, allowLockOnlyFallback)
	return 0
}

type importListData struct {
	inspectImports map[string]config.Import
	directNames    []string
	lock           *packman.Lockfile
}

func loadImportListData(cityPath string) (importListData, error) {
	scope, err := loadImportScopeFS(fsys.OSFS{}, cityPath)
	if err != nil {
		return importListData{}, err
	}
	lock, err := readImportLockfile(fsys.OSFS{}, cityPath)
	if err != nil {
		return importListData{}, err
	}
	inspectImports, err := collectInspectableImportsFS(fsys.OSFS{}, cityPath, scope)
	if err != nil {
		return importListData{}, err
	}
	directNames := make([]string, 0, len(inspectImports))
	for name := range inspectImports {
		directNames = append(directNames, name)
	}
	sort.Strings(directNames)
	return importListData{inspectImports: inspectImports, directNames: directNames, lock: lock}, nil
}

func writeImportListDirect(stdout io.Writer, names []string, imports map[string]config.Import, lock *packman.Lockfile) map[string]bool {
	directSources := make(map[string]bool)
	for _, name := range names {
		imp := imports[name]
		if source := writeImportListDirectEntry(stdout, name, imp, lock); source != "" {
			directSources[source] = true
		}
	}
	return directSources
}

func writeImportListDirectEntry(stdout io.Writer, name string, imp config.Import, lock *packman.Lockfile) string {
	if !isRemoteImportSource(imp.Source) {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", name, imp.Source, imp.Version, "(path)") //nolint:errcheck
		return ""
	}
	pack, ok := lock.Packs[imp.Source]
	if !ok {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", name, imp.Source, imp.Version, "(unlocked)") //nolint:errcheck
		return imp.Source
	}
	fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", name, imp.Source, imp.Version, pack.Version) //nolint:errcheck
	return imp.Source
}

func writeImportListTransitive(stdout io.Writer, graph []*importGraphNode, lock *packman.Lockfile, directSources map[string]bool, allowLockOnlyFallback bool) {
	transitive := collectTransitiveImports(graph, directSources)
	if len(transitive) == 0 && allowLockOnlyFallback {
		for source, pack := range lock.Packs {
			if !directSources[source] {
				transitive[source] = pack
			}
		}
	}
	transitiveSources := make([]string, 0, len(transitive))
	for source := range transitive {
		transitiveSources = append(transitiveSources, source)
	}
	sort.Strings(transitiveSources)
	for _, source := range transitiveSources {
		fmt.Fprintf(stdout, "(transitive)\t%s\t\t%s\n", source, transitive[source].Version) //nolint:errcheck
	}
}

func doImportWhy(cityPath, target string, stdout, stderr io.Writer) int {
	scope, err := loadImportScopeFS(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}
	lock, err := readImportLockfile(fsys.OSFS{}, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}
	inspectImports, err := collectInspectableImportsFS(fsys.OSFS{}, cityPath, scope)
	if err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}
	graph, err := buildImportGraph(inspectImports, lock)
	if err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}

	matches, err := findImportWhyMatches(graph, target)
	if err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := writeImportWhy(stdout, target, matches); err != nil {
		fmt.Fprintf(stderr, "gc import why: %v\n", err) //nolint:errcheck
		return 1
	}
	return 0
}

func writeImportTree(stdout io.Writer, imports map[string]config.Import, lock *packman.Lockfile) error {
	names := make([]string, 0, len(imports))
	for name := range imports {
		names = append(names, name)
	}
	sort.Strings(names)

	seen := make(map[string]bool)
	for _, name := range names {
		imp := imports[name]
		if err := writeImportTreeNode(stdout, name, imp, lock, "", true, seen); err != nil {
			return err
		}
	}
	return nil
}

func writeImportTreeNode(stdout io.Writer, name string, imp config.Import, lock *packman.Lockfile, prefix string, direct bool, seen map[string]bool) error {
	if !isRemoteImportSource(imp.Source) {
		return writeImportPathNode(stdout, name, imp, prefix)
	}
	return writeRemoteImportTreeNode(stdout, name, imp, lock, prefix, direct, seen)
}

func writeImportPathNode(stdout io.Writer, name string, imp config.Import, prefix string) error {
	_, err := fmt.Fprintf(stdout, "%s%s (path) - %s\n", prefix, name, imp.Source)
	return err
}

func writeRemoteImportTreeNode(stdout io.Writer, name string, imp config.Import, lock *packman.Lockfile, prefix string, direct bool, seen map[string]bool) error {
	pack, ok := lock.Packs[imp.Source]
	if !ok {
		_, err := fmt.Fprintf(stdout, "%s%s (unlocked) - %s\n", prefix, name, imp.Source)
		return err
	}
	line := formatRemoteImportTreeLine(name, imp, pack.Version)
	if !direct && seen[imp.Source] {
		_, err := fmt.Fprintln(stdout, prefix+line)
		return err
	}
	seen[imp.Source] = true
	if _, err := fmt.Fprintln(stdout, prefix+line); err != nil {
		return err
	}
	if !imp.ImportIsTransitive() {
		return nil
	}
	return writeRemoteImportTreeChildren(stdout, imp.Source, pack.Commit, lock, prefix, seen)
}

func formatRemoteImportTreeLine(name string, imp config.Import, version string) string {
	if imp.Version != "" {
		return fmt.Sprintf("%s %s (%s) - %s", name, version, imp.Version, imp.Source)
	}
	return fmt.Sprintf("%s %s - %s", name, version, imp.Source)
}

func writeRemoteImportTreeChildren(stdout io.Writer, source, commit string, lock *packman.Lockfile, prefix string, seen map[string]bool) error {
	children, err := packman.ReadCachedPackImports(source, commit)
	if err != nil {
		return err
	}
	childNames := make([]string, 0, len(children))
	for childName := range children {
		childNames = append(childNames, childName)
	}
	sort.Strings(childNames)
	for _, childName := range childNames {
		if err := writeImportTreeNode(stdout, childName, children[childName], lock, prefix+"  ", false, seen); err != nil {
			return err
		}
	}
	return nil
}

type importGraphNode struct {
	Name       string
	Import     config.Import
	Resolved   packman.LockedPack
	HasLock    bool
	Children   []*importGraphNode
	directRoot bool
}

func buildImportGraph(imports map[string]config.Import, lock *packman.Lockfile) ([]*importGraphNode, error) {
	names := make([]string, 0, len(imports))
	for name := range imports {
		names = append(names, name)
	}
	sort.Strings(names)

	nodes := make([]*importGraphNode, 0, len(names))
	for _, name := range names {
		node, err := buildImportGraphNode(name, imports[name], lock, map[string]bool{}, true)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func buildImportGraphNode(name string, imp config.Import, lock *packman.Lockfile, stack map[string]bool, direct bool) (*importGraphNode, error) {
	node := &importGraphNode{
		Name:       name,
		Import:     imp,
		directRoot: direct,
	}
	expand, err := prepareImportGraphExpansion(node, lock, stack)
	if err != nil {
		return nil, err
	}
	if !expand {
		return node, nil
	}
	if err := buildImportGraphChildren(node, lock, stack); err != nil {
		return nil, err
	}
	return node, nil
}

func prepareImportGraphExpansion(node *importGraphNode, lock *packman.Lockfile, stack map[string]bool) (bool, error) {
	if !isRemoteImportSource(node.Import.Source) {
		return false, nil
	}
	pack, ok := lock.Packs[node.Import.Source]
	if !ok {
		return false, nil
	}
	node.Resolved = pack
	node.HasLock = true
	return node.Import.ImportIsTransitive() && !stack[node.Import.Source], nil
}

func buildImportGraphChildren(node *importGraphNode, lock *packman.Lockfile, stack map[string]bool) error {
	children, err := packman.ReadCachedPackImports(node.Import.Source, node.Resolved.Commit)
	if err != nil {
		return err
	}
	childNames := make([]string, 0, len(children))
	for childName := range children {
		childNames = append(childNames, childName)
	}
	sort.Strings(childNames)

	nextStack := make(map[string]bool, len(stack)+1)
	for key, value := range stack {
		nextStack[key] = value
	}
	nextStack[node.Import.Source] = true

	node.Children = make([]*importGraphNode, 0, len(childNames))
	for _, childName := range childNames {
		child, err := buildImportGraphNode(childName, children[childName], lock, nextStack, false)
		if err != nil {
			return err
		}
		node.Children = append(node.Children, child)
	}
	return nil
}

func collectTransitiveImports(nodes []*importGraphNode, directSources map[string]bool) map[string]packman.LockedPack {
	transitive := make(map[string]packman.LockedPack)
	var walk func(node *importGraphNode)
	walk = func(node *importGraphNode) {
		if node == nil {
			return
		}
		if node.HasLock && !directSources[node.Import.Source] {
			transitive[node.Import.Source] = node.Resolved
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, node := range nodes {
		for _, child := range node.Children {
			walk(child)
		}
	}
	return transitive
}

func findImportWhyMatches(nodes []*importGraphNode, target string) ([][]*importGraphNode, error) {
	sourceMatches, nameMatches := collectImportWhyMatches(nodes, target)
	if len(sourceMatches) > 0 {
		return sourceMatches, nil
	}
	if len(nameMatches) == 0 {
		return nil, fmt.Errorf("import %q not found", target)
	}
	return resolveImportWhyNameMatches(target, nameMatches)
}

func collectImportWhyMatches(nodes []*importGraphNode, target string) ([][]*importGraphNode, [][]*importGraphNode) {
	var sourceMatches [][]*importGraphNode
	var nameMatches [][]*importGraphNode
	var walk func(node *importGraphNode, path []*importGraphNode)
	walk = func(node *importGraphNode, path []*importGraphNode) {
		if node == nil {
			return
		}
		path = append(path, node)
		if node.Import.Source == target {
			sourceMatches = append(sourceMatches, append([]*importGraphNode(nil), path...))
		}
		if node.Name == target || importDisplayName(node.Name) == target {
			nameMatches = append(nameMatches, append([]*importGraphNode(nil), path...))
		}
		for _, child := range node.Children {
			walk(child, path)
		}
	}
	for _, node := range nodes {
		walk(node, nil)
	}
	return sourceMatches, nameMatches
}

func resolveImportWhyNameMatches(target string, nameMatches [][]*importGraphNode) ([][]*importGraphNode, error) {
	sources := make(map[string]bool)
	for _, path := range nameMatches {
		last := path[len(path)-1]
		sources[last.Import.Source] = true
	}
	if len(sources) > 1 {
		options := make([]string, 0, len(sources))
		for source := range sources {
			options = append(options, source)
		}
		sort.Strings(options)
		return nil, fmt.Errorf("import %q is ambiguous; use one of: %s", target, strings.Join(options, ", "))
	}

	return nameMatches, nil
}

func importDisplayName(name string) string {
	if rest, ok := strings.CutPrefix(name, "default-rig:"); ok {
		return rest
	}
	return name
}

func writeImportWhy(stdout io.Writer, target string, matches [][]*importGraphNode) error {
	if len(matches) == 0 {
		return fmt.Errorf("no matches")
	}
	primary := matches[0][len(matches[0])-1]
	if err := writeImportWhySummary(stdout, target, primary, hasDirectImportWhyMatch(matches)); err != nil {
		return err
	}
	if err := writeImportWhyDetails(stdout, primary); err != nil {
		return err
	}
	return writeImportWhyPaths(stdout, matches)
}

func importWhyLabel(target string, primary *importGraphNode) string {
	if primary.Name == "" {
		return target
	}
	if target == primary.Import.Source {
		return primary.Import.Source
	}
	return primary.Name
}

func hasDirectImportWhyMatch(matches [][]*importGraphNode) bool {
	for _, path := range matches {
		if len(path) == 1 {
			return true
		}
	}
	return false
}

func writeImportWhySummary(stdout io.Writer, target string, primary *importGraphNode, direct bool) error {
	relation := "present transitively"
	if direct {
		relation = "a direct import"
	}
	_, err := fmt.Fprintf(stdout, "%s is %s\n", importWhyLabel(target, primary), relation)
	return err
}

func writeImportWhyDetails(stdout io.Writer, primary *importGraphNode) error {
	if _, err := fmt.Fprintf(stdout, "source: %s\n", primary.Import.Source); err != nil {
		return err
	}
	if primary.Import.Version != "" {
		if _, err := fmt.Fprintf(stdout, "constraint: %s\n", primary.Import.Version); err != nil {
			return err
		}
	}
	if primary.HasLock {
		if _, err := fmt.Fprintf(stdout, "resolved: %s\n", primary.Resolved.Version); err != nil {
			return err
		}
	}
	return nil
}

func writeImportWhyPaths(stdout io.Writer, matches [][]*importGraphNode) error {
	for _, path := range matches {
		if len(path) <= 1 {
			continue
		}
		names := make([]string, 0, len(path))
		for _, node := range path {
			names = append(names, node.Name)
		}
		if _, err := fmt.Fprintf(stdout, "via: %s\n", strings.Join(names, " -> ")); err != nil {
			return err
		}
	}
	return nil
}

func loadCityPackManifestFS(fs fsys.FS, cityPath string) (*cityPackManifest, error) {
	path := filepath.Join(cityPath, "pack.toml")
	data, err := fs.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		return defaultCityPackManifest(fs, cityPath), nil
	}
	return decodeCityPackManifest(fs, cityPath, data)
}

// defaultCityPackManifest returns the initial manifest for a new city.
func defaultCityPackManifest(fs fsys.FS, cityPath string) *cityPackManifest {
	return &cityPackManifest{
		CityPackManifestBody: CityPackManifestBody{
			Pack: config.PackMeta{
				Name:   defaultCityPackName(fs, cityPath),
				Schema: cityPackSchema,
			},
			Imports: make(map[string]config.Import),
		},
	}
}

// decodeCityPackManifest decodes and fills defaults for a stored manifest.
func decodeCityPackManifest(fs fsys.FS, cityPath string, data []byte) (*cityPackManifest, error) {
	var manifest cityPackManifest
	if _, err := toml.Decode(string(data), &manifest); err != nil {
		return nil, fmt.Errorf("parsing pack.toml: %w", err)
	}
	if manifest.Pack.Name == "" {
		manifest.Pack.Name = defaultCityPackName(fs, cityPath)
	}
	if manifest.Pack.Schema == 0 {
		manifest.Pack.Schema = cityPackSchema
	}
	if manifest.Imports == nil {
		manifest.Imports = make(map[string]config.Import)
	}
	if len(manifest.Defaults.Rig.Imports) > 0 {
		ordered, err := config.LoadRootPackDefaultRigImports(fs, cityPath)
		if err != nil {
			return nil, err
		}
		manifest.DefaultRigImportOrder = make([]string, 0, len(ordered))
		for _, bound := range ordered {
			manifest.DefaultRigImportOrder = append(manifest.DefaultRigImportOrder, bound.Binding)
		}
	}
	return &manifest, nil
}

func writeCityPackManifest(fs fsys.FS, cityPath string, manifest *cityPackManifest) error {
	if manifest == nil {
		manifest = &cityPackManifest{}
	}
	if manifest.Pack.Name == "" {
		manifest.Pack.Name = defaultCityPackName(fs, cityPath)
	}
	if manifest.Pack.Schema == 0 {
		manifest.Pack.Schema = cityPackSchema
	}
	if manifest.Imports == nil {
		manifest.Imports = make(map[string]config.Import)
	}

	var buf bytes.Buffer
	body := manifest.CityPackManifestBody
	if err := toml.NewEncoder(&buf).Encode(body); err != nil {
		return fmt.Errorf("encoding pack.toml: %w", err)
	}
	if err := writeOrderedDefaultRigImports(&buf, manifest); err != nil {
		return err
	}
	return fsys.WriteFileAtomic(fs, filepath.Join(cityPath, "pack.toml"), buf.Bytes(), 0o644)
}

func writeOrderedDefaultRigImports(buf *bytes.Buffer, manifest *cityPackManifest) error {
	names := orderedDefaultRigImportNames(manifest)
	if len(names) == 0 {
		return nil
	}

	for _, name := range names {
		imp := manifest.Defaults.Rig.Imports[name]
		fmt.Fprintf(buf, "\n[defaults.rig.imports.%s]\n", strconv.Quote(name)) //nolint:errcheck
		if err := toml.NewEncoder(buf).Encode(imp); err != nil {
			return fmt.Errorf("encoding defaults.rig.imports.%s: %w", name, err)
		}
	}
	return nil
}

// orderedDefaultRigImportNames keeps explicit order and sorts remaining imports.
func orderedDefaultRigImportNames(manifest *cityPackManifest) []string {
	if manifest == nil || len(manifest.Defaults.Rig.Imports) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(manifest.Defaults.Rig.Imports))
	names := make([]string, 0, len(manifest.Defaults.Rig.Imports))
	for _, name := range manifest.DefaultRigImportOrder {
		if _, ok := manifest.Defaults.Rig.Imports[name]; ok && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	var remaining []string
	for name := range manifest.Defaults.Rig.Imports {
		if !seen[name] {
			remaining = append(remaining, name)
		}
	}
	sort.Strings(remaining)
	return append(names, remaining...)
}

func defaultCityPackName(fs fsys.FS, cityPath string) string {
	cfg, err := config.Load(fs, filepath.Join(cityPath, "city.toml"))
	if err == nil {
		return config.EffectiveCityName(cfg, filepath.Base(cityPath))
	}
	return filepath.Base(cityPath)
}

func deriveImportName(source string) string {
	trimmed := strings.TrimSuffix(strings.TrimRight(source, "/"), ".git")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	if i := strings.LastIndex(trimmed, ":"); i >= 0 && !strings.Contains(trimmed, string(filepath.Separator)) {
		trimmed = trimmed[i+1:]
	}
	return trimmed
}

func isRemoteImportSource(source string) bool {
	return strings.HasPrefix(source, "git@") ||
		strings.HasPrefix(source, "ssh://") ||
		strings.HasPrefix(source, "https://") ||
		strings.HasPrefix(source, "http://") ||
		strings.HasPrefix(source, "file://") ||
		strings.HasPrefix(source, "github.com/")
}

func hasRepositoryRefInSource(source string) bool {
	if strings.Contains(source, "/tree/") {
		return true
	}
	if i := strings.Index(source, "://"); i >= 0 {
		return strings.Contains(source[i+3:], "#")
	}
	return strings.Contains(source, "#")
}

func defaultImportVersionForSource(source string) (string, error) {
	resolved, err := resolveImportVersion.v(source, "")
	if err == nil {
		return defaultImportConstraint.v(resolved.Version)
	}
	if !errors.Is(err, packman.ErrNoSemverTags) {
		return "", err
	}
	commit, err := resolveImportHeadCommit.v(source)
	if err != nil {
		return "", err
	}
	return "sha:" + commit, nil
}

func normalizeImportAddSource(fs fsys.FS, cityPath, source string) (string, bool, error) {
	if isRemoteImportSource(source) {
		return source, true, nil
	}

	targetDir, err := resolveImportAddPath(cityPath, source)
	if err != nil {
		return "", false, err
	}
	if err := validateImportPackTarget(fs, targetDir); err != nil {
		return "", false, err
	}

	canonical, ok, err := canonicalizeLocalGitImportSource(targetDir)
	if err != nil {
		return "", false, err
	}
	if ok {
		return canonical, true, nil
	}
	return source, false, nil
}

func resolveImportAddPath(cityPath, source string) (string, error) {
	switch {
	case strings.HasPrefix(source, "//"):
		return filepath.Join(cityPath, strings.TrimPrefix(source, "//")), nil
	case source == "~" || strings.HasPrefix(source, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving home dir: %w", err)
		}
		return filepath.Join(home, strings.TrimPrefix(source, "~/")), nil
	case filepath.IsAbs(source):
		return source, nil
	default:
		return filepath.Join(cityPath, source), nil
	}
}

func validateImportPackTarget(fs fsys.FS, targetDir string) error {
	info, err := fs.Stat(targetDir)
	if err != nil {
		return fmt.Errorf("resolving source: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source is not a directory")
	}
	packPath := filepath.Join(targetDir, "pack.toml")
	if _, err := fs.Stat(packPath); err != nil {
		return fmt.Errorf("invalid pack target: missing pack.toml")
	}
	if _, err := config.Load(fs, packPath); err != nil {
		return fmt.Errorf("invalid pack target: %w", err)
	}
	return nil
}

func canonicalizeLocalGitImportSource(targetDir string) (string, bool, error) {
	repoRoot, ok, err := localGitRepoRoot(targetDir)
	if err != nil || !ok {
		return "", ok, err
	}
	resolvedTarget, err := filepath.EvalSymlinks(targetDir)
	if err != nil {
		resolvedTarget = targetDir
	}
	rel, err := filepath.Rel(repoRoot, resolvedTarget)
	if err != nil {
		return "", false, fmt.Errorf("computing import subpath: %w", err)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(repoRoot)}
	canonical := u.String()
	if rel != "." {
		canonical += "//" + filepath.ToSlash(rel)
	}
	return canonical, true, nil
}

func localGitRepoRoot(targetDir string) (string, bool, error) {
	cmd := exec.Command("git", "-C", targetDir, "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := string(out)
		if strings.Contains(text, "not a git repository") {
			return "", false, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("probing git target: %w", err)
	}
	return strings.TrimSpace(string(out)), true, nil
}

func defaultImportHeadCommit(source string) (string, error) {
	cloneURL := config.NormalizeRemoteSource(source)
	cmd := exec.Command("git", "ls-remote", cloneURL, "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("resolving HEAD for %q: %w", source, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return "", fmt.Errorf("resolving HEAD for %q: empty response", source)
	}
	return fields[0], nil
}
