package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/spf13/cobra"
)

const initPackSchemaVersion = 2

type initPackMeta struct {
	Name        string                   `toml:"name"`
	Version     string                   `toml:"version,omitempty"`
	Schema      int                      `toml:"schema"`
	Description string                   `toml:"description,omitempty"`
	RequiresGC  string                   `toml:"requires_gc,omitempty"`
	Includes    []string                 `toml:"includes,omitempty"`
	Requires    []config.PackRequirement `toml:"requires,omitempty"`
}

type packDefaults struct {
	Rig packRigDefaults `toml:"rig,omitempty"`
}

type packRigDefaults struct {
	Imports map[string]config.Import `toml:"imports,omitempty"`
}

type initPackConfig struct {
	Pack initPackMeta `toml:"pack"`
	InitPackSections
}

type InitPackSections struct {
	Imports        map[string]config.Import       `toml:"imports,omitempty"`
	AgentDefaults  config.AgentDefaults           `toml:"agent_defaults,omitempty"`
	AgentsDefaults config.AgentDefaults           `toml:"agents,omitempty" jsonschema:"-"`
	Defaults       packDefaults                   `toml:"defaults,omitempty"`
	Agents         []config.Agent                 `toml:"agent"`
	NamedSessions  []config.NamedSession          `toml:"named_session,omitempty"`
	Services       []config.Service               `toml:"service,omitempty"`
	Providers      map[string]config.ProviderSpec `toml:"providers,omitempty"`
	Formulas       config.FormulasConfig          `toml:"formulas,omitempty"`
	Patches        config.Patches                 `toml:"patches,omitempty"`
	Doctor         []config.PackDoctorEntry       `toml:"doctor,omitempty"`
	Commands       []config.PackCommandEntry      `toml:"commands,omitempty"`
	Global         config.PackGlobal              `toml:"global,omitempty"`
}

var initConventionDirs = []string{
	"agents",
	"commands",
	"doctor",
	citylayout.FormulasRoot,
	citylayout.OrdersRoot,
	"template-fragments",
	"overlays",
	"assets",
}

// wizardConfig carries the results of the interactive init wizard (or defaults
// for non-interactive paths). doInit uses it to decide which config to write.
type wizardConfig struct {
	interactive      bool   // true if the wizard ran with user interaction
	configName       string // canonical values: "minimal", "gastown", or "custom"
	provider         string // built-in provider key, or "" if startCommand set
	startCommand     string // custom start command (workspace-level)
	bootstrapProfile string // hosted bootstrap profile, or "" for local defaults
}

// defaultWizardConfig returns a non-interactive wizardConfig that produces
// a single mayor agent with no provider.
func defaultWizardConfig() wizardConfig {
	return wizardConfig{configName: "minimal"}
}

func canBootstrapExistingCity(wiz wizardConfig) bool {
	return wiz == defaultWizardConfig()
}

const (
	bootstrapProfileK8sCell          = "k8s-cell"
	bootstrapProfileSingleHostCompat = "single-host-compat"
)

// isTerminal reports whether f is connected to a terminal (not a pipe or file).
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// readLine reads a single line from br and returns it trimmed.
// Returns empty string on EOF or error.
func readLine(br *bufio.Reader) string {
	line, err := br.ReadString('\n')
	if err != nil {
		return strings.TrimSpace(line)
	}
	return strings.TrimSpace(line)
}

// runWizard runs the interactive init wizard, asking the user to choose a
// config template and a coding agent provider. If stdin is nil, returns
// defaultWizardConfig() (non-interactive).
func runWizard(stdin io.Reader, stdout io.Writer) wizardConfig {
	if stdin == nil {
		return defaultWizardConfig()
	}

	br := bufio.NewReader(stdin)
	configName := promptWizardTemplate(br, stdout)

	// Custom config → skip agent question, return minimal config.
	if configName == "custom" {
		return wizardConfig{
			interactive: true,
			configName:  "custom",
		}
	}

	order := config.BuiltinProviderOrder()
	builtins := config.BuiltinProviders()
	customNum := len(order) + 1
	promptWizardAgentMenu(stdout, order, builtins, customNum)
	provider, startCommand := promptWizardAgent(br, stdout, order, builtins, customNum)

	return wizardConfig{
		interactive:  true,
		configName:   configName,
		provider:     provider,
		startCommand: startCommand,
	}
}

func promptWizardTemplate(br *bufio.Reader, stdout io.Writer) string {
	fmt.Fprintln(stdout, "Welcome to Gas City SDK!")                                //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "")                                                        //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "Choose a config template:")                               //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "  1. minimal   — default coding agent (default)")         //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "  2. gastown   — multi-agent orchestration pack")         //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "  3. custom    — empty workspace, configure it yourself") //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "Template [1]: ")                                           //nolint:errcheck // best-effort stdout
	choice := readLine(br)
	switch choice {
	case "2", "gastown":
		return "gastown"
	case "3", "custom":
		return "custom"
	case "", "1", "minimal", "tutorial":
		return "minimal"
	default:
		fmt.Fprintf(stdout, "Unknown template %q, using minimal.\n", choice) //nolint:errcheck // best-effort stdout
		return "minimal"
	}
}

func promptWizardAgentMenu(stdout io.Writer, order []string, builtins map[string]config.ProviderSpec, customNum int) {
	fmt.Fprintln(stdout, "")                          //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "Choose your coding agent:") //nolint:errcheck // best-effort stdout
	for i, name := range order {
		suffix := ""
		if i == 0 {
			suffix = "  (default)"
		}
		fmt.Fprintf(stdout, "  %d. %s%s\n", i+1, builtins[name].DisplayName, suffix) //nolint:errcheck // best-effort stdout
	}
	fmt.Fprintf(stdout, "  %d. Custom command\n", customNum) //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "Agent [1]: ")                       //nolint:errcheck // best-effort stdout
}

func promptWizardAgent(br *bufio.Reader, stdout io.Writer, order []string, builtins map[string]config.ProviderSpec, customNum int) (string, string) {
	choice := readLine(br)
	provider := resolveAgentChoice(choice, order, builtins, customNum)
	if provider != "" {
		return provider, ""
	}
	if choice == fmt.Sprintf("%d", customNum) || choice == "Custom command" {
		fmt.Fprintf(stdout, "Enter start command: ") //nolint:errcheck // best-effort stdout
		return "", readLine(br)
	}
	if choice != "" {
		fmt.Fprintf(stdout, "Unknown agent %q, using %s.\n", choice, builtins[order[0]].DisplayName) //nolint:errcheck // best-effort stdout
	}
	return order[0], ""
}

// resolveAgentChoice maps user input to a provider name. Input can be a
// number (1-based), a display name, or a provider key. Returns "" if the
// input doesn't match any built-in provider.
func resolveAgentChoice(input string, order []string, builtins map[string]config.ProviderSpec, _ int) string {
	if input == "" {
		return order[0]
	}
	// Check by number.
	n, err := strconv.Atoi(input)
	if err == nil && n >= 1 && n <= len(order) {
		return order[n-1]
	}
	// Check by display name or provider key.
	for _, name := range order {
		if input == builtins[name].DisplayName || input == name {
			return name
		}
	}
	return ""
}

