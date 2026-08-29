package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/spf13/cobra"
)

func newFormulaCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "formula",
		Short: "Manage and inspect formulas",
	}

	cmd.AddCommand(newFormulaListCmd(stdout, stderr))
	cmd.AddCommand(newFormulaShowCmd(stdout, stderr))
	cmd.AddCommand(newFormulaCookCmd(stdout, stderr))
	return cmd
}

func newFormulaListCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available formulas",
		Long: `List all formulas available in the city's formula search paths.

Formulas are discovered from city-level and rig-level formula directories
configured via packs and formulas_dir settings.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			paths := allFormulaSearchPaths(stderr)
			if len(paths) == 0 {
				_, _ = fmt.Fprintln(stdout, "No formula search paths configured.")
				return nil
			}

			names := formulaNamesFromPaths(paths)
			if len(names) == 0 {
				_, _ = fmt.Fprintln(stdout, "No formulas found.")
				return nil
			}

			for _, name := range names {
				_, _ = fmt.Fprintln(stdout, name)
			}
			return nil
		},
	}
}

func formulaNamesFromPaths(paths []string) []string {
	winners := make(map[string]bool)
	for _, dir := range paths {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name, ok := formula.TrimTOMLFilename(entry.Name())
			if !ok {
				continue
			}
			winners[name] = true
		}
	}

	names := make([]string, 0, len(winners))
	for name := range winners {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func newFormulaShowCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <formula-name>",
		Short: "Show a compiled formula recipe",
		Long: `Compile and display a formula recipe.

By default, shows the recipe with {{variable}} placeholders intact.
Use --var to substitute variables and preview the resolved output.

