package graphroute

import (
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/session"
)

type fixedAgentResolver struct {
	agent config.Agent
	ok    bool
}

func (r fixedAgentResolver) ResolveAgent(*config.City, string, string) (config.Agent, bool) {
	return r.agent, r.ok
}

func sessionStore(items ...beads.Bead) beads.Store {
	return beads.NewMemStoreFrom(len(items), items, nil)
}

func sessionBead(id, name, alias, status string) beads.Bead {
	return beads.Bead{
		ID:     id,
		Type:   session.BeadType,
		Status: status,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": name,
			"alias":        alias,
		},
	}
}

func graphConfig(agents ...config.Agent) *config.City {
	return &config.City{
		Workspace: config.Workspace{Name: "city"},
		Agents:    agents,
	}
}

func graphRecipe(steps ...formula.RecipeStep) *formula.Recipe {
	return &formula.Recipe{Name: "workflow", Steps: steps}
}

func graphRoot() formula.RecipeStep {
	return formula.RecipeStep{
		ID:     "workflow",
		IsRoot: true,
		Metadata: map[string]string{
			"gc.kind":             "workflow",
			"gc.formula_contract": "graph.v2",
		},
	}
}

func TestGraphRouteHelpersCoverBlankAndOverrideCases(t *testing.T) {
	if got := GraphRouteRigContext("  rig/worker  "); got != "rig" {
		t.Fatalf("GraphRouteRigContext trim = %q, want rig", got)
	}
	for _, input := range []string{"", "/worker", "worker", "rig/one/two"} {
		want := ""
		if input == "rig/one/two" {
			want = "rig/one"
		}
		if got := GraphRouteRigContext(input); got != want {
			t.Errorf("GraphRouteRigContext(%q) = %q, want %q", input, got, want)
		}
	}

	if got := GraphWorkflowRouteVars(nil, map[string]string{"x": "provided"}); got["x"] != "provided" {
		t.Fatalf("nil recipe variables = %#v", got)
	}
	empty := ""
	routeVars := GraphWorkflowRouteVars(&formula.Recipe{Vars: map[string]*formula.VarDef{
		"nil-def":       nil,
		"nil-default":   {},
		"empty-default": {Default: &empty},
		"overridden":    {Default: stringPtr("default")},
	}}, map[string]string{"overridden": "provided"})
	if routeVars["nil-def"] != "" || routeVars["nil-default"] != "" || routeVars["empty-default"] != "" || routeVars["overridden"] != "provided" {
		t.Fatalf("merged route variables = %#v", routeVars)
	}

	if got := GraphStepRouteTarget(nil, nil); got != "" {
		t.Fatalf("nil step target = %q", got)
	}
	step := &formula.RecipeStep{Assignee: " {{who}} ", Metadata: map[string]string{"gc.run_target": "fallback"}}
	if got := GraphStepRouteTarget(step, map[string]string{"who": "direct"}); got != "direct" {
		t.Fatalf("assignee target = %q", got)
	}
	step.Assignee = ""
	if got := GraphStepRouteTarget(step, nil); got != "fallback" {
		t.Fatalf("metadata target = %q", got)
	}
	step.Metadata = nil
	if got := GraphStepRouteTarget(step, nil); got != "" {
		t.Fatalf("nil metadata target = %q", got)
	}

	wrongKind := &formula.Recipe{Steps: []formula.RecipeStep{{Metadata: map[string]string{"gc.kind": "workflow", "gc.formula_contract": "other"}}}}
	if IsCompiledGraphWorkflow(wrongKind) {
		t.Fatal("wrong graph contract was accepted")
	}
	if IsCompiledGraphWorkflow(&formula.Recipe{Steps: []formula.RecipeStep{{Metadata: map[string]string{"gc.kind": "other", "gc.formula_contract": "graph.v2"}}}}) {
		t.Fatal("wrong graph kind was accepted")
	}
}

func stringPtr(value string) *string { return &value }

