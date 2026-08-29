// Package graphroute decorates compiled formula recipes with graph.v2
// routing metadata. It resolves step assignments to agents, handles
// control dispatcher routing, and manages graph step binding resolution.
package graphroute

import (
	"fmt"
	"maps"
	"strings"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/session"
)

// GraphExecutionRouteMetaKey is the metadata key for the execution route.
const GraphExecutionRouteMetaKey = "gc.execution_routed_to"

// AgentResolver resolves an agent name to a config.Agent.
type AgentResolver interface {
	ResolveAgent(_ *config.City, _ string, _ string) (config.Agent, bool)
}

// DirectSessionResolver optionally materializes or resolves a direct
// assignee target to a concrete session bead ID.
type DirectSessionResolver func(store beads.Store, cityName, cityPath string, cfg *config.City, target, rigContext string) (string, bool, error)

// Deps provides the narrow dependencies needed for graph routing.
type Deps struct {
	Resolver              AgentResolver
	CityPath              string
	DirectSessionResolver DirectSessionResolver
}

// GraphRouteBinding captures how a graph.v2 step is routed to an agent.
type GraphRouteBinding struct {
	QualifiedName string
	SessionName   string
	// DirectSessionID bypasses config routing and assigns the step to a
	// concrete session bead ID. When set, gc.routed_to is intentionally
	// omitted because execution already targets a specific session.
	DirectSessionID string
	MetadataOnly    bool
}

type graphStepTarget struct {
	value        string
	fromAssignee bool
}

// GraphStepBindingOptions provides the variable and runtime context used to
// resolve a graph step's route.
type GraphStepBindingOptions struct {
	RouteVars  map[string]string
	Fallback   GraphRouteBinding
	RigContext string
	Store      beads.Store
	CityName   string
	Config     *config.City
	Deps       Deps
}

// GraphWorkflowRouteOptions describes the metadata and runtime context used
// to decorate a graph.v2 workflow recipe.
type GraphWorkflowRouteOptions struct {
	Recipe       *formula.Recipe
	RouteVars    map[string]string
	SourceBeadID string
	ScopeKind    string
	ScopeRef     string
	RootStoreRef string
	RoutedTo     string
	SessionName  string
	Store        beads.Store
	CityName     string
	Config       *config.City
	Deps         Deps
}

// GraphRoutingOptions describes the recipe and runtime context used to apply
// graph routing.
type GraphRoutingOptions struct {
	Recipe       *formula.Recipe
	Agent        *config.Agent
	RoutedTo     string
	Vars         map[string]string
	SourceBeadID string
	ScopeKind    string
	ScopeRef     string
	StoreRef     string
	Store        beads.Store
	CityName     string
	Config       *config.City
	Deps         Deps
}

type graphStepBindingState struct {
	stepByID   map[string]*formula.RecipeStep
	stepAlias  map[string]string
	depsByStep map[string][]string
	cache      map[string]GraphRouteBinding
	resolving  map[string]bool
}

// IsControlDispatcherKind reports whether a gc.kind value is a control-
// dispatcher kind (routed to the control dispatcher agent).
func IsControlDispatcherKind(kind string) bool {
	switch kind {
	case "check", "fanout", "retry-eval", "scope-check", "workflow-finalize", "retry", "ralph":
		return true
	default:
		return false
	}
}

// IsWorkflowTopologyKind reports whether a gc.kind value identifies a
// workflow-topology step (root workflow, scope latch, or formula spec).
// Routing never lands on these — they exist to structure the graph, not
// to be claimed by an agent.
func IsWorkflowTopologyKind(kind string) bool {
	switch kind {
	case "workflow", "scope", "spec":
		return true
	default:
		return false
	}
}

// IsCompiledGraphWorkflow reports whether a compiled recipe is a graph.v2
// workflow.
func IsCompiledGraphWorkflow(recipe *formula.Recipe) bool {
	if recipe == nil || len(recipe.Steps) == 0 {
		return false
	}
	root := recipe.Steps[0]
	return root.Metadata["gc.kind"] == "workflow" && root.Metadata["gc.formula_contract"] == "graph.v2"
}

