package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
	"github.com/gastownhall/gascity/internal/worker"
)

var errTemplateTargetNotFound = errors.New("template target not found")

type ensureSessionForTemplateOptions struct {
	forceFresh          bool
	materializeMetadata map[string]string
}

func ensureSessionForTemplate(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	templateName string,
	stderr io.Writer,
) (string, error) {
	return ensureSessionForTemplateWithOptions(cityPath, cfg, store, templateName, stderr, ensureSessionForTemplateOptions{})
}

func ensureSessionForTemplateWithOptions(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	templateName string,
	stderr io.Writer,
	opts ensureSessionForTemplateOptions,
) (string, error) {
	return materializeSessionForTemplateWithOptions(cityPath, cfg, store, templateName, stderr, opts)
}

func materializeSessionForTemplateWithOptions(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	templateName string,
	stderr io.Writer,
	opts ensureSessionForTemplateOptions,
) (string, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	templateName = normalizeNamedSessionTarget(templateName)
	if templateName == "" {
		return "", fmt.Errorf("%w: %q", errTemplateTargetNotFound, templateName)
	}
	if store == nil {
		return "", fmt.Errorf("session store unavailable for template %q", templateName)
	}
	if cfg == nil {
		return "", fmt.Errorf("city config unavailable for template %q", templateName)
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	found, spec, hasNamed, err := resolveTemplateMaterializationTarget(cfg, cityName, templateName, opts)
	if err != nil {
		return "", err
	}
	if !hasNamed {
		return materializeSessionForAgentConfig(cityPath, cfg, store, &found)
	}
	req := namedSessionMaterializationRequest{
		cityPath: cityPath,
		cfg:      cfg,
		store:    store,
		spec:     spec,
		opts:     opts,
		stderr:   stderr,
	}
	if name, ok := existingNamedSessionName(req, cityName); ok {
		return name, nil
	}
	return materializeConfiguredNamedSession(req)
}

type namedSessionMaterializationRequest struct {
	cityPath string
	cfg      *config.City
	store    beads.Store
	spec     namedSessionSpec
	opts     ensureSessionForTemplateOptions
	stderr   io.Writer
}

type namedSessionRuntime struct {
	resolved         *config.ResolvedProvider
	provider         runtime.Provider
	sessionTransport string
	sessionCommand   string
	workDir          string
	providerName     string
}

func resolveTemplateMaterializationTarget(cfg *config.City, cityName, templateName string, opts ensureSessionForTemplateOptions) (config.Agent, namedSessionSpec, bool, error) {
	var (
		found    config.Agent
		spec     namedSessionSpec
		hasNamed bool
	)
	if !opts.forceFresh {
		var err error
		spec, hasNamed, err = findNamedSessionSpecForTarget(cfg, cityName, templateName)
		if err != nil {
			return config.Agent{}, namedSessionSpec{}, false, err
		}
	}
	if hasNamed {
		return found, spec, true, nil
	}
	var foundTpl bool
	found, foundTpl = resolveSessionTemplate(cfg, templateName, currentRigContext(cfg))
	if !foundTpl {
		return config.Agent{}, namedSessionSpec{}, false, fmt.Errorf("%w: %q", errTemplateTargetNotFound, templateName)
	}
	if !opts.forceFresh {
		if resolvedSpec, foundNamed := findNamedSessionSpec(cfg, cityName, found.QualifiedName()); foundNamed {
			spec = resolvedSpec
			hasNamed = true
		}
	}
	return found, spec, hasNamed, nil
}

func existingNamedSessionName(req namedSessionMaterializationRequest, cityName string) (string, bool) {
	snapshot, err := loadSessionBeadSnapshot(req.store)
	if err != nil {
		return "", false
	}
	if bead, ok := findCanonicalNamedSessionBead(snapshot, req.spec); ok {
		if name := bead.Metadata["session_name"]; name != "" {
			return name, true
		}
	}
	// No open bead found. Reopen the closed canonical bead to preserve its ID.
	bead, ok := reopenClosedConfiguredNamedSessionBead(reopenNamedSessionRequest{
		cityPath: req.cityPath, store: req.store, cfg: req.cfg, cityName: cityName,
		identity: req.spec.Identity, sessionName: req.spec.SessionName, state: "stopped",
		now: time.Now().UTC(), extraMeta: req.opts.materializeMetadata, stderr: req.stderr,
	})
	if !ok {
		return "", false
	}
	name := strings.TrimSpace(bead.Metadata["session_name"])
	if name == "" {
		return "", false
	}
	snapshot.add(bead)
	return name, true
}

func materializeConfiguredNamedSession(req namedSessionMaterializationRequest) (string, error) {
	runtimeConfig, err := resolveNamedSessionRuntime(req)
	if err != nil {
		return "", err
	}
	handle, err := newNamedSessionHandle(req, runtimeConfig)
	if err != nil {
		return "", err
	}
	return createNamedSession(req, handle)
}

func resolveNamedSessionRuntime(req namedSessionMaterializationRequest) (namedSessionRuntime, error) {
	resolved, err := config.ResolveProvider(req.spec.Agent, &req.cfg.Workspace, req.cfg.Providers, exec.LookPath)
	if err != nil {
		return namedSessionRuntime{}, err
	}
	sessionTransport := config.ResolveSessionCreateTransport(req.spec.Agent.Session, resolved)
	provider := newSessionProvider()
	if err := validateResolvedSessionTransport(resolved, sessionTransport, provider); err != nil {
		return namedSessionRuntime{}, err
	}
	sessionCommand, err := resolvedSessionCommand(req.cityPath, resolved, nil, sessionTransport)
	if err != nil {
		return namedSessionRuntime{}, err
	}
	qualifiedName := workdirutil.SessionQualifiedName(req.cityPath, *req.spec.Agent, req.cfg.Rigs, req.spec.Identity, "")
	workDir, err := resolveWorkDirForQualifiedName(req.cityPath, req.cfg, req.spec.Agent, qualifiedName)
	if err != nil {
		return namedSessionRuntime{}, err
	}
	providerName := ""
	if req.spec.Agent != nil {
		providerName = req.spec.Agent.Provider
	}
	return namedSessionRuntime{
		resolved:         resolved,
		provider:         provider,
		sessionTransport: sessionTransport,
		sessionCommand:   sessionCommand,
		workDir:          workDir,
		providerName:     providerName,
	}, nil
}

func newNamedSessionHandle(req namedSessionMaterializationRequest, runtimeConfig namedSessionRuntime) (worker.Handle, error) {
	extraMeta := map[string]string{
		namedSessionMetadataKey:      boolMetadata(true),
		namedSessionIdentityMetadata: req.spec.Identity,
		namedSessionModeMetadata:     req.spec.Mode,
		"session_origin":             "named",
	}
	for k, v := range req.opts.materializeMetadata {
		extraMeta[k] = v
	}
	if family := resolvedProviderFamilyMetadata(runtimeConfig.resolved); family != "" {
		extraMeta["provider_kind"] = family
	}
	// Preserve the resolved built-in family for downstream session behavior.
	if runtimeConfig.resolved.BuiltinAncestor != "" && runtimeConfig.resolved.BuiltinAncestor != runtimeConfig.resolved.Name {
		extraMeta["builtin_ancestor"] = runtimeConfig.resolved.BuiltinAncestor
	}
	return newWorkerSessionHandleForResolvedRuntimeWithConfig(newWorkerSessionHandleRequest{
		CityPath:     req.cityPath,
		Store:        req.store,
		Provider:     runtimeConfig.provider,
		Config:       req.cfg,
		Alias:        req.spec.Identity,
		ExplicitName: req.spec.SessionName,
		Template:     namedSessionBackingTemplate(req.spec),
		Title:        req.spec.Identity,
		Command:      runtimeConfig.sessionCommand,
		ProviderName: runtimeConfig.providerName,
		WorkDir:      runtimeConfig.workDir,
		Transport:    runtimeConfig.sessionTransport,
		Resolved:     runtimeConfig.resolved,
		Metadata:     extraMeta,
	})
}

func createNamedSession(req namedSessionMaterializationRequest, handle worker.Handle) (string, error) {
	if cityUsesManagedReconciler(req.cityPath) && pokeController(req.cityPath) == nil {
		info, createErr := createNamedSessionWithMode(req, handle, worker.CreateModeDeferred)
		if createErr == nil {
			_ = pokeController(req.cityPath)
			return info.SessionName, nil
		}
		if name, ok := recoverNamedSessionAfterCreateFailure(req, "create failure"); ok {
			return name, nil
		}
		return "", createErr
	}
	info, err := createNamedSessionWithMode(req, handle, worker.CreateModeStarted)
	if err == nil {
		return info.SessionName, nil
	}
	if name, ok := recoverNamedSessionAfterCreateFailure(req, "transport create failure"); ok {
		return name, nil
	}
	return "", err
}

func createNamedSessionWithMode(req namedSessionMaterializationRequest, handle worker.Handle, mode worker.CreateMode) (session.Info, error) {
	var info session.Info
	err := session.WithCitySessionIdentifierLocks(req.cityPath, []string{req.spec.Identity, req.spec.SessionName}, func() error {
		if err := session.EnsureAliasAvailableWithConfigForOwner(req.store, req.cfg, req.spec.Identity, "", req.spec.Identity); err != nil {
			return err
		}
		if err := session.EnsureSessionNameAvailableWithConfigForOwner(req.store, req.cfg, req.spec.SessionName, "", req.spec.Identity); err != nil {
			return err
		}
		var createErr error
		info, createErr = handle.Create(context.Background(), mode)
		return createErr
	})
	return info, err
}

func recoverNamedSessionAfterCreateFailure(req namedSessionMaterializationRequest, phase string) (string, bool) {
	snapshot, err := loadSessionBeadSnapshot(req.store)
	if err != nil {
		if req.stderr != nil {
			fmt.Fprintf(req.stderr, "session materialize: reloading canonical named session %q after %s: %v\n", req.spec.Identity, phase, err) //nolint:errcheck
		}
		return "", false
	}
	bead, ok := findCanonicalNamedSessionBead(snapshot, req.spec)
	if !ok {
		return "", false
	}
	name := bead.Metadata["session_name"]
	return name, name != ""
}

func ensureSessionIDForTemplateWithOptions(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	templateName string,
	stderr io.Writer,
	opts ensureSessionForTemplateOptions,
) (string, error) {
	sessionName, err := materializeSessionForTemplateWithOptions(cityPath, cfg, store, templateName, stderr, opts)
	if err != nil {
		return "", err
	}
	sessionID, err := session.ResolveSessionID(store, sessionName)
	if err != nil {
		return "", fmt.Errorf("resolving materialized session %q: %w", sessionName, err)
	}
	return sessionID, nil
}

func materializeSessionForAgentConfig(cityPath string, cfg *config.City, store beads.Store, agentCfg *config.Agent) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("city config unavailable")
	}
	if store == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	if agentCfg == nil {
		return "", fmt.Errorf("agent config unavailable")
	}
	req := agentSessionMaterializationRequest{cityPath: cityPath, cfg: cfg, store: store, agentCfg: agentCfg}
	runtimeConfig, err := resolveAgentSessionRuntime(req)
	if err != nil {
		return "", err
	}
	handle, err := newAgentSessionHandle(req, runtimeConfig)
	if err != nil {
		return "", err
	}
	return createAgentSession(req, runtimeConfig, handle)
}