func TestApplyGraphRouteBindingAllModes(t *testing.T) {
	tests := []struct {
		name         string
		binding      GraphRouteBinding
		wantAssignee string
		wantRoute    string
	}{
		{name: "direct", binding: GraphRouteBinding{DirectSessionID: "gc-1", QualifiedName: "stale"}, wantAssignee: "gc-1"},
		{name: "metadata only", binding: GraphRouteBinding{QualifiedName: "rig/pool", MetadataOnly: true}, wantRoute: "rig/pool"},
		{name: "session", binding: GraphRouteBinding{QualifiedName: "rig/worker", SessionName: "rig--worker"}, wantAssignee: "rig--worker", wantRoute: "rig/worker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			step := &formula.RecipeStep{Assignee: "old", Metadata: map[string]string{"gc.routed_to": "old"}}
			ApplyGraphRouteBinding(step, tt.binding)
			if step.Assignee != tt.wantAssignee {
				t.Errorf("assignee = %q, want %q", step.Assignee, tt.wantAssignee)
			}
			if got := step.Metadata["gc.routed_to"]; got != tt.wantRoute {
				t.Errorf("route = %q, want %q", got, tt.wantRoute)
			}
		})
	}

	step := &formula.RecipeStep{Assignee: "old", Metadata: map[string]string{"gc.routed_to": "old", GraphExecutionRouteMetaKey: "old"}}
	ApplyGraphControlRouteBinding(step, GraphRouteBinding{DirectSessionID: "gc-2"})
	if step.Assignee != "gc-2" || step.Metadata["gc.routed_to"] != "" {
		t.Fatalf("direct control binding = %#v", step)
	}
	ApplyGraphControlRouteBinding(step, GraphRouteBinding{SessionName: "control-session"})
	if step.Assignee != "control-session" || step.Metadata["gc.routed_to"] != "" {
		t.Fatalf("session control binding = %#v", step)
	}
	ApplyGraphControlRouteBinding(step, GraphRouteBinding{})
	if step.Assignee != "" || step.Metadata["gc.routed_to"] != "" {
		t.Fatalf("empty control binding = %#v", step)
	}

	step = &formula.RecipeStep{Metadata: map[string]string{GraphExecutionRouteMetaKey: "stale", "gc.routed_to": "stale"}}
	AssignGraphStepRoute(step, GraphRouteBinding{}, &GraphRouteBinding{})
	if _, ok := step.Metadata[GraphExecutionRouteMetaKey]; ok {
		t.Fatal("empty control execution route was not removed")
	}
	AssignGraphStepRoute(step, GraphRouteBinding{QualifiedName: "executor"}, nil)
	if _, ok := step.Metadata[GraphExecutionRouteMetaKey]; ok {
		t.Fatal("ordinary execution route was not removed")
	}
	if got := WorkflowExecutionRouteFromMeta(nil); got != "" {
		t.Fatalf("nil workflow metadata = %q", got)
	}
	if got := WorkflowExecutionRouteFromMeta(map[string]string{GraphExecutionRouteMetaKey: "  ", "gc.routed_to": " fallback "}); got != "fallback" {
		t.Fatalf("blank execution route fallback = %q", got)
	}
}

func TestControlDispatcherBindingReportsAllResolutionFailures(t *testing.T) {
	if _, err := ControlDispatcherBinding(nil, "city", graphConfig(), "", Deps{Resolver: fixedAgentResolver{ok: false}}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown dispatcher error = %v", err)
	}
	if _, err := ControlDispatcherBinding(nil, "city", graphConfig(), "", Deps{Resolver: fixedAgentResolver{ok: true}}); err == nil || !strings.Contains(err.Error(), "session name") {
		t.Fatalf("empty dispatcher identity error = %v", err)
	}
	if _, err := ControlDispatcherBinding(nil, "city", nil, "", Deps{Resolver: fixedAgentResolver{ok: true}}); err == nil || !strings.Contains(err.Error(), "requires config") {
		t.Fatalf("nil config error = %v", err)
	}
}