Examples:
  gc formula show mol-feature
  gc formula show mol-feature --var title="Auth system" --var branch=main`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			varFlags, _ := cmd.Flags().GetStringArray("var")

			vars := make(map[string]string, len(varFlags))
			for _, v := range varFlags {
				key, value, ok := strings.Cut(v, "=")
				if ok && key != "" {
					vars[key] = value
				}
			}

			compileVars := vars

			searchPaths, err := formulaSearchPathsForScope(stderr)
			if err != nil {
				return err
			}
			recipe, err := formula.CompileWithoutRuntimeVarValidation(cmd.Context(), name, searchPaths, compileVars)
			if err != nil {
				return err
			}
			if len(vars) > 0 {
				if err := formula.ValidateProvidedVarDefs(recipe.Vars, vars); err != nil {
					return err
				}
			}

			// Apply var substitution for display only when --var flags were provided.
			// Without explicit vars, placeholders stay intact per documented behavior.
			var displayVars map[string]string
			if len(vars) > 0 {
				displayVars = formula.ApplyDefaults(
					&formula.Formula{Vars: recipe.Vars},
					vars,
				)
			}

			renderFormulaRecipe(stdout, recipe, displayVars)

			return nil
		},
	}

	cmd.Flags().StringArray("var", nil, "variable substitution for preview (key=value)")
	return cmd
}

func renderFormulaRecipe(stdout io.Writer, recipe *formula.Recipe, displayVars map[string]string) {
	_, _ = fmt.Fprintf(stdout, "Formula: %s\n", recipe.Name)
	if recipe.Description != "" {
		description := recipe.Description
		if len(displayVars) > 0 {
			description = formula.Substitute(description, displayVars)
		}
		_, _ = fmt.Fprintf(stdout, "Description: %s\n", description)
	}
	if recipe.Phase != "" {
		_, _ = fmt.Fprintf(stdout, "Phase: %s\n", recipe.Phase)
	}
	if recipe.RootOnly {
		_, _ = fmt.Fprintln(stdout, "Root only: true")
	}
	renderFormulaVariables(stdout, recipe)
	renderFormulaSteps(stdout, recipe, displayVars)
}

func renderFormulaVariables(stdout io.Writer, recipe *formula.Recipe) {
	if len(recipe.Vars) == 0 {
		return
	}
	names := make([]string, 0, len(recipe.Vars))
	for name := range recipe.Vars {
		names = append(names, name)
	}
	slices.Sort(names)

	requiredNames, optionalNames := splitFormulaVariableNames(names, recipe.Vars)
	writeRequiredFormulaVariables(stdout, recipe, requiredNames)
	writeOptionalFormulaVariables(stdout, recipe, requiredNames, optionalNames)
}

func splitFormulaVariableNames(names []string, vars map[string]*formula.VarDef) ([]string, []string) {
	requiredNames := make([]string, 0, len(names))
	optionalNames := make([]string, 0, len(names))
	for _, name := range names {
		def := vars[name]
		if def != nil && def.Required {
			requiredNames = append(requiredNames, name)
			continue
		}
		optionalNames = append(optionalNames, name)
	}
	return requiredNames, optionalNames
}

func writeRequiredFormulaVariables(stdout io.Writer, recipe *formula.Recipe, names []string) {
	if len(names) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nRequired vars:")
		for _, name := range names {
			def := recipe.Vars[name]
			_, _ = fmt.Fprintf(stdout, "  {{%s}}: %s\n", name, def.Description)
		}
	}
}

func writeOptionalFormulaVariables(stdout io.Writer, recipe *formula.Recipe, requiredNames, optionalNames []string) {
	if len(optionalNames) == 0 {
		return
	}
	header := "\nVariables:"
	if len(requiredNames) > 0 {
		header = "\nOptional vars:"
	}
	_, _ = fmt.Fprintln(stdout, header)
	for _, name := range optionalNames {
		def := recipe.Vars[name]
		attrStr := ""
		if def != nil && def.Default != nil {
			attrStr = " (default=" + *def.Default + ")"
		}
		_, _ = fmt.Fprintf(stdout, "  {{%s}}: %s%s\n", name, def.Description, attrStr)
	}
}

func renderFormulaSteps(stdout io.Writer, recipe *formula.Recipe, displayVars map[string]string) {
	displayCount := len(recipe.Steps)
	for _, step := range recipe.Steps {
		if step.IsRoot {
			displayCount--
		}
	}
	_, _ = fmt.Fprintf(stdout, "\nSteps (%d):\n", displayCount)
	for i, step := range recipe.Steps {
		if step.IsRoot {
			continue
		}
		title := step.Title
		if len(displayVars) > 0 {
			title = formula.Substitute(title, displayVars)
		}
		typeStr := ""
		if step.Type != "" && step.Type != "task" {
			typeStr = fmt.Sprintf(" (%s)", step.Type)
		}
		depStr := formulaStepDependencyText(recipe, step.ID)
		connector := "├──"
		if i == len(recipe.Steps)-1 {
			connector = "└──"
		}
		_, _ = fmt.Fprintf(stdout, "  %s %s: %s%s%s\n", connector, step.ID, title, typeStr, depStr)
	}
}

func formulaStepDependencyText(recipe *formula.Recipe, stepID string) string {
	var blockDeps []string
	for _, dep := range recipe.Deps {
		if dep.StepID == stepID && dep.Type == "blocks" {
			blockDeps = append(blockDeps, dep.DependsOnID)
		}
	}
	if len(blockDeps) == 0 {
		return ""
	}
	return fmt.Sprintf(" [needs: %s]", strings.Join(blockDeps, ", "))
}

func newFormulaCookCmd(stdout, stderr io.Writer) *cobra.Command {
	var title string
	var vars []string
	var metadata []string
	var attach string
	cmd := &cobra.Command{
		Use:   "cook <formula-name>",
		Short: "Instantiate a formula into the current bead store",
		Long: `Compile and instantiate a formula as real beads in the current store.

This is a low-level workflow construction tool. It creates the formula root
and all compiled step beads without routing any work.