type agentSessionMaterializationRequest struct {
	cityPath string
	cfg      *config.City
	store    beads.Store
	agentCfg *config.Agent
}

type agentSessionRuntime struct {
	resolved         *config.ResolvedProvider
	provider         runtime.Provider
	sessionTransport string
	sessionCommand   string
	explicitName     string
	sessionQualified string
	workDir          string
}

func resolveAgentSessionRuntime(req agentSessionMaterializationRequest) (agentSessionRuntime, error) {
	resolved, err := config.ResolveProvider(req.agentCfg, &req.cfg.Workspace, req.cfg.Providers, exec.LookPath)
	if err != nil {
		return agentSessionRuntime{}, err
	}
	sessionTransport := config.ResolveSessionCreateTransport(req.agentCfg.Session, resolved)
	provider := newSessionProvider()
	if err := validateResolvedSessionTransport(resolved, sessionTransport, provider); err != nil {
		return agentSessionRuntime{}, err
	}
	sessionCommand, err := resolvedSessionCommand(req.cityPath, resolved, nil, sessionTransport)
	if err != nil {
		return agentSessionRuntime{}, err
	}
	explicitName, err := sessionExplicitNameForNewSession(req.agentCfg, "")
	if err != nil {
		return agentSessionRuntime{}, err
	}
	sessionQualified := workdirutil.SessionQualifiedName(req.cityPath, *req.agentCfg, req.cfg.Rigs, "", explicitName)
	workDir, err := resolveWorkDirForQualifiedName(req.cityPath, req.cfg, req.agentCfg, sessionQualified)
	if err != nil {
		return agentSessionRuntime{}, err
	}
	return agentSessionRuntime{
		resolved:         resolved,
		provider:         provider,
		sessionTransport: sessionTransport,
		sessionCommand:   sessionCommand,
		explicitName:     explicitName,
		sessionQualified: sessionQualified,
		workDir:          workDir,
	}, nil
}