const initProgressSteps = 8

// initExitAlreadyInitialized is the process exit code for an init request
// that targets an already-initialized city. The supervisor API depends on
// this value to translate gc init conflicts into HTTP 409.
const initExitAlreadyInitialized = 2

func logInitProgress(stdout io.Writer, step int, msg string) {
	if stdout == nil {
		return
	}
	fmt.Fprintf(stdout, "[%d/%d] %s\n", step, initProgressSteps, msg) //nolint:errcheck // best-effort stdout
}

func initAlreadyInitialized(stderr io.Writer) int {
	fmt.Fprintln(stderr, "gc init: already initialized") //nolint:errcheck // best-effort stderr
	return initExitAlreadyInitialized
}

func newInitCmd(stdout, stderr io.Writer) *cobra.Command {
	var fileFlag string
	var fromFlag string
	var nameFlag string
	var providerFlag string
	var bootstrapProfileFlag string
	var skipProviderReadiness bool
	cmd := &cobra.Command{
		Use:   "init [path]",
		Short: "Initialize a new city",
		Long: `Create a new Gas City workspace in the given directory (or cwd).

Runs an interactive wizard to choose a config template and coding agent
provider. Creates the .gc/ runtime directory plus pack.toml, city.toml,
the standard top-level directories, and .template.md prompt templates, then
materializes builtin packs under .gc/system/packs. Use --provider to create the default minimal city
non-interactively, or --file to initialize from an existing TOML config file.`,
		Example: `  gc init
  gc init ~/my-city
  gc init --provider codex ~/my-city
  gc init --provider codex --bootstrap-profile k8s-cell /city
  gc init --name my-city
  gc init --from ~/elan --name elan /city
  gc init --file examples/gastown.toml ~/bright-lights`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if fromFlag != "" {
				return exitForCode(cmdInitFromDirWithOptions(fromFlag, args, nameFlag, stdout, stderr, skipProviderReadiness))
			}
			if fileFlag != "" {
				return exitForCode(cmdInitFromFileWithOptions(fileFlag, args, nameFlag, stdout, stderr, skipProviderReadiness))
			}
			return exitForCode(cmdInitWithOptions(args, providerFlag, bootstrapProfileFlag, nameFlag, stdout, stderr, skipProviderReadiness))
		},
	}
	cmd.Flags().StringVar(&fileFlag, "file", "", "path to a TOML file to use as city.toml")
	cmd.Flags().StringVar(&fromFlag, "from", "", "path to an example city directory to copy")
	cmd.Flags().StringVar(&nameFlag, "name", "", "workspace name (default: target directory basename)")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "built-in workspace provider to use for the default mayor config")
	cmd.Flags().StringVar(&bootstrapProfileFlag, "bootstrap-profile", "", "bootstrap profile to apply for hosted/container defaults")
	cmd.Flags().BoolVar(&skipProviderReadiness, "skip-provider-readiness", false, "skip provider login/readiness checks during init and continue startup")
	cmd.MarkFlagsMutuallyExclusive("file", "from")
	cmd.MarkFlagsMutuallyExclusive("provider", "file")
	cmd.MarkFlagsMutuallyExclusive("provider", "from")
	cmd.MarkFlagsMutuallyExclusive("bootstrap-profile", "file")
	cmd.MarkFlagsMutuallyExclusive("bootstrap-profile", "from")
	return cmd
}

// cmdInit initializes a new city at the given path (or cwd if no path given).
// Runs the interactive wizard to choose a config template and provider.
// Creates the runtime scaffold and city.toml. If the bead provider is "bd", also
// runs bd init.
func cmdInit(args []string, providerFlag, bootstrapProfileFlag string, stdout, stderr io.Writer) int {
	return cmdInitWithOptions(args, providerFlag, bootstrapProfileFlag, "", stdout, stderr, false)
}

func cmdInitWithOptions(args []string, providerFlag, bootstrapProfileFlag, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	cityPath, err := initTargetPath(args)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if handled, code := resumeExistingInitIfPossible(fsys.OSFS{}, cityPath, stdout, stderr, "gc init", true, skipProviderReadiness); handled {
		return code
	}
	wiz, err := chooseInitWizard(providerFlag, bootstrapProfileFlag, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if code := doInit(fsys.OSFS{}, cityPath, wiz, nameOverride, stdout, stderr); code != 0 {
		return code
	}
	return finalizeInit(cityPath, stdout, stderr, initFinalizeOptions{
		skipProviderReadiness: skipProviderReadiness,
		showProgress:          true,
		commandName:           "gc init",
	})
}

func initTargetPath(args []string) (string, error) {
	if len(args) > 0 {
		return filepath.Abs(args[0])
	}
	return os.Getwd()
}

func chooseInitWizard(providerFlag, bootstrapProfileFlag string, stdout io.Writer) (wizardConfig, error) {
	if providerFlag != "" || bootstrapProfileFlag != "" {
		return initWizardConfig(providerFlag, bootstrapProfileFlag)
	}
	if !isTerminal(os.Stdin) {
		return defaultWizardConfig(), nil
	}
	wiz := runWizard(os.Stdin, stdout)
	maybePrintWizardProviderGuidance(wiz, stdout)
	return wiz, nil
}

func resumeExistingInitIfPossible(fs fsys.FS, cityPath string, stdout, stderr io.Writer, commandName string, showProgress bool, skipProviderReadiness bool) (bool, int) {
	if !cityCanResumeInitFS(fs, cityPath) {
		return false, 0
	}
	if stdout != nil {
		fmt.Fprintf(stdout, "City %q already exists; reusing existing configuration and resuming startup checks.\n", filepath.Base(cityPath)) //nolint:errcheck // best-effort stdout
	}
	return true, finalizeInit(cityPath, stdout, stderr, initFinalizeOptions{
		skipProviderReadiness: skipProviderReadiness,
		showProgress:          showProgress,
		commandName:           commandName,
	})
}

func initWizardConfig(providerFlag, bootstrapProfileFlag string) (wizardConfig, error) {
	provider, err := normalizeInitProvider(providerFlag)
	if err != nil {
		return wizardConfig{}, err
	}
	bootstrapProfile, err := normalizeBootstrapProfile(bootstrapProfileFlag)
	if err != nil {
		return wizardConfig{}, err
	}
	return wizardConfig{
		configName:       "minimal",
		provider:         provider,
		bootstrapProfile: bootstrapProfile,
	}, nil
}

func normalizeInitProvider(provider string) (string, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return "", nil
	}
	if _, ok := config.BuiltinProviders()[provider]; ok {
		return provider, nil
	}
	return "", fmt.Errorf("unknown provider %q (expected one of: %s)", provider, strings.Join(config.BuiltinProviderOrder(), ", "))
}