// GraphWorkflowRouteVars builds the route variable map by merging recipe
// defaults with user-provided variables.
func GraphWorkflowRouteVars(recipe *formula.Recipe, provided map[string]string) map[string]string {
	routeVars := make(map[string]string, len(provided))
	if recipe != nil {
		for name, def := range recipe.Vars {
			if def != nil && def.Default != nil {
				routeVars[name] = *def.Default
			}
		}
	}
	maps.Copy(routeVars, provided)
	return routeVars
}

// GraphRouteRigContext extracts the rig context (directory prefix) from
// a qualified agent name like "rig/agent".
func GraphRouteRigContext(route string) string {
	route = strings.TrimSpace(route)
	if route == "" {
		return ""
	}
	idx := strings.LastIndex(route, "/")
	if idx <= 0 {
		return ""
	}
	return route[:idx]
}

// GraphStepRouteTarget extracts the route target from a step's direct-session
// assignee or gc.run_target metadata, applying variable substitution.
func GraphStepRouteTarget(step *formula.RecipeStep, routeVars map[string]string) string {
	return parseGraphStepRouteTarget(step, routeVars).value
}

func parseGraphStepRouteTarget(step *formula.RecipeStep, routeVars map[string]string) graphStepTarget {
	if step == nil {
		return graphStepTarget{}
	}
	target := strings.TrimSpace(formula.Substitute(step.Assignee, routeVars))
	if target != "" {
		return graphStepTarget{value: target, fromAssignee: true}
	}
	if step.Metadata == nil {
		return graphStepTarget{}
	}
	return graphStepTarget{value: strings.TrimSpace(formula.Substitute(step.Metadata["gc.run_target"], routeVars))}
}

// ApplyGraphRouteBinding sets the routing metadata on a recipe step.
func ApplyGraphRouteBinding(step *formula.RecipeStep, binding GraphRouteBinding) {
	if binding.DirectSessionID != "" {
		delete(step.Metadata, "gc.routed_to")
		step.Assignee = binding.DirectSessionID
		return
	}
	step.Metadata["gc.routed_to"] = binding.QualifiedName
	if binding.MetadataOnly {
		step.Assignee = ""
		return
	}
	step.Assignee = binding.SessionName
}

// ApplyGraphControlRouteBinding routes control steps directly to the
// control-dispatcher session when possible. gc.routed_to intentionally means
// "work for this config queue"; using it for a named dispatcher would create
// config-routed work instead of delivering to the known dispatcher session.
func ApplyGraphControlRouteBinding(step *formula.RecipeStep, binding GraphRouteBinding) {
	if binding.DirectSessionID != "" {
		delete(step.Metadata, "gc.routed_to")
		step.Assignee = binding.DirectSessionID
		return
	}
	if binding.SessionName != "" {
		delete(step.Metadata, "gc.routed_to")
		step.Assignee = binding.SessionName
		return
	}
	delete(step.Metadata, "gc.routed_to")
	step.Assignee = ""
}

// AssignGraphStepRoute applies routing to a step, optionally diverting
// control steps to the control dispatcher.
func AssignGraphStepRoute(step *formula.RecipeStep, executionBinding GraphRouteBinding, controlBinding *GraphRouteBinding) {
	if controlBinding != nil {
		if executionBinding.QualifiedName != "" {
			step.Metadata[GraphExecutionRouteMetaKey] = executionBinding.QualifiedName
		} else {
			delete(step.Metadata, GraphExecutionRouteMetaKey)
		}
		ApplyGraphControlRouteBinding(step, *controlBinding)
		return
	}
	delete(step.Metadata, GraphExecutionRouteMetaKey)
	ApplyGraphRouteBinding(step, executionBinding)
}