With --attach=<bead-id>, the sub-DAG is created as children of the given
bead. The bead gains a blocking dependency on the sub-DAG root, so it won't
close until the sub-DAG completes. This is the core primitive for late-bound
DAG expansion — any agent, script, or workflow step can call it to expand a
bead into a sub-workflow at runtime.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFormulaCook(cmd.Context(), args[0], stdout, stderr, formulaCookOptions{
				Title:    title,
				Vars:     vars,
				Metadata: metadata,
				Attach:   attach,
			})
		},
	}
	cmd.Flags().StringVarP(&title, "title", "t", "", "override root bead title")
	cmd.Flags().StringArrayVar(&vars, "var", nil, "variable substitution for formula (key=value, repeatable)")
	cmd.Flags().StringArrayVar(&metadata, "meta", nil, "set root bead metadata after cook (key=value, repeatable)")
	cmd.Flags().StringVar(&attach, "attach", "", "attach sub-DAG to existing bead (bead gains blocking dep on sub-DAG root)")
	return cmd
}

type formulaCookOptions struct {
	Title    string
	Vars     []string
	Metadata []string
	Attach   string
}

func runFormulaCook(ctx context.Context, name string, stdout, stderr io.Writer, opts formulaCookOptions) error {
	cityPath, scope, store, err := resolveFormulaCookStore(stderr)
	if err != nil {
		return err
	}
	cookVars := parseFormulaVars(opts.Vars)
	if opts.Attach != "" {
		return attachFormula(ctx, cityPath, name, scope, store, stdout, opts.Title, opts.Attach, cookVars)
	}
	return cookFormula(ctx, name, scope, store, stdout, opts.Title, opts.Metadata, cookVars)
}

func resolveFormulaCookStore(stderr io.Writer) (string, formulaScope, beads.Store, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return "", formulaScope{}, nil, err
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return "", formulaScope{}, nil, err
	}
	scope, err := resolveFormulaScope(cfg, cityPath)
	if err != nil {
		return "", formulaScope{}, nil, err
	}
	store, err := openStoreAtForCity(scope.storeRoot, cityPath)
	if err != nil {
		return "", formulaScope{}, nil, err
	}
	return cityPath, scope, store, nil
}

func attachFormula(ctx context.Context, cityPath, name string, scope formulaScope, store beads.Store, stdout io.Writer, title, attach string, vars map[string]string) error {
	recipe, err := formula.CompileWithoutRuntimeVarValidation(ctx, name, scope.searchPaths, vars)
	if err != nil {
		return fmt.Errorf("compile: %w", err)
	}
	result, err := molecule.Attach(ctx, store, recipe, attach, molecule.AttachOptions{Title: title, Vars: vars})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Attached: %s -> %s (root: %s)\n", attach, result.RootID, result.WorkflowRootID)
	_, _ = fmt.Fprintf(stdout, "Root: %s\n", result.RootID)
	_, _ = fmt.Fprintf(stdout, "Created: %d\n", result.Created)
	_ = pokeControlDispatch(cityPath)
	return nil
}

func cookFormula(ctx context.Context, name string, scope formulaScope, store beads.Store, stdout io.Writer, title string, metadata []string, vars map[string]string) error {
	result, err := molecule.Cook(ctx, store, name, scope.searchPaths, molecule.Options{Title: title, Vars: vars})
	if err != nil {
		return err
	}
	rootMeta, err := parseMetadataArgs(metadata)
	if err != nil {
		return err
	}
	if len(rootMeta) > 0 {
		if err := store.SetMetadataBatch(result.RootID, rootMeta); err != nil {
			return fmt.Errorf("setting root metadata on %s: %w", result.RootID, err)
		}
	}
	_, _ = fmt.Fprintf(stdout, "Root: %s\n", result.RootID)
	_, _ = fmt.Fprintf(stdout, "Created: %d\n", result.Created)
	keys := make([]string, 0, len(result.IDMapping))
	for stepID := range result.IDMapping {
		keys = append(keys, stepID)
	}
	slices.Sort(keys)
	for _, stepID := range keys {
		_, _ = fmt.Fprintf(stdout, "%s -> %s\n", stepID, result.IDMapping[stepID])
	}
	return nil
}