func normalizeBootstrapProfile(profile string) (string, error) {
	switch strings.TrimSpace(profile) {
	case "":
		return "", nil
	case bootstrapProfileK8sCell, "kubernetes", "kubernetes-cell":
		return bootstrapProfileK8sCell, nil
	case bootstrapProfileSingleHostCompat:
		return bootstrapProfileSingleHostCompat, nil
	default:
		return "", fmt.Errorf("unknown bootstrap profile %q", profile)
	}
}

func initPromptTemplatePath(templatePath string) (string, bool) {
	if !strings.HasPrefix(templatePath, citylayout.PromptsRoot+string(filepath.Separator)) {
		return "", false
	}
	base := filepath.Base(templatePath)
	switch {
	case strings.HasSuffix(base, canonicalPromptTemplateSuffix):
		base = strings.TrimSuffix(base, canonicalPromptTemplateSuffix)
	case strings.HasSuffix(base, legacyPromptTemplateSuffix):
		base = strings.TrimSuffix(base, legacyPromptTemplateSuffix)
	case strings.HasSuffix(base, ".md"):
		base = strings.TrimSuffix(base, ".md")
	default:
		return "", false
	}
	if base == "" {
		return "", false
	}
	return filepath.Join("agents", base, "prompt.template.md"), true
}

func rewriteInitPromptTemplates(cfg *config.City) {
	if cfg == nil {
		return
	}
	for i := range cfg.Agents {
		if next, ok := initPromptTemplatePath(cfg.Agents[i].PromptTemplate); ok {
			cfg.Agents[i].PromptTemplate = next
		}
	}
}

