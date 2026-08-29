package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

var errSessionTemplateNotFound = errors.New("session template not found")

type sessionCreateRequest struct {
	// Kind discriminates the session target: "agent" or "provider".
	Kind              string            `json:"kind,omitempty"`
	Name              string            `json:"name,omitempty"`
	Alias             string            `json:"alias,omitempty"`
	LegacySessionName *string           `json:"session_name,omitempty"`
	Message           string            `json:"message,omitempty"`
	Async             bool              `json:"async,omitempty"`
	Options           map[string]string `json:"options,omitempty"`
	// ProjectID is an opaque identifier for the MC project context.
	// Stored in bead metadata for session-to-project association.
	ProjectID string `json:"project_id,omitempty"`
	Title     string `json:"title,omitempty"`
}

func (s *Server) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	store := s.state.CityBeadStore()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no bead store configured")
		return
	}

	body, ok := decodeSessionCreateRequest(w, r)
	if !ok || !validateSessionCreateRequest(w, body) {
		return
	}
	idemKey, bodyHash, handled := s.reserveSessionCreate(w, r, body)
	if handled {
		return
	}
	if body.Kind == "provider" {
		s.createProviderSession(w, r, store, body, body.Name, idemKey, bodyHash)
		return
	}
	s.createHTTPAgentSession(w, r, store, body, idemKey, bodyHash)
}

func decodeSessionCreateRequest(w http.ResponseWriter, r *http.Request) (sessionCreateRequest, bool) {
	var body sessionCreateRequest
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
		return sessionCreateRequest{}, false
	}
	if body.LegacySessionName != nil {
		writeError(w, http.StatusBadRequest, "invalid", "session_name is no longer accepted; use alias")
		return sessionCreateRequest{}, false
	}
	return body, true
}

func validateSessionCreateRequest(w http.ResponseWriter, body sessionCreateRequest) bool {
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "invalid", "name is required")
		return false
	}
	if body.Kind != "agent" && body.Kind != "provider" {
		writeError(w, http.StatusBadRequest, "invalid_kind", "kind must be 'agent' or 'provider'")
		return false
	}
	return true
}

func (s *Server) reserveSessionCreate(w http.ResponseWriter, r *http.Request, body sessionCreateRequest) (string, string, bool) {
	idemKey := scopedIdemKey(r, r.Header.Get("Idempotency-Key"))
	if idemKey == "" {
		return "", "", false
	}
	bodyHash := hashBody(body)
	return idemKey, bodyHash, s.idem.handleIdempotent(w, idemKey, bodyHash)
}

type agentSessionCreatePlan struct {
	resolved  *config.ResolvedProvider
	transport string
	template  string
}

func (s *Server) resolveAgentSessionCreate(w http.ResponseWriter, body sessionCreateRequest, idemKey string) (agentSessionCreatePlan, bool) {
	resolved, _, transport, template, err := s.resolveSessionTemplateForCreate(body.Name)
	if err != nil {
		if errors.Is(err, errSessionTemplateNotFound) {
			s.idem.unreserve(idemKey)
			writeError(w, http.StatusNotFound, "agent_not_found", "agent '"+body.Name+"' not found")
			return agentSessionCreatePlan{}, false
		}
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return agentSessionCreatePlan{}, false
	}
	transport, err = validateSessionTransport(resolved, transport, s.state.SessionProvider())
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusServiceUnavailable, "provider_unavailable", err.Error())
		return agentSessionCreatePlan{}, false
	}
	// Agent track stores a transport-aligned base command only.
	// Do NOT inject OptionsSchema defaults or explicit overrides here.
	// Options are stored as template_overrides and applied at start time
	// by the session lifecycle via ResolveExplicitOptions.
	if len(body.Options) > 0 {
		if len(resolved.OptionsSchema) == 0 {
			s.idem.unreserve(idemKey)
			writeError(w, http.StatusBadRequest, "unknown_option", "agent '"+body.Name+"' does not accept options")
			return agentSessionCreatePlan{}, false
		}
		// Validate options against the schema without applying defaults.
		if _, err := config.ResolveExplicitOptions(resolved.OptionsSchema, body.Options); err != nil {
			s.idem.unreserve(idemKey)
			if errors.Is(err, config.ErrUnknownOption) {
				writeError(w, http.StatusBadRequest, "unknown_option", err.Error())
				return agentSessionCreatePlan{}, false
			}
			writeError(w, http.StatusBadRequest, "invalid_option_value", err.Error())
			return agentSessionCreatePlan{}, false
		}
	}
	return agentSessionCreatePlan{resolved: resolved, transport: transport, template: template}, true
}

