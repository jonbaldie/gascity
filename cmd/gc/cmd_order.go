package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/orders"
	"github.com/spf13/cobra"
)

func newOrderCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "order",
		Short: "Manage orders (scheduled and event-driven dispatch)",
		Long: `Manage orders — scheduled or event-driven dispatch of formulas and scripts.

Orders live in flat orders/<name>.toml files. Each order pairs a trigger
condition (cooldown, cron, condition, event, or manual) with an action
(a formula or an exec script). The controller evaluates triggers on each
tick and dispatches work when a trigger opens.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Fprintln(stderr, "gc order: missing subcommand (list, show, run, check, history)") //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc order: unknown subcommand %q\n", args[0]) //nolint:errcheck // best-effort stderr
			}
			return errExit
		},
	}
	cmd.AddCommand(
		newOrderListCmd(stdout, stderr),
		newOrderShowCmd(stdout, stderr),
		newOrderRunCmd(stdout, stderr),
		newOrderCheckCmd(stdout, stderr),
		newOrderHistoryCmd(stdout, stderr),
	)
	return cmd
}

func newOrderListCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available orders",
		Long: `List all available orders with their trigger type, schedule, and target.

Scans orders/ directories for flat .toml files defining trigger conditions,
scheduling parameters, and target pools.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdOrderList(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newOrderShowCmd(stdout, stderr io.Writer) *cobra.Command {
	var rig string
	cmd := &cobra.Command{
		Use:   "show <name>",
		Short: "Show details of an order",
		Long: `Display detailed information about a named order.

Shows the order name, description, formula reference, trigger type,
scheduling parameters, check command, target, and source file.
Use --rig to disambiguate same-name orders in different rigs.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdOrderShow(args[0], rig, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&rig, "rig", "", "rig name to disambiguate same-name orders")
	return cmd
}

func newOrderRunCmd(stdout, stderr io.Writer) *cobra.Command {
	var rig string
	cmd := &cobra.Command{
		Use:   "run <name>",
		Short: "Execute an order manually",
		Long: `Execute an order manually, bypassing its trigger conditions.

Instantiates a wisp from the order's formula and routes it to the
configured target (if any). Useful for testing orders or triggering
them outside their normal schedule.
Use --rig to disambiguate same-name orders in different rigs.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdOrderRun(args[0], rig, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&rig, "rig", "", "rig name to disambiguate same-name orders")
	return cmd
}

func newOrderCheckCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check which orders are due to run",
		Long: `Evaluate trigger conditions for all orders and show which are due.

Prints a table with each order's trigger, due status, and reason. Returns
exit code 0 if any order is due, 1 if none are due.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdOrderCheck(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newOrderHistoryCmd(stdout, stderr io.Writer) *cobra.Command {
	var rig string
	cmd := &cobra.Command{
		Use:   "history [name]",
		Short: "Show order execution history",
		Long: `Show execution history for orders.

Queries bead history for past order runs. Optionally filter by order
name. Use --rig to filter by rig.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			if cmdOrderHistory(name, rig, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&rig, "rig", "", "rig name to filter order history")
	return cmd
}

// loadOrders is the common preamble for order commands: resolve city,
// load config, scan formula layers for all orders (city + rig).
func loadOrders(stderr io.Writer, cmdName string) ([]orders.Order, int) {
	_, _, aa, code := loadOrdersWithCity(stderr, cmdName)
	return aa, code
}

func loadOrdersWithCity(stderr io.Writer, cmdName string) (string, *config.City, []orders.Order, int) {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
		return "", nil, nil, 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
		return "", nil, nil, 1
	}
	aa, code := loadAllOrders(cityPath, cfg, stderr, cmdName)
	return cityPath, cfg, aa, code
}

// loadAllOrders scans city layers + per-rig exclusive layers for orders.
// Rig orders get their Rig field stamped.
func loadAllOrders(cityPath string, cfg *config.City, stderr io.Writer, cmdName string) ([]orders.Order, int) {
	allAA, err := scanAllOrders(cityPath, cfg, stderr, cmdName)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
		return nil, 1
	}

	// Apply order overrides from city config.
	if len(cfg.Orders.Overrides) > 0 {
		if err := orders.ApplyOverrides(allAA, convertOverrides(cfg.Orders.Overrides)); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
			return nil, 1
		}
	}

	return allAA, 0
}

