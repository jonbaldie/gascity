// Package auto provides a composite [runtime.Provider] that routes
// sessions to a default backend (typically tmux) or ACP based on
// per-session registration. Sessions are registered as ACP via
// [Provider.RouteACP] before [Provider.Start] is called. Unregistered
// sessions route to the default backend.
package auto

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

type routingOps struct {
	owner *Provider
}

type sessionOps struct {
	owner *Provider
}

type interactionOps struct {
	owner *Provider
}

type metadataOps struct {
	owner *Provider
}

type inspectionOps struct {
	owner *Provider
}

// Provider routes session operations to a default or ACP backend
// based on per-session registration.
type Provider struct {
	routingOps
	sessionOps
	interactionOps
	metadataOps
	inspectionOps

	defaultSP runtime.Provider
	acpSP     runtime.Provider

	mu     sync.RWMutex
	routes map[string]bool // true = ACP
}

var (
	_ runtime.Provider                      = (*Provider)(nil)
	_ runtime.InteractionProvider           = (*Provider)(nil)
	_ runtime.InterruptBoundaryWaitProvider = (*Provider)(nil)
	_ runtime.InterruptedTurnResetProvider  = (*Provider)(nil)
	_ runtime.TransportCapabilityProvider   = (*Provider)(nil)
)

// New creates a composite provider. defaultSP handles sessions not
// registered as ACP. acpSP handles sessions registered via RouteACP.
func New(defaultSP, acpSP runtime.Provider) *Provider {
	p := &Provider{
		defaultSP: defaultSP,
		acpSP:     acpSP,
		routes:    make(map[string]bool),
	}
	p.routingOps.owner = p
	p.sessionOps.owner = p
	p.interactionOps.owner = p
	p.metadataOps.owner = p
	p.inspectionOps.owner = p
	return p
}

// RouteACP registers a session name to use the ACP backend.
// Must be called before Start for that session.
func (o *routingOps) RouteACP(name string) {
	p := o.owner
	p.mu.Lock()
	p.routes[name] = true
	p.mu.Unlock()
}

// Unroute removes a session's routing entry. Called on Stop to avoid
// leaking entries for destroyed sessions.
func (o *routingOps) Unroute(name string) {
	p := o.owner
	p.mu.Lock()
	delete(p.routes, name)
	p.mu.Unlock()
}

func (o *routingOps) route(name string) runtime.Provider {
	p := o.owner
	p.mu.RLock()
	isACP := p.routes[name]
	p.mu.RUnlock()
	if isACP {
		return p.acpSP
	}
	return p.defaultSP
}

// SupportsTransport reports whether this provider can route the requested
// session transport.
func (o *routingOps) SupportsTransport(transport string) bool {
	p := o.owner
	if transport != "acp" {
		return true
	}
	if provider, ok := p.acpSP.(runtime.TransportCapabilityProvider); ok {
		return provider.SupportsTransport(transport)
	}
	return false
}

// DetectTransport reports the backend currently hosting the named session.
// It returns "acp" for ACP-backed sessions and "" for default or unknown.
func (o *routingOps) DetectTransport(name string) string {
	p := o.owner
	if p.defaultSP.IsRunning(name) {
		return ""
	}
	if p.acpSP.IsRunning(name) {
		return "acp"
	}
	return ""
}

// Start delegates to the routed backend.
func (o *sessionOps) Start(ctx context.Context, name string, cfg runtime.Config) error {
	p := o.owner
	return p.route(name).Start(ctx, name, cfg)
}

// Stop delegates to the routed backend and cleans up the route entry
// only on success. If the routed backend fails, tries the other backend
// to handle stale/missing route entries (e.g., after controller restart).
func (o *sessionOps) Stop(name string) error {
	p := o.owner
	route := p.stopRouteFor(name)
	primaryErr := route.primary.Stop(name)
	if handled, err := p.primaryStopResult(name, route, primaryErr); handled {
		return err
	}
	return p.stopFallback(name, route, primaryErr)
}

type stopRoute struct {
	primary              runtime.Provider
	other                runtime.Provider
	primaryLabel         string
	otherLabel           string
	primaryRunning       bool
	primaryExplicitRoute bool
}

func (o *routingOps) stopRouteFor(name string) stopRoute {
	p := o.owner
	p.mu.RLock()
	routedACP := p.routes[name]
	p.mu.RUnlock()
	route := stopRoute{
		primaryLabel:         "default",
		otherLabel:           "acp",
		primaryExplicitRoute: routedACP,
		primary:              p.defaultSP,
		other:                p.acpSP,
	}
	if routedACP {
		route.primaryLabel, route.otherLabel = route.otherLabel, route.primaryLabel
		route.primary, route.other = route.other, route.primary
	}
	route.primaryRunning = route.primary.IsRunning(name)
	return route
}