type agentSessionCreateState struct {
	alias       string
	createCtx   agentCreateContext
	resolvedCfg worker.ResolvedSessionConfig
}

func (s *Server) createHTTPAgentSession(w http.ResponseWriter, r *http.Request, store beads.Store, body sessionCreateRequest, idemKey, bodyHash string) {
	state, ok := s.prepareAgentSessionCreate(w, body, idemKey)
	if !ok {
		return
	}
	handle, err := s.newResolvedWorkerSessionHandle(store, state.resolvedCfg)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return
	}
	info, err := s.createHTTPAgentSessionInfo(r, store, handle, state)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return
	}
	s.finishAgentSessionCreate(w, store, body, idemKey, bodyHash, info)
}

func (s *Server) prepareAgentSessionCreate(w http.ResponseWriter, body sessionCreateRequest, idemKey string) (agentSessionCreateState, bool) {
	plan, ok := s.resolveAgentSessionCreate(w, body, idemKey)
	if !ok {
		return agentSessionCreateState{}, false
	}
	createCtx, ok := s.resolveAgentSessionCreateContext(w, plan.template, body.Alias, idemKey)
	if !ok {
		return agentSessionCreateState{}, false
	}
	resolvedCfg, ok := s.buildAgentSessionCreateConfig(w, body, plan, createCtx, idemKey)
	if !ok {
		return agentSessionCreateState{}, false
	}
	return agentSessionCreateState{alias: createCtx.Alias, createCtx: createCtx, resolvedCfg: resolvedCfg}, true
}

func (s *Server) resolveAgentSessionCreateContext(w http.ResponseWriter, template, requestedAlias, idemKey string) (agentCreateContext, bool) {
	alias, err := session.ValidateAlias(requestedAlias)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return agentCreateContext{}, false
	}
	createCtx, err := s.resolveAgentCreateContext(template, alias)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return agentCreateContext{}, false
	}
	return createCtx, true
}

func (s *Server) buildAgentSessionCreateConfig(w http.ResponseWriter, body sessionCreateRequest, plan agentSessionCreatePlan, createCtx agentCreateContext, idemKey string) (worker.ResolvedSessionConfig, bool) {
	workDir := createCtx.WorkDir
	mcpServers, err := s.sessionMCPServers(plan.template, plan.resolved.Name, createCtx.Identity, workDir, plan.transport, body.Kind)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return worker.ResolvedSessionConfig{}, false
	}
	launchCommand, err := config.BuildProviderLaunchCommandWithoutOptions(s.state.CityPath(), plan.resolved, plan.transport)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return worker.ResolvedSessionConfig{}, false
	}
	extraMeta, err := agentSessionCreateMetadata(body.Options, body.Message, plan.transport, createCtx.Identity, mcpServers)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return worker.ResolvedSessionConfig{}, false
	}
	// Agent sessions always use async (bead-only) creation. The reconciler
	// starts the agent process on the next tick.
	resolvedCfg, err := resolvedSessionConfigForProvider(resolvedSessionConfigInput{Alias: createCtx.Alias, ExplicitName: createCtx.ExplicitName, Template: plan.template, Title: providerSessionTitle(body.Title, plan.template), Transport: plan.transport, Metadata: extraMeta, Resolved: plan.resolved, Command: launchCommand.Command, WorkDir: workDir, MCPServers: mcpServers})
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return worker.ResolvedSessionConfig{}, false
	}
	return resolvedCfg, true
}