func scanAllOrders(cityPath string, cfg *config.City, stderr io.Writer, cmdName string) ([]orders.Order, error) {
	// City-level orders.
	cRoots := cityOrderRoots(cityPath, cfg)
	cLayers := cityFormulaLayers(cityPath, cfg)
	cityAA, err := orders.ScanRoots(fsys.OSFS{}, cRoots, cfg.Orders.Skip)
	if err != nil {
		return nil, err
	}

	// Per-rig orders from rig-exclusive layers.
	var rigAA []orders.Order
	for rigName, layers := range cfg.FormulaLayers.Rigs {
		exclusive := rigExclusiveLayers(layers, cLayers)
		if len(exclusive) == 0 {
			continue
		}
		ra, err := orders.ScanRoots(fsys.OSFS{}, rigOrderRoots(cityPath, cfg, exclusive), cfg.Orders.Skip)
		if err != nil {
			fmt.Fprintf(stderr, "%s: rig %s: %v\n", cmdName, rigName, err) //nolint:errcheck // best-effort stderr
			continue
		}
		for i := range ra {
			ra[i].Rig = rigName
		}
		rigAA = append(rigAA, ra...)
	}

	allAA := make([]orders.Order, 0, len(cityAA)+len(rigAA))
	allAA = append(allAA, cityAA...)
	allAA = append(allAA, rigAA...)
	return allAA, nil
}

// cityFormulaLayers returns the formula directory layers for city-level order
// scanning. Uses FormulaLayers.City if populated (from LoadWithIncludes),
// otherwise falls back to the single formulas dir.
func cityFormulaLayers(cityPath string, cfg *config.City) []string {
	if len(cfg.FormulaLayers.City) > 0 {
		return cfg.FormulaLayers.City
	}
	return []string{citylayout.ResolveFormulasDir(cityPath, cfg.FormulasDir())}
}

func cityOrderRoots(cityPath string, cfg *config.City) []orders.ScanRoot {
	formulaLayers := cityFormulaLayers(cityPath, cfg)
	localFormulas := citylayout.ResolveFormulasDir(cityPath, cfg.FormulasDir())
	roots := make([]orders.ScanRoot, 0, len(formulaLayers)+len(cfg.PackDirs)+2)
	seen := make(map[string]bool, len(formulaLayers)+len(cfg.PackDirs)+2)
	appendRoot := func(root orders.ScanRoot) {
		key := filepath.Clean(root.Dir) + "\n" + filepath.Clean(root.FormulaLayer)
		if seen[key] {
			return
		}
		seen[key] = true
		roots = append(roots, root)
	}

	// Formula layers include system packs (via LoadWithIncludes extraIncludes)
	// and user packs (via workspace.includes). City-local formulas are highest
	// priority and override pack formulas when order names collide.
	for _, layer := range formulaLayers {
		if layer == localFormulas {
			for _, root := range []string{citylayout.OrdersPath(cityPath)} {
				appendRoot(orders.ScanRoot{
					Dir:          root,
					FormulaLayer: localFormulas,
				})
			}
			continue
		}
		appendRoot(orders.ScanRoot{
			Dir:          filepath.Join(filepath.Dir(layer), "orders"),
			FormulaLayer: layer,
		})
	}

	return roots
}

func rigOrderRoots(_ string, _ *config.City, formulaLayers []string) []orders.ScanRoot {
	roots := make([]orders.ScanRoot, 0, len(formulaLayers))
	for _, layer := range formulaLayers {
		roots = append(roots, orders.ScanRoot{
			Dir:          filepath.Join(filepath.Dir(layer), "orders"),
			FormulaLayer: layer,
		})
	}
	return roots
}

// --- gc order list ---

func cmdOrderList(stdout, stderr io.Writer) int {
	aa, code := loadOrders(stderr, "gc order list")
	if code != 0 {
		return code
	}
	return doOrderList(aa, stdout)
}