// WorkflowExecutionRouteFromMeta extracts the execution route from bead metadata.
func WorkflowExecutionRouteFromMeta(meta map[string]string) string {
	if meta == nil {
		return ""
	}
	if routedTo := strings.TrimSpace(meta[GraphExecutionRouteMetaKey]); routedTo != "" {
		return routedTo
	}
	return strings.TrimSpace(meta["gc.routed_to"])
}

// WorkflowExecutionRoute extracts the execution route from a bead.
func WorkflowExecutionRoute(bead beads.Bead) string {
	return WorkflowExecutionRouteFromMeta(bead.Metadata)
}

// ControlDispatcherBinding resolves the graph routing binding for the
// control dispatcher agent.
func ControlDispatcherBinding(store beads.Store, cityName string, cfg *config.City, rigContext string, deps Deps) (GraphRouteBinding, error) {
	if cfg == nil {
		return GraphRouteBinding{}, fmt.Errorf("control-dispatcher route requires config")
	}
	if deps.Resolver == nil {
		return GraphRouteBinding{}, fmt.Errorf("ResolveAgent not configured")
	}
	agentCfg, ok := deps.Resolver.ResolveAgent(cfg, config.ControlDispatcherAgentName, rigContext)
	if !ok {
		return GraphRouteBinding{}, fmt.Errorf("control-dispatcher agent %q not found", config.ControlDispatcherAgentName)
	}
	binding := GraphRouteBinding{QualifiedName: agentCfg.QualifiedName()}
	sn := agentutil.LookupSessionName(store, cityName, agentCfg.QualifiedName(), cfg.Workspace.SessionTemplate)
	if sn == "" {
		return GraphRouteBinding{}, fmt.Errorf("could not resolve session name for %q", agentCfg.QualifiedName())
	}
	binding.SessionName = sn
	return binding, nil
}

// ResolveGraphStepBinding resolves the routing binding for a graph step
// (without route variables).
func ResolveGraphStepBinding(stepID string, stepByID map[string]*formula.RecipeStep, stepAlias map[string]string, depsByStep map[string][]string, cache map[string]GraphRouteBinding, resolving map[string]bool, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	return ResolveGraphStepBindingWithVars(stepID, stepByID, stepAlias, depsByStep, cache, resolving, options)
}

// ResolveGraphStepBindingWithVars resolves the routing binding for a graph
// step with variable substitution support.
func ResolveGraphStepBindingWithVars(stepID string, stepByID map[string]*formula.RecipeStep, stepAlias map[string]string, depsByStep map[string][]string, cache map[string]GraphRouteBinding, resolving map[string]bool, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	state := graphStepBindingState{
		stepByID:   stepByID,
		stepAlias:  stepAlias,
		depsByStep: depsByStep,
		cache:      cache,
		resolving:  resolving,
	}
	return resolveGraphStepBinding(stepID, state, options)
}

func resolveGraphStepBinding(stepID string, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	if aliased, ok := state.stepAlias[stepID]; ok {
		stepID = aliased
	}
	if binding, ok := state.cache[stepID]; ok {
		return binding, nil
	}
	if state.resolving[stepID] {
		return GraphRouteBinding{}, fmt.Errorf("graph.v2 routing cycle while resolving %s", stepID)
	}
	step := state.stepByID[stepID]
	if step == nil {
		return options.Fallback, nil
	}
	state.resolving[stepID] = true
	defer delete(state.resolving, stepID)

	target := parseGraphStepRouteTarget(step, options.RouteVars)
	if target.value == "" {
		binding, found, err := resolveImplicitGraphBinding(stepID, step, state, options)
		if err != nil {
			return GraphRouteBinding{}, err
		}
		if !found {
			binding = options.Fallback
		}
		state.cache[stepID] = binding
		return binding, nil
	}
	return resolveExplicitGraphBinding(stepID, target, state, options)
}