func agentSessionCreateMetadata(options map[string]string, message, transport, identity string, mcpServers []runtime.MCPServerConfig) (map[string]string, error) {
	// Build template_overrides metadata. Includes schema overrides AND
	// the initial message (as "initial_message" key). The reconciler
	// handles both: schema overrides map to CLI flags, initial_message
	// is appended to the prompt on first start only.
	extraMeta := sessionTemplateOverridesMetadata(options, message)
	if extraMeta == nil {
		extraMeta = make(map[string]string)
	}
	extraMeta["agent_name"] = identity
	extraMeta["session_origin"] = "ephemeral"
	if transport != "acp" {
		return extraMeta, nil
	}
	return session.WithStoredMCPMetadata(extraMeta, identity, mcpServers)
}

func (s *Server) createHTTPAgentSessionInfo(r *http.Request, store beads.Store, handle worker.Handle, state agentSessionCreateState) (session.Info, error) {
	reservationIDs := []string{state.alias, state.createCtx.ExplicitName}
	reserveConcreteIdentity := state.createCtx.Agent.SupportsMultipleSessions() && strings.TrimSpace(state.createCtx.Identity) != ""
	if reserveConcreteIdentity {
		reservationIDs = append(reservationIDs, state.createCtx.Identity)
	}
	var info session.Info
	err := session.WithCitySessionIdentifierLocks(s.state.CityPath(), reservationIDs, func() error {
		if err := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), state.alias, ""); err != nil {
			return err
		}
		if reserveConcreteIdentity && state.createCtx.Identity != state.alias {
			if err := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), state.createCtx.Identity, ""); err != nil {
				return err
			}
		}
		if err := session.EnsureSessionNameAvailableWithConfig(store, s.state.Config(), state.createCtx.ExplicitName, ""); err != nil {
			return err
		}
		var createErr error
		info, createErr = handle.Create(r.Context(), worker.CreateModeDeferred)
		return createErr
	})
	return info, err
}

func (s *Server) finishAgentSessionCreate(w http.ResponseWriter, store beads.Store, body sessionCreateRequest, idemKey, bodyHash string, info session.Info) {
	// Persist kind, option metadata, and project_id on the bead.
	// template_overrides is already set during bead creation.
	s.persistSessionMeta(store, info.ID, "agent", body.ProjectID, nil)
	s.state.Poke() // wake reconciler to start the agent

	// Auto-generate a title from the user's message if no explicit title was provided.
	titleProvider := s.resolveTitleProvider()
	MaybeGenerateTitleAsync(store, info.ID, body.Title, body.Message, titleProvider, info.WorkDir, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "session %s: "+format+"\n", append([]any{info.ID}, args...)...)
	})

	resp := sessionToResponse(info, s.state.Config())
	resp.Kind = "agent"
	if catalog, catErr := s.workerSessionCatalog(store); catErr == nil {
		if caps, capErr := catalog.SubmissionCapabilities(info.ID); capErr == nil {
			resp.SubmissionCapabilities = caps
		}
	}
	if handle, handleErr := s.workerHandleForSession(store, info.ID); handleErr == nil {
		s.enrichSessionResponse(&resp, info, s.state.Config(), handle, false, true, true)
	}
	statusCode := http.StatusAccepted // always async for agent sessions
	s.idem.storeResponse(idemKey, bodyHash, statusCode, resp)
	writeJSON(w, statusCode, resp)
}

// createProviderSession handles the "provider" kind session creation.
// Resolves a bare provider (not an agent template) and creates a session.
func (s *Server) createProviderSession(w http.ResponseWriter, r *http.Request, store beads.Store, body sessionCreateRequest, providerName, idemKey, bodyHash string) {
	plan, ok := s.prepareHTTPProviderSession(w, body, providerName, idemKey)
	if !ok {
		return
	}
	info, ok := s.createHTTPProviderSession(w, r, store, plan, idemKey)
	if !ok {
		return
	}
	s.finishHTTPProviderSession(w, r, store, body, plan, idemKey, bodyHash, info)
}