func TestResolveGraphStepBindingImplicitKindsAndCache(t *testing.T) {
	fallback := GraphRouteBinding{QualifiedName: "default", SessionName: "default-session"}
	worker := &formula.RecipeStep{ID: "workflow.work"}
	control := &formula.RecipeStep{ID: "workflow.check", Metadata: map[string]string{"gc.kind": "scope-check", "gc.control_for": "workflow.work"}}
	finalize := &formula.RecipeStep{ID: "workflow.final", Metadata: map[string]string{"gc.kind": "workflow-finalize"}}
	unknown := &formula.RecipeStep{ID: "workflow.unknown", Metadata: map[string]string{"gc.kind": "task"}}
	stepByID := map[string]*formula.RecipeStep{worker.ID: worker, control.ID: control, finalize.ID: finalize, unknown.ID: unknown}
	cache := map[string]GraphRouteBinding{}
	resolving := map[string]bool{}
	options := GraphStepBindingOptions{Fallback: fallback, Config: graphConfig(), Deps: Deps{Resolver: fixedAgentResolver{ok: false}}}
	if got, err := ResolveGraphStepBinding("check", stepByID, map[string]string{"check": control.ID}, nil, cache, resolving, options); err != nil || got != fallback {
		t.Fatalf("alias control binding = %#v, %v", got, err)
	}
	if got, err := ResolveGraphStepBinding("workflow.final", stepByID, nil, nil, cache, resolving, options); err != nil || got != fallback {
		t.Fatalf("finalize binding = %#v, %v", got, err)
	}
	if got, err := ResolveGraphStepBinding("workflow.unknown", stepByID, nil, nil, cache, resolving, options); err != nil || got != fallback {
		t.Fatalf("fallback binding = %#v, %v", got, err)
	}
	if got, err := ResolveGraphStepBinding("missing", stepByID, nil, nil, cache, resolving, options); err != nil || got != fallback {
		t.Fatalf("missing binding = %#v, %v", got, err)
	}
	cache[worker.ID] = GraphRouteBinding{QualifiedName: "cached"}
	if got, err := ResolveGraphStepBinding(worker.ID, stepByID, nil, nil, cache, resolving, options); err != nil || got.QualifiedName != "cached" {
		t.Fatalf("cached binding = %#v, %v", got, err)
	}
}