func resolveImplicitGraphBinding(stepID string, step *formula.RecipeStep, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, bool, error) {
	switch step.Metadata["gc.kind"] {
	case "scope-check", "fanout":
		return resolveControlTargetBinding(step, state, options)
	case "workflow-finalize":
		return options.Fallback, true, nil
	case "retry-eval":
		return resolveRetryEvalBinding(step, state, options)
	case "check":
		return resolveCheckBinding(stepID, step, state, options)
	default:
		return GraphRouteBinding{}, false, nil
	}
}

func resolveControlTargetBinding(step *formula.RecipeStep, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, bool, error) {
	controlTarget := strings.TrimSpace(step.Metadata["gc.control_for"])
	if controlTarget == "" {
		return GraphRouteBinding{}, false, nil
	}
	binding, err := resolveGraphStepBinding(controlTarget, state, options)
	return binding, true, err
}

func resolveRetryEvalBinding(step *formula.RecipeStep, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, bool, error) {
	subjectID := retryEvalSubjectID(step, state)
	if subjectID == "" {
		return GraphRouteBinding{}, false, nil
	}
	binding, err := resolveGraphStepBinding(subjectID, state, options)
	return binding, true, err
}

func retryEvalSubjectID(step *formula.RecipeStep, state graphStepBindingState) string {
	deps := state.depsByStep[step.ID]
	for _, depID := range deps {
		depStep := state.stepByID[depID]
		if depStep == nil {
			continue
		}
		switch depStep.Metadata["gc.kind"] {
		case "retry-run", "run":
			return depID
		}
	}
	if len(deps) > 0 {
		return deps[0]
	}
	return ""
}

func resolveCheckBinding(stepID string, step *formula.RecipeStep, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, bool, error) {
	var resolved GraphRouteBinding
	found := false
	for _, depID := range state.depsByStep[step.ID] {
		if depID == "" {
			continue
		}
		binding, err := resolveGraphStepBinding(depID, state, options)
		if err != nil {
			return GraphRouteBinding{}, false, err
		}
		if !found {
			resolved = binding
			found = true
			continue
		}
		if binding != resolved {
			return GraphRouteBinding{}, false, fmt.Errorf("step %s: inconsistent control routing between deps (%+v vs %+v)", stepID, resolved, binding)
		}
	}
	return resolved, found, nil
}

func resolveExplicitGraphBinding(stepID string, target graphStepTarget, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	if options.Config == nil {
		return GraphRouteBinding{}, fmt.Errorf("graph.v2 routing for %s requires config", stepID)
	}
	if options.Deps.Resolver == nil {
		return GraphRouteBinding{}, fmt.Errorf("ResolveAgent not configured")
	}
	if target.fromAssignee {
		return resolveAssignedGraphBinding(stepID, target.value, state, options)
	}
	return resolveConfiguredGraphBinding(stepID, target.value, state, options)
}

func resolveAssignedGraphBinding(stepID, target string, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	binding, ok, err := resolveGraphDirectSessionBinding(options.Store, options.CityName, options.Config, target, options.RigContext, options.Deps)
	if err != nil {
		return GraphRouteBinding{}, fmt.Errorf("step %s: %w", stepID, err)
	}
	if ok {
		state.cache[stepID] = binding
		return binding, nil
	}
	return GraphRouteBinding{}, fmt.Errorf("step %s: assignee target %q did not resolve to a concrete session; use gc.run_target for config routing", stepID, target)
}

func resolveConfiguredGraphBinding(stepID, target string, state graphStepBindingState, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	agentCfg, ok := options.Deps.Resolver.ResolveAgent(options.Config, target, options.RigContext)
	if !ok {
		return GraphRouteBinding{}, fmt.Errorf("step %s: unknown graph.v2 target %q", stepID, target)
	}
	binding := GraphRouteBinding{QualifiedName: agentCfg.QualifiedName()}
	if agentutil.IsMultiSessionAgent(&agentCfg) {
		binding.MetadataOnly = true
		state.cache[stepID] = binding
		return binding, nil
	}
	sn := agentutil.LookupSessionName(options.Store, options.CityName, agentCfg.QualifiedName(), options.Config.Workspace.SessionTemplate)
	if sn == "" {
		return GraphRouteBinding{}, fmt.Errorf("step %s: could not resolve session name for %q", stepID, agentCfg.QualifiedName())
	}
	binding.SessionName = sn
	state.cache[stepID] = binding
	return binding, nil
}

