package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/dispatch"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
	"github.com/spf13/cobra"
)

var dispatchControlSessionProvider = newHook(newSessionProvider)

func sourceWorkflowCommandContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// convoyDispatchSubcommands returns the dispatch-related subcommands to add to gc convoy.
func convoyDispatchSubcommands(stdout, stderr io.Writer) []*cobra.Command {
	return []*cobra.Command{
		newConvoyControlCmd(stdout, stderr),
		newConvoyPokeCmd(stdout, stderr),
		newConvoyDeleteCmd(stdout, stderr),
		newConvoyDeleteSourceCmd(stdout, stderr),
		newConvoyReopenSourceCmd(stdout, stderr),
	}
}

// newWorkflowCmd returns a hidden alias for backwards compatibility.
func newWorkflowCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "workflow",
		Short:  "Alias for gc convoy (deprecated)",
		Hidden: true,
	}
	cmd.AddCommand(convoyDispatchSubcommands(stdout, stderr)...)
	return cmd
}

func newConvoyControlCmd(stdout, stderr io.Writer) *cobra.Command {
	var serve bool
	var follow string
	cmd := &cobra.Command{
		Use:   "control [bead-id]",
		Short: "Execute control beads or run the control-dispatcher loop",
		Long: `Process a single control bead, or run the control-dispatcher loop
with --serve to continuously process ready control beads.
Use --follow <agent> to filter the serve loop to a specific agent template.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if serve || follow != "" {
				if follow != "" {
					args = append(args, follow)
				}
				return runConvoyControlServe(args, stdout, stderr)
			}
			if len(args) == 0 {
				return fmt.Errorf("bead-id is required (or use --serve)")
			}
			if err := runControlDispatcher(args[0], stdout, stderr); err != nil {
				if errors.Is(err, dispatch.ErrControlPending) {
					return nil
				}
				_, _ = fmt.Fprintf(stderr, "gc convoy control: %v\n", err)
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&serve, "serve", false, "Run the control-dispatcher loop (continuous)")
	cmd.Flags().StringVar(&follow, "follow", "", "Run serve loop filtered to a specific agent template")
	return cmd
}

func newConvoyPokeCmd(_ io.Writer, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "poke",
		Short:  "Trigger immediate control dispatch reconciliation",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cityPath, err := resolveCity()
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "gc convoy poke: %v\n", err)
				return errExit
			}
			if err := pokeControlDispatch(cityPath); err != nil {
				_, _ = fmt.Fprintf(stderr, "gc convoy poke: %v\n", err)
				return errExit
			}
			return nil
		},
	}
	return cmd
}

func pokeControlDispatch(cityPath string) error {
	if _, err := sendControllerCommand(cityPath, "control-dispatcher"); err == nil {
		return nil
	}
	return pokeController(cityPath)
}

func runControlDispatcher(beadID string, stdout, stderr io.Writer) error {
	cityPath, err := resolveCity()
	if err != nil {
		return err
	}

	// Manual control dispatch keeps the operator convenience of resolving a
	// bead ID across city and rig stores.
	store, bead, storePath, err := findBeadAcrossStores(cityPath, beadID, stderr)
	if err != nil {
		return fmt.Errorf("loading bead %s: %w", beadID, err)
	}

	return runControlDispatcherWithStore(cityPath, storePath, store, bead, beadID, stdout, stderr)
}

func runControlDispatcherInStore(cityPath, storePath, beadID string, stdout, stderr io.Writer) error {
	if cityPath == "" {
		var err error
		cityPath, err = resolveCity()
		if err != nil {
			return err
		}
	}
	if storePath == "" {
		storePath = cityPath
	}

	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return err
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	store, err := openControlStoreAtForCity(storePath, cityPath, cfg)
	if err != nil {
		return fmt.Errorf("opening scoped control store %q: %w", storePath, err)
	}
	bead, err := store.Get(beadID)
	if err != nil {
		return fmt.Errorf("loading bead %s from scoped control store %q: %w", beadID, storePath, err)
	}

	return runControlDispatcherWithStore(cityPath, storePath, store, bead, beadID, stdout, stderr)
}

func runControlDispatcherWithStore(cityPath, storePath string, store beads.Store, bead beads.Bead, beadID string, stdout, stderr io.Writer) error {
	opts := dispatch.ProcessOptions{CityPath: cityPath, StorePath: storePath}
	opts.Tracef = workflowTracef
	if controlDispatchNeedsConfig(bead.Metadata["gc.kind"]) {
		cfg, err := loadCityConfig(cityPath, stderr)
		if err != nil {
			return err
		}
		resolveRigPaths(cityPath, cfg.Rigs)
		if err := configureControlDispatchOptions(&opts, bead, store, cityPath, cfg); err != nil {
			return err
		}
	}

	result, err := dispatch.ProcessControl(store, bead, opts)
	if err != nil {
		return err
	}
	printControlDispatchResult(stdout, beadID, result)
	return nil
}

func controlDispatchNeedsConfig(kind string) bool {
	switch kind {
	case "check", "fanout", "retry-eval", "retry", "ralph":
		return true
	default:
		return false
	}
}

func configureControlDispatchOptions(opts *dispatch.ProcessOptions, bead beads.Bead, store beads.Store, cityPath string, cfg *config.City) error {
	switch bead.Metadata["gc.kind"] {
	case "check", "fanout":
		opts.FormulaSearchPaths = workflowFormulaSearchPaths(cfg, bead)
		opts.PrepareFragment = func(fragment *formula.FragmentRecipe, source beads.Bead) error {
			return decorateDynamicFragmentRecipe(fragment, source, store, loadedCityName(cfg, cityPath), cityPath, cfg)
		}
	case "retry-eval", "retry", "ralph":
		if bead.Metadata["gc.kind"] != "retry-eval" {
			opts.FormulaSearchPaths = workflowFormulaSearchPaths(cfg, bead)
		}
		sp := dispatchControlSessionProvider.v()
		opts.RecycleSession = func(subject beads.Bead) error {
			if strings.TrimSpace(subject.Assignee) == "" {
				return fmt.Errorf("subject %s missing assignee for pooled retry recycle", subject.ID)
			}
			return workerKillSessionTargetWithConfig("", store, sp, cfg, subject.Assignee)
		}
	}
	return nil
}

func printControlDispatchResult(stdout io.Writer, beadID string, result dispatch.ControlResult) {
	if !result.Processed {
		return
	}
	_, _ = fmt.Fprintf(stdout, "control dispatch: bead=%s action=%s", beadID, result.Action)
	if result.Created > 0 {
		_, _ = fmt.Fprintf(stdout, " created=%d", result.Created)
	}
	if result.Skipped > 0 {
		_, _ = fmt.Fprintf(stdout, " skipped=%d", result.Skipped)
	}
	fmt.Fprintln(stdout) //nolint:errcheck
}

func openControlStoreAtForCity(storePath, cityPath string, cfg *config.City) (beads.Store, error) {
	if cfg != nil {
		for _, rig := range cfg.Rigs {
			rigPath := rig.Path
			if !filepath.IsAbs(rigPath) {
				rigPath = filepath.Join(cityPath, rigPath)
			}
			if samePath(rigPath, storePath) {
				if !scopeUsesManagedBdStoreContract(cityPath, storePath) {
					return openStoreAtForCity(storePath, cityPath)
				}
				return bdStoreForRig(storePath, cityPath, cfg), nil
			}
		}
	}
	return openStoreAtForCity(storePath, cityPath)
}

// findBeadAcrossStores tries the city store first, then all rig stores,
// returning the store and bead on first match.
func findBeadAcrossStores(cityPath, beadID string, warningWriter io.Writer) (beads.Store, beads.Bead, string, error) {
	// Try city store first.
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return nil, beads.Bead{}, "", fmt.Errorf("opening city store: %w", err)
	}
	if b, err := cityStore.Get(beadID); err == nil {
		return cityStore, b, cityPath, nil
	} else if !errors.Is(err, beads.ErrNotFound) {
		return nil, beads.Bead{}, "", fmt.Errorf("getting bead %q from %s: %w", beadID, cityPath, err)
	}

	// Try rig stores.
	cfg, err := loadCityConfig(cityPath, warningWriter)
	if err != nil {
		return nil, beads.Bead{}, "", fmt.Errorf("getting bead %q: not in city store, and config unavailable: %w", beadID, err)
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	for _, rig := range cfg.Rigs {
		store, err := openControlStoreAtForCity(rig.Path, cityPath, cfg)
		if err != nil {
			return nil, beads.Bead{}, "", fmt.Errorf("opening rig store %q: %w", rig.Name, err)
		}
		bead, err := store.Get(beadID)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, beads.Bead{}, "", fmt.Errorf("getting bead %q from %s: %w", beadID, rig.Path, err)
		}
		return store, bead, rig.Path, nil
	}
	return nil, beads.Bead{}, "", fmt.Errorf("getting bead %q: %w", beadID, beads.ErrNotFound)
}

func findUniqueBeadAcrossStoresView(cityPath, beadID string) (convoyStoreView, beads.Bead, error) {
	cfg, err := loadCityConfig(cityPath, os.Stderr)
	if err != nil {
		return convoyStoreView{}, beads.Bead{}, fmt.Errorf("loading city config for bead %q: %w", beadID, err)
	}
	stores, skips, err := openSourceWorkflowStores(cfg, cityPath, beadID)
	if err != nil {
		return convoyStoreView{}, beads.Bead{}, err
	}
	if len(skips) > 0 {
		// Surface skipped stores so a not-found isn't silently masking a
		// store we couldn't open.
		fmt.Fprintln(os.Stderr, "warning:", formatSourceWorkflowStoreSkips(skips)) //nolint:errcheck
	}
	var (
		foundView convoyStoreView
		foundBead beads.Bead
		found     bool
	)
	for _, candidate := range stores {
		bead, err := candidate.store.Get(beadID)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return convoyStoreView{}, beads.Bead{}, fmt.Errorf("getting bead %q from %s: %w", beadID, candidate.path, err)
		}
		if found {
			return convoyStoreView{}, beads.Bead{}, fmt.Errorf(
				"source bead %s exists in multiple stores (%s and %s); source workflow commands require a uniquely resolvable source bead id",
				beadID,
				foundView.path,
				candidate.path,
			)
		}
		foundView = candidate
		foundBead = bead
		found = true
	}
	if !found {
		return convoyStoreView{}, beads.Bead{}, fmt.Errorf("getting bead %q: %w", beadID, beads.ErrNotFound)
	}
	return foundView, foundBead, nil
}

func workflowFormulaSearchPaths(cfg *config.City, bead beads.Bead) []string {
	if cfg == nil {
		return nil
	}
	routedTo := workflowExecutionRoute(bead)
	if routedTo == "" {
		return cfg.FormulaLayers.City
	}
	rigName, _ := config.ParseQualifiedName(routedTo)
	if paths := cfg.FormulaLayers.SearchPaths(rigName); len(paths) > 0 {
		return paths
	}
	return cfg.FormulaLayers.City
}

func decorateDynamicFragmentRecipe(fragment *formula.FragmentRecipe, source beads.Bead, store beads.Store, cityName, cityPath string, cfg *config.City) error {
	if fragment == nil {
		return fmt.Errorf("fragment recipe is nil")
	}
	defaultRoute, err := graphFallbackBindingForBead(source, store, cityName, cfg)
	if err != nil {
		return err
	}
	routingRigContext := graphRouteRigContext(defaultRoute.QualifiedName)
	controlRoute, err := controlDispatcherBinding(store, cityName, cfg, routingRigContext)
	if err != nil {
		return err
	}
	prepareDynamicFragmentSteps(fragment, source)
	formula.ApplyFragmentRecipeGraphControls(fragment)
	index := indexDynamicFragment(fragment)
	return routeDynamicFragmentSteps(fragment, index, defaultRoute, controlRoute, routingRigContext, store, cityName, cityPath, cfg)
}

type dynamicFragmentIndex struct {
	stepByID   map[string]*formula.RecipeStep
	stepAlias  map[string]string
	depsByStep map[string][]string
}

func prepareDynamicFragmentSteps(fragment *formula.FragmentRecipe, source beads.Bead) {
	for i := range fragment.Steps {
		step := &fragment.Steps[i]
		if step.Metadata == nil {
			step.Metadata = make(map[string]string)
		} else {
			step.Metadata = maps.Clone(step.Metadata)
		}
		step.Metadata["gc.dynamic_fragment"] = "true"
		propagateDynamicScopeMetadata(step, source)
	}
}

func indexDynamicFragment(fragment *formula.FragmentRecipe) dynamicFragmentIndex {
	return dynamicFragmentIndex{
		stepByID:   indexDynamicFragmentSteps(fragment),
		stepAlias:  aliasDynamicFragmentSteps(fragment),
		depsByStep: indexDynamicFragmentDeps(fragment),
	}
}

func indexDynamicFragmentSteps(fragment *formula.FragmentRecipe) map[string]*formula.RecipeStep {
	steps := make(map[string]*formula.RecipeStep, len(fragment.Steps))
	for i := range fragment.Steps {
		steps[fragment.Steps[i].ID] = &fragment.Steps[i]
	}
	return steps
}

func aliasDynamicFragmentSteps(fragment *formula.FragmentRecipe) map[string]string {
	aliases := make(map[string]string, len(fragment.Steps))
	for i := range fragment.Steps {
		if short, ok := strings.CutPrefix(fragment.Steps[i].ID, fragment.Name+"."); ok {
			aliases[short] = fragment.Steps[i].ID
		}
	}
	return aliases
}

func indexDynamicFragmentDeps(fragment *formula.FragmentRecipe) map[string][]string {
	depsByStep := make(map[string][]string, len(fragment.Deps))
	for _, dep := range fragment.Deps {
		if !isDynamicFragmentDependency(dep.Type) {
			continue
		}
		depsByStep[dep.StepID] = append(depsByStep[dep.StepID], dep.DependsOnID)
	}
	return depsByStep
}

func isDynamicFragmentDependency(kind string) bool {
	switch kind {
	case "blocks", "waits-for", "conditional-blocks":
		return true
	default:
		return false
	}
}

func routeDynamicFragmentSteps(fragment *formula.FragmentRecipe, index dynamicFragmentIndex, fallback, controlRoute graphRouteBinding, rigContext string, store beads.Store, cityName, cityPath string, cfg *config.City) error {
	bindingCache := make(map[string]graphRouteBinding, len(fragment.Steps))
	resolving := make(map[string]bool, len(fragment.Steps))
	for i := range fragment.Steps {
		step := &fragment.Steps[i]
		if skipDynamicFragmentStep(step) {
			continue
		}
		binding, err := resolveGraphStepBinding(graphBindingRequest{
			stepID: step.ID, stepByID: index.stepByID, stepAlias: index.stepAlias,
			depsByStep: index.depsByStep, cache: bindingCache, resolving: resolving,
			fallback: fallback, rigContext: rigContext, store: store,
			cityName: cityName, cityPath: cityPath, cfg: cfg,
		})
		if err != nil {
			return err
		}
		if isControlDispatcherKind(step.Metadata["gc.kind"]) {
			assignGraphStepRoute(step, binding, &controlRoute)
			continue
		}
		assignGraphStepRoute(step, binding, nil)
	}
	return nil
}

func skipDynamicFragmentStep(step *formula.RecipeStep) bool {
	switch step.Metadata["gc.kind"] {
	case "workflow", "scope", "ralph", "retry", "spec":
		return true
	default:
		return false
	}
}

func graphFallbackBindingForBead(source beads.Bead, store beads.Store, cityName string, cfg *config.City) (graphRouteBinding, error) {
	routedTo := workflowExecutionRoute(source)
	if routedTo == "" {
		return graphRouteBinding{SessionName: source.Assignee}, nil
	}
	if cfg == nil {
		return graphRouteBinding{}, fmt.Errorf("graph.v2 routing for %s requires config", source.ID)
	}

	agentCfg, ok := resolveAgentIdentity(cfg, routedTo, graphRouteRigContext(routedTo))
	if !ok {
		return graphRouteBinding{}, fmt.Errorf("unknown graph.v2 fallback target %q on %s", routedTo, source.ID)
	}

	binding := graphRouteBinding{QualifiedName: agentCfg.QualifiedName()}
	if agentCfg.SupportsInstanceExpansion() {
		binding.MetadataOnly = true
		return binding, nil
	}
	if source.Assignee != "" {
		binding.SessionName = source.Assignee
		return binding, nil
	}
	sn := lookupSessionNameOrLegacy(store, cityName, agentCfg.QualifiedName(), cfg.Workspace.SessionTemplate)
	if sn == "" {
		return graphRouteBinding{}, fmt.Errorf("could not resolve session name for %q", agentCfg.QualifiedName())
	}
	binding.SessionName = sn
	return binding, nil
}

func propagateDynamicScopeMetadata(step *formula.RecipeStep, source beads.Bead) {
	if step == nil {
		return
	}
	if step.Metadata == nil {
		step.Metadata = make(map[string]string)
	}
	copyDynamicScopeMetadata(step, source)
	assignDynamicScopeRole(step)
}

func copyDynamicScopeMetadata(step *formula.RecipeStep, source beads.Bead) {
	if scopeRef := strings.TrimSpace(source.Metadata["gc.scope_ref"]); scopeRef != "" && step.Metadata["gc.scope_ref"] == "" {
		step.Metadata["gc.scope_ref"] = scopeRef
	}
	if onFail := strings.TrimSpace(source.Metadata["gc.on_fail"]); onFail != "" && step.Metadata["gc.on_fail"] == "" {
		step.Metadata["gc.on_fail"] = onFail
	}
	for _, key := range []string{"gc.step_id", "gc.ralph_step_id", "gc.attempt"} {
		if value := strings.TrimSpace(source.Metadata[key]); value != "" && step.Metadata[key] == "" {
			step.Metadata[key] = value
		}
	}
}

func assignDynamicScopeRole(step *formula.RecipeStep) {
	if step.Metadata["gc.scope_ref"] == "" || step.Metadata["gc.scope_role"] != "" {
		return
	}
	if role := dynamicScopeRole(step.Metadata["gc.kind"]); role != "" {
		step.Metadata["gc.scope_role"] = role
	}
}

func dynamicScopeRole(kind string) string {
	switch kind {
	case "scope":
		return ""
	case "scope-check", "workflow-finalize", "fanout", "check", "retry-eval", "retry", "ralph":
		return "control"
	default:
		return "member"
	}
}

func newConvoyDeleteCmd(stdout, stderr io.Writer) *cobra.Command {
	var force bool
	var deleteBeads bool
	cmd := &cobra.Command{
		Use:   "delete <convoy-id>",
		Short: "Close or delete a convoy and all its beads",
		Long: `Close all open beads in a convoy, or delete them.

Searches all stores (city + rigs) for the convoy root and all beads
with matching gc.root_bead_id. Without --force, shows a preview.

By default, beads are closed with gc.outcome=skipped. Use --delete to
remove them from the store via bd delete --cascade --force.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdWorkflowDelete(args[0], force, deleteBeads, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Actually close/delete (without this, shows preview)")
	cmd.Flags().BoolVar(&deleteBeads, "delete", false, "Delete beads from the store instead of closing")
	return cmd
}

func newConvoyDeleteSourceCmd(stdout, stderr io.Writer) *cobra.Command {
	var apply bool
	var deleteBeads bool
	var rigName string
	var storeRef string
	cmd := &cobra.Command{
		Use:   "delete-source <source-bead-id>",
		Short: "Close workflows sourced from a bead",
		Long: `Find every live workflow root sourced from the given bead and close
its subtree. By default this is a preview. Use --apply to mutate.
Use --delete with --apply to also delete closed beads.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if deleteBeads && !apply {
				fmt.Fprintln(stderr, "gc workflow delete-source: --delete requires --apply") //nolint:errcheck
				return errExit
			}
			selector, err := parseSourceWorkflowStoreSelector(rigName, storeRef)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "gc workflow delete-source: %v\n", err)
				return errExit
			}
			return exitForCode(cmdWorkflowDeleteSource(args[0], selector, apply, deleteBeads, stdout, stderr))
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "Actually close/delete matched workflows")
	cmd.Flags().BoolVar(&deleteBeads, "delete", false, "Also delete beads from the store after closing")
	cmd.Flags().StringVar(&rigName, "rig", "", "Select the rig store for the source bead")
	cmd.Flags().StringVar(&storeRef, "store-ref", "", "Select the source bead store (city:<name> or rig:<name>)")
	return cmd
}

func newConvoyReopenSourceCmd(stdout, stderr io.Writer) *cobra.Command {
	var rigName string
	var storeRef string
	cmd := &cobra.Command{
		Use:   "reopen-source <source-bead-id>",
		Short: "Reopen a source bead after workflow cleanup",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			selector, err := parseSourceWorkflowStoreSelector(rigName, storeRef)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: %v\n", err)
				return errExit
			}
			return exitForCode(cmdWorkflowReopenSource(args[0], selector, stdout, stderr))
		},
	}
	cmd.Flags().StringVar(&rigName, "rig", "", "Select the rig store for the source bead")
	cmd.Flags().StringVar(&storeRef, "store-ref", "", "Select the source bead store (city:<name> or rig:<name>)")
	return cmd
}

type workflowStoreMatch struct {
	store  beads.Store
	beads  []beads.Bead
	label  string
	path   string
	runner beads.CommandRunner
}

func cmdWorkflowDelete(workflowID string, force, deleteBeads bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow delete: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc workflow delete: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	matches, err := findWorkflowDeleteMatches(cfg, cityPath, workflowID)
	if err != nil {
		fmt.Fprintf(stderr, "gc workflow delete: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	total, openCount := workflowDeleteSummary(matches)
	if total == 0 {
		fmt.Fprintf(stderr, "gc workflow delete: no beads found for workflow %s\n", workflowID) //nolint:errcheck // best-effort stderr
		return 1
	}
	printWorkflowDeleteSummary(stdout, workflowID, matches, total, openCount, deleteBeads)
	if !force {
		fmt.Fprintln(stdout, "\nDry run. Use --force to proceed.") //nolint:errcheck // best-effort stdout
		return 0
	}
	return applyWorkflowDelete(matches, deleteBeads, stdout, stderr)
}

func findWorkflowDeleteMatches(cfg *config.City, cityPath, workflowID string) ([]workflowStoreMatch, error) {
	stores, err := openConvoyStores(cfg, cityPath, workflowID, func(dir string) (beads.Store, error) {
		return openControlStoreAtForCity(dir, cityPath, cfg)
	})
	if err != nil {
		return nil, err
	}
	matches := make([]workflowStoreMatch, 0, len(stores))
	for _, info := range stores {
		found := findWorkflowBeads(info.store, workflowID)
		if len(found) == 0 {
			continue
		}
		matches = append(matches, workflowStoreMatch{
			store:  info.store,
			beads:  found,
			label:  workflowDeleteStoreLabel(cfg, cityPath, info.path),
			path:   info.path,
			runner: workflowDeleteRunnerForPath(cfg, cityPath, info.path),
		})
	}
	return matches, nil
}

func workflowDeleteSummary(matches []workflowStoreMatch) (total, openCount int) {
	for _, match := range matches {
		total += len(match.beads)
		for _, bead := range match.beads {
			if bead.Status != "closed" {
				openCount++
			}
		}
	}
	return total, openCount
}

func printWorkflowDeleteSummary(stdout io.Writer, workflowID string, matches []workflowStoreMatch, total, openCount int, deleteBeads bool) {
	action := "close"
	if deleteBeads {
		action = "delete"
	}
	fmt.Fprintf(stdout, "Workflow %s: %d beads (%d open) — %s\n", workflowID, total, openCount, action) //nolint:errcheck // best-effort stdout
	for _, match := range matches {
		fmt.Fprintf(stdout, "  %s: %d beads\n", match.label, len(match.beads)) //nolint:errcheck // best-effort stdout
	}
}

func applyWorkflowDelete(matches []workflowStoreMatch, deleteBeads bool, stdout, stderr io.Writer) int {
	if deleteBeads {
		deleted, err := deleteWorkflowMatches(matches)
		if err != nil {
			fmt.Fprintf(stderr, "  batch delete: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		fmt.Fprintf(stdout, "Deleted %d beads\n", deleted) //nolint:errcheck // best-effort stdout
		return 0
	}
	closed := closeWorkflowMatches(matches)
	fmt.Fprintf(stdout, "Closed %d open beads\n", closed) //nolint:errcheck // best-effort stdout
	return 0
}

func closeWorkflowMatches(matches []workflowStoreMatch) int {
	closed := 0
	for _, m := range matches {
		ids := workflowBeadIDs(m.beads)
		n, _ := m.store.CloseAll(ids, map[string]string{"gc.outcome": "skipped"})
		closed += n
	}
	return closed
}

func workflowDeleteRunnerForPath(cfg *config.City, cityPath, scopePath string) beads.CommandRunner {
	if samePath(scopePath, cityPath) {
		return bdCommandRunnerForCity(cityPath)
	}
	return bdCommandRunnerForRig(cityPath, cfg, scopePath)
}

func deleteWorkflowMatches(matches []workflowStoreMatch) (int, error) {
	deleted := 0
	for _, m := range matches {
		if m.runner == nil {
			return deleted, fmt.Errorf("%s: delete runner missing", m.label)
		}
		ids := workflowBeadIDs(m.beads)
		args := append([]string{"delete"}, ids...)
		args = append(args, "--cascade", "--force")
		if _, err := m.runner(m.path, "bd", args...); err != nil {
			return deleted, fmt.Errorf("%s: %w", m.label, err)
		}
		deleted += len(ids)
	}
	return deleted, nil
}

type sourceWorkflowStoreMatch struct {
	label string
	store beads.Store
	roots []beads.Bead
	beads []beads.Bead
}

type sourceWorkflowStoreSelector struct {
	storeRef string
}

type sourceWorkflowDeleteOptions struct {
	cityPath     string
	sourceBeadID string
	cfg          *config.City
	selector     sourceWorkflowStoreSelector
	apply        bool
	deleteBeads  bool
	stdout       io.Writer
	stderr       io.Writer
}

type resolvedSourceWorkflowTarget struct {
	sourceBeadID string
	storeRef     string
	storeView    convoyStoreView
	sourceBead   beads.Bead
}

func parseSourceWorkflowStoreSelector(rigName, storeRef string) (sourceWorkflowStoreSelector, error) {
	rigName = strings.TrimSpace(rigName)
	storeRef = strings.TrimSpace(storeRef)
	if rigName != "" && storeRef != "" {
		return sourceWorkflowStoreSelector{}, fmt.Errorf("--rig and --store-ref are mutually exclusive")
	}
	if rigName != "" {
		storeRef = "rig:" + rigName
	}
	return sourceWorkflowStoreSelector{storeRef: storeRef}, nil
}

func resolveSourceWorkflowTarget(cfg *config.City, cityPath, sourceBeadID string, selector sourceWorkflowStoreSelector, requireSource bool) (resolvedSourceWorkflowTarget, error) {
	sourceBeadID = sourceworkflow.NormalizeSourceBeadID(sourceBeadID)
	target := resolvedSourceWorkflowTarget{sourceBeadID: sourceBeadID}
	if selector.storeRef != "" {
		view, resolvedStoreRef, err := openSourceWorkflowStoreRef(cfg, cityPath, selector.storeRef)
		if err != nil {
			return resolvedSourceWorkflowTarget{}, err
		}
		target.storeRef = resolvedStoreRef
		target.storeView = view
		bead, err := view.store.Get(sourceBeadID)
		switch {
		case err == nil:
			target.sourceBead = bead
		case errors.Is(err, beads.ErrNotFound):
			if requireSource {
				return resolvedSourceWorkflowTarget{}, fmt.Errorf("getting bead %q: %w", sourceBeadID, beads.ErrNotFound)
			}
		default:
			return resolvedSourceWorkflowTarget{}, fmt.Errorf("getting bead %q from %s: %w", sourceBeadID, workflowDeleteStoreLabel(cfg, cityPath, view.path), err)
		}
		return target, nil
	}
	view, bead, err := findUniqueBeadAcrossStoresView(cityPath, sourceBeadID)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) && !requireSource {
			return target, nil
		}
		return resolvedSourceWorkflowTarget{}, sourceWorkflowSelectionError(err, sourceBeadID)
	}
	target.storeView = view
	target.sourceBead = bead
	target.storeRef = workflowStoreRefForDir(view.path, cityPath, loadedCityName(cfg, cityPath), cfg)
	return target, nil
}

func sourceWorkflowSelectionError(err error, sourceBeadID string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "exists in multiple stores") {
		return fmt.Errorf("%w; rerun with --rig <name> or --store-ref <city:name|rig:name>", err)
	}
	if errors.Is(err, beads.ErrNotFound) {
		return fmt.Errorf("getting bead %q: %w", sourceBeadID, beads.ErrNotFound)
	}
	return err
}

func openSourceWorkflowStoreRef(cfg *config.City, cityPath, storeRef string) (convoyStoreView, string, error) {
	storeRef = strings.TrimSpace(storeRef)
	switch {
	case storeRef == "", storeRef == "city":
		return openSourceWorkflowCityStore(cfg, cityPath, "")
	case strings.HasPrefix(storeRef, "city:"):
		return openSourceWorkflowCityStore(cfg, cityPath, storeRef)
	case strings.HasPrefix(storeRef, "rig:"):
		return openSourceWorkflowRigStore(cfg, cityPath, strings.TrimPrefix(storeRef, "rig:"))
	default:
		return convoyStoreView{}, "", fmt.Errorf("invalid --store-ref %q (want city:<name> or rig:<name>)", storeRef)
	}
}

// openSourceWorkflowCityStore opens the city workflow store.
func openSourceWorkflowCityStore(cfg *config.City, cityPath, storeRef string) (convoyStoreView, string, error) {
	store, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return convoyStoreView{}, "", fmt.Errorf("opening city store: %w", err)
	}
	if storeRef != "" {
		return convoyStoreView{path: cityPath, store: store}, storeRef, nil
	}
	cityName := loadedCityName(cfg, cityPath)
	if cityName == "" {
		cityName = "city"
	}
	return convoyStoreView{path: cityPath, store: store}, "city:" + cityName, nil
}

// openSourceWorkflowRigStore opens the workflow store for one named rig.
func openSourceWorkflowRigStore(cfg *config.City, cityPath, rigName string) (convoyStoreView, string, error) {
	for _, rig := range cfg.Rigs {
		if rig.Name != rigName {
			continue
		}
		rigPath := resolveStoreScopeRoot(cityPath, rig.Path)
		store, err := openStoreAtForCity(rigPath, cityPath)
		if err != nil {
			return convoyStoreView{}, "", fmt.Errorf("opening rig store %s: %w", rigName, err)
		}
		return convoyStoreView{path: rigPath, store: store}, "rig:" + rigName, nil
	}
	return convoyStoreView{}, "", fmt.Errorf("rig %q not found", rigName)
}

func applySourceWorkflowMatchCleanup(match sourceWorkflowStoreMatch, deleteBeads bool, stderr io.Writer) (closed, deleted int, incomplete bool) {
	ids := workflowBeadIDs(match.beads)
	n, closeErr := match.store.CloseAll(ids, map[string]string{"gc.outcome": "skipped"})
	closed += n
	if closeErr != nil {
		incomplete = true
		_, _ = fmt.Fprintf(stderr, "store=%s close_error=%v\n", match.label, closeErr)
		return closed, deleted, incomplete
	}
	if !deleteBeads {
		return closed, deleted, incomplete
	}
	count, errs := deleteWorkflowBeads(match.store, ids)
	deleted += count
	for _, deleteErr := range errs {
		incomplete = true
		_, _ = fmt.Fprintf(stderr, "store=%s delete_error=%v\n", match.label, deleteErr)
	}
	return closed, deleted, incomplete
}

func cmdWorkflowDeleteSource(sourceBeadID string, selector sourceWorkflowStoreSelector, apply, deleteBeads bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow delete-source: %v\n", err)
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow delete-source: %v\n", err)
		return 1
	}
	target, err := resolveSourceWorkflowTarget(cfg, cityPath, sourceBeadID, selector, false)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow delete-source: %v\n", err)
		return 1
	}
	lockScope := sourceWorkflowLockScope(target, cityPath)
	ctx, cancel := sourceWorkflowCommandContext()
	defer cancel()
	options := sourceWorkflowDeleteOptions{
		cityPath: cityPath, sourceBeadID: sourceBeadID, cfg: cfg, selector: selector,
		apply: apply, deleteBeads: deleteBeads, stdout: stdout, stderr: stderr,
	}
	resultCode, runErr := runWorkflowDeleteSourceLocked(ctx, lockScope, options)
	if runErr != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow delete-source: %v\n", runErr)
		return 1
	}
	return resultCode
}

func sourceWorkflowLockScope(target resolvedSourceWorkflowTarget, cityPath string) string {
	if scope := strings.TrimSpace(target.storeView.path); scope != "" {
		return scope
	}
	return cityPath
}

func runWorkflowDeleteSourceLocked(ctx context.Context, lockScope string, options sourceWorkflowDeleteOptions) (int, error) {
	resultCode := 0
	runErr := sourceworkflow.WithLock(ctx, options.cityPath, lockScope, options.sourceBeadID, func() error {
		target, err := resolveSourceWorkflowTarget(options.cfg, options.cityPath, options.sourceBeadID, options.selector, false)
		if err != nil {
			return err
		}
		matches, skips, err := collectSourceWorkflowMatches(options.cfg, options.cityPath, options.sourceBeadID, target.storeRef)
		if err != nil {
			return err
		}
		resultCode, err = processWorkflowDeleteSource(options, target, matches, skips)
		return err
	})
	return resultCode, runErr
}

func processWorkflowDeleteSource(options sourceWorkflowDeleteOptions, target resolvedSourceWorkflowTarget, matches []sourceWorkflowStoreMatch, skips []sourceWorkflowStoreSkip) (int, error) {
	if len(skips) > 0 {
		// delete-source cannot close live roots it can't see. Warn rather than silently declaring success.
		fmt.Fprintln(options.stderr, "warning:", formatSourceWorkflowStoreSkips(skips)) //nolint:errcheck
	}
	if target.storeRef == "" && len(matches) > 1 {
		return 0, fmt.Errorf(
			"source workflow %s has live roots in multiple stores (%s); rerun with --rig <name> or --store-ref <city:name|rig:name>",
			options.sourceBeadID,
			strings.Join(sourceWorkflowMatchLabels(matches), ", "),
		)
	}
	totalRoots, totalBeads, openCount := summarizeSourceWorkflowMatches(matches)
	if totalRoots == 0 {
		return reportAlreadyCleanSourceWorkflow(options.cfg, options.cityPath, options.sourceBeadID, target, options.apply, options.stdout)
	}
	if !options.apply {
		return reportSourceWorkflowPreview(options.sourceBeadID, matches, totalRoots, totalBeads, openCount, options.stdout), nil
	}
	return applySourceWorkflowCleanup(options, target, matches, totalRoots, totalBeads)
}

func reportAlreadyCleanSourceWorkflow(cfg *config.City, cityPath, sourceBeadID string, target resolvedSourceWorkflowTarget, apply bool, stdout io.Writer) (int, error) {
	cleared := false
	if apply {
		var err error
		cleared, err = clearSourceWorkflowMetadata(cfg, cityPath, target)
		if err != nil {
			return 0, err
		}
	}
	_, _ = fmt.Fprintf(stdout, "result=already_clean source_bead_id=%s matched_roots=0 matched_beads=0 closed=0 deleted=0 metadata_cleared=%t\n", sourceBeadID, cleared)
	return 0, nil
}

func reportSourceWorkflowPreview(sourceBeadID string, matches []sourceWorkflowStoreMatch, totalRoots, totalBeads, openCount int, stdout io.Writer) int {
	_, _ = fmt.Fprintf(stdout, "result=preview source_bead_id=%s matched_roots=%d matched_beads=%d open_beads=%d\n", sourceBeadID, totalRoots, totalBeads, openCount)
	for _, match := range matches {
		_, _ = fmt.Fprintf(stdout, "store=%s roots=%s beads=%d\n", match.label, strings.Join(rootIDs(match.roots), ","), len(match.beads))
	}
	return 0
}

func applySourceWorkflowCleanup(options sourceWorkflowDeleteOptions, target resolvedSourceWorkflowTarget, matches []sourceWorkflowStoreMatch, totalRoots, totalBeads int) (int, error) {
	closed, deleted, incomplete := cleanupSourceWorkflowMatches(matches, options.deleteBeads, options.stderr)
	stillOpen, err := countOpenMatchedBeads(matches)
	if err != nil {
		return 0, err
	}
	incomplete = incomplete || stillOpen > 0
	cleared := false
	if !incomplete {
		cleared, err = clearSourceWorkflowMetadata(options.cfg, options.cityPath, target)
		if err != nil {
			return 0, err
		}
	}
	if incomplete {
		_, _ = fmt.Fprintf(options.stdout, "result=incomplete source_bead_id=%s matched_roots=%d matched_beads=%d closed=%d deleted=%d metadata_cleared=false still_open=%d\n", options.sourceBeadID, totalRoots, totalBeads, closed, deleted, stillOpen)
		return 1, nil
	}
	_, _ = fmt.Fprintf(options.stdout, "result=cleaned source_bead_id=%s matched_roots=%d matched_beads=%d closed=%d deleted=%d metadata_cleared=%t\n", options.sourceBeadID, totalRoots, totalBeads, closed, deleted, cleared)
	return 0, nil
}

func cleanupSourceWorkflowMatches(matches []sourceWorkflowStoreMatch, deleteBeads bool, stderr io.Writer) (closed, deleted int, incomplete bool) {
	for _, match := range matches {
		matchClosed, matchDeleted, matchIncomplete := applySourceWorkflowMatchCleanup(match, deleteBeads, stderr)
		closed += matchClosed
		deleted += matchDeleted
		incomplete = incomplete || matchIncomplete
	}
	return closed, deleted, incomplete
}

func cmdWorkflowReopenSource(sourceBeadID string, selector sourceWorkflowStoreSelector, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: %v\n", err)
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: %v\n", err)
		return 1
	}

	resultCode := 0
	target, err := resolveSourceWorkflowTarget(cfg, cityPath, sourceBeadID, selector, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: %v\n", err)
		return 1
	}
	if target.storeView.store == nil || strings.TrimSpace(target.sourceBead.ID) == "" {
		_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: getting bead %q: %v\n", sourceBeadID, beads.ErrNotFound)
		return 1
	}
	ctx, cancel := sourceWorkflowCommandContext()
	defer cancel()
	resultCode, runErr := runWorkflowReopenSourceLocked(ctx, cityPath, sourceBeadID, cfg, selector, target.storeView.path, stdout, stderr)
	if runErr != nil {
		_, _ = fmt.Fprintf(stderr, "gc workflow reopen-source: %v\n", runErr)
		return 1
	}
	return resultCode
}

func runWorkflowReopenSourceLocked(ctx context.Context, cityPath, sourceBeadID string, cfg *config.City, selector sourceWorkflowStoreSelector, lockScope string, stdout, stderr io.Writer) (int, error) {
	resultCode := 0
	runErr := sourceworkflow.WithLock(ctx, cityPath, lockScope, sourceBeadID, func() error {
		target, err := resolveSourceWorkflowTarget(cfg, cityPath, sourceBeadID, selector, true)
		if err != nil {
			return err
		}
		if target.storeView.store == nil || strings.TrimSpace(target.sourceBead.ID) == "" {
			return fmt.Errorf("getting bead %q: %w", sourceBeadID, beads.ErrNotFound)
		}
		matches, skips, err := collectSourceWorkflowMatches(cfg, cityPath, sourceBeadID, target.storeRef)
		if err != nil {
			return err
		}
		if len(skips) > 0 {
			// reopen-source risks re-slinging a bead whose true blocking root sits in a store we could not scan.
			fmt.Fprintln(stderr, "warning:", formatSourceWorkflowStoreSkips(skips)) //nolint:errcheck
		}
		totalRoots, _, _ := summarizeSourceWorkflowMatches(matches)
		if totalRoots > 0 {
			printWorkflowReopenConflict(stderr, sourceBeadID, matches)
			resultCode = 3
			return nil
		}
		if err := reopenSourceWorkflowBead(target); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "result=reopened source_bead_id=%s\n", sourceBeadID)
		return nil
	})
	return resultCode, runErr
}

func printWorkflowReopenConflict(stderr io.Writer, sourceBeadID string, matches []sourceWorkflowStoreMatch) {
	ids := make([]string, 0)
	for _, match := range matches {
		ids = append(ids, rootIDs(match.roots)...)
	}
	_, _ = fmt.Fprintf(stderr, "result=conflict source_bead_id=%s blocking_workflow_ids=%s\n", sourceBeadID, strings.Join(ids, ","))
}

func reopenSourceWorkflowBead(target resolvedSourceWorkflowTarget) error {
	currentSource, err := target.storeView.store.Get(target.sourceBead.ID)
	if err != nil {
		return err
	}
	if err := target.storeView.store.SetMetadata(currentSource.ID, "workflow_id", ""); err != nil {
		return err
	}
	// Clear gc.routed_to so a subsequent re-sling is not silently short-circuited by CheckBeadState's idempotency fast-path.
	// CheckBeadState treats a bead with gc.routed_to == target as already routed; a recovered bead must look like a fresh candidate for assignment.
	if err := target.storeView.store.SetMetadata(currentSource.ID, "gc.routed_to", ""); err != nil {
		return err
	}
	open := "open"
	unassigned := ""
	return target.storeView.store.Update(currentSource.ID, beads.UpdateOpts{Status: &open, Assignee: &unassigned})
}

// findWorkflowBeads returns all beads belonging to a workflow resolved by
// either root bead ID or logical gc.workflow_id, plus descendants keyed by the
// resolved root bead IDs.
func workflowDeleteStoreLabel(cfg *config.City, cityPath, scopePath string) string {
	if scopePath == cityPath {
		return "city"
	}
	if cfg != nil {
		for _, rig := range cfg.Rigs {
			if strings.TrimSpace(rig.Path) == "" {
				continue
			}
			if resolveStoreScopeRoot(cityPath, rig.Path) == scopePath {
				return "rig:" + rig.Name
			}
		}
	}
	return scopePath
}

func deleteWorkflowBeads(store beads.Store, ids []string) (int, []error) {
	deleted := 0
	var errs []error
	for _, id := range ids {
		if err := deleteWorkflowBead(store, id); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			continue
		}
		deleted++
	}
	return deleted, errs
}

func deleteWorkflowBead(store beads.Store, id string) error {
	downDeps, err := store.DepList(id, "down")
	if err != nil {
		return fmt.Errorf("list down deps: %w", err)
	}
	upDeps, err := store.DepList(id, "up")
	if err != nil {
		return fmt.Errorf("list up deps: %w", err)
	}
	removedDown := make([]beads.Dep, 0, len(downDeps))
	for _, dep := range downDeps {
		if err := store.DepRemove(id, dep.DependsOnID); err != nil {
			return withWorkflowDeleteRestoreError(
				fmt.Errorf("remove down dep %s -> %s: %w", id, dep.DependsOnID, err),
				restoreWorkflowDeleteDeps(store, removedDown, nil),
			)
		}
		removedDown = append(removedDown, dep)
	}
	removedUp := make([]beads.Dep, 0, len(upDeps))
	for _, dep := range upDeps {
		if err := store.DepRemove(dep.IssueID, id); err != nil {
			return withWorkflowDeleteRestoreError(
				fmt.Errorf("remove up dep %s -> %s: %w", dep.IssueID, id, err),
				restoreWorkflowDeleteDeps(store, removedDown, removedUp),
			)
		}
		removedUp = append(removedUp, dep)
	}
	if err := store.Delete(id); err != nil {
		return withWorkflowDeleteRestoreError(
			fmt.Errorf("delete bead: %w", err),
			restoreWorkflowDeleteDeps(store, removedDown, removedUp),
		)
	}
	return nil
}

func withWorkflowDeleteRestoreError(primary, restoreErr error) error {
	if restoreErr == nil {
		return primary
	}
	return errors.Join(primary, fmt.Errorf("rollback failed: %w", restoreErr))
}

func restoreWorkflowDeleteDeps(store beads.Store, downDeps, upDeps []beads.Dep) error {
	var restoreErr error
	for _, dep := range downDeps {
		if err := store.DepAdd(dep.IssueID, dep.DependsOnID, dep.Type); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore dep %s -> %s: %w", dep.IssueID, dep.DependsOnID, err))
		}
	}
	for _, dep := range upDeps {
		if err := store.DepAdd(dep.IssueID, dep.DependsOnID, dep.Type); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore dep %s -> %s: %w", dep.IssueID, dep.DependsOnID, err))
		}
	}
	return restoreErr
}

func collectSourceWorkflowMatches(cfg *config.City, cityPath, sourceBeadID, sourceStoreRef string) ([]sourceWorkflowStoreMatch, []sourceWorkflowStoreSkip, error) {
	stores, skips, err := openSourceWorkflowStores(cfg, cityPath, sourceBeadID)
	if err != nil {
		return nil, skips, err
	}
	matches := make([]sourceWorkflowStoreMatch, 0, len(stores))
	for _, info := range stores {
		rootStoreRef := workflowStoreRefForDir(info.path, cityPath, loadedCityName(cfg, cityPath), cfg)
		roots, err := sourceworkflow.ListLiveRoots(info.store, sourceBeadID, sourceStoreRef, rootStoreRef)
		if err != nil {
			return nil, skips, err
		}
		if len(roots) == 0 {
			continue
		}
		beadSet := make([]beads.Bead, 0, len(roots))
		for _, root := range roots {
			beadSet = append(beadSet, findWorkflowBeads(info.store, root.ID)...)
		}
		matches = append(matches, sourceWorkflowStoreMatch{
			label: workflowDeleteStoreLabel(cfg, cityPath, info.path),
			store: info.store,
			roots: roots,
			beads: uniqueBeads(beadSet),
		})
	}
	return matches, skips, nil
}

func sourceWorkflowMatchLabels(matches []sourceWorkflowStoreMatch) []string {
	labels := make([]string, 0, len(matches))
	for _, match := range matches {
		labels = append(labels, match.label)
	}
	return labels
}

func summarizeSourceWorkflowMatches(matches []sourceWorkflowStoreMatch) (roots, beadsTotal, openCount int) {
	for _, match := range matches {
		roots += len(match.roots)
		beadsTotal += len(match.beads)
		for _, bead := range match.beads {
			if bead.Status != "closed" {
				openCount++
			}
		}
	}
	return roots, beadsTotal, openCount
}

func countOpenMatchedBeads(matches []sourceWorkflowStoreMatch) (int, error) {
	open := 0
	for _, match := range matches {
		for _, bead := range match.beads {
			current, err := match.store.Get(bead.ID)
			if err != nil {
				if errors.Is(err, beads.ErrNotFound) {
					continue
				}
				return 0, err
			}
			if current.Status != "closed" {
				open++
			}
		}
	}
	return open, nil
}

// sourceWorkflowStoreSkip records a candidate store that could not be opened
// during a source-workflow singleton scan. Tolerating unopenable stores
// avoids turning a rig-local problem into a city-wide outage, but the
// silent skip creates a correctness hole: a cross-store live root living
// in the broken rig is invisible to the singleton check. Callers MUST
// surface skips (stderr, SlingResult.MetadataErrors, etc.) so operators
// can see when singleton coverage has degraded and decide whether to
// proceed or repair the rig first.
type sourceWorkflowStoreSkip struct {
	path string
	err  error
}

// formatSourceWorkflowStoreSkips renders skipped stores as a single
// human-readable warning line suitable for stderr or MetadataErrors.
func formatSourceWorkflowStoreSkips(skips []sourceWorkflowStoreSkip) string {
	if len(skips) == 0 {
		return ""
	}
	parts := make([]string, 0, len(skips))
	for _, skip := range skips {
		parts = append(parts, fmt.Sprintf("%s (%v)", skip.path, skip.err))
	}
	return fmt.Sprintf(
		"source-workflow singleton scan skipped %d unopenable store(s); cross-store roots in those stores are invisible: %s",
		len(skips),
		strings.Join(parts, "; "),
	)
}

// openSourceWorkflowStores opens every candidate bead store used for
// source-workflow singleton checks. It tolerates broken non-selected stores
// the same way openConvoyStores does: a failure to open one rig's store must
// not block launches or recovery city-wide. Only when *every* candidate is
// unopenable do we surface the first error, because at that point the
// singleton check has no stores to scan and we cannot proceed safely. Stores
// explicitly selected via --rig / --store-ref still go through
// openSourceWorkflowStoreRef, which is strict on purpose.
//
// The second return value lists the stores that were skipped — callers are
// expected to surface these (see formatSourceWorkflowStoreSkips) so operators
// can see when singleton coverage degraded.
func openSourceWorkflowStores(cfg *config.City, cityPath, beadID string) ([]convoyStoreView, []sourceWorkflowStoreSkip, error) {
	return openSourceWorkflowStoresWith(cfg, cityPath, beadID, func(dir string) (beads.Store, error) {
		return openStoreAtForCity(dir, cityPath)
	})
}

// openSourceWorkflowStoresWith is the testable core of openSourceWorkflowStores.
// It takes the store-opening callback explicitly so tests can inject broken
// rig stores without touching the filesystem.
func openSourceWorkflowStoresWith(cfg *config.City, cityPath, beadID string, openStore func(string) (beads.Store, error)) ([]convoyStoreView, []sourceWorkflowStoreSkip, error) {
	candidates := convoyStoreCandidates(cfg, cityPath, beadID)
	var (
		stores   = make([]convoyStoreView, 0, len(candidates))
		skips    []sourceWorkflowStoreSkip
		firstErr error
	)
	for _, dir := range candidates {
		store, err := openStore(dir)
		if err != nil {
			wrapped := fmt.Errorf("opening source workflow store %s: %w", dir, err)
			skips = append(skips, sourceWorkflowStoreSkip{path: dir, err: err})
			if firstErr == nil {
				firstErr = wrapped
			}
			continue
		}
		stores = append(stores, convoyStoreView{path: dir, store: store})
	}
	if len(stores) > 0 {
		return stores, skips, nil
	}
	if firstErr != nil {
		return nil, skips, firstErr
	}
	return nil, skips, fmt.Errorf("no source workflow stores available")
}

func clearSourceWorkflowMetadata(cfg *config.City, cityPath string, target resolvedSourceWorkflowTarget) (bool, error) {
	storeView, bead, found, err := sourceWorkflowMetadataTarget(cfg, cityPath, target)
	if err != nil || !found {
		return false, err
	}
	if strings.TrimSpace(bead.Metadata["workflow_id"]) == "" {
		return false, nil
	}
	if err := storeView.store.SetMetadata(bead.ID, "workflow_id", ""); err != nil {
		return false, err
	}
	return true, nil
}

func sourceWorkflowMetadataTarget(cfg *config.City, cityPath string, target resolvedSourceWorkflowTarget) (convoyStoreView, beads.Bead, bool, error) {
	storeView := target.storeView
	if storeView.store == nil || strings.TrimSpace(storeView.path) == "" {
		if target.storeRef == "" {
			return convoyStoreView{}, beads.Bead{}, false, nil
		}
		var err error
		storeView, _, err = openSourceWorkflowStoreRef(cfg, cityPath, target.storeRef)
		if err != nil {
			return convoyStoreView{}, beads.Bead{}, false, err
		}
	}
	bead := target.sourceBead
	if strings.TrimSpace(bead.ID) != "" {
		return storeView, bead, true, nil
	}
	current, err := storeView.store.Get(target.sourceBeadID)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			return convoyStoreView{}, beads.Bead{}, false, nil
		}
		return convoyStoreView{}, beads.Bead{}, false, err
	}
	return storeView, current, true, nil
}

func rootIDs(roots []beads.Bead) []string {
	ids := make([]string, 0, len(roots))
	for _, root := range roots {
		if root.ID == "" {
			continue
		}
		ids = append(ids, root.ID)
	}
	return ids
}

func uniqueBeads(bb []beads.Bead) []beads.Bead {
	out := make([]beads.Bead, 0, len(bb))
	seen := make(map[string]struct{}, len(bb))
	for _, bead := range bb {
		if bead.ID == "" {
			continue
		}
		if _, ok := seen[bead.ID]; ok {
			continue
		}
		seen[bead.ID] = struct{}{}
		out = append(out, bead)
	}
	return out
}

func findWorkflowBeads(store beads.Store, workflowID string) []beads.Bead {
	roots := findWorkflowRoots(store, workflowID)
	if len(roots) == 0 {
		return nil
	}
	all := append([]beads.Bead(nil), roots...)
	for _, root := range roots {
		all = append(all, findWorkflowDescendants(store, root.ID)...)
	}
	return uniqueBeads(all)
}

func findWorkflowRoots(store beads.Store, workflowID string) []beads.Bead {
	roots := make([]beads.Bead, 0, 2)
	seen := make(map[string]struct{}, 2)
	if root, err := store.Get(workflowID); err == nil {
		roots = appendWorkflowRoot(roots, seen, root, workflowID)
	}
	listed, err := store.List(beads.ListQuery{
		Metadata:      map[string]string{"gc.workflow_id": workflowID},
		IncludeClosed: true,
	})
	if err != nil {
		return roots
	}
	for _, root := range listed {
		roots = appendWorkflowRoot(roots, seen, root, workflowID)
	}
	return roots
}

func appendWorkflowRoot(roots []beads.Bead, seen map[string]struct{}, root beads.Bead, workflowID string) []beads.Bead {
	resolvedWorkflowID := strings.TrimSpace(root.Metadata["gc.workflow_id"])
	// Match sourceworkflow.IsWorkflowRoot so graph.v2-only roots are collected
	// alongside legacy roots.
	if !sourceworkflow.IsWorkflowRoot(root) || (root.ID != workflowID && resolvedWorkflowID != workflowID) {
		return roots
	}
	if _, ok := seen[root.ID]; ok {
		return roots
	}
	seen[root.ID] = struct{}{}
	return append(roots, root)
}

func findWorkflowDescendants(store beads.Store, rootID string) []beads.Bead {
	beadsForRoot, err := store.List(beads.ListQuery{
		Metadata:      map[string]string{"gc.root_bead_id": rootID},
		IncludeClosed: true,
	})
	if err != nil {
		return nil
	}
	return beadsForRoot
}

func workflowBeadIDs(bb []beads.Bead) []string {
	ids := make([]string, len(bb))
	for i, b := range bb {
		ids[i] = b.ID
	}
	return ids
}