func ensureInitConventionDirs(fs fsys.FS, cityPath string) error {
	for _, rel := range initConventionDirs {
		if err := fs.MkdirAll(filepath.Join(cityPath, rel), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func writeInitPackToml(fs fsys.FS, cityPath string, packCfg initPackConfig) error {
	content, err := marshalInitPackConfig(packCfg)
	if err != nil {
		return err
	}
	return fs.WriteFile(filepath.Join(cityPath, "pack.toml"), content, 0o644)
}

func marshalInitPackConfig(cfg initPackConfig) ([]byte, error) {
	type encodedInitPackMeta struct {
		Name        string                   `toml:"name"`
		Version     string                   `toml:"version,omitempty"`
		Schema      int                      `toml:"schema"`
		Description string                   `toml:"description,omitempty"`
		RequiresGC  string                   `toml:"requires_gc,omitempty"`
		Includes    []string                 `toml:"includes,omitempty"`
		Requires    []config.PackRequirement `toml:"requires,omitempty"`
	}
	type encodedInitPackConfig struct {
		Pack          encodedInitPackMeta            `toml:"pack"`
		Imports       map[string]config.Import       `toml:"imports,omitempty"`
		AgentDefaults *config.AgentDefaults          `toml:"agent_defaults,omitempty"`
		Defaults      *packDefaults                  `toml:"defaults,omitempty"`
		Agents        []config.Agent                 `toml:"agent,omitempty"`
		NamedSessions []config.NamedSession          `toml:"named_session,omitempty"`
		Services      []config.Service               `toml:"service,omitempty"`
		Providers     map[string]config.ProviderSpec `toml:"providers,omitempty"`
		Formulas      *config.FormulasConfig         `toml:"formulas,omitempty"`
		Patches       *config.Patches                `toml:"patches,omitempty"`
		Doctor        []config.PackDoctorEntry       `toml:"doctor,omitempty"`
		Commands      []config.PackCommandEntry      `toml:"commands,omitempty"`
		Global        *config.PackGlobal             `toml:"global,omitempty"`
	}

	encCfg := encodedInitPackConfig{
		Pack: encodedInitPackMeta{
			Name:        cfg.Pack.Name,
			Version:     cfg.Pack.Version,
			Schema:      cfg.Pack.Schema,
			Description: cfg.Pack.Description,
			RequiresGC:  cfg.Pack.RequiresGC,
			Includes:    cfg.Pack.Includes,
			Requires:    cfg.Pack.Requires,
		},
		Imports:       cfg.Imports,
		Agents:        cfg.Agents,
		NamedSessions: cfg.NamedSessions,
		Services:      cfg.Services,
		Providers:     cfg.Providers,
		Doctor:        cfg.Doctor,
		Commands:      cfg.Commands,
	}
	if !isZeroValue(cfg.AgentDefaults) {
		encCfg.AgentDefaults = &cfg.AgentDefaults
	}
	if !isZeroValue(cfg.Defaults) {
		encCfg.Defaults = &cfg.Defaults
	}
	if !isZeroValue(cfg.Formulas) {
		encCfg.Formulas = &cfg.Formulas
	}
	if !isZeroValue(cfg.Patches) {
		encCfg.Patches = &cfg.Patches
	}
	if !isZeroValue(cfg.Global) {
		encCfg.Global = &cfg.Global
	}

	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(encCfg); err != nil {
		return nil, fmt.Errorf("marshal pack.toml: %w", err)
	}
	return buf.Bytes(), nil
}

func isZeroValue(v any) bool {
	return reflect.ValueOf(v).IsZero()
}

func newInitPackConfig(cityName string) initPackConfig {
	return initPackConfig{
		Pack: initPackMeta{
			Name:   cityName,
			Schema: initPackSchemaVersion,
		},
	}
}

// splitInitConfig separates a composed init template City into its
// portable pack-first shape and the machine-local city runtime shape:
//
//   - pack.toml owns the portable definition: [pack], [[agent]],
//     [[named_session]], [imports.*], [providers.*], agent/service
//     patches, formulas, and agent_defaults.
//   - city.toml keeps only runtime-local deployment settings (e.g.
//     workspace.provider, workspace.start_command, api, daemon, beads).
//   - workspace.name and workspace.prefix migrate to .gc/site.toml via
//     persistInitWorkspaceIdentity, so they are cleared here to avoid
//     duplicating the city's machine-local identity in city.toml.
func splitInitConfig(cityName string, cfg *config.City) (initPackConfig, config.City) {
	packCfg := newInitPackConfig(cityName)
	if cfg == nil {
		return packCfg, config.City{}
	}
	cityCfg := initCityConfigWithoutPack(cfg)
	packCfg.Agents = append([]config.Agent(nil), cfg.Agents...)
	packCfg.NamedSessions = append([]config.NamedSession(nil), cfg.NamedSessions...)
	packCfg.Imports = copyInitImports(cfg.Imports)
	packCfg.Providers = copyInitProviders(cfg.Providers)
	packCfg.AgentDefaults = cfg.AgentDefaults
	if isZeroValue(packCfg.AgentDefaults) && !isZeroValue(cfg.AgentsDefaults) {
		packCfg.AgentDefaults = cfg.AgentsDefaults
	}
	packCfg.Formulas = cfg.Formulas
	packCfg.Patches = cfg.Patches
	moveInitServices(&packCfg, &cityCfg, cfg.Services)
	moveInitIncludes(&packCfg, &cityCfg, cfg.Workspace.Includes)
	moveInitDefaultRigImports(&packCfg, &cityCfg, cfg.DefaultRigImports)
	return packCfg, cityCfg
}

func initCityConfigWithoutPack(cfg *config.City) config.City {
	cityCfg := *cfg
	cityCfg.Agents = nil
	cityCfg.NamedSessions = nil
	cityCfg.Imports = nil
	cityCfg.Providers = nil
	cityCfg.Services = nil
	cityCfg.Formulas = config.FormulasConfig{}
	cityCfg.Patches = config.Patches{}
	cityCfg.AgentDefaults = config.AgentDefaults{}
	cityCfg.AgentsDefaults = config.AgentDefaults{}
	cityCfg.Workspace.Name = ""
	cityCfg.Workspace.Prefix = ""
	return cityCfg
}

func copyInitImports(imports map[string]config.Import) map[string]config.Import {
	if len(imports) == 0 {
		return nil
	}
	copy := make(map[string]config.Import, len(imports))
	for name, value := range imports {
		copy[name] = value
	}
	return copy
}

func copyInitProviders(providers map[string]config.ProviderSpec) map[string]config.ProviderSpec {
	if len(providers) == 0 {
		return nil
	}
	copy := make(map[string]config.ProviderSpec, len(providers))
	for name, value := range providers {
		copy[name] = value
	}
	return copy
}

func moveInitServices(packCfg *initPackConfig, cityCfg *config.City, services []config.Service) {
	for _, service := range services {
		if service.PublishMode == "direct" {
			cityCfg.Services = append(cityCfg.Services, service)
			continue
		}
		packCfg.Services = append(packCfg.Services, service)
	}
}

func moveInitIncludes(packCfg *initPackConfig, cityCfg *config.City, includes []string) {
	if len(includes) == 0 {
		return
	}
	packCfg.Pack.Includes = appendUniqueStrings(append([]string(nil), packCfg.Pack.Includes...), includes...)
	cityCfg.Workspace.Includes = nil
}

func moveInitDefaultRigImports(packCfg *initPackConfig, cityCfg *config.City, imports map[string]config.Import) {
	if len(imports) == 0 {
		return
	}
	packCfg.Defaults = packDefaults{Rig: packRigDefaults{Imports: copyInitImports(imports)}}
	cityCfg.Workspace.DefaultRigIncludes = nil
}

func decodeInitPackTemplate(data []byte, cityName string) (initPackConfig, error) {
	cfg := newInitPackConfig(cityName)
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return initPackConfig{}, fmt.Errorf("parse pack template: %w", err)
	}
	cfg.Pack.Name = cityName
	cfg.Pack.Schema = initPackSchemaVersion
	return cfg, nil
}

func applyInitPackTemplateExtras(dst *initPackConfig, src initPackConfig) {
	if dst == nil {
		return
	}
	dst.Pack.Version = src.Pack.Version
	dst.Pack.Description = src.Pack.Description
	dst.Pack.RequiresGC = src.Pack.RequiresGC
	dst.Pack.Includes = appendUniqueStrings(
		append([]string(nil), dst.Pack.Includes...),
		src.Pack.Includes...,
	)
	dst.Pack.Requires = append([]config.PackRequirement(nil), src.Pack.Requires...)
	dst.Doctor = append([]config.PackDoctorEntry(nil), src.Doctor...)
	dst.Commands = append([]config.PackCommandEntry(nil), src.Commands...)
	if !isZeroValue(src.Global) {
		dst.Global = src.Global
	}
}

func appendUniqueStrings(dst []string, items ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, item := range dst {
		seen[item] = struct{}{}
	}
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		dst = append(dst, item)
	}
	return dst
}

func cmdInitFromFileWithOptions(fileArg string, args []string, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	var cityPath string
	if len(args) > 0 {
		var err error
		cityPath, err = filepath.Abs(args[0])
		if err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	} else {
		var err error
		cityPath, err = os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}

	return cmdInitFromTOMLFileWithOptions(fsys.OSFS{}, fileArg, cityPath, nameOverride, stdout, stderr, skipProviderReadiness)
}

// cmdInitFromTOMLFile initializes a city by copying a user-provided TOML
// file as city.toml. Creates the runtime scaffold, visible roots, and runs bead init.
func cmdInitFromTOMLFile(fs fsys.FS, tomlSrc, cityPath string, stdout, stderr io.Writer) int {
	return cmdInitFromTOMLFileWithOptions(fs, tomlSrc, cityPath, "", stdout, stderr, false)
}

func cmdInitFromTOMLFileWithOptions(fs fsys.FS, tomlSrc, cityPath, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	input, code := readInitTOMLSource(tomlSrc, cityPath, nameOverride, stderr)
	if code != 0 {
		return code
	}
	if code := prepareInitTOMLScaffold(fs, cityPath, input.cfg, stderr); code != 0 {
		return code
	}
	if code := writeInitTOMLConfig(fs, cityPath, input, stderr); code != 0 {
		return code
	}

	fmt.Fprintf(stdout, "Welcome to Gas City!\n")                                                 //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "Initialized city %q from %s.\n", input.cityName, filepath.Base(tomlSrc)) //nolint:errcheck // best-effort stdout
	return finalizeInit(cityPath, stdout, stderr, initFinalizeOptions{
		skipProviderReadiness: skipProviderReadiness,
		commandName:           "gc init",
	})
}

type initTOMLSource struct {
	cfg        *config.City
	pack       initPackConfig
	cityName   string
	cityPrefix string
}

func readInitTOMLSource(tomlSrc, cityPath, nameOverride string, stderr io.Writer) (initTOMLSource, int) {
	data, err := os.ReadFile(tomlSrc)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: reading %q: %v\n", tomlSrc, err) //nolint:errcheck // best-effort stderr
		return initTOMLSource{}, 1
	}
	cfg, err := config.Parse(data)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return initTOMLSource{}, 1
	}
	cityName := resolveCityName(nameOverride, "", cityPath)
	pack, err := decodeInitPackTemplate(data, cityName)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return initTOMLSource{}, 1
	}
	cfg.Workspace.Name = cityName
	return initTOMLSource{cfg: cfg, pack: pack, cityName: cityName, cityPrefix: strings.TrimSpace(cfg.Workspace.Prefix)}, 0
}