func resolveGraphDirectSessionBinding(store beads.Store, cityName string, cfg *config.City, target, rigContext string, deps Deps) (GraphRouteBinding, bool, error) {
	target = strings.TrimSpace(target)
	if store == nil || target == "" {
		return GraphRouteBinding{}, false, nil
	}
	if binding, ok, err := resolveInjectedDirectSession(store, cityName, cfg, target, rigContext, deps); err != nil || ok {
		return binding, ok, err
	}
	if binding, ok := resolveExactDirectSession(store, target); ok {
		return binding, true, nil
	}
	if isConfiguredGraphTarget(cfg, target, rigContext, deps) {
		return GraphRouteBinding{}, false, nil
	}
	return resolveNamedDirectSession(store, target)
}

func resolveInjectedDirectSession(store beads.Store, cityName string, cfg *config.City, target, rigContext string, deps Deps) (GraphRouteBinding, bool, error) {
	if deps.DirectSessionResolver != nil {
		id, ok, err := deps.DirectSessionResolver(store, cityName, deps.CityPath, cfg, target, rigContext)
		if err != nil {
			return GraphRouteBinding{}, false, err
		}
		if ok {
			return GraphRouteBinding{DirectSessionID: id}, true, nil
		}
	}
	return GraphRouteBinding{}, false, nil
}

func resolveExactDirectSession(store beads.Store, target string) (GraphRouteBinding, bool) {
	// Exact session bead IDs are unambiguous and must win even when they
	// collide with a config target name.
	if id, err := session.ResolveSessionIDByExactID(store, target); err == nil {
		return activeDirectSessionBinding(store, id)
	}
	return GraphRouteBinding{}, false
}

func isConfiguredGraphTarget(cfg *config.City, target, rigContext string, deps Deps) bool {
	if cfg == nil || deps.Resolver == nil {
		return false
	}
	_, ok := deps.Resolver.ResolveAgent(cfg, target, rigContext)
	return ok
}

func resolveNamedDirectSession(store beads.Store, target string) (GraphRouteBinding, bool, error) {
	if id, err := session.ResolveSessionID(store, target); err == nil {
		binding, ok := activeDirectSessionBinding(store, id)
		return binding, ok, nil
	}
	return GraphRouteBinding{}, false, nil
}

func activeDirectSessionBinding(store beads.Store, id string) (GraphRouteBinding, bool) {
	bead, err := store.Get(id)
	if err != nil || !session.IsSessionBeadOrRepairable(bead) || bead.Status == "closed" {
		return GraphRouteBinding{}, false
	}
	return GraphRouteBinding{DirectSessionID: bead.ID}, true
}

// DecorateGraphWorkflowRecipe applies routing metadata to all steps in a
// graph.v2 workflow recipe.
func DecorateGraphWorkflowRecipe(options GraphWorkflowRouteOptions) error {
	recipe := options.Recipe
	if recipe == nil {
		return fmt.Errorf("workflow recipe is nil")
	}
	defaultRoute := graphWorkflowDefaultRoute(options)
	routingRigContext := GraphRouteRigContext(defaultRoute.QualifiedName)
	controlRoute, err := ControlDispatcherBinding(options.Store, options.CityName, options.Config, routingRigContext, options.Deps)
	if err != nil {
		return err
	}
	stepByID, stepAlias, depsByStep := graphWorkflowRouteIndexes(recipe)
	return decorateGraphWorkflowSteps(recipe, options, routingRigContext, defaultRoute, controlRoute, stepByID, stepAlias, depsByStep)
}