type httpProviderSessionCreatePlan struct {
	resolved    *config.ResolvedProvider
	optMeta     map[string]string
	template    string
	title       string
	workDir     string
	alias       string
	mcpIdentity string
	transport   string
	command     string
	mcpServers  []runtime.MCPServerConfig
	extraMeta   map[string]string
	resolvedCfg worker.ResolvedSessionConfig
}

func (s *Server) prepareHTTPProviderSession(w http.ResponseWriter, body sessionCreateRequest, providerName, idemKey string) (httpProviderSessionCreatePlan, bool) {
	cfg := s.state.Config()
	if cfg == nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "city config not loaded yet")
		return httpProviderSessionCreatePlan{}, false
	}
	resolved, optMeta, ok := s.resolveHTTPProviderDefinition(w, cfg, body, providerName, idemKey)
	if !ok {
		return httpProviderSessionCreatePlan{}, false
	}
	alias, ok := s.resolveHTTPProviderAlias(w, body.Alias, idemKey)
	if !ok {
		return httpProviderSessionCreatePlan{}, false
	}
	transport, ok := s.resolveHTTPProviderTransport(w, resolved, idemKey)
	if !ok {
		return httpProviderSessionCreatePlan{}, false
	}
	mcpIdentity, ok := s.resolveHTTPProviderMCPIdentity(w, providerName, alias, idemKey)
	if !ok {
		return httpProviderSessionCreatePlan{}, false
	}
	command, mcpServers, extraMeta, ok := s.prepareHTTPProviderRuntime(w, body, resolved, mcpIdentity, transport, idemKey)
	if !ok {
		return httpProviderSessionCreatePlan{}, false
	}
	resolvedCfg, err := resolvedSessionConfigForProvider(resolvedSessionConfigInput{Alias: alias, Template: providerName, Title: providerSessionTitle(body.Title, resolved.Name), Transport: transport, Metadata: extraMeta, Resolved: resolved, Command: command, WorkDir: s.state.CityPath(), MCPServers: mcpServers})
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return httpProviderSessionCreatePlan{}, false
	}
	return httpProviderSessionCreatePlan{resolved: resolved, optMeta: optMeta, template: providerName, title: providerSessionTitle(body.Title, resolved.Name), workDir: s.state.CityPath(), alias: alias, mcpIdentity: mcpIdentity, transport: transport, command: command, mcpServers: mcpServers, extraMeta: extraMeta, resolvedCfg: resolvedCfg}, true
}

func (s *Server) resolveHTTPProviderDefinition(w http.ResponseWriter, cfg *config.City, body sessionCreateRequest, providerName, idemKey string) (*config.ResolvedProvider, map[string]string, bool) {
	resolved, err := config.ResolveProvider(
		&config.Agent{Provider: providerName},
		&cfg.Workspace,
		cfg.Providers,
		exec.LookPath,
	)
	if err != nil {
		s.idem.unreserve(idemKey)
		if errors.Is(err, config.ErrProviderNotInPATH) {
			writeError(w, http.StatusServiceUnavailable, "provider_unavailable", err.Error())
			return nil, nil, false
		}
		if errors.Is(err, config.ErrProviderNotFound) {
			writeError(w, http.StatusNotFound, "provider_not_found", "provider '"+providerName+"' not found")
			return nil, nil, false
		}
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, nil, false
	}
	optMeta, ok := s.resolveHTTPProviderOptions(w, resolved, body.Options, providerName, idemKey)
	if !ok {
		return nil, nil, false
	}
	if !s.validateHTTPProviderAsync(w, body, idemKey) {
		return nil, nil, false
	}
	return resolved, optMeta, true
}

func (s *Server) resolveHTTPProviderOptions(w http.ResponseWriter, resolved *config.ResolvedProvider, options map[string]string, providerName, idemKey string) (map[string]string, bool) {
	if len(options) > 0 && len(resolved.OptionsSchema) == 0 {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusBadRequest, "unknown_option", "provider '"+providerName+"' does not accept options")
		return nil, false
	}
	if len(resolved.OptionsSchema) == 0 {
		return nil, true
	}
	_, optMeta, optErr := config.ResolveOptions(resolved.OptionsSchema, options, resolved.EffectiveDefaults)
	if optErr == nil {
		return optMeta, true
	}
	s.idem.unreserve(idemKey)
	if errors.Is(optErr, config.ErrUnknownOption) {
		writeError(w, http.StatusBadRequest, "unknown_option", optErr.Error())
		return nil, false
	}
	writeError(w, http.StatusBadRequest, "invalid_option_value", optErr.Error())
	return nil, false
}