func prepareInitTOMLScaffold(fs fsys.FS, cityPath string, cfg *config.City, stderr io.Writer) int {
	if cityAlreadyInitializedFS(fs, cityPath) {
		return initAlreadyInitialized(stderr)
	}
	if err := ensureCityScaffoldFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := ensureInitConventionDirs(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if code := installClaudeHooks(fs, cityPath, stderr); code != 0 {
		return code
	}
	return writeInitAgentPrompts(fs, cityPath, cfg, stderr)
}

func writeInitTOMLConfig(fs fsys.FS, cityPath string, input initTOMLSource, stderr io.Writer) int {
	rewriteInitPromptTemplates(input.cfg)
	packCfg, cityCfg := splitInitConfig(input.cityName, input.cfg)
	applyInitPackTemplateExtras(&packCfg, input.pack)
	if err := writeInitPackToml(fs, cityPath, packCfg); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := ResolveFormulas(cityPath, []string{filepath.Join(cityPath, citylayout.FormulasRoot)}); err != nil {
		fmt.Fprintf(stderr, "gc init: resolving formulas: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	content, err := cityCfg.Marshal()
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	tomlPath := filepath.Join(cityPath, "city.toml")
	if err := fs.WriteFile(tomlPath, content, 0o644); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := persistInitWorkspaceIdentity(fs, cityPath, tomlPath, &cityCfg, input.cityName, input.cityPrefix); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return writeInitRuntimeMetadata(fs, cityPath, input.cfg, stderr)
}

func writeInitRuntimeMetadata(fs fsys.FS, cityPath string, cfg *config.City, stderr io.Writer) int {
	if err := ensureGitignoreEntries(fs, cityPath, cityGitignoreEntries); err != nil {
		fmt.Fprintf(stderr, "gc init: writing .gitignore: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if !shouldBootstrapScopedFileStore(cfg) {
		return 0
	}
	if err := bootstrapScopedFileProviderCityFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: bootstrapping file bead store: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

// doInit is the pure logic for "gc init". It creates the city directory
// structure and writes city.toml. Minimal configs use WizardCity
// when a provider or start command is supplied; otherwise init writes the
// default mayor-only city. Errors if the runtime scaffold already exists. Accepts an
// injected FS for testability.
func doInit(fs fsys.FS, cityPath string, wiz wizardConfig, nameOverride string, stdout, stderr io.Writer) int {
	tomlPath := filepath.Join(cityPath, citylayout.CityConfigFile)
	if cityHasScaffoldFS(fs, cityPath) {
		return initAlreadyInitialized(stderr)
	}
	if _, err := fs.Stat(tomlPath); err == nil {
		return bootstrapExistingInit(fs, cityPath, tomlPath, wiz, nameOverride, stdout, stderr)
	}
	return createInitialInit(fs, cityPath, tomlPath, wiz, nameOverride, stdout, stderr)
}

func bootstrapExistingInit(fs fsys.FS, cityPath, tomlPath string, wiz wizardConfig, nameOverride string, stdout, stderr io.Writer) int {
	if !canBootstrapExistingCity(wiz) {
		return initAlreadyInitialized(stderr)
	}
	if err := ensureCityScaffoldFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if code := installClaudeHooks(fs, cityPath, stderr); code != 0 {
		return code
	}
	if nameOverride != "" {
		if code := overrideCityName(fs, tomlPath, nameOverride, stderr); code != 0 {
			return code
		}
	}
	cityName := resolveCityName(nameOverride, "", cityPath)
	fmt.Fprintln(stdout, "Welcome to Gas City!")                              //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "Bootstrapped city %q runtime scaffold.\n", cityName) //nolint:errcheck // best-effort stdout
	return 0
}

func createInitialInit(fs fsys.FS, cityPath, tomlPath string, wiz wizardConfig, nameOverride string, stdout, stderr io.Writer) int {
	if code := prepareInitialInitDirectory(fs, cityPath, stdout, stderr); code != 0 {
		return code
	}
	cityName := resolveCityName(nameOverride, "", cityPath)
	cfg := initialInitCityConfig(cityName, wiz)
	if code := writeInitialInitConfig(fs, cityPath, tomlPath, cityName, &cfg, stdout, stderr); code != 0 {
		return code
	}
	printInitialInitResult(wiz, cityName, stdout)
	return 0
}

func prepareInitialInitDirectory(fs fsys.FS, cityPath string, stdout, stderr io.Writer) int {
	logInitProgress(stdout, 1, "Creating runtime scaffold")
	if err := ensureCityScaffoldFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := ensureInitConventionDirs(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	// Install Claude Code hooks (settings.json).
	logInitProgress(stdout, 2, "Installing hooks (Claude Code)")
	if code := installClaudeHooks(fs, cityPath, stderr); code != 0 {
		return code
	}
	return 0
}

func initialInitCityConfig(cityName string, wiz wizardConfig) config.City {
	var cfg config.City
	switch {
	case wiz.configName == "custom":
		cfg = config.DefaultCity(cityName)
	case wiz.configName == "gastown":
		cfg = config.GastownCity(cityName, wiz.provider, wiz.startCommand)
	case wiz.provider != "" || wiz.startCommand != "":
		cfg = config.WizardCity(cityName, wiz.provider, wiz.startCommand)
	default:
		cfg = config.DefaultCity(cityName)
	}
	applyBootstrapProfile(&cfg, wiz.bootstrapProfile)
	return cfg
}

func writeInitialInitConfig(fs fsys.FS, cityPath, tomlPath, cityName string, cfg *config.City, stdout, stderr io.Writer) int {
	logInitProgress(stdout, 3, "Writing default prompts")
	if code := writeInitAgentPrompts(fs, cityPath, cfg, stderr); code != 0 {
		return code
	}
	formulasDir := filepath.Join(cityPath, citylayout.FormulasRoot)
	if err := ResolveFormulas(cityPath, []string{formulasDir}); err != nil {
		fmt.Fprintf(stderr, "gc init: resolving formulas: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	rewriteInitPromptTemplates(cfg)
	packCfg, cityCfg := splitInitConfig(cityName, cfg)
	content, err := cityCfg.Marshal()
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	logInitProgress(stdout, 4, "Writing pack.toml")
	if err := writeInitPackToml(fs, cityPath, packCfg); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	logInitProgress(stdout, 5, "Writing city configuration")
	if err := fs.WriteFile(tomlPath, content, 0o644); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := persistInitWorkspaceIdentity(fs, cityPath, tomlPath, &cityCfg, cityName, strings.TrimSpace(cfg.Workspace.Prefix)); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return writeInitRuntimeMetadata(fs, cityPath, cfg, stderr)
}

func printInitialInitResult(wiz wizardConfig, cityName string, stdout io.Writer) {
	switch {
	case wiz.interactive:
		fmt.Fprintf(stdout, "Created %s config (Level 1) in %q.\n", wiz.configName, cityName) //nolint:errcheck // best-effort stdout
	case wiz.provider != "":
		fmt.Fprintln(stdout, "Welcome to Gas City!")                                                   //nolint:errcheck // best-effort stdout
		fmt.Fprintf(stdout, "Initialized city %q with default provider %q.\n", cityName, wiz.provider) //nolint:errcheck // best-effort stdout
	default:
		fmt.Fprintln(stdout, "Welcome to Gas City!")                                     //nolint:errcheck // best-effort stdout
		fmt.Fprintf(stdout, "Initialized city %q with default mayor agent.\n", cityName) //nolint:errcheck // best-effort stdout
	}
}

func applyBootstrapProfile(cfg *config.City, profile string) {
	if profile == bootstrapProfileK8sCell {
		cfg.API.Port = config.DefaultAPIPort
		cfg.API.Bind = "0.0.0.0"
		cfg.API.AllowMutations = true
	}
}

// installClaudeHooks writes Claude Code hook settings for the city.
// Delegates to hooks.Install which is idempotent (won't overwrite existing files).
func installClaudeHooks(fs fsys.FS, cityPath string, stderr io.Writer) int {
	if err := hooks.Install(fs, cityPath, cityPath, []string{"claude"}); err != nil {
		fmt.Fprintf(stderr, "gc init: installing claude hooks: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

func shouldBootstrapScopedFileStore(cfg *config.City) bool {
	if v := strings.TrimSpace(os.Getenv("GC_BEADS")); v != "" {
		return v == "file"
	}
	if cfg == nil {
		return false
	}
	return strings.TrimSpace(cfg.Beads.Provider) == "file"
}

func bootstrapScopedFileProviderCityFS(fs fsys.FS, cityPath string) error {
	if err := fs.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		return err
	}
	if err := fs.WriteFile(fileStoreLayoutMarkerPath(cityPath), []byte(fileStoreLayoutScopedV1+"\n"), 0o644); err != nil {
		return err
	}
	beadsPath := filepath.Join(cityPath, ".gc", "beads.json")
	if _, err := fs.Stat(beadsPath); err == nil {
		return nil
	}
	return fs.WriteFile(beadsPath, []byte("{\"seq\":0,\"beads\":[]}\n"), 0o644)
}

// writeInitAgentPrompts creates the agents/ directory and writes only the
// default prompt scaffolds referenced by the init template's explicit agents.
// This keeps a freshly initialized city aligned with the city.toml it writes
// instead of silently creating additional convention-discoverable agents.
func writeInitAgentPrompts(fs fsys.FS, cityPath string, cfg *config.City, stderr io.Writer) int {
	if err := fs.MkdirAll(filepath.Join(cityPath, "agents"), 0o755); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if cfg == nil {
		return 0
	}
	seen := make(map[string]bool, len(cfg.Agents))
	for _, agent := range cfg.Agents {
		dst, ok := initPromptTemplatePath(agent.PromptTemplate)
		if !ok || seen[dst] {
			continue
		}
		seen[dst] = true
		data, err := defaultPrompts.ReadFile(agent.PromptTemplate)
		if err != nil {
			fmt.Fprintf(stderr, "gc init: reading embedded %s: %v\n", agent.PromptTemplate, err) //nolint:errcheck // best-effort stderr
			return 1
		}
		dst = filepath.Join(cityPath, dst)
		if err := fs.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		if err := fs.WriteFile(dst, data, 0o644); err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}
	return 0
}

// initFromSkip returns true for files and directories that should be excluded
// when copying a city template directory via --from. Skips .gc/ runtime state.
func initFromSkip(relPath string, isDir bool) bool {
	top, _, _ := strings.Cut(relPath, string(filepath.Separator))
	if top == ".gc" {
		return true
	}
	if !isDir && strings.HasSuffix(filepath.Base(relPath), "_test.go") {
		return true
	}
	return false
}

// initFromSkipForSource returns the source-aware skip policy for gc init --from.
// PackV2 templates should not carry the deprecated top-level scripts/ shim
// forward into the new city, but real files and foreign symlink trees remain
// user-owned and are copied through unchanged.
func initFromSkipForSource(srcDir string) overlay.SkipFunc {
	return initFromSkipForSourceFS(fsys.OSFS{}, srcDir)
}

func initFromSkipForSourceFS(srcFS fsys.FS, srcDir string) overlay.SkipFunc {
	skipTopLevelScripts := shouldSkipLegacyTopLevelScripts(srcFS, srcDir)
	return func(relPath string, isDir bool) bool {
		if skipTopLevelScripts {
			top, _, _ := strings.Cut(relPath, string(filepath.Separator))
			if top == "scripts" {
				return true
			}
		}
		return initFromSkip(relPath, isDir)
	}
}

func shouldSkipLegacyTopLevelScripts(srcFS fsys.FS, srcDir string) bool {
	if sourceTemplatePackSchemaFS(srcFS, srcDir) < initPackSchemaVersion {
		return false
	}
	_, ok, err := legacyShimLinksFS(srcDir, sourceTemplateLegacyScriptOriginsFS(srcFS, srcDir), srcFS, srcDir)
	return err == nil && ok
}

func sourceTemplateLegacyScriptOriginsFS(srcFS fsys.FS, srcDir string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	add := func(candidates []string) {
		for _, dir := range candidates {
			dir = filepath.Clean(dir)
			if _, ok := seen[dir]; ok {
				continue
			}
			seen[dir] = struct{}{}
			dirs = append(dirs, dir)
		}
	}

	add(legacyLocalScriptOriginsFS(srcFS, srcDir))

	cfg, _, err := config.LoadWithIncludes(srcFS, filepath.Join(srcDir, "city.toml"))
	if err == nil {
		add(legacyScriptSourceDirsFS(srcFS, cfg.PackDirs))
	}

	return dirs
}

func sourceTemplatePackSchemaFS(srcFS fsys.FS, srcDir string) int {
	data, err := srcFS.ReadFile(filepath.Join(srcDir, "pack.toml"))
	if err != nil {
		return 0
	}
	var pc initPackConfig
	if _, err := toml.Decode(string(data), &pc); err != nil {
		return 0
	}
	return pc.Pack.Schema
}

// overrideCityName reads an existing city.toml, updates workspace.name, and writes it back.
func overrideCityName(f fsys.FS, tomlPath, name string, stderr io.Writer) int {
	cfg, err := loadCityConfigForEditFS(f, tomlPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	cfg.Workspace.Name = name
	if err := writeCityConfigForEditFS(f, tomlPath, cfg); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

// resolveCityName returns the workspace name to use during init.
// Priority: explicit --name flag > name set on the source/template config >
// target directory basename.
func resolveCityName(nameOverride, sourceName, cityPath string) string {
	if n := strings.TrimSpace(nameOverride); n != "" {
		return n
	}
	if n := strings.TrimSpace(sourceName); n != "" {
		return n
	}
	return strings.TrimSpace(filepath.Base(cityPath))
}

func cmdInitFromDirWithOptions(fromDir string, args []string, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	var cityPath string
	if len(args) > 0 {
		var err error
		cityPath, err = filepath.Abs(args[0])
		if err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	} else {
		var err error
		cityPath, err = os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}

	srcDir, err := filepath.Abs(fromDir)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	return doInitFromDirWithOptions(srcDir, cityPath, nameOverride, stdout, stderr, skipProviderReadiness)
}

// doInitFromDir copies an example city directory to a new city path,
// writes machine-local workspace identity to .gc/site.toml, and
// installs the standard runtime scaffold.
func doInitFromDir(srcDir, cityPath string, stdout, stderr io.Writer) int {
	return doInitFromDirWithOptions(srcDir, cityPath, "", stdout, stderr, false)
}

func doInitFromDirWithOptionsFS(fs fsys.FS, srcDir, cityPath, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	if code := copyInitSource(fs, srcDir, cityPath, stderr); code != 0 {
		return code
	}

	copiedToml := filepath.Join(cityPath, "city.toml")
	cfg, cityName, cityPrefix, persistSiteIdentity, err := rewriteCopiedInitFromIdentity(fs, cityPath, nameOverride)
	if err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if persistSiteIdentity {
		if err := persistInitWorkspaceIdentity(fs, cityPath, copiedToml, cfg, cityName, cityPrefix); err != nil {
			fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}
	if code := prepareCopiedInitScaffold(fs, cityPath, cfg, stderr); code != 0 {
		return code
	}
	finishCopiedInitRuntime(cityPath, copiedToml, stderr)

	fmt.Fprintln(stdout, "Welcome to Gas City!")                                           //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "Initialized city %q from %s.\n", cityName, filepath.Base(srcDir)) //nolint:errcheck // best-effort stdout
	return finalizeInit(cityPath, stdout, stderr, initFinalizeOptions{
		skipProviderReadiness: skipProviderReadiness,
		commandName:           "gc init",
	})
}

func copyInitSource(fs fsys.FS, srcDir, cityPath string, stderr io.Writer) int {
	if _, err := os.Stat(filepath.Join(srcDir, "city.toml")); err != nil {
		fmt.Fprintf(stderr, "gc init --from: source %q has no city.toml\n", srcDir) //nolint:errcheck // best-effort stderr
		return 1
	}
	if cityAlreadyInitializedFS(fs, cityPath) {
		return initAlreadyInitialized(stderr)
	}
	if err := fs.MkdirAll(cityPath, 0o755); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := overlay.CopyDirWithSkip(srcDir, cityPath, initFromSkipForSourceFS(fs, srcDir), stderr); err != nil {
		fmt.Fprintf(stderr, "gc init --from: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

func prepareCopiedInitScaffold(fs fsys.FS, cityPath string, cfg *config.City, stderr io.Writer) int {
	if err := ensureCityScaffoldFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if err := ensureInitConventionDirs(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if code := installClaudeHooks(fs, cityPath, stderr); code != 0 {
		return code
	}
	if err := ensureGitignoreEntries(fs, cityPath, cityGitignoreEntries); err != nil {
		fmt.Fprintf(stderr, "gc init: writing .gitignore: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if !shouldBootstrapScopedFileStore(cfg) {
		return 0
	}
	if err := bootstrapScopedFileProviderCityFS(fs, cityPath); err != nil {
		fmt.Fprintf(stderr, "gc init: bootstrapping file bead store: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

func finishCopiedInitRuntime(cityPath, copiedToml string, stderr io.Writer) {
	expandedCfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, copiedToml)
	if err != nil {
		return
	}
	if len(expandedCfg.FormulaLayers.City) > 0 {
		if resolveErr := ResolveFormulas(cityPath, expandedCfg.FormulaLayers.City); resolveErr != nil {
			fmt.Fprintf(stderr, "gc init: resolving formulas: %v\n", resolveErr) //nolint:errcheck // best-effort stderr
		}
	}
	pruneLegacyConfiguredScripts(cityPath, expandedCfg, func(scope string, pruneErr error) {
		fmt.Fprintf(stderr, "gc init: pruning legacy %s scripts: %v\n", scope, pruneErr) //nolint:errcheck // best-effort stderr
	})
}

func doInitFromDirWithOptions(srcDir, cityPath, nameOverride string, stdout, stderr io.Writer, skipProviderReadiness bool) int {
	return doInitFromDirWithOptionsFS(fsys.OSFS{}, srcDir, cityPath, nameOverride, stdout, stderr, skipProviderReadiness)
}

func rewriteCopiedInitFromIdentity(fs fsys.FS, cityPath, nameOverride string) (*config.City, string, string, bool, error) {
	copiedToml := filepath.Join(cityPath, "city.toml")
	data, err := fs.ReadFile(copiedToml)
	if err != nil {
		return nil, "", "", false, fmt.Errorf("reading copied city.toml: %w", err)
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return nil, "", "", false, err
	}

	cityName := resolveCityName(nameOverride, "", cityPath)
	cityPrefix := strings.TrimSpace(cfg.Workspace.Prefix)
	packPath := filepath.Join(cityPath, "pack.toml")
	hasPack, err := copiedInitHasPack(fs, packPath)
	if err != nil {
		return nil, "", "", false, err
	}
	if !hasPack {
		cfg.Workspace.Name = cityName
		if err := writeCopiedInitCityConfig(fs, copiedToml, cfg); err != nil {
			return nil, "", "", false, err
		}
		return cfg, cityName, cityPrefix, false, nil
	}
	cfg.Workspace.Name = ""
	cfg.Workspace.Prefix = ""

	if err := writeCopiedInitCityConfig(fs, copiedToml, cfg); err != nil {
		return nil, "", "", false, err
	}
	if err := rewriteCopiedInitPackName(fs, cityPath, cityName); err != nil {
		return nil, "", "", false, err
	}
	return cfg, cityName, cityPrefix, true, nil
}

func copiedInitHasPack(fs fsys.FS, packPath string) (bool, error) {
	if _, err := fs.Stat(packPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func writeCopiedInitCityConfig(fs fsys.FS, copiedToml string, cfg *config.City) error {
	content, err := cfg.Marshal()
	if err != nil {
		return err
	}
	return fs.WriteFile(copiedToml, content, 0o644)
}

func rewriteCopiedInitPackName(fs fsys.FS, cityPath, cityName string) error {
	packPath := filepath.Join(cityPath, "pack.toml")
	data, err := fs.ReadFile(packPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading copied pack.toml: %w", err)
	}

	updated, err := rewritePackNameInCopiedPackToml(data, cityName)
	if err != nil {
		return fmt.Errorf("updating copied pack.toml: %w", err)
	}
	if err := fsys.WriteFileAtomic(fs, packPath, updated, 0o644); err != nil {
		return fmt.Errorf("writing copied pack.toml: %w", err)
	}
	return nil
}

func rewritePackNameInCopiedPackToml(data []byte, cityName string) ([]byte, error) {
	lines := splitPreserveNewlines(string(data))
	scan := copiedPackTomlScan{lines: lines}
	result := scan.findName()
	if result.nameIndex >= 0 {
		lines[result.nameIndex] = rewritePackNameLine(lines[result.nameIndex], cityName)
		return []byte(strings.Join(lines, "")), nil
	}
	if !result.sawPackTable {
		return nil, fmt.Errorf("pack.toml missing [pack] table")
	}
	lines = insertPackNameLine(lines, result.insertIndex, cityName, detectPackTomlLineEnding(lines))
	return []byte(strings.Join(lines, "")), nil
}

type copiedPackTomlScan struct {
	lines              []string
	inPackTable        bool
	sawPackTable       bool
	multilineDelimiter string
}

type copiedPackTomlScanResult struct {
	nameIndex    int
	insertIndex  int
	sawPackTable bool
}

func (s *copiedPackTomlScan) findName() copiedPackTomlScanResult {
	result := copiedPackTomlScanResult{nameIndex: -1, insertIndex: len(s.lines)}
	for i, line := range s.lines {
		if s.multilineDelimiter != "" {
			s.consumeMultiline(line)
			continue
		}
		handled, stop := s.consumeTableHeader(line, i, &result)
		if stop {
			return result
		}
		if handled {
			continue
		}
		if !s.inPackTable {
			continue
		}
		if isPackNameAssignment(line) {
			result.nameIndex = i
			return result
		}
		s.multilineDelimiter = startsUnterminatedTOMLMultilineString(line)
	}
	result.sawPackTable = s.sawPackTable
	return result
}

func (s *copiedPackTomlScan) consumeMultiline(line string) {
	if multilineStringEndsOnLine(line, s.multilineDelimiter) {
		s.multilineDelimiter = ""
	}
}

func (s *copiedPackTomlScan) consumeTableHeader(line string, index int, result *copiedPackTomlScanResult) (bool, bool) {
	trimmed := strings.TrimSpace(line)
	if !isTOMLTableHeader(trimmed) {
		return false, false
	}
	if s.inPackTable {
		result.insertIndex = index
		result.sawPackTable = true
		return true, true
	}
	s.inPackTable = isPackTableHeader(trimmed)
	if s.inPackTable {
		s.sawPackTable = true
	}
	return true, false
}

func isPackNameAssignment(line string) bool {
	key, _, hasAssignment := strings.Cut(stripTOMLInlineComment(strings.TrimSpace(line)), "=")
	return hasAssignment && strings.TrimSpace(key) == "name"
}

func detectPackTomlLineEnding(lines []string) string {
	for _, line := range lines {
		if strings.HasSuffix(line, "\n") {
			return "\n"
		}
	}
	return "\n"
}

func splitPreserveNewlines(text string) []string {
	if text == "" {
		return nil
	}
	var lines []string
	start := 0
	for i, r := range text {
		if r != '\n' {
			continue
		}
		lines = append(lines, text[start:i+1])
		start = i + 1
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

func isTOMLTableHeader(line string) bool {
	return strings.HasPrefix(line, "[")
}

func isPackTableHeader(line string) bool {
	if !strings.HasPrefix(line, "[") {
		return false
	}
	end := strings.Index(line, "]")
	if end == -1 {
		return false
	}
	return strings.TrimSpace(line[1:end]) == "pack"
}

func insertPackNameLine(lines []string, idx int, cityName, lineEnding string) []string {
	inserted := "name = " + strconv.Quote(cityName) + lineEnding
	lines = append(lines, "")
	copy(lines[idx+1:], lines[idx:])
	lines[idx] = inserted
	return lines
}

func rewritePackNameLine(line, cityName string) string {
	indentLen := len(line) - len(strings.TrimLeft(line, " \t"))
	indent := line[:indentLen]
	lineEnding := ""
	if strings.HasSuffix(line, "\n") {
		lineEnding = "\n"
	}
	comment := ""
	if suffix := tomlInlineCommentSuffix(strings.TrimRight(line, "\n")); suffix != "" {
		comment = " " + suffix
	}
	return indent + "name = " + strconv.Quote(cityName) + comment + lineEnding
}

func startsUnterminatedTOMLMultilineString(line string) string {
	code := stripTOMLInlineComment(line)
	for _, delimiter := range []string{`"""`, `'''`} {
		if strings.Count(code, delimiter)%2 == 1 {
			return delimiter
		}
	}
	return ""
}

func multilineStringEndsOnLine(line, delimiter string) bool {
	return strings.Count(line, delimiter)%2 == 1
}

func stripTOMLInlineComment(line string) string {
	if suffix := tomlInlineCommentSuffix(line); suffix != "" {
		return strings.TrimSuffix(line, suffix)
	}
	return line
}

func tomlInlineCommentSuffix(line string) string {
	state := tomlInlineCommentState{}
	lineLength := len(line)
	for i := 0; i < lineLength; i++ {
		if suffix := state.consume(line, i); suffix != "" {
			return suffix
		}
	}
	return ""
}

type tomlInlineCommentState struct {
	inBasic   bool
	inLiteral bool
	escaped   bool
}

func (s *tomlInlineCommentState) consume(line string, index int) string {
	ch := line[index]
	if s.escaped {
		s.escaped = false
		return ""
	}
	if s.inBasic {
		s.consumeBasic(ch)
		return ""
	}
	if s.inLiteral {
		if ch == '\'' {
			s.inLiteral = false
		}
		return ""
	}
	return s.consumeUnquoted(line, index)
}

func (s *tomlInlineCommentState) consumeBasic(ch byte) {
	switch ch {
	case '\\':
		s.escaped = true
	case '"':
		s.inBasic = false
	}
}

func (s *tomlInlineCommentState) consumeUnquoted(line string, index int) string {
	switch line[index] {
	case '#':
		return line[index:]
	case '"':
		if strings.HasPrefix(line[index:], `"""`) {
			return ""
		}
		s.inBasic = true
	case '\'':
		if strings.HasPrefix(line[index:], `'''`) {
			return ""
		}
		s.inLiteral = true
	}
	return ""
}

func persistInitWorkspaceIdentity(fs fsys.FS, cityPath, cityTomlPath string, cfg *config.City, cityName, cityPrefix string) error {
	if err := config.PersistWorkspaceSiteBinding(fs, cityPath, cityName, cityPrefix); err != nil {
		if restoreErr := restoreLegacyWorkspaceIdentity(fs, cityTomlPath, cfg, cityName, cityPrefix); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restoring legacy workspace identity: %w", restoreErr))
		}
		return err
	}
	return nil
}

func restoreLegacyWorkspaceIdentity(fs fsys.FS, cityTomlPath string, cfg *config.City, cityName, cityPrefix string) error {
	if cfg == nil {
		return nil
	}
	restored := *cfg
	restored.Workspace.Name = strings.TrimSpace(cityName)
	restored.Workspace.Prefix = strings.TrimSpace(cityPrefix)
	restored.ResolvedWorkspaceName = ""
	restored.ResolvedWorkspacePrefix = ""
	content, err := restored.Marshal()
	if err != nil {
		return fmt.Errorf("marshal %q: %w", cityTomlPath, err)
	}
	if err := fs.WriteFile(cityTomlPath, content, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", cityTomlPath, err)
	}
	return nil
}