func graphWorkflowDefaultRoute(options GraphWorkflowRouteOptions) GraphRouteBinding {
	defaultRoute := GraphRouteBinding{QualifiedName: options.RoutedTo}
	if options.SessionName == "" {
		defaultRoute.MetadataOnly = true
		return defaultRoute
	}
	defaultRoute.SessionName = options.SessionName
	return defaultRoute
}

func graphWorkflowRouteIndexes(recipe *formula.Recipe) (map[string]*formula.RecipeStep, map[string]string, map[string][]string) {
	stepByID := make(map[string]*formula.RecipeStep, len(recipe.Steps))
	stepAlias := make(map[string]string, len(recipe.Steps))
	for i := range recipe.Steps {
		stepByID[recipe.Steps[i].ID] = &recipe.Steps[i]
		if short, ok := strings.CutPrefix(recipe.Steps[i].ID, recipe.Name+"."); ok {
			stepAlias[short] = recipe.Steps[i].ID
		}
	}
	depsByStep := make(map[string][]string, len(recipe.Deps))
	for _, dep := range recipe.Deps {
		if !isGraphRoutingDependency(dep.Type) {
			continue
		}
		depsByStep[dep.StepID] = append(depsByStep[dep.StepID], dep.DependsOnID)
	}
	return stepByID, stepAlias, depsByStep
}

func isGraphRoutingDependency(depType string) bool {
	switch depType {
	case "blocks", "waits-for", "conditional-blocks":
		return true
	default:
		return false
	}
}

func decorateGraphWorkflowSteps(recipe *formula.Recipe, options GraphWorkflowRouteOptions, rigContext string, defaultRoute, controlRoute GraphRouteBinding, stepByID map[string]*formula.RecipeStep, stepAlias map[string]string, depsByStep map[string][]string) error {
	bindingCache := make(map[string]GraphRouteBinding, len(recipe.Steps))
	resolvingSet := make(map[string]bool, len(recipe.Steps))
	for i := range recipe.Steps {
		step := &recipe.Steps[i]
		prepareGraphWorkflowStep(step, options)
		if step.IsRoot {
			continue
		}
		if IsWorkflowTopologyKind(step.Metadata["gc.kind"]) {
			continue
		}
		binding, err := ResolveGraphStepBindingWithVars(step.ID, stepByID, stepAlias, depsByStep, bindingCache, resolvingSet, GraphStepBindingOptions{
			RouteVars:  options.RouteVars,
			Fallback:   defaultRoute,
			RigContext: rigContext,
			Store:      options.Store,
			CityName:   options.CityName,
			Config:     options.Config,
			Deps:       options.Deps,
		})
		if err != nil {
			return err
		}
		if IsControlDispatcherKind(step.Metadata["gc.kind"]) {
			AssignGraphStepRoute(step, binding, &controlRoute)
			continue
		}
		AssignGraphStepRoute(step, binding, nil)
	}
	return nil
}

func prepareGraphWorkflowStep(step *formula.RecipeStep, options GraphWorkflowRouteOptions) {
	if step.Metadata == nil {
		step.Metadata = make(map[string]string)
	} else {
		step.Metadata = maps.Clone(step.Metadata)
	}
	if options.RootStoreRef != "" {
		step.Metadata["gc.root_store_ref"] = options.RootStoreRef
	}
	if !step.IsRoot {
		return
	}
	step.Metadata["gc.run_target"] = options.RoutedTo
	if options.SourceBeadID != "" {
		step.Metadata["gc.source_bead_id"] = options.SourceBeadID
		if options.RootStoreRef != "" {
			step.Metadata["gc.source_store_ref"] = options.RootStoreRef
		}
	}
	if options.ScopeKind != "" {
		step.Metadata["gc.scope_kind"] = options.ScopeKind
	}
	if options.ScopeRef != "" {
		step.Metadata["gc.scope_ref"] = options.ScopeRef
	}
}