func (o *routingOps) primaryStopResult(name string, route stopRoute, err error) (bool, error) {
	p := o.owner
	if err != nil {
		return false, nil
	}
	if route.primaryRunning {
		p.Unroute(name)
		return true, nil
	}
	if !route.primaryExplicitRoute {
		return false, nil
	}
	if route.other.IsRunning(name) {
		return true, fmt.Errorf("%s backend: stop succeeded without liveness confirmation while %s backend still reports the session running", route.primaryLabel, route.otherLabel)
	}
	p.Unroute(name)
	return true, nil
}

func (o *routingOps) stopFallback(name string, route stopRoute, primaryErr error) error {
	p := o.owner
	if primaryErr == nil {
		primaryErr = fmt.Errorf("%w: %q", runtime.ErrSessionNotFound, name)
	}
	otherRunning := route.other.IsRunning(name)
	otherErr := route.other.Stop(name)
	if otherErr == nil {
		if !otherRunning {
			otherErr = fmt.Errorf("%w: %q", runtime.ErrSessionNotFound, name)
		} else if (route.primaryRunning || route.primaryExplicitRoute) && !runtime.IsSessionGone(primaryErr) {
			return fmt.Errorf("%s backend: %w", route.primaryLabel, primaryErr)
		}
	}
	mergedErr := runtime.MergeBackendStopErrors(
		runtime.BackendError{Label: route.primaryLabel, Err: primaryErr},
		runtime.BackendError{Label: route.otherLabel, Err: otherErr},
	)
	if mergedErr != nil {
		return mergedErr
	}
	p.Unroute(name)
	return nil
}

// Interrupt delegates to the routed backend.
func (o *sessionOps) Interrupt(name string) error {
	p := o.owner
	return p.route(name).Interrupt(name)
}

// IsRunning checks the routed backend first. If it reports not running,
// falls through to the other backend to handle route table inconsistencies.
func (o *sessionOps) IsRunning(name string) bool {
	p := o.owner
	if p.route(name).IsRunning(name) {
		return true
	}
	// Fall through: check the other backend in case routing is stale.
	p.mu.RLock()
	isACP := p.routes[name]
	p.mu.RUnlock()
	if isACP {
		return p.defaultSP.IsRunning(name)
	}
	return p.acpSP.IsRunning(name)
}

// IsAttached delegates to the routed backend.
func (o *sessionOps) IsAttached(name string) bool {
	p := o.owner
	return p.route(name).IsAttached(name)
}

// Attach delegates to the routed backend. ACP sessions return an error.
func (o *sessionOps) Attach(name string) error {
	p := o.owner
	p.mu.RLock()
	isACP := p.routes[name]
	p.mu.RUnlock()
	if isACP {
		return fmt.Errorf("agent %q uses ACP transport (no terminal to attach to)", name)
	}
	return p.defaultSP.Attach(name)
}

// ProcessAlive delegates to the routed backend.
func (o *sessionOps) ProcessAlive(name string, processNames []string) bool {
	p := o.owner
	return p.route(name).ProcessAlive(name, processNames)
}

// Nudge delegates to the routed backend.
func (o *sessionOps) Nudge(name string, content []runtime.ContentBlock) error {
	p := o.owner
	return p.route(name).Nudge(name, content)
}

// WaitForIdle delegates to the routed backend when it supports explicit
// idle-boundary waiting.
func (o *interactionOps) WaitForIdle(ctx context.Context, name string, timeout time.Duration) error {
	p := o.owner
	if wp, ok := p.route(name).(runtime.IdleWaitProvider); ok {
		return wp.WaitForIdle(ctx, name, timeout)
	}
	return runtime.ErrInteractionUnsupported
}

// NudgeNow delegates to the routed backend when it supports immediate
// injection without an internal wait-idle step.
func (o *interactionOps) NudgeNow(name string, content []runtime.ContentBlock) error {
	p := o.owner
	if np, ok := p.route(name).(runtime.ImmediateNudgeProvider); ok {
		return np.NudgeNow(name, content)
	}
	return p.route(name).Nudge(name, content)
}

// ResetInterruptedTurn delegates to the routed backend when it supports
// provider-native interrupted-turn discard semantics.
func (o *interactionOps) ResetInterruptedTurn(ctx context.Context, name string) error {
	p := o.owner
	if rp, ok := p.route(name).(runtime.InterruptedTurnResetProvider); ok {
		return rp.ResetInterruptedTurn(ctx, name)
	}
	return runtime.ErrInteractionUnsupported
}