// doOrderList prints a table of orders. Accepts pre-scanned orders for testability.
func doOrderList(aa []orders.Order, stdout io.Writer) int {
	if len(aa) == 0 {
		fmt.Fprintln(stdout, "No orders found.") //nolint:errcheck // best-effort stdout
		return 0
	}

	hasRig := anyOrderHasRig(aa)
	if hasRig {
		fmt.Fprintf(stdout, "%-20s %-8s %-12s %-15s %-15s %s\n", "NAME", "TYPE", "TRIGGER", "INTERVAL/SCHED", "RIG", "TARGET") //nolint:errcheck
	} else {
		fmt.Fprintf(stdout, "%-20s %-8s %-12s %-15s %s\n", "NAME", "TYPE", "TRIGGER", "INTERVAL/SCHED", "TARGET") //nolint:errcheck
	}
	for _, a := range aa {
		typ, timing, pool, rig := orderListFields(a)
		if hasRig {
			fmt.Fprintf(stdout, "%-20s %-8s %-12s %-15s %-15s %s\n", a.Name, typ, a.Trigger, timing, rig, pool) //nolint:errcheck
		} else {
			fmt.Fprintf(stdout, "%-20s %-8s %-12s %-15s %s\n", a.Name, typ, a.Trigger, timing, pool) //nolint:errcheck
		}
	}
	return 0
}

// orderListFields returns the display values for one order table row.
func orderListFields(order orders.Order) (string, string, string, string) {
	typ := "formula"
	if order.IsExec() {
		typ = "exec"
	}
	timing := order.Interval
	if timing == "" {
		timing = order.Schedule
	}
	if timing == "" {
		timing = order.On
	}
	if timing == "" {
		timing = "-"
	}
	pool := order.Pool
	if pool == "" {
		pool = "-"
	}
	rig := order.Rig
	if rig == "" {
		rig = "-"
	}
	return typ, timing, pool, rig
}

// anyOrderHasRig returns true if any order in the list has a non-empty Rig.
func anyOrderHasRig(aa []orders.Order) bool {
	for _, a := range aa {
		if a.Rig != "" {
			return true
		}
	}
	return false
}

// --- gc order show ---

func cmdOrderShow(name, rig string, stdout, stderr io.Writer) int {
	aa, code := loadOrders(stderr, "gc order show")
	if code != 0 {
		return code
	}
	return doOrderShow(aa, name, rig, stdout, stderr)
}

// doOrderShow prints details of a named order.
func doOrderShow(aa []orders.Order, name, rig string, stdout, stderr io.Writer) int {
	a, ok := findOrder(aa, name, rig)
	if !ok {
		fmt.Fprintf(stderr, "gc order show: order %q not found\n", name) //nolint:errcheck // best-effort stderr
		return 1
	}

	w := func(s string) { fmt.Fprintln(stdout, s) } //nolint:errcheck // best-effort stdout
	for _, line := range orderShowIdentityLines(a) {
		w(line)
	}
	for _, line := range orderShowTriggerLines(a) {
		w(line)
	}
	for _, line := range orderShowTargetLines(a) {
		w(line)
	}
	return 0
}

func orderShowIdentityLines(order orders.Order) []string {
	lines := []string{fmt.Sprintf("Order:  %s", order.Name)}
	if order.Rig != "" {
		lines = append(lines, fmt.Sprintf("Rig:         %s", order.Rig))
	}
	if order.Description != "" {
		lines = append(lines, fmt.Sprintf("Description: %s", order.Description))
	}
	if order.IsExec() {
		return append(lines, fmt.Sprintf("Exec:        %s", order.Exec))
	}
	return append(lines, fmt.Sprintf("Formula:     %s", order.Formula))
}

func orderShowTriggerLines(order orders.Order) []string {
	lines := []string{fmt.Sprintf("Trigger:     %s", order.Trigger)}
	if order.Interval != "" {
		lines = append(lines, fmt.Sprintf("Interval:    %s", order.Interval))
	}
	if order.Schedule != "" {
		lines = append(lines, fmt.Sprintf("Schedule:    %s", order.Schedule))
	}
	if order.Check != "" {
		lines = append(lines, fmt.Sprintf("Check:       %s", order.Check))
	}
	if order.On != "" {
		lines = append(lines, fmt.Sprintf("On:          %s", order.On))
	}
	return lines
}

func orderShowTargetLines(order orders.Order) []string {
	lines := make([]string, 0, 2)
	if order.Pool != "" {
		lines = append(lines, fmt.Sprintf("Target:      %s", order.Pool))
	}
	return append(lines, fmt.Sprintf("Source:      %s", order.Source))
}

// --- gc order run ---