// ApplyGraphRouting decorates a compiled recipe with routing metadata.
// For graph.v2 workflows it delegates to DecorateGraphWorkflowRecipe. For
// standalone legacy [[steps]] recipes it stamps gc.routed_to on every
// non-root step so EffectiveWorkQuery tier-3 and pool scale_check can see
// the work (fixes #796). Attached legacy formulas intentionally stay on the
// molecule_id flow: only the source bead is routed, and the internal molecule
// steps remain private instructions for the assignee. Pool demand for attached
// legacy formulas comes from the already-routed source bead via the ready and
// in_progress tiers; the molecule count is only for standalone routed roots.
// Returns early with no effect when cfg is nil.

func ApplyGraphRouting(options GraphRoutingOptions) error {
	if options.Recipe == nil || options.Config == nil {
		return nil
	}
	if handled, err := applyLegacyGraphRouting(options); handled {
		return err
	}
	agent, ok := graphRoutingAgent(options)
	if !ok {
		return nil
	}
	sessionName, err := graphRoutingSessionName(agent, options)
	if err != nil {
		return err
	}
	routeVars := GraphWorkflowRouteVars(options.Recipe, options.Vars)
	return DecorateGraphWorkflowRecipe(GraphWorkflowRouteOptions{
		Recipe:       options.Recipe,
		RouteVars:    routeVars,
		SourceBeadID: options.SourceBeadID,
		ScopeKind:    options.ScopeKind,
		ScopeRef:     options.ScopeRef,
		RootStoreRef: options.StoreRef,
		RoutedTo:     options.RoutedTo,
		SessionName:  sessionName,
		Store:        options.Store,
		CityName:     options.CityName,
		Config:       options.Config,
		Deps:         options.Deps,
	})
}

func applyLegacyGraphRouting(options GraphRoutingOptions) (bool, error) {
	if IsCompiledGraphWorkflow(options.Recipe) {
		return false, nil
	}
	if strings.TrimSpace(options.SourceBeadID) == "" {
		stampLegacyRecipeRouting(options.Recipe, options.RoutedTo)
	}
	return true, nil
}

func graphRoutingAgent(options GraphRoutingOptions) (*config.Agent, bool) {
	if options.Agent != nil {
		return options.Agent, true
	}
	if options.Deps.Resolver == nil {
		return nil, false
	}
	rigContext := GraphRouteRigContext(options.RoutedTo)
	baseName := graphRouteBaseName(options.RoutedTo)
	resolved, ok := options.Deps.Resolver.ResolveAgent(options.Config, baseName, rigContext)
	if !ok {
		return nil, false
	}
	return &resolved, true
}

func graphRouteBaseName(route string) string {
	if i := strings.LastIndex(route, "/"); i >= 0 {
		return route[i+1:]
	}
	return route
}

func graphRoutingSessionName(agent *config.Agent, options GraphRoutingOptions) (string, error) {
	if agentutil.IsMultiSessionAgent(agent) {
		return "", nil
	}
	sessionName := agentutil.LookupSessionName(options.Store, options.CityName, agent.QualifiedName(), options.Config.Workspace.SessionTemplate)
	if sessionName == "" {
		return "", fmt.Errorf("could not resolve session name for %q", agent.QualifiedName())
	}
	return sessionName, nil
}

// stampLegacyRecipeRouting mirrors the graph.v2 path in ApplyGraphRouteBinding:
// routing is set unconditionally on every non-root, non-topology step. The
// root bead is excluded because InstantiateSlingFormula stamps it via the
// SlingResult path.
func stampLegacyRecipeRouting(recipe *formula.Recipe, routedTo string) {
	routedTo = strings.TrimSpace(routedTo)
	if recipe == nil || routedTo == "" {
		return
	}
	for i := range recipe.Steps {
		step := &recipe.Steps[i]
		if step.IsRoot {
			continue
		}
		if IsWorkflowTopologyKind(step.Metadata["gc.kind"]) {
			continue
		}
		if step.Metadata == nil {
			step.Metadata = make(map[string]string, 1)
		}
		step.Metadata["gc.routed_to"] = routedTo
	}
}
