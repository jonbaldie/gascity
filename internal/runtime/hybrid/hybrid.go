// Package hybrid provides a composite [runtime.Provider] that routes
// operations to a local or remote backend based on session name.
package hybrid

import (
	"context"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// Provider routes session operations to a local or remote provider
// based on a name-matching function.
type Provider struct {
	local    runtime.Provider
	remote   runtime.Provider
	isRemote func(name string) bool
	sessionProvider
	interactionProvider
	metadataProvider
	inspectionProvider
}

type routeDelegate struct {
	owner *Provider
}

func (d routeDelegate) backend(name string) runtime.Provider {
	return d.owner.route(name)
}

type sessionProvider struct {
	routeDelegate
}

type interactionProvider struct {
	routeDelegate
}

type metadataProvider struct {
	routeDelegate
}

type inspectionProvider struct {
	routeDelegate
}

var (
	_ runtime.Provider                      = (*Provider)(nil)
	_ runtime.InteractionProvider           = (*Provider)(nil)
	_ runtime.InterruptBoundaryWaitProvider = (*Provider)(nil)
	_ runtime.InterruptedTurnResetProvider  = (*Provider)(nil)
)

// New creates a hybrid provider. isRemote returns true for sessions
// that should be managed by the remote provider.
func New(local, remote runtime.Provider, isRemote func(string) bool) *Provider {
	p := &Provider{local: local, remote: remote, isRemote: isRemote}
	d := routeDelegate{owner: p}
	p.sessionProvider = sessionProvider{routeDelegate: d}
	p.interactionProvider = interactionProvider{routeDelegate: d}
	p.metadataProvider = metadataProvider{routeDelegate: d}
	p.inspectionProvider = inspectionProvider{routeDelegate: d}
	return p
}

func (p *Provider) route(name string) runtime.Provider {
	if p.isRemote(name) {
		return p.remote
	}
	return p.local
}

// Start delegates to the routed backend.
func (p *sessionProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	return p.backend(name).Start(ctx, name, cfg)
}

// Stop delegates to the routed backend.
func (p *sessionProvider) Stop(name string) error {
	return p.backend(name).Stop(name)
}

// Interrupt delegates to the routed backend.
func (p *sessionProvider) Interrupt(name string) error {
	return p.backend(name).Interrupt(name)
}

// IsRunning delegates to the routed backend.
func (p *sessionProvider) IsRunning(name string) bool {
	return p.backend(name).IsRunning(name)
}

// IsAttached delegates to the routed backend.
func (p *sessionProvider) IsAttached(name string) bool {
	return p.backend(name).IsAttached(name)
}

// Attach delegates to the routed backend.
func (p *sessionProvider) Attach(name string) error {
	return p.backend(name).Attach(name)
}

// ProcessAlive delegates to the routed backend.
func (p *sessionProvider) ProcessAlive(name string, processNames []string) bool {
	return p.backend(name).ProcessAlive(name, processNames)
}

// Nudge delegates to the routed backend.
func (p *sessionProvider) Nudge(name string, content []runtime.ContentBlock) error {
	return p.backend(name).Nudge(name, content)
}

// WaitForIdle delegates to the routed backend when it supports explicit
// idle-boundary waiting.
func (p *interactionProvider) WaitForIdle(ctx context.Context, name string, timeout time.Duration) error {
	if wp, ok := p.backend(name).(runtime.IdleWaitProvider); ok {
		return wp.WaitForIdle(ctx, name, timeout)
	}
	return runtime.ErrInteractionUnsupported
}

// NudgeNow delegates to the routed backend when it supports immediate
// injection without an internal wait-idle step.
func (p *interactionProvider) NudgeNow(name string, content []runtime.ContentBlock) error {
	if np, ok := p.backend(name).(runtime.ImmediateNudgeProvider); ok {
		return np.NudgeNow(name, content)
	}
	return p.backend(name).Nudge(name, content)
}

// ResetInterruptedTurn delegates to the routed backend when it supports
// provider-native interrupted-turn discard semantics.
func (p *interactionProvider) ResetInterruptedTurn(ctx context.Context, name string) error {
	if rp, ok := p.backend(name).(runtime.InterruptedTurnResetProvider); ok {
		return rp.ResetInterruptedTurn(ctx, name)
	}
	return runtime.ErrInteractionUnsupported
}

// WaitForInterruptBoundary delegates to the routed backend when it can confirm
// a provider-native interrupt boundary before the next turn is injected.
func (p *interactionProvider) WaitForInterruptBoundary(ctx context.Context, name string, since time.Time, timeout time.Duration) error {
	if wp, ok := p.backend(name).(runtime.InterruptBoundaryWaitProvider); ok {
		return wp.WaitForInterruptBoundary(ctx, name, since, timeout)
	}
	return runtime.ErrInteractionUnsupported
}

// Pending delegates to the routed backend when it supports structured
// interactions.
func (p *interactionProvider) Pending(name string) (*runtime.PendingInteraction, error) {
	if ip, ok := p.backend(name).(runtime.InteractionProvider); ok {
		return ip.Pending(name)
	}
	return nil, runtime.ErrInteractionUnsupported
}

// Respond delegates to the routed backend when it supports structured
// interactions.
func (p *interactionProvider) Respond(name string, response runtime.InteractionResponse) error {
	if ip, ok := p.backend(name).(runtime.InteractionProvider); ok {
		return ip.Respond(name, response)
	}
	return runtime.ErrInteractionUnsupported
}

// SetMeta delegates to the routed backend.
func (p *metadataProvider) SetMeta(name, key, value string) error {
	return p.backend(name).SetMeta(name, key, value)
}

// GetMeta delegates to the routed backend.
func (p *metadataProvider) GetMeta(name, key string) (string, error) {
	return p.backend(name).GetMeta(name, key)
}

// RemoveMeta delegates to the routed backend.
func (p *metadataProvider) RemoveMeta(name, key string) error {
	return p.backend(name).RemoveMeta(name, key)
}

// Peek delegates to the routed backend.
func (p *inspectionProvider) Peek(name string, lines int) (string, error) {
	return p.backend(name).Peek(name, lines)
}

// ListRunning queries both backends and returns best-effort results plus a
// partial-list error when one backend fails.
func (p *inspectionProvider) ListRunning(prefix string) ([]string, error) {
	local, lErr := p.owner.local.ListRunning(prefix)
	remote, rErr := p.owner.remote.ListRunning(prefix)
	return runtime.MergeBackendListResults(
		runtime.BackendListResult{Label: "local", Names: local, Err: lErr},
		runtime.BackendListResult{Label: "remote", Names: remote, Err: rErr},
	)
}

// GetLastActivity delegates to the routed backend.
func (p *inspectionProvider) GetLastActivity(name string) (time.Time, error) {
	return p.backend(name).GetLastActivity(name)
}

// ClearScrollback delegates to the routed backend.
func (p *inspectionProvider) ClearScrollback(name string) error {
	return p.backend(name).ClearScrollback(name)
}

// CopyTo delegates to the routed backend.
func (p *inspectionProvider) CopyTo(name, src, relDst string) error {
	return p.backend(name).CopyTo(name, src, relDst)
}

// SendKeys delegates to the routed backend.
func (p *inspectionProvider) SendKeys(name string, keys ...string) error {
	return p.backend(name).SendKeys(name, keys...)
}

// RunLive delegates to the routed backend.
func (p *sessionProvider) RunLive(name string, cfg runtime.Config) error {
	return p.backend(name).RunLive(name, cfg)
}

// Capabilities returns the intersection of both backends' capabilities.
// A capability is reported only if both local and remote support it.
func (p *inspectionProvider) Capabilities() runtime.ProviderCapabilities {
	lc := p.owner.local.Capabilities()
	rc := p.owner.remote.Capabilities()
	return runtime.ProviderCapabilities{
		CanReportAttachment: lc.CanReportAttachment && rc.CanReportAttachment,
		CanReportActivity:   lc.CanReportActivity && rc.CanReportActivity,
	}
}

// SleepCapability reports idle sleep capability for the routed backend.
func (p *inspectionProvider) SleepCapability(name string) runtime.SessionSleepCapability {
	if scp, ok := p.backend(name).(runtime.SleepCapabilityProvider); ok {
		return scp.SleepCapability(name)
	}
	return runtime.SessionSleepCapabilityDisabled
}