func newAgentSessionHandle(req agentSessionMaterializationRequest, runtimeConfig agentSessionRuntime) (worker.Handle, error) {
	extraMeta := map[string]string{
		"agent_name":     runtimeConfig.sessionQualified,
		"session_origin": "manual",
	}
	if family := resolvedProviderFamilyMetadata(runtimeConfig.resolved); family != "" {
		extraMeta["provider_kind"] = family
	}
	if runtimeConfig.resolved.BuiltinAncestor != "" && runtimeConfig.resolved.BuiltinAncestor != runtimeConfig.resolved.Name {
		extraMeta["builtin_ancestor"] = runtimeConfig.resolved.BuiltinAncestor
	}
	return newWorkerSessionHandleForResolvedRuntimeWithConfig(newWorkerSessionHandleRequest{
		CityPath:     req.cityPath,
		Store:        req.store,
		Provider:     runtimeConfig.provider,
		Config:       req.cfg,
		ExplicitName: runtimeConfig.explicitName,
		Template:     req.agentCfg.QualifiedName(),
		Title:        req.agentCfg.QualifiedName(),
		Command:      runtimeConfig.sessionCommand,
		ProviderName: req.agentCfg.Provider,
		WorkDir:      runtimeConfig.workDir,
		Transport:    runtimeConfig.sessionTransport,
		Resolved:     runtimeConfig.resolved,
		Metadata:     extraMeta,
	})
}