func (s *Server) validateHTTPProviderAsync(w http.ResponseWriter, body sessionCreateRequest, idemKey string) bool {
	if body.Async && strings.TrimSpace(body.Message) != "" {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusBadRequest, "invalid", "message is not supported with async session creation; create the session, then POST /v0/session/{id}/messages")
		return false
	}
	if body.Async {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusBadRequest, "invalid", "async session creation is only supported for configured agent templates")
		return false
	}
	return true
}

func (s *Server) resolveHTTPProviderAlias(w http.ResponseWriter, requestedAlias, idemKey string) (string, bool) {
	alias, err := session.ValidateAlias(requestedAlias)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return "", false
	}
	return alias, true
}

func (s *Server) resolveHTTPProviderTransport(w http.ResponseWriter, resolved *config.ResolvedProvider, idemKey string) (string, bool) {
	transport, err := providerSessionTransport(resolved, s.state.SessionProvider())
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusServiceUnavailable, "provider_unavailable", err.Error())
		return "", false
	}
	return transport, true
}

func (s *Server) resolveHTTPProviderMCPIdentity(w http.ResponseWriter, providerName, alias, idemKey string) (string, bool) {
	mcpIdentity, err := providerSessionMCPIdentity(providerName, alias)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return "", false
	}
	return mcpIdentity, true
}

func (s *Server) prepareHTTPProviderRuntime(w http.ResponseWriter, body sessionCreateRequest, resolved *config.ResolvedProvider, mcpIdentity, transport, idemKey string) (string, []runtime.MCPServerConfig, map[string]string, bool) {
	launchCommand, err := config.BuildProviderLaunchCommand(s.state.CityPath(), resolved, body.Options, transport)
	if err != nil {
		s.idem.unreserve(idemKey)
		if errors.Is(err, config.ErrUnknownOption) {
			writeError(w, http.StatusBadRequest, "unknown_option", err.Error())
			return "", nil, nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid_option_value", err.Error())
		return "", nil, nil, false
	}
	mcpServers, err := s.providerSessionMCPServers(resolved.Name, mcpIdentity, s.state.CityPath(), transport)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return "", nil, nil, false
	}
	extraMeta := map[string]string{"session_origin": "manual"}
	if transport != "acp" {
		return launchCommand.Command, mcpServers, extraMeta, true
	}
	extraMeta, err = session.WithStoredMCPMetadata(extraMeta, mcpIdentity, mcpServers)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return "", nil, nil, false
	}
	return launchCommand.Command, mcpServers, extraMeta, true
}

func (s *Server) createHTTPProviderSession(w http.ResponseWriter, r *http.Request, store beads.Store, plan httpProviderSessionCreatePlan, idemKey string) (session.Info, bool) {
	handle, err := s.newResolvedWorkerSessionHandle(store, plan.resolvedCfg)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return session.Info{}, false
	}
	info, err := s.createHTTPProviderSessionInfo(r, store, handle, plan.alias)
	if err != nil {
		s.idem.unreserve(idemKey)
		writeSessionManagerError(w, err)
		return session.Info{}, false
	}
	return info, true
}

func (s *Server) createHTTPProviderSessionInfo(r *http.Request, store beads.Store, handle worker.Handle, alias string) (session.Info, error) {
	var info session.Info
	err := session.WithCitySessionAliasLock(s.state.CityPath(), alias, func() error {
		if err := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), alias, ""); err != nil {
			return err
		}
		var createErr error
		info, createErr = handle.Create(r.Context(), worker.CreateModeStarted)
		return createErr
	})
	return info, err
}

