package worker

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// SessionRuntimeResolver resolves provider/runtime details for an existing
// session-backed worker without exposing SessionSpec mutation to callers.
type SessionRuntimeResolver func(info sessionpkg.Info, sessionKind string, metadata map[string]string) (*ResolvedRuntime, error)

// FactoryConfig constructs worker-owned session handles and catalogs without
// leaking session.Manager setup into higher layers.
type FactoryConfig struct {
	Store                 beads.Store
	Provider              runtime.Provider
	CityPath              string
	SearchPaths           []string
	Recorder              events.Recorder
	ResolveTransport      func(template, provider string) string
	ResolveSessionRuntime SessionRuntimeResolver
}

type (
	handleOps     struct{ *Factory }
	transcriptOps struct{ *Factory }
)

// Factory centralizes worker-boundary object construction for callers such as
// the API server and gc CLI.
type Factory struct {
	manager               *sessionpkg.Manager
	store                 beads.Store
	provider              runtime.Provider
	searchPaths           []string
	recorder              events.Recorder
	resolveSessionRuntime SessionRuntimeResolver
	handleOps
	transcriptOps
}

// NewFactory constructs a Factory backed by a session.Manager configured for
// the caller's city/runtime context.
func NewFactory(cfg FactoryConfig) (*Factory, error) {
	var manager *sessionpkg.Manager
	switch {
	case cfg.ResolveTransport != nil:
		manager = sessionpkg.NewManagerWithTransportResolverAndCityPath(
			cfg.Store,
			cfg.Provider,
			cfg.CityPath,
			cfg.ResolveTransport,
		)
	case cfg.CityPath != "":
		manager = sessionpkg.NewManagerWithCityPath(cfg.Store, cfg.Provider, cfg.CityPath)
	default:
		manager = sessionpkg.NewManager(cfg.Store, cfg.Provider)
	}
	return newFactory(manager, cfg.Store, cfg.Provider, cfg.SearchPaths, cfg.Recorder, cfg.ResolveSessionRuntime)
}

// NewFactoryFromManager wraps an already-constructed session manager behind the
// worker boundary. Primarily useful in tests.
func NewFactoryFromManager(manager *sessionpkg.Manager, searchPaths []string) (*Factory, error) {
	return newFactory(manager, nil, nil, searchPaths, nil, nil)
}

func newFactory(manager *sessionpkg.Manager, store beads.Store, provider runtime.Provider, searchPaths []string, recorder events.Recorder, resolveRuntime SessionRuntimeResolver) (*Factory, error) {
	if manager == nil {
		return nil, fmt.Errorf("%w: manager is required", ErrHandleConfig)
	}
	f := &Factory{
		manager:               manager,
		store:                 store,
		provider:              provider,
		searchPaths:           append([]string(nil), searchPaths...),
		recorder:              recorder,
		resolveSessionRuntime: resolveRuntime,
	}
	f.handleOps.Factory = f
	f.transcriptOps.Factory = f
	return f, nil
}

// Catalog returns a worker-owned session catalog backed by the factory's
// session manager.
func (f *handleOps) Catalog() (*SessionCatalog, error) {
	return NewSessionCatalog(f.manager)
}

// Session returns a worker-owned session handle backed by the factory's
// session manager and transcript search paths.
func (f *handleOps) Session(spec SessionSpec) (*SessionHandle, error) {
	return NewSessionHandle(SessionHandleConfig{
		Manager:     f.manager,
		SearchPaths: append([]string(nil), f.searchPaths...),
		Recorder:    f.recorder,
		Session:     spec,
	})
}

// SessionByID rebuilds a session-backed worker handle from persisted session
// metadata and the factory's optional resolved-runtime hook.
func (f *handleOps) SessionByID(id string) (Handle, error) {
	info, err := f.manager.Get(id)
	if err != nil {
		return nil, err
	}

	spec := SessionSpec{
		ID:       id,
		Template: info.Template,
		Title:    info.Title,
		Alias:    info.Alias,
		Command:  info.Command,
		Provider: info.Provider,
		WorkDir:  info.WorkDir,
		Resume: sessionpkg.ProviderResume{
			ResumeFlag:    info.ResumeFlag,
			ResumeStyle:   info.ResumeStyle,
			ResumeCommand: info.ResumeCommand,
		},
	}
	sessionKind := ""
	var metadata map[string]string
	if f.store != nil {
		if bead, beadErr := f.store.Get(id); beadErr == nil {
			sessionKind = strings.TrimSpace(bead.Metadata["mc_session_kind"])
			if profile := strings.TrimSpace(bead.Metadata["worker_profile"]); profile != "" {
				spec.Profile = Profile(profile)
			}
			metadata = cloneStringMap(bead.Metadata)
		}
	}
	if f.resolveSessionRuntime != nil {
		resolved, err := f.resolveSessionRuntime(info, sessionKind, metadata)
		if err != nil {
			return nil, err
		}
		applyResolvedRuntimeToSessionSpec(&spec, resolved)
	}
	return f.Session(spec)
}