func createAgentSession(req agentSessionMaterializationRequest, runtimeConfig agentSessionRuntime, handle worker.Handle) (string, error) {
	if cityUsesManagedReconciler(req.cityPath) && pokeController(req.cityPath) == nil {
		info, err := createAgentSessionWithMode(req, runtimeConfig, handle, worker.CreateModeDeferred)
		if err == nil {
			_ = pokeController(req.cityPath)
			return info.SessionName, nil
		}
		return "", err
	}
	info, err := createAgentSessionWithMode(req, runtimeConfig, handle, worker.CreateModeStarted)
	if err != nil {
		return "", err
	}
	return info.SessionName, nil
}

func createAgentSessionWithMode(req agentSessionMaterializationRequest, runtimeConfig agentSessionRuntime, handle worker.Handle, mode worker.CreateMode) (session.Info, error) {
	var info session.Info
	err := session.WithCitySessionIdentifierLocks(req.cityPath, []string{runtimeConfig.explicitName, runtimeConfig.sessionQualified}, func() error {
		if err := session.EnsureAliasAvailableWithConfig(req.store, req.cfg, runtimeConfig.sessionQualified, ""); err != nil {
			return err
		}
		if err := session.EnsureSessionNameAvailableWithConfig(req.store, req.cfg, runtimeConfig.explicitName, ""); err != nil {
			return err
		}
		var createErr error
		info, createErr = handle.Create(context.Background(), mode)
		return createErr
	})
	return info, err
}