func TestResolveGraphStepBindingRetryAndCheckRoutes(t *testing.T) {
	base := GraphRouteBinding{QualifiedName: "base"}
	run := &formula.RecipeStep{ID: "run"}
	other := &formula.RecipeStep{ID: "other"}
	retryEval := &formula.RecipeStep{ID: "eval", Metadata: map[string]string{"gc.kind": "retry-eval"}}
	check := &formula.RecipeStep{ID: "check", Metadata: map[string]string{"gc.kind": "check"}}
	stepByID := map[string]*formula.RecipeStep{"run": run, "other": other, "eval": retryEval, "check": check}
	options := GraphStepBindingOptions{Fallback: base, Config: graphConfig(), Deps: Deps{Resolver: fixedAgentResolver{ok: false}}}

	deps := map[string][]string{"eval": {"other", "run"}}
	got, err := ResolveGraphStepBinding("eval", stepByID, nil, deps, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got != base {
		t.Fatalf("retry eval binding = %#v, %v", got, err)
	}
	deps = map[string][]string{"eval": {"unknown"}}
	got, err = ResolveGraphStepBinding("eval", stepByID, nil, deps, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got != base {
		t.Fatalf("retry fallback binding = %#v, %v", got, err)
	}
	deps = map[string][]string{"eval": nil}
	got, err = ResolveGraphStepBinding("eval", stepByID, nil, deps, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got != base {
		t.Fatalf("retry empty binding = %#v, %v", got, err)
	}

	stepByID["same"] = &formula.RecipeStep{ID: "same"}
	check.ID = "check"
	deps = map[string][]string{"check": {"run", "same", ""}}
	got, err = ResolveGraphStepBinding("check", stepByID, nil, deps, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got != base {
		t.Fatalf("consistent check fallback = %#v, %v", got, err)
	}
	stepByID["run"].Metadata = map[string]string{"gc.run_target": "first"}
	stepByID["other"].Metadata = map[string]string{"gc.run_target": "second"}
	options.Config = graphConfig(config.Agent{Name: "first", MaxActiveSessions: intPtr(1)}, config.Agent{Name: "second", MaxActiveSessions: intPtr(1)})
	options.Deps = Deps{Resolver: testAgentResolver{}}
	deps = map[string][]string{"check": {"run", "other"}}
	if _, err := ResolveGraphStepBinding("check", stepByID, nil, deps, map[string]GraphRouteBinding{}, map[string]bool{}, options); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("inconsistent check error = %v", err)
	}
}

func TestResolveGraphStepBindingExplicitAgentAndSessionRoutes(t *testing.T) {
	fixed := config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: intPtr(1)}
	pool := config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)}
	cfg := graphConfig(fixed, pool)
	resolver := testAgentResolver{}
	options := GraphStepBindingOptions{Config: cfg, Store: nil, CityName: "city", RigContext: "rig", Deps: Deps{Resolver: resolver}}
	stepByID := map[string]*formula.RecipeStep{
		"fixed": {ID: "fixed", Metadata: map[string]string{"gc.run_target": "worker"}},
		"pool":  {ID: "pool", Metadata: map[string]string{"gc.run_target": "pool"}},
	}
	got, err := ResolveGraphStepBinding("fixed", stepByID, nil, nil, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got.QualifiedName != "rig/worker" || got.SessionName != "rig--worker" || got.MetadataOnly {
		t.Fatalf("fixed route = %#v, %v", got, err)
	}
	got, err = ResolveGraphStepBinding("pool", stepByID, nil, nil, map[string]GraphRouteBinding{}, map[string]bool{}, options)
	if err != nil || got.QualifiedName != "rig/pool" || !got.MetadataOnly {
		t.Fatalf("pool route = %#v, %v", got, err)
	}
	stepByID["missing"] = &formula.RecipeStep{ID: "missing", Metadata: map[string]string{"gc.run_target": "unknown"}}
	if _, err := ResolveGraphStepBinding("missing", stepByID, nil, nil, map[string]GraphRouteBinding{}, map[string]bool{}, options); err == nil || !strings.Contains(err.Error(), "unknown graph.v2 target") {
		t.Fatalf("unknown target error = %v", err)
	}
	options.Config = nil
	if _, err := ResolveGraphStepBinding("fixed", stepByID, nil, nil, map[string]GraphRouteBinding{}, map[string]bool{}, options); err == nil || !strings.Contains(err.Error(), "requires config") {
		t.Fatalf("nil config error = %v", err)
	}
	options.Config = cfg
	options.Deps = Deps{}
	if _, err := ResolveGraphStepBinding("fixed", stepByID, nil, nil, map[string]GraphRouteBinding{}, map[string]bool{}, options); err == nil || !strings.Contains(err.Error(), "ResolveAgent") {
		t.Fatalf("nil resolver error = %v", err)
	}
}

func TestResolveGraphDirectSessionBindingPrecedenceAndStates(t *testing.T) {
	if got, ok, err := resolveGraphDirectSessionBinding(nil, "city", nil, "target", "", Deps{}); err != nil || ok || got != (GraphRouteBinding{}) {
		t.Fatalf("nil store binding = %#v, %v, %v", got, ok, err)
	}
	if got, ok, err := resolveGraphDirectSessionBinding(beads.NewMemStore(), "city", nil, " ", "", Deps{}); err != nil || ok || got != (GraphRouteBinding{}) {
		t.Fatalf("blank target binding = %#v, %v, %v", got, ok, err)
	}
	store := sessionStore(sessionBead("gc-1", "live", "live-alias", "open"), sessionBead("gc-2", "closed", "closed-alias", "closed"))
	configured := graphConfig(config.Agent{Name: "live", MaxActiveSessions: intPtr(1)})
	resolver := testAgentResolver{}
	if got, ok, err := resolveGraphDirectSessionBinding(store, "city", configured, "gc-1", "", Deps{Resolver: resolver}); err != nil || !ok || got.DirectSessionID != "gc-1" {
		t.Fatalf("exact binding = %#v, %v, %v", got, ok, err)
	}
	if got, ok, err := resolveGraphDirectSessionBinding(store, "city", configured, "live", "", Deps{Resolver: resolver}); err != nil || ok || got != (GraphRouteBinding{}) {
		t.Fatalf("configured collision binding = %#v, %v, %v", got, ok, err)
	}
	if got, ok, err := resolveGraphDirectSessionBinding(store, "city", nil, "live", "", Deps{}); err != nil || !ok || got.DirectSessionID != "gc-1" {
		t.Fatalf("named active binding = %#v, %v, %v", got, ok, err)
	}
	if got, ok, err := resolveGraphDirectSessionBinding(store, "city", nil, "closed", "", Deps{}); err != nil || ok || got != (GraphRouteBinding{}) {
		t.Fatalf("closed named binding = %#v, %v, %v", got, ok, err)
	}
	if got, ok := activeDirectSessionBinding(store, "gc-2"); ok || got != (GraphRouteBinding{}) {
		t.Fatalf("closed exact binding = %#v, %v", got, ok)
	}
	if got, ok := activeDirectSessionBinding(store, "missing"); ok || got != (GraphRouteBinding{}) {
		t.Fatalf("missing exact binding = %#v, %v", got, ok)
	}

	called := false
	injected := func(beads.Store, string, string, *config.City, string, string) (string, bool, error) {
		called = true
		return "gc-injected", true, nil
	}
	got, ok, err := resolveGraphDirectSessionBinding(store, "city", nil, "target", "rig", Deps{DirectSessionResolver: injected})
	if err != nil || !ok || got.DirectSessionID != "gc-injected" || !called {
		t.Fatalf("injected binding = %#v, %v, %v, called=%v", got, ok, err, called)
	}
	wantErr := errors.New("resolver failed")
	_, _, err = resolveGraphDirectSessionBinding(store, "city", nil, "target", "", Deps{DirectSessionResolver: func(beads.Store, string, string, *config.City, string, string) (string, bool, error) {
		return "", false, wantErr
	}})
	if !errors.Is(err, wantErr) {
		t.Fatalf("injected resolver error = %v", err)
	}
}

func TestGraphWorkflowIndexesAndDecoration(t *testing.T) {
	recipe := &formula.Recipe{
		Name: "workflow",
		Steps: []formula.RecipeStep{
			graphRoot(),
			{ID: "workflow.work", Metadata: nil},
			{ID: "workflow.scope", Metadata: map[string]string{"gc.kind": "scope"}},
		},
		Deps: []formula.RecipeDep{
			{StepID: "workflow.work", DependsOnID: "workflow.scope", Type: "parent-child"},
			{StepID: "workflow.work", DependsOnID: "workflow.scope", Type: "blocks"},
			{StepID: "workflow.work", DependsOnID: "workflow.scope", Type: "waits-for"},
			{StepID: "workflow.work", DependsOnID: "workflow.scope", Type: "conditional-blocks"},
			{StepID: "workflow.work", DependsOnID: "workflow.scope", Type: "other"},
		},
	}
	byID, aliases, deps := graphWorkflowRouteIndexes(recipe)
	if byID["workflow.work"] == nil || aliases["work"] != "workflow.work" {
		t.Fatalf("workflow indexes = %#v, %#v", byID, aliases)
	}
	if len(deps["workflow.work"]) != 3 || isGraphRoutingDependency("other") || !isGraphRoutingDependency("waits-for") {
		t.Fatalf("workflow dependencies = %#v", deps)
	}

	cfg := graphConfig(config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: intPtr(1)}, config.Agent{Name: config.ControlDispatcherAgentName, MaxActiveSessions: intPtr(1)})
	routeVars := map[string]string{"agent": "worker"}
	recipe.Steps[1].Metadata = map[string]string{"gc.run_target": "{{agent}}", "keep": "yes"}
	err := DecorateGraphWorkflowRecipe(GraphWorkflowRouteOptions{
		Recipe:       recipe,
		RouteVars:    routeVars,
		SourceBeadID: "source",
		ScopeKind:    "city",
		ScopeRef:     "city-ref",
		RootStoreRef: "store-ref",
		RoutedTo:     "rig/worker",
		CityName:     "city",
		Config:       cfg,
		Deps:         Deps{Resolver: testAgentResolver{}},
	})
	if err != nil {
		t.Fatalf("decorate metadata-only route: %v", err)
	}
	root := recipe.Steps[0]
	if root.Metadata["gc.run_target"] != "rig/worker" || root.Metadata["gc.source_store_ref"] != "store-ref" || root.Metadata["gc.scope_ref"] != "city-ref" {
		t.Fatalf("root metadata = %#v", root.Metadata)
	}
	work := recipe.Steps[1]
	if work.Metadata["keep"] != "yes" || work.Metadata["gc.routed_to"] != "rig/worker" || work.Assignee != "rig--worker" || work.Metadata["gc.source_bead_id"] != "" {
		t.Fatalf("work routing = %#v", work)
	}
	if _, ok := recipe.Steps[2].Metadata["gc.routed_to"]; ok {
		t.Fatal("topology step was routed")
	}

	recipe = graphRecipe(graphRoot(), formula.RecipeStep{ID: "workflow.control", Metadata: map[string]string{"gc.kind": "check"}})
	err = DecorateGraphWorkflowRecipe(GraphWorkflowRouteOptions{Recipe: recipe, RoutedTo: "rig/worker", SessionName: "rig--worker", CityName: "city", Config: cfg, Deps: Deps{Resolver: testAgentResolver{}}})
	if err != nil {
		t.Fatalf("decorate control route: %v", err)
	}
	if recipe.Steps[1].Assignee != config.ControlDispatcherAgentName || recipe.Steps[1].Metadata["gc.routed_to"] != "" || recipe.Steps[1].Metadata[GraphExecutionRouteMetaKey] != "rig/worker" {
		t.Fatalf("control routing = %#v", recipe.Steps[1])
	}

	if err := DecorateGraphWorkflowRecipe(GraphWorkflowRouteOptions{Recipe: graphRecipe(graphRoot()), RoutedTo: "worker"}); err == nil {
		t.Fatal("decoration without config unexpectedly succeeded")
	}
}