func cmdOrderRun(name, rig string, stdout, stderr io.Writer) int {
	cityPath, cfg, aa, code := loadOrdersWithCity(stderr, "gc order run")
	if code != 0 {
		return code
	}
	a, ok := findOrder(aa, name, rig)
	if !ok {
		fmt.Fprintf(stderr, "gc order run: order %q not found\n", name) //nolint:errcheck // best-effort stderr
		return 1
	}
	if a.IsExec() {
		return doOrderRunExec(a, cityPath, cfg, stdout, stderr)
	}
	store, storeCode := openOrderStoreForOrder(cityPath, cfg, a, stderr, "gc order run")
	if store == nil {
		return storeCode
	}

	ep, epCode := openCityEventsProvider(stderr, "gc order run")
	if ep == nil {
		return epCode
	}
	defer ep.Close() //nolint:errcheck // best-effort
	return doOrderRun(aa, name, rig, cityPath, store, ep, stdout, stderr)
}

// doOrderRun executes an order manually: instantiates a wisp from the
// order's formula (or runs exec script directly) and routes it to the
// configured target.
func doOrderRun(aa []orders.Order, name, rig, cityPath string, store beads.Store, ep events.Provider, stdout, stderr io.Writer) int {
	a, ok := findOrder(aa, name, rig)
	if !ok {
		fmt.Fprintf(stderr, "gc order run: order %q not found\n", name) //nolint:errcheck // best-effort stderr
		return 1
	}

	// Exec orders: run the script directly.
	if a.IsExec() {
		cfg, cfgErr := loadCityConfig(cityPath, stderr)
		if cfgErr != nil {
			fmt.Fprintf(stderr, "gc order run: %v\n", cfgErr) //nolint:errcheck // best-effort stderr
			return 1
		}
		return doOrderRunExec(a, cityPath, cfg, stdout, stderr)
	}

	headSeq := orderRunHeadSeq(a, ep)
	cfg, cityName, ok := loadOrderRunConfig(cityPath, stderr)
	if !ok {
		return 1
	}
	recipe, ok := compileOrderRunRecipe(a, stderr)
	if !ok {
		return 1
	}
	pool, ok := resolveOrderRunPool(a, cfg, stderr)
	if !ok {
		return 1
	}
	decorateOrderRunRecipe(a, recipe, pool, cityPath, cityName, cfg, store, stderr)
	rootID, ok := instantiateOrderRun(recipe, store, stderr)
	if !ok {
		return 1
	}

	scoped := a.ScopedName()
	update := orderRunUpdate(a, scoped, headSeq, pool, ep)
	if err := store.Update(rootID, update); err != nil {
		fmt.Fprintf(stderr, "gc order run: labeling wisp: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	printOrderRunResult(stdout, name, rootID, a.Pool != "", pool)
	return 0
}

func orderRunHeadSeq(order orders.Order, ep events.Provider) uint64 {
	if order.Trigger != "event" || ep == nil {
		return 0
	}
	headSeq, _ := ep.LatestSeq()
	return headSeq
}

func loadOrderRunConfig(cityPath string, stderr io.Writer) (*config.City, string, bool) {
	if !citylayout.HasCityConfig(cityPath) && !citylayout.HasRuntimeRoot(cityPath) {
		return nil, "", true
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, "", false
	}
	return cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), true
}

func compileOrderRunRecipe(order orders.Order, stderr io.Writer) (*formula.Recipe, bool) {
	var searchPaths []string
	if order.FormulaLayer != "" {
		searchPaths = []string{order.FormulaLayer}
	}
	recipe, err := formula.CompileWithoutRuntimeVarValidation(context.Background(), order.Formula, searchPaths, nil)
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, false
	}
	if err := molecule.ValidateRecipeRuntimeVars(recipe, molecule.Options{}); err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil, false
	}
	return recipe, true
}