// HandleForTarget resolves a session target to a session-backed worker when
// possible, falling back to a runtime-only handle for legacy live sessions.
func (f *handleOps) HandleForTarget(target string, processNames []string) (Handle, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, sessionpkg.ErrSessionNotFound
	}
	if handle, handled, err := f.handleFromStoredTarget(target); handled {
		return handle, err
	}
	if f.provider == nil {
		return nil, sessionpkg.ErrSessionNotFound
	}
	return f.RuntimeHandle(target, f.runtimeProviderName(target), "", processNames)
}

func (f *handleOps) handleFromStoredTarget(target string) (Handle, bool, error) {
	if f.store == nil {
		return nil, false, nil
	}
	if id, err := sessionpkg.ResolveSessionIDByExactID(f.store, target); err == nil {
		handle, handleErr := f.SessionByID(id)
		return handle, true, handleErr
	} else if !errors.Is(err, sessionpkg.ErrSessionNotFound) {
		return nil, true, err
	}
	if id, err := sessionpkg.ResolveSessionID(f.store, target); err == nil {
		handle, handleErr := f.SessionByID(id)
		return handle, true, handleErr
	} else if !errors.Is(err, sessionpkg.ErrSessionNotFound) {
		return nil, true, err
	}
	if f.provider == nil {
		return nil, false, nil
	}
	sessionID, err := f.provider.GetMeta(target, "GC_SESSION_ID")
	if err != nil || strings.TrimSpace(sessionID) == "" {
		return nil, false, nil
	}
	handle, handleErr := f.SessionByID(strings.TrimSpace(sessionID))
	return handle, true, handleErr
}

func (f *handleOps) runtimeProviderName(target string) string {
	providerName := strings.TrimSpace(target)
	liveProvider, err := f.provider.GetMeta(target, "GC_PROVIDER")
	if err == nil && strings.TrimSpace(liveProvider) != "" {
		providerName = strings.TrimSpace(liveProvider)
	}
	return providerName
}

// RuntimeHandle constructs a runtime-only worker handle using the factory's
// configured provider and recorder.
func (f *handleOps) RuntimeHandle(sessionName, providerName, transport string, processNames []string) (Handle, error) {
	if f.provider == nil {
		return nil, sessionpkg.ErrSessionNotFound
	}
	return NewRuntimeHandle(RuntimeHandleConfig{
		Provider:     f.provider,
		SessionName:  sessionName,
		ProviderName: providerName,
		Transport:    transport,
		ProcessNames: append([]string(nil), processNames...),
		Recorder:     f.recorder,
	})
}

// Adapter returns a transcript adapter configured with the factory's search
// paths for callers that need transcript reads outside a session handle.
func (f *transcriptOps) Adapter() SessionLogAdapter {
	return SessionLogAdapter{SearchPaths: append([]string(nil), f.searchPaths...)}
}

// DiscoverTranscript returns the best available transcript path for a worker.
func (f *transcriptOps) DiscoverTranscript(provider, workDir, gcSessionID string) string {
	return f.Adapter().DiscoverTranscript(provider, workDir, gcSessionID)
}

// DiscoverWorkDirTranscript resolves the best provider-specific transcript for
// a workdir without requiring a stable session identifier.
func (f *transcriptOps) DiscoverWorkDirTranscript(provider, workDir string) string {
	return f.Adapter().DiscoverWorkDirTranscript(provider, workDir)
}

// TailMeta reads model/context metadata from a discovered transcript path.
func (f *transcriptOps) TailMeta(path string) (*TranscriptTailMeta, error) {
	return f.Adapter().TailMeta(path)
}

// AgentMappings lists subagent transcript mappings for a parent transcript.
func (f *transcriptOps) AgentMappings(path string) ([]AgentMapping, error) {
	return f.Adapter().AgentMappings(path)
}

// ReadAgentTranscript loads a subagent transcript while preserving raw
// message fidelity for worker-owned API surfaces.
func (f *transcriptOps) ReadAgentTranscript(path, agentID string) (*AgentTranscriptResult, error) {
	return f.Adapter().ReadAgentTranscript(path, agentID)
}

// ReadTranscript loads a provider transcript while preserving raw pagination
// and message fidelity for worker-owned API/CLI surfaces.
func (f *transcriptOps) ReadTranscript(req TranscriptRequest) (*TranscriptResult, error) {
	return f.Adapter().ReadTranscript(req)
}

// LoadHistory loads and normalizes a provider transcript.
func (f *transcriptOps) LoadHistory(req LoadRequest) (*HistorySnapshot, error) {
	return f.Adapter().LoadHistory(req)
}