func TestApplyGraphRoutingGraphAndLegacyEdges(t *testing.T) {
	cfg := graphConfig(config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: intPtr(1)}, config.Agent{Name: config.ControlDispatcherAgentName, MaxActiveSessions: intPtr(1)})
	resolver := testAgentResolver{}
	graph := graphRecipe(graphRoot(), formula.RecipeStep{ID: "workflow.work", Metadata: map[string]string{}})
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: graph, RoutedTo: "rig/worker", Agent: &cfg.Agents[0], CityName: "city", Config: cfg, Deps: Deps{Resolver: resolver}}); err != nil {
		t.Fatalf("apply graph route: %v", err)
	}
	if graph.Steps[1].Assignee != "rig--worker" {
		t.Fatalf("graph assignee = %q", graph.Steps[1].Assignee)
	}

	pool := config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)}
	graph = graphRecipe(graphRoot(), formula.RecipeStep{ID: "workflow.work", Metadata: map[string]string{}})
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: graph, RoutedTo: "rig/pool", Agent: &pool, CityName: "city", Config: graphConfig(pool, config.Agent{Name: config.ControlDispatcherAgentName, MaxActiveSessions: intPtr(1)}), Deps: Deps{Resolver: resolver}}); err != nil {
		t.Fatalf("apply pool route: %v", err)
	}
	if graph.Steps[1].Assignee != "" || graph.Steps[1].Metadata["gc.routed_to"] != "rig/pool" {
		t.Fatalf("pool graph route = %#v", graph.Steps[1])
	}

	noAgent := graphRecipe(graphRoot(), formula.RecipeStep{ID: "workflow.work", Metadata: map[string]string{}})
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: noAgent, RoutedTo: "missing", CityName: "city", Config: cfg}); err != nil {
		t.Fatalf("no resolver route: %v", err)
	}
	if _, ok := noAgent.Steps[1].Metadata["gc.routed_to"]; ok {
		t.Fatal("unresolved graph route was stamped")
	}
	emptyAgent := graphRecipe(graphRoot(), formula.RecipeStep{ID: "workflow.work", Metadata: map[string]string{}})
	emptyFixedAgent := config.Agent{MaxActiveSessions: intPtr(1)}
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: emptyAgent, RoutedTo: "", Agent: &emptyFixedAgent, CityName: "city", Config: cfg, Deps: Deps{Resolver: resolver}}); err == nil || !strings.Contains(err.Error(), "could not resolve session") {
		t.Fatalf("empty agent route error = %v", err)
	}

	legacy := &formula.Recipe{Steps: []formula.RecipeStep{{IsRoot: true}, {ID: "step"}}}
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: legacy, RoutedTo: "  ", Config: cfg}); err != nil {
		t.Fatalf("blank legacy route: %v", err)
	}
	if legacy.Steps[1].Metadata != nil {
		t.Fatalf("blank legacy route changed metadata = %#v", legacy.Steps[1].Metadata)
	}
	legacy = &formula.Recipe{Steps: []formula.RecipeStep{{IsRoot: true}, {ID: "step"}}}
	if err := ApplyGraphRouting(GraphRoutingOptions{Recipe: legacy, RoutedTo: "worker", Config: cfg}); err != nil {
		t.Fatalf("nil metadata legacy route: %v", err)
	}
	if legacy.Steps[1].Metadata["gc.routed_to"] != "worker" {
		t.Fatalf("legacy route metadata = %#v", legacy.Steps[1].Metadata)
	}
	if err := ApplyGraphRouting(GraphRoutingOptions{Config: cfg}); err != nil {
		t.Fatalf("nil recipe route: %v", err)
	}
}