func resolveOrderRunPool(order orders.Order, cfg *config.City, stderr io.Writer) (string, bool) {
	if order.Pool == "" {
		return "", true
	}
	pool, err := qualifyOrderPool(order, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	return pool, true
}

func decorateOrderRunRecipe(order orders.Order, recipe *formula.Recipe, pool, cityPath, cityName string, cfg *config.City, store beads.Store, stderr io.Writer) {
	if order.Pool == "" || cfg == nil {
		return
	}
	if err := applyGraphRouting(graphRoutingRequest{
		recipe:   recipe,
		routedTo: pool,
		store:    store,
		cityName: cityName,
		cityPath: cityPath,
		cfg:      cfg,
	}); err != nil {
		fmt.Fprintf(stderr, "gc order run: routing decoration failed: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

func instantiateOrderRun(recipe *formula.Recipe, store beads.Store, stderr io.Writer) (string, bool) {
	cookResult, err := molecule.Instantiate(context.Background(), store, recipe, molecule.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	return cookResult.RootID, true
}

func orderRunUpdate(order orders.Order, scoped string, headSeq uint64, pool string, ep events.Provider) beads.UpdateOpts {
	update := beads.UpdateOpts{Labels: []string{"order-run:" + scoped}}
	if order.Trigger == "event" && ep != nil {
		update.Labels = append(update.Labels, "order:"+scoped, fmt.Sprintf("seq:%d", headSeq))
	}
	if order.Pool != "" {
		update.Metadata = map[string]string{"gc.routed_to": pool}
	}
	return update
}

func printOrderRunResult(stdout io.Writer, name, rootID string, routed bool, pool string) {
	fmt.Fprintf(stdout, "Order %q executed: wisp %s", name, rootID) //nolint:errcheck
	if routed {
		fmt.Fprintf(stdout, " → gc.routed_to=%s", pool) //nolint:errcheck
	}
	fmt.Fprintln(stdout) //nolint:errcheck
}

// doOrderRunExec runs an exec order directly via shell.
func doOrderRunExec(a orders.Order, cityPath string, cfg *config.City, stdout, stderr io.Writer) int {
	var maxTimeout time.Duration
	if cfg != nil {
		maxTimeout = cfg.Orders.MaxTimeoutDuration()
	}
	timeout := effectiveTimeout(a, maxTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	target, err := resolveOrderExecTarget(cityPath, cfg, a)
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	env := orderExecEnv(cityPath, cfg, target, a)

	output, err := shellExecRunner(ctx, a.Exec, target.ScopeRoot, env)
	if err != nil {
		fmt.Fprintf(stderr, "gc order run: exec failed: %v\n", err) //nolint:errcheck
		if len(output) > 0 {
			fmt.Fprintf(stderr, "%s", output) //nolint:errcheck
		}
		return 1
	}
	if len(output) > 0 {
		fmt.Fprintf(stdout, "%s", output) //nolint:errcheck
	}
	fmt.Fprintf(stdout, "Order %q executed (exec)\n", a.Name) //nolint:errcheck
	return 0
}

// --- gc order check ---

func cmdOrderCheck(stdout, stderr io.Writer) int {
	cityPath, cfg, aa, code := loadOrdersWithCity(stderr, "gc order check")
	if code != 0 {
		return code
	}

	ep, epCode := openCityEventsProvider(stderr, "gc order check")
	if ep == nil {
		return epCode
	}
	defer ep.Close() //nolint:errcheck // best-effort
	return doOrderCheckWithStoresResolverScoped(cityPath, cfg, aa, time.Now(), ep, cachedOrderStoresResolver(cityPath, cfg), stdout, stderr)
}

// orderLastRunFn returns a LastRunFunc that queries BdStore for the most
// recent bead labeled order-run:<name>. Returns zero time if never run.
func orderLastRunFn(store beads.Store) orders.LastRunFunc {
	return func(name string) (time.Time, error) {
		label := "order-run:" + name
		results, err := store.List(beads.ListQuery{
			Label:         label,
			Limit:         1,
			IncludeClosed: true,
			Sort:          beads.SortCreatedDesc,
		})
		if err != nil {
			return time.Time{}, err
		}
		if len(results) == 0 {
			return time.Time{}, nil
		}
		return results[0].CreatedAt, nil
	}
}

// doOrderCheck evaluates triggers for all orders and prints a table.
// Returns 0 if any are due, 1 if none are due.
func doOrderCheck(aa []orders.Order, now time.Time, lastRunFn orders.LastRunFunc, stdout io.Writer) int {
	if len(aa) == 0 {
		fmt.Fprintln(stdout, "No orders found.") //nolint:errcheck // best-effort stdout
		return 1
	}

	hasRig := anyOrderHasRig(aa)
	if hasRig {
		fmt.Fprintf(stdout, "%-20s %-12s %-15s %-5s %s\n", "NAME", "TRIGGER", "RIG", "DUE", "REASON") //nolint:errcheck
	} else {
		fmt.Fprintf(stdout, "%-20s %-12s %-5s %s\n", "NAME", "TRIGGER", "DUE", "REASON") //nolint:errcheck
	}
	anyDue := false
	for _, a := range aa {
		result := orders.CheckTrigger(a, now, lastRunFn, nil, nil)
		due := "no"
		if result.Due {
			due = "yes"
			anyDue = true
		}
		if hasRig {
			rig := a.Rig
			if rig == "" {
				rig = "-"
			}
			fmt.Fprintf(stdout, "%-20s %-12s %-15s %-5s %s\n", a.Name, a.Trigger, rig, due, result.Reason) //nolint:errcheck
		} else {
			fmt.Fprintf(stdout, "%-20s %-12s %-5s %s\n", a.Name, a.Trigger, due, result.Reason) //nolint:errcheck
		}
	}

	if anyDue {
		return 0
	}
	return 1
}

func doOrderCheckWithStoresResolver(aa []orders.Order, now time.Time, ep events.Provider, resolveStores orderStoresResolver, stdout, stderr io.Writer) int {
	return doOrderCheckWithStoresResolverScoped("", nil, aa, now, ep, resolveStores, stdout, stderr)
}

type orderCheckContext struct {
	cityPath      string
	cfg           *config.City
	now           time.Time
	ep            events.Provider
	resolveStores orderStoresResolver
}

func doOrderCheckWithStoresResolverScoped(cityPath string, cfg *config.City, aa []orders.Order, now time.Time, ep events.Provider, resolveStores orderStoresResolver, stdout, stderr io.Writer) int {
	if len(aa) == 0 {
		fmt.Fprintln(stdout, "No orders found.") //nolint:errcheck // best-effort stdout
		return 1
	}

	hasRig := anyOrderHasRig(aa)
	printOrderCheckHeader(stdout, hasRig)
	ctx := orderCheckContext{cityPath: cityPath, cfg: cfg, now: now, ep: ep, resolveStores: resolveStores}
	anyDue := false
	for _, a := range aa {
		result, err := ctx.evaluate(a)
		if err != nil {
			fmt.Fprintln(stderr, err) //nolint:errcheck // best-effort stderr
			return 1
		}
		if result.Due {
			anyDue = true
		}
		printOrderCheckRow(stdout, a, result, hasRig)
	}

	return orderCheckExitCode(anyDue)
}

func (ctx orderCheckContext) evaluate(order orders.Order) (orders.TriggerResult, error) {
	stores, err := ctx.resolveStores(order)
	if err != nil {
		return orders.TriggerResult{}, fmt.Errorf("gc order check: %w", err)
	}
	lastRunFn, lastRunErr := orderCheckLastRunFn(stores)
	cursorFn, err := ctx.cursorFn(order, stores)
	if err != nil {
		return orders.TriggerResult{}, err
	}
	triggerOpts, err := orderTriggerOptions(ctx.cityPath, ctx.cfg, order)
	if err != nil {
		return orders.TriggerResult{}, fmt.Errorf("gc order check: %w", err)
	}
	result := orders.CheckTriggerWithOptions(order, ctx.now, lastRunFn, ctx.ep, cursorFn, triggerOpts)
	if err := lastRunErr(); err != nil {
		return orders.TriggerResult{}, fmt.Errorf("gc order check: reading last run for %s: %w", order.ScopedName(), err)
	}
	return result, nil
}

func orderCheckLastRunFn(stores []beads.Store) (orders.LastRunFunc, func() error) {
	baseLastRunFn := orders.LastRunAcrossStores(stores...)
	var lastRunErr error
	return func(orderName string) (time.Time, error) {
			last, err := baseLastRunFn(orderName)
			if err != nil {
				lastRunErr = err
			}
			return last, err
		}, func() error {
			return lastRunErr
		}
}

func (ctx orderCheckContext) cursorFn(order orders.Order, stores []beads.Store) (orders.CursorFunc, error) {
	cursorFn := orders.CursorAcrossStores(stores...)
	if order.Trigger != "event" {
		return cursorFn, nil
	}
	cursor, err := bdCursorAcrossStores(order.ScopedName(), stores...)
	if err != nil {
		return nil, fmt.Errorf("gc order check: reading event cursor for %s: %w", order.ScopedName(), err)
	}
	return func(string) uint64 { return cursor }, nil
}

func printOrderCheckHeader(stdout io.Writer, hasRig bool) {
	if hasRig {
		fmt.Fprintf(stdout, "%-20s %-12s %-15s %-5s %s\n", "NAME", "TRIGGER", "RIG", "DUE", "REASON") //nolint:errcheck
		return
	}
	fmt.Fprintf(stdout, "%-20s %-12s %-5s %s\n", "NAME", "TRIGGER", "DUE", "REASON") //nolint:errcheck
}

func printOrderCheckRow(stdout io.Writer, order orders.Order, result orders.TriggerResult, hasRig bool) {
	due := "no"
	if result.Due {
		due = "yes"
	}
	if hasRig {
		rig := order.Rig
		if rig == "" {
			rig = "-"
		}
		fmt.Fprintf(stdout, "%-20s %-12s %-15s %-5s %s\n", order.Name, order.Trigger, rig, due, result.Reason) //nolint:errcheck
		return
	}
	fmt.Fprintf(stdout, "%-20s %-12s %-5s %s\n", order.Name, order.Trigger, due, result.Reason) //nolint:errcheck
}

func orderCheckExitCode(anyDue bool) int {
	if anyDue {
		return 0
	}
	return 1
}

// --- gc order history ---

func cmdOrderHistory(name, rig string, stdout, stderr io.Writer) int {
	cityPath, cfg, aa, code := loadOrdersWithCity(stderr, "gc order history")
	if code != 0 {
		return code
	}
	return doOrderHistoryWithStoresResolver(name, rig, aa, cachedOrderHistoryStoresResolver(cityPath, cfg, stderr), stdout, stderr)
}

// doOrderHistory queries bead history for order runs and prints a table.
// When name is empty, shows history for all orders. When name is given,
// filters to that order only. When rig is non-empty, also filters by rig.
func doOrderHistory(name, rig string, aa []orders.Order, store beads.Store, stdout io.Writer) int {
	return doOrderHistoryWithStoreResolver(name, rig, aa, func(orders.Order) (beads.Store, error) {
		return store, nil
	}, stdout, io.Discard)
}

func doOrderHistoryWithStoreResolver(name, rig string, aa []orders.Order, resolveStore orderStoreResolver, stdout, stderr io.Writer) int {
	return doOrderHistoryWithStoresResolver(name, rig, aa, func(a orders.Order) ([]beads.Store, error) {
		store, err := resolveStore(a)
		if err != nil {
			return nil, err
		}
		return []beads.Store{store}, nil
	}, stdout, stderr)
}

type orderHistoryEntry struct {
	order     string
	rig       string
	id        string
	createdAt time.Time
}

func doOrderHistoryWithStoresResolver(name, rig string, aa []orders.Order, resolveStores orderStoresResolver, stdout, stderr io.Writer) int {
	targets := filterOrderHistoryTargets(aa, name, rig)
	entries, ok := collectOrderHistoryEntries(targets, resolveStores, stderr)
	if !ok {
		return 1
	}
	if len(entries) == 0 {
		printNoOrderHistory(stdout, name)
		return 0
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].createdAt.After(entries[j].createdAt)
	})
	printOrderHistoryTable(stdout, entries)
	return 0
}

func filterOrderHistoryTargets(aa []orders.Order, name, rig string) []orders.Order {
	if name == "" && rig == "" {
		return aa
	}
	targets := make([]orders.Order, 0, len(aa))
	for _, order := range aa {
		if orderMatchesHistoryFilter(order, name, rig) {
			targets = append(targets, order)
		}
	}
	return targets
}

func orderMatchesHistoryFilter(order orders.Order, name, rig string) bool {
	if name != "" && order.Name != name {
		return false
	}
	return rig == "" || order.Rig == rig
}

func collectOrderHistoryEntries(targets []orders.Order, resolveStores orderStoresResolver, stderr io.Writer) ([]orderHistoryEntry, bool) {
	var entries []orderHistoryEntry
	seenEntries := make(map[string]bool)
	for _, order := range targets {
		stores, err := resolveStores(order)
		if err != nil {
			fmt.Fprintf(stderr, "gc order history: %v\n", err) //nolint:errcheck // best-effort stderr
			return nil, false
		}
		orderEntries, ok := collectOrderHistoryForOrder(order, stores, seenEntries, stderr)
		if !ok {
			return nil, false
		}
		entries = append(entries, orderEntries...)
	}
	return entries, true
}

func collectOrderHistoryForOrder(order orders.Order, stores []beads.Store, seenEntries map[string]bool, stderr io.Writer) ([]orderHistoryEntry, bool) {
	var entries []orderHistoryEntry
	label := "order-run:" + order.ScopedName()
	for i, store := range stores {
		if store == nil {
			continue
		}
		results, err := store.List(beads.ListQuery{Label: label, IncludeClosed: true, Sort: beads.SortCreatedDesc})
		if err != nil {
			fmt.Fprintf(stderr, "gc order history: %v\n", err) //nolint:errcheck // best-effort stderr
			if i == 0 {
				return nil, false
			}
			continue
		}
		entries = append(entries, newOrderHistoryEntries(order, results, seenEntries)...)
	}
	return entries, true
}

func newOrderHistoryEntries(order orders.Order, results []beads.Bead, seenEntries map[string]bool) []orderHistoryEntry {
	entries := make([]orderHistoryEntry, 0, len(results))
	for _, bead := range results {
		key := order.ScopedName() + "\x00" + bead.ID + "\x00" + bead.CreatedAt.Format(time.RFC3339Nano) + "\x00" + bead.Title
		if seenEntries[key] {
			continue
		}
		seenEntries[key] = true
		entries = append(entries, orderHistoryEntry{order: order.Name, rig: order.Rig, id: bead.ID, createdAt: bead.CreatedAt})
	}
	return entries
}

func printNoOrderHistory(stdout io.Writer, name string) {
	if name != "" {
		fmt.Fprintf(stdout, "No order history for %q.\n", name) //nolint:errcheck
		return
	}
	fmt.Fprintln(stdout, "No order history.") //nolint:errcheck
}

func printOrderHistoryTable(stdout io.Writer, entries []orderHistoryEntry) {
	if orderHistoryHasRig(entries) {
		printOrderHistoryWithRig(stdout, entries)
		return
	}
	printOrderHistoryWithoutRig(stdout, entries)
}

func orderHistoryHasRig(entries []orderHistoryEntry) bool {
	for _, entry := range entries {
		if entry.rig != "" {
			return true
		}
	}
	return false
}

func printOrderHistoryWithRig(stdout io.Writer, entries []orderHistoryEntry) {
	fmt.Fprintf(stdout, "%-20s %-15s %-15s %s\n", "ORDER", "RIG", "BEAD", "EXECUTED") //nolint:errcheck
	for _, entry := range entries {
		rig := entry.rig
		if rig == "" {
			rig = "-"
		}
		fmt.Fprintf(stdout, "%-20s %-15s %-15s %s\n", entry.order, rig, entry.id, entry.createdAt.Format(time.RFC3339)) //nolint:errcheck
	}
}

func printOrderHistoryWithoutRig(stdout io.Writer, entries []orderHistoryEntry) {
	fmt.Fprintf(stdout, "%-20s %-15s %s\n", "ORDER", "BEAD", "EXECUTED") //nolint:errcheck
	for _, entry := range entries {
		fmt.Fprintf(stdout, "%-20s %-15s %s\n", entry.order, entry.id, entry.createdAt.Format(time.RFC3339)) //nolint:errcheck
	}
}

// findOrder looks up an order by name and optional rig.
// When rig is empty, returns the first match by name (prefers city-level).
// When rig is non-empty, matches exact rig.
func findOrder(aa []orders.Order, name, rig string) (orders.Order, bool) {
	for _, a := range aa {
		if a.Name == name && (rig == "" || a.Rig == rig) {
			return a, true
		}
	}
	return orders.Order{}, false
}

func bdCursor(store beads.Store, orderName string) (uint64, error) {
	beadList, err := store.List(beads.ListQuery{
		Label:         "order:" + orderName,
		IncludeClosed: true,
		Sort:          beads.SortCreatedDesc,
	})
	if err != nil {
		return 0, fmt.Errorf("listing event cursor beads for order %q: %w", orderName, err)
	}
	labelSets := make([][]string, len(beadList))
	for i, b := range beadList {
		labelSets[i] = b.Labels
	}
	return orders.MaxSeqFromLabels(labelSets), nil
}

func bdCursorAcrossStores(orderName string, stores ...beads.Store) (uint64, error) {
	var maxSeq uint64
	for i, store := range stores {
		if store == nil {
			continue
		}
		seq, err := bdCursor(store, orderName)
		if err != nil {
			return 0, fmt.Errorf("store %d: %w", i, err)
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq, nil
}
