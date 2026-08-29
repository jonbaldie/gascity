package sling

// This file provides backward-compatible exports for graph routing
// types and functions that have moved to internal/graphroute.
// Callers should migrate to importing graphroute directly.

import (
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/graphroute"
)

// GraphRouteBinding is an alias for graphroute.GraphRouteBinding.
type GraphRouteBinding = graphroute.GraphRouteBinding

// GraphStepBindingOptions provides routing state for step resolution.
type GraphStepBindingOptions struct {
	RouteVars  map[string]string
	Fallback   GraphRouteBinding
	RigContext string
	Store      beads.Store
	CityName   string
	Config     *config.City
	Deps       SlingDeps
}

// GraphWorkflowRouteOptions describes a graph workflow decoration request.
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
	Deps         SlingDeps
}

// GraphRoutingOptions describes a graph routing request.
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
	Deps         SlingDeps
}

// GraphExecutionRouteMetaKey is an alias for graphroute.GraphExecutionRouteMetaKey.
const GraphExecutionRouteMetaKey = graphroute.GraphExecutionRouteMetaKey

// IsCompiledGraphWorkflow delegates to graphroute.
func IsCompiledGraphWorkflow(recipe *formula.Recipe) bool {
	return graphroute.IsCompiledGraphWorkflow(recipe)
}

// IsControlDispatcherKind delegates to graphroute.
func IsControlDispatcherKind(kind string) bool {
	return graphroute.IsControlDispatcherKind(kind)
}

// IsWorkflowTopologyKind delegates to graphroute.
func IsWorkflowTopologyKind(kind string) bool {
	return graphroute.IsWorkflowTopologyKind(kind)
}

// GraphRouteRigContext delegates to graphroute.
func GraphRouteRigContext(route string) string {
	return graphroute.GraphRouteRigContext(route)
}

// GraphWorkflowRouteVars delegates to graphroute.
func GraphWorkflowRouteVars(recipe *formula.Recipe, provided map[string]string) map[string]string {
	return graphroute.GraphWorkflowRouteVars(recipe, provided)
}

// ApplyGraphRouteBinding delegates to graphroute.
func ApplyGraphRouteBinding(step *formula.RecipeStep, binding GraphRouteBinding) {
	graphroute.ApplyGraphRouteBinding(step, binding)
}

// AssignGraphStepRoute delegates to graphroute.
func AssignGraphStepRoute(step *formula.RecipeStep, executionBinding GraphRouteBinding, controlBinding *GraphRouteBinding) {
	graphroute.AssignGraphStepRoute(step, executionBinding, controlBinding)
}

// WorkflowExecutionRouteFromMeta delegates to graphroute.
func WorkflowExecutionRouteFromMeta(meta map[string]string) string {
	return graphroute.WorkflowExecutionRouteFromMeta(meta)
}

// WorkflowExecutionRoute delegates to graphroute.
func WorkflowExecutionRoute(bead beads.Bead) string {
	return graphroute.WorkflowExecutionRoute(bead)
}

// ApplyGraphRouting delegates to graphroute with sling deps adapted.
func ApplyGraphRouting(options GraphRoutingOptions) error {
	gdeps := graphRouteDeps(options.Deps)
	return graphroute.ApplyGraphRouting(graphroute.GraphRoutingOptions{
		Recipe:       options.Recipe,
		Agent:        options.Agent,
		RoutedTo:     options.RoutedTo,
		Vars:         options.Vars,
		SourceBeadID: options.SourceBeadID,
		ScopeKind:    options.ScopeKind,
		ScopeRef:     options.ScopeRef,
		StoreRef:     options.StoreRef,
		Store:        options.Store,
		CityName:     options.CityName,
		Config:       options.Config,
		Deps:         gdeps,
	})
}

func graphRouteDeps(deps SlingDeps) graphroute.Deps {
	return graphroute.Deps{
		Resolver:              deps.Resolver,
		CityPath:              deps.CityPath,
		DirectSessionResolver: deps.DirectSessionResolver,
	}
}

// ControlDispatcherBinding delegates to graphroute with sling deps adapted.
func ControlDispatcherBinding(store beads.Store, cityName string, cfg *config.City, rigContext string, deps SlingDeps) (GraphRouteBinding, error) {
	return graphroute.ControlDispatcherBinding(store, cityName, cfg, rigContext, graphRouteDeps(deps))
}

// ResolveGraphStepBindingWithVars delegates to graphroute.
func ResolveGraphStepBindingWithVars(stepID string, stepByID map[string]*formula.RecipeStep, stepAlias map[string]string, depsByStep map[string][]string, cache map[string]GraphRouteBinding, resolving map[string]bool, options GraphStepBindingOptions) (GraphRouteBinding, error) {
	return graphroute.ResolveGraphStepBindingWithVars(stepID, stepByID, stepAlias, depsByStep, cache, resolving, graphroute.GraphStepBindingOptions{
		RouteVars:  options.RouteVars,
		Fallback:   options.Fallback,
		RigContext: options.RigContext,
		Store:      options.Store,
		CityName:   options.CityName,
		Config:     options.Config,
		Deps:       graphRouteDeps(options.Deps),
	})
}

// DecorateGraphWorkflowRecipe delegates to graphroute.
func DecorateGraphWorkflowRecipe(options GraphWorkflowRouteOptions) error {
	return graphroute.DecorateGraphWorkflowRecipe(graphroute.GraphWorkflowRouteOptions{
		Recipe:       options.Recipe,
		RouteVars:    options.RouteVars,
		SourceBeadID: options.SourceBeadID,
		ScopeKind:    options.ScopeKind,
		ScopeRef:     options.ScopeRef,
		RootStoreRef: options.RootStoreRef,
		RoutedTo:     options.RoutedTo,
		SessionName:  options.SessionName,
		Store:        options.Store,
		CityName:     options.CityName,
		Config:       options.Config,
		Deps:         graphRouteDeps(options.Deps),
	})
}