// WaitForInterruptBoundary delegates to the routed backend when it can confirm
// a provider-native interrupt boundary before the next turn is injected.
func (o *interactionOps) WaitForInterruptBoundary(ctx context.Context, name string, since time.Time, timeout time.Duration) error {
	p := o.owner
	if wp, ok := p.route(name).(runtime.InterruptBoundaryWaitProvider); ok {
		return wp.WaitForInterruptBoundary(ctx, name, since, timeout)
	}
	return runtime.ErrInteractionUnsupported
}

// Pending delegates to the routed backend when it supports structured
// interactions.
func (o *interactionOps) Pending(name string) (*runtime.PendingInteraction, error) {
	p := o.owner
	if ip, ok := p.route(name).(runtime.InteractionProvider); ok {
		return ip.Pending(name)
	}
	return nil, runtime.ErrInteractionUnsupported
}

// Respond delegates to the routed backend when it supports structured
// interactions.
func (o *interactionOps) Respond(name string, response runtime.InteractionResponse) error {
	p := o.owner
	if ip, ok := p.route(name).(runtime.InteractionProvider); ok {
		return ip.Respond(name, response)
	}
	return runtime.ErrInteractionUnsupported
}

// SetMeta delegates to the routed backend.
func (o *metadataOps) SetMeta(name, key, value string) error {
	p := o.owner
	return p.route(name).SetMeta(name, key, value)
}

// GetMeta delegates to the routed backend.
func (o *metadataOps) GetMeta(name, key string) (string, error) {
	p := o.owner
	return p.route(name).GetMeta(name, key)
}

// RemoveMeta delegates to the routed backend.
func (o *metadataOps) RemoveMeta(name, key string) error {
	p := o.owner
	return p.route(name).RemoveMeta(name, key)
}

// Peek delegates to the routed backend.
func (o *inspectionOps) Peek(name string, lines int) (string, error) {
	p := o.owner
	return p.route(name).Peek(name, lines)
}

// ListRunning queries both backends and returns best-effort results plus a
// partial-list error when one backend fails.
func (o *inspectionOps) ListRunning(prefix string) ([]string, error) {
	p := o.owner
	defaultList, dErr := p.defaultSP.ListRunning(prefix)
	acpList, aErr := p.acpSP.ListRunning(prefix)
	return runtime.MergeBackendListResults(
		runtime.BackendListResult{Label: "default", Names: defaultList, Err: dErr},
		runtime.BackendListResult{Label: "acp", Names: acpList, Err: aErr},
	)
}

// GetLastActivity delegates to the routed backend.
func (o *inspectionOps) GetLastActivity(name string) (time.Time, error) {
	p := o.owner
	return p.route(name).GetLastActivity(name)
}

// ClearScrollback delegates to the routed backend.
func (o *inspectionOps) ClearScrollback(name string) error {
	p := o.owner
	return p.route(name).ClearScrollback(name)
}

// CopyTo delegates to the routed backend.
func (o *inspectionOps) CopyTo(name, src, relDst string) error {
	p := o.owner
	return p.route(name).CopyTo(name, src, relDst)
}

// SendKeys delegates to the routed backend.
func (p *Provider) SendKeys(name string, keys ...string) error {
	return p.route(name).SendKeys(name, keys...)
}

// RunLive delegates to the routed backend.
func (o *sessionOps) RunLive(name string, cfg runtime.Config) error {
	p := o.owner
	return p.route(name).RunLive(name, cfg)
}

// Capabilities returns the intersection of both backends' capabilities.
// A capability is reported only if both default and ACP support it.
func (o *inspectionOps) Capabilities() runtime.ProviderCapabilities {
	p := o.owner
	dc := p.defaultSP.Capabilities()
	ac := p.acpSP.Capabilities()
	return runtime.ProviderCapabilities{
		CanReportAttachment: dc.CanReportAttachment && ac.CanReportAttachment,
		CanReportActivity:   dc.CanReportActivity && ac.CanReportActivity,
	}
}

// SleepCapability reports idle sleep capability for the routed backend.
func (o *inspectionOps) SleepCapability(name string) runtime.SessionSleepCapability {
	p := o.owner
	if scp, ok := p.route(name).(runtime.SleepCapabilityProvider); ok {
		return scp.SleepCapability(name)
	}
	return runtime.SessionSleepCapabilityDisabled
}