func (s *Server) finishHTTPProviderSession(w http.ResponseWriter, r *http.Request, store beads.Store, body sessionCreateRequest, plan httpProviderSessionCreatePlan, idemKey, bodyHash string, info session.Info) {
	// Persist kind, option metadata, and project_id on the bead.
	s.persistSessionMeta(store, info.ID, "provider", body.ProjectID, plan.optMeta)
	if body.Async {
		s.state.Poke()
	}

	// Auto-generate a title from the user's message if no explicit title was provided.
	titleProvider := s.resolveTitleProvider()
	MaybeGenerateTitleAsync(store, info.ID, body.Title, body.Message, titleProvider, info.WorkDir, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "session %s: "+format+"\n", append([]any{info.ID}, args...)...)
	})
	if !s.deliverHTTPProviderInitialMessage(w, r, store, body.Message, info.ID, idemKey) {
		return
	}
	s.writeHTTPProviderSessionResponse(w, store, info, idemKey, bodyHash)
}

func (s *Server) deliverHTTPProviderInitialMessage(w http.ResponseWriter, r *http.Request, store beads.Store, message, sessionID, idemKey string) bool {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return true
	}
	if _, sendErr := s.submitMessageToSession(r.Context(), store, sessionID, msg, session.SubmitIntentDefault); sendErr == nil {
		return true
	} else {
		log.Printf("session %s: initial message delivery failed: %v", sessionID, sendErr)
		rollbackErr := s.rollbackCreatedSession(store, sessionID)
		s.idem.unreserve(idemKey)
		if rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, "message_delivery_failed", fmt.Sprintf("initial message delivery failed: %v (rollback failed: %v)", sendErr, rollbackErr))
			return false
		}
		writeError(w, http.StatusInternalServerError, "message_delivery_failed", fmt.Sprintf("initial message delivery failed: %v", sendErr))
		return false
	}
}

func (s *Server) writeHTTPProviderSessionResponse(w http.ResponseWriter, store beads.Store, info session.Info, idemKey, bodyHash string) {
	resp := sessionToResponse(info, s.state.Config())
	resp.Kind = "provider"
	if catalog, catErr := s.workerSessionCatalog(store); catErr == nil {
		if caps, capErr := catalog.SubmissionCapabilities(info.ID); capErr == nil {
			resp.SubmissionCapabilities = caps
		}
	}
	if handle, handleErr := s.workerHandleForSession(store, info.ID); handleErr == nil {
		s.enrichSessionResponse(&resp, info, s.state.Config(), handle, false, true, true)
	}
	statusCode := http.StatusCreated
	s.idem.storeResponse(idemKey, bodyHash, statusCode, resp)
	writeJSON(w, statusCode, resp)
}

func sessionTemplateOverridesMetadata(options map[string]string, message string) map[string]string {
	allOverrides := make(map[string]string, len(options)+1)
	for k, v := range options {
		allOverrides[k] = v
	}
	if msg := strings.TrimSpace(message); msg != "" {
		allOverrides["initial_message"] = msg
	}
	if len(allOverrides) == 0 {
		return nil
	}
	overridesJSON, err := json.Marshal(allOverrides)
	if err != nil {
		return nil
	}
	return map[string]string{"template_overrides": string(overridesJSON)}
}

func (s *Server) rollbackCreatedSession(store beads.Store, sessionID string) error {
	if store == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if err := s.sessionManager(store).Close(sessionID); err != nil {
		return fmt.Errorf("close created session: %w", err)
	}
	if err := store.Delete(sessionID); err != nil {
		return fmt.Errorf("delete created session bead: %w", err)
	}
	return nil
}

// persistSessionMeta writes option metadata and project_id to the session bead.
func (s *Server) persistSessionMeta(store beads.Store, sessionID, kind, projectID string, optMeta map[string]string) {
	batch := make(map[string]string)
	for k, v := range optMeta {
		batch[k] = v
	}
	if kind != "" && kind != "provider" {
		batch["mc_session_kind"] = kind
	}
	if projectID != "" {
		batch["mc_project_id"] = projectID
	}
	if len(batch) > 0 {
		if err := store.SetMetadataBatch(sessionID, batch); err != nil {
			log.Printf("persistSessionMeta: session %s: %v", sessionID, err)
		}
	}
}