func parseFormulaVars(varFlags []string) map[string]string {
	if len(varFlags) == 0 {
		return nil
	}
	vars := make(map[string]string, len(varFlags))
	for _, v := range varFlags {
		key, value, ok := strings.Cut(v, "=")
		if ok && key != "" {
			vars[key] = value
		}
	}
	if len(vars) == 0 {
		return nil
	}
	return vars
}

func parseMetadataArgs(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid metadata %q (want key=value)", item)
		}
		out[key] = value
	}
	return out, nil
}

// formulaScope is the resolved rig/city context for a formula invocation.
// searchPaths falls back to city-level layers when the rig has no
// rig-specific entry (see FormulaLayers.SearchPaths).
type formulaScope struct {
	storeRoot   string
	searchPaths []string
}

// resolveFormulaScope determines the rig (if any) under which a formula
// invocation should run. Priority: --rig flag > enclosing rig from cwd >
// city.
func resolveFormulaScope(cfg *config.City, cityPath string) (formulaScope, error) {
	if name := strings.TrimSpace(rigFlag.String()); name != "" {
		rig, ok := rigByName(cfg, name)
		if !ok {
			return formulaScope{}, fmt.Errorf("rig %q not found", name)
		}
		if strings.TrimSpace(rig.Path) == "" {
			return formulaScope{}, fmt.Errorf("rig %q is declared but has no path binding — run `gc rig add <dir> --name %s` to bind it", rig.Name, rig.Name)
		}
		return rigFormulaScope(cfg, cityPath, rig), nil
	}

	if cwd, err := os.Getwd(); err == nil {
		// resolveRigForDir already filters unbound rigs (see
		// rig_scope_resolution.go), so a true return guarantees rig.Path is
		// non-empty.
		if rig, ok, rerr := resolveRigForDir(cfg, cityPath, cwd); rerr != nil {
			return formulaScope{}, rerr
		} else if ok {
			return rigFormulaScope(cfg, cityPath, rig), nil
		}
	}

	return formulaScope{
		storeRoot:   cityPath,
		searchPaths: cfg.FormulaLayers.City,
	}, nil
}

func rigFormulaScope(cfg *config.City, cityPath string, rig config.Rig) formulaScope {
	return formulaScope{
		storeRoot:   resolveStoreScopeRoot(cityPath, rig.Path),
		searchPaths: cfg.FormulaLayers.SearchPaths(rig.Name),
	}
}

// formulaSearchPathsForScope resolves the active formula scope (honoring
// --rig and cwd) and returns its search paths. Used by read-only commands
// like `gc formula show` that don't need to open a store.
func formulaSearchPathsForScope(warningWriter ...io.Writer) ([]string, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return nil, err
	}
	cfg, err := loadCityConfig(cityPath, warningWriter...)
	if err != nil {
		return nil, err
	}
	scope, err := resolveFormulaScope(cfg, cityPath)
	if err != nil {
		return nil, err
	}
	return scope.searchPaths, nil
}

// allFormulaSearchPaths returns the deduplicated union of formula search
// paths across city and all rigs. Used by gc formula list to discover
// every available formula regardless of scope.
func allFormulaSearchPaths(warningWriter ...io.Writer) []string {
	cityPath, err := resolveCity()
	if err != nil {
		return nil
	}
	cfg, err := loadCityConfig(cityPath, warningWriter...)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var all []string
	add := func(paths []string) {
		for _, p := range paths {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				all = append(all, p)
			}
		}
	}
	add(cfg.FormulaLayers.City)
	for _, layers := range cfg.FormulaLayers.Rigs {
		add(layers)
	}
	return all
}
