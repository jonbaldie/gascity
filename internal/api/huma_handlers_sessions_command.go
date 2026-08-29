package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/worker"
)

// Command-side session handlers (create, patch, submit, message, stop, kill,
// respond, suspend, close, wake, rename). Split out of huma_handlers_sessions.go
// to isolate mutation logic from reads and streaming.

func (s *Server) humaHandleSessionCreate(ctx context.Context, input *SessionCreateInput) (*SessionCreateOutput, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	body := input.Body
	if err := validateSessionCreateBody(body); err != nil {
		return nil, err
	}
	if body.Kind == "provider" {
		return s.humaCreateProviderSession(ctx, store, body, body.Name)
	}
	return s.humaCreateAgentSession(ctx, store, body)
}

func validateSessionCreateBody(body sessionCreateBody) error {
	if body.LegacySessionName != nil {
		return huma.Error400BadRequest("session_name is no longer accepted; use alias")
	}
	if body.Name == "" {
		return huma.Error400BadRequest("name is required")
	}
	if body.Kind != "agent" && body.Kind != "provider" {
		return huma.Error400BadRequest("kind must be 'agent' or 'provider'")
	}
	return nil
}

func (s *Server) humaCreateAgentSession(ctx context.Context, store beads.Store, body sessionCreateBody) (*SessionCreateOutput, error) {
	plan, err := s.prepareAgentSession(body)
	if err != nil {
		return nil, err
	}
	info, err := s.createAgentSession(ctx, store, plan)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	s.persistSessionMeta(store, info.ID, "agent", body.ProjectID, nil)
	s.state.Poke()
	MaybeGenerateTitleAsync(store, info.ID, body.Title, body.Message, s.resolveTitleProvider(), info.WorkDir, sessionTitleLogger(info.ID))
	return s.agentSessionCreateResponse(store, info)
}

type agentSessionPlan struct {
	resolved                *config.ResolvedProvider
	template, title         string
	alias, explicitName     string
	identity, workDir       string
	transport, command      string
	mcpServers              []runtime.MCPServerConfig
	extraMeta               map[string]string
	reservationIDs          []string
	reserveConcreteIdentity bool
}

func (s *Server) prepareAgentSession(body sessionCreateBody) (agentSessionPlan, error) {
	resolved, transport, template, _, err := s.resolveAgentSessionProvider(body.Name, body.Options)
	if err != nil {
		return agentSessionPlan{}, err
	}
	alias, err := session.ValidateAlias(body.Alias)
	if err != nil {
		return agentSessionPlan{}, humaSessionManagerError(err)
	}
	createCtx, err := s.resolveAgentSessionIdentity(template, alias)
	if err != nil {
		return agentSessionPlan{}, err
	}
	launchCommand, err := config.BuildProviderLaunchCommandWithoutOptions(s.state.CityPath(), resolved, transport)
	if err != nil {
		return agentSessionPlan{}, huma.Error500InternalServerError(err.Error())
	}
	mcpServers, err := s.sessionMCPServers(template, resolved.Name, createCtx.Identity, createCtx.WorkDir, transport, "agent")
	if err != nil {
		return agentSessionPlan{}, huma.Error500InternalServerError(err.Error())
	}
	reservationIDs := []string{createCtx.Alias, createCtx.ExplicitName}
	reserveConcrete := createCtx.Agent.SupportsMultipleSessions() && strings.TrimSpace(createCtx.Identity) != ""
	if reserveConcrete {
		reservationIDs = append(reservationIDs, createCtx.Identity)
	}
	return agentSessionPlan{
		resolved: resolved, template: template, title: providerSessionTitle(body.Title, template),
		alias: createCtx.Alias, explicitName: createCtx.ExplicitName, identity: createCtx.Identity,
		workDir: createCtx.WorkDir, transport: transport, command: launchCommand.Command,
		mcpServers: mcpServers, extraMeta: sessionTemplateOverridesMetadata(body.Options, body.Message),
		reservationIDs: reservationIDs, reserveConcreteIdentity: reserveConcrete,
	}, nil
}

func (s *Server) resolveAgentSessionProvider(name string, options map[string]string) (*config.ResolvedProvider, string, string, string, error) {
	resolved, workDir, transport, template, err := s.resolveSessionTemplateWithBareNameFallback(name)
	if err != nil {
		if errors.Is(err, errSessionTemplateNotFound) {
			return nil, "", "", "", huma.Error404NotFound("agent '" + name + "' not found")
		}
		return nil, "", "", "", huma.Error500InternalServerError(err.Error())
	}
	transport, err = validateSessionTransport(resolved, transport, s.state.SessionProvider())
	if err != nil {
		return nil, "", "", "", huma.Error503ServiceUnavailable(err.Error())
	}
	if err := validateAgentSessionOptions(resolved, name, options); err != nil {
		return nil, "", "", "", err
	}
	return resolved, transport, template, workDir, nil
}

func (s *Server) resolveAgentSessionIdentity(template, alias string) (agentCreateContext, error) {
	if s.state.Config() == nil {
		return agentCreateContext{}, huma.Error500InternalServerError("no city config loaded")
	}
	createCtx, err := s.resolveAgentCreateContext(template, alias)
	if err != nil {
		return agentCreateContext{}, huma.Error500InternalServerError(err.Error())
	}
	return createCtx, nil
}

func validateAgentSessionOptions(resolved *config.ResolvedProvider, name string, options map[string]string) error {
	if len(options) == 0 {
		return nil
	}
	if len(resolved.OptionsSchema) == 0 {
		return huma.Error400BadRequest("agent '" + name + "' does not accept options")
	}
	if _, err := config.ResolveExplicitOptions(resolved.OptionsSchema, options); err != nil {
		return huma.Error400BadRequest(err.Error())
	}
	return nil
}

func (s *Server) createAgentSession(ctx context.Context, store beads.Store, plan agentSessionPlan) (session.Info, error) {
	var info session.Info
	err := session.WithCitySessionIdentifierLocks(s.state.CityPath(), plan.reservationIDs, func() error {
		return s.createAgentSessionLocked(ctx, store, &plan, &info)
	})
	return info, err
}

func (s *Server) createAgentSessionLocked(ctx context.Context, store beads.Store, plan *agentSessionPlan, info *session.Info) error {
	if err := checkAgentSessionAvailability(store, s.state.Config(), plan); err != nil {
		return err
	}
	if err := prepareAgentSessionMetadata(plan); err != nil {
		return err
	}
	resolvedCfg, err := resolvedSessionConfigForProvider(resolvedSessionConfigInput{Alias: plan.alias, ExplicitName: plan.explicitName, Template: plan.template, Title: plan.title, Transport: plan.transport, Metadata: plan.extraMeta, Resolved: plan.resolved, Command: plan.command, WorkDir: plan.workDir, MCPServers: plan.mcpServers})
	if err != nil {
		return err
	}
	handle, err := s.newResolvedWorkerSessionHandle(store, resolvedCfg)
	if err != nil {
		return err
	}
	created, err := handle.Create(ctx, worker.CreateModeDeferred)
	*info = created
	return err
}

func checkAgentSessionAvailability(store beads.Store, cfg *config.City, plan *agentSessionPlan) error {
	if err := session.EnsureAliasAvailableWithConfig(store, cfg, plan.alias, ""); err != nil {
		return err
	}
	if plan.reserveConcreteIdentity && plan.identity != plan.alias {
		if err := session.EnsureAliasAvailableWithConfig(store, cfg, plan.identity, ""); err != nil {
			return err
		}
	}
	return session.EnsureSessionNameAvailableWithConfig(store, cfg, plan.explicitName, "")
}

func prepareAgentSessionMetadata(plan *agentSessionPlan) error {
	if plan.extraMeta == nil {
		plan.extraMeta = make(map[string]string)
	}
	plan.extraMeta["agent_name"] = plan.identity
	plan.extraMeta["session_origin"] = "manual"
	if plan.transport != "acp" {
		return nil
	}
	metadata, err := session.WithStoredMCPMetadata(plan.extraMeta, plan.identity, plan.mcpServers)
	plan.extraMeta = metadata
	return err
}

func (s *Server) agentSessionCreateResponse(store beads.Store, info session.Info) (*SessionCreateOutput, error) {
	resp := sessionToResponse(info, s.state.Config())
	resp.Kind = "agent"
	if caps, err := s.sessionManager(store).SubmissionCapabilities(info.ID); err == nil {
		resp.SubmissionCapabilities = caps
	}
	s.enrichSessionResponse(&resp, info, s.state.Config(), s.state.SessionProvider(), false, true, true)
	return &SessionCreateOutput{Status: http.StatusAccepted, Body: resp}, nil
}

// humaCreateProviderSession handles the "provider" kind session creation.

func (s *Server) humaCreateProviderSession(ctx context.Context, store beads.Store, body sessionCreateBody, providerName string) (*SessionCreateOutput, error) {
	plan, err := s.prepareProviderSession(body, providerName)
	if err != nil {
		return nil, err
	}
	info, err := s.createProviderSessionFromPlan(ctx, store, plan)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	s.persistSessionMeta(store, info.ID, "provider", body.ProjectID, plan.optMeta)
	MaybeGenerateTitleAsync(store, info.ID, body.Title, body.Message, s.resolveTitleProvider(), info.WorkDir, sessionTitleLogger(info.ID))
	if err := s.deliverProviderInitialMessage(ctx, store, info.ID, body.Message); err != nil {
		return nil, err
	}
	return s.providerSessionCreateResponse(store, info)
}

type providerSessionPlan struct {
	resolved    *config.ResolvedProvider
	template    string
	title       string
	workDir     string
	alias       string
	mcpIdentity string
	transport   string
	command     string
	mcpServers  []runtime.MCPServerConfig
	resume      session.ProviderResume
	extraMeta   map[string]string
	optMeta     map[string]string
	hints       runtime.Config
}

func (s *Server) prepareProviderSession(body sessionCreateBody, providerName string) (providerSessionPlan, error) {
	cfg := s.state.Config()
	if cfg == nil {
		return providerSessionPlan{}, huma.Error503ServiceUnavailable("city config not loaded yet")
	}
	resolved, optMeta, err := prepareProviderSessionDefinition(cfg, body, providerName)
	if err != nil {
		return providerSessionPlan{}, err
	}

	alias, err := session.ValidateAlias(body.Alias)
	if err != nil {
		return providerSessionPlan{}, humaSessionManagerError(err)
	}
	transport, err := providerSessionTransport(resolved, s.state.SessionProvider())
	if err != nil {
		return providerSessionPlan{}, huma.Error503ServiceUnavailable(err.Error())
	}
	mcpIdentity, err := providerSessionMCPIdentity(resolved.Name, alias)
	if err != nil {
		return providerSessionPlan{}, huma.Error500InternalServerError(err.Error())
	}
	command, mcpServers, extraMeta, err := s.prepareProviderSessionRuntime(body, resolved, mcpIdentity, transport)
	if err != nil {
		return providerSessionPlan{}, err
	}
	return providerSessionPlan{
		resolved: resolved, template: providerName, title: providerSessionTitle(body.Title, resolved.Name),
		workDir: s.state.CityPath(), alias: alias, mcpIdentity: mcpIdentity, transport: transport,
		command: command, mcpServers: mcpServers,
		resume:    session.ProviderResume{ResumeFlag: resolved.ResumeFlag, ResumeStyle: resolved.ResumeStyle, ResumeCommand: resolved.ResumeCommand, SessionIDFlag: resolved.SessionIDFlag},
		extraMeta: extraMeta, optMeta: optMeta, hints: sessionCreateHints(resolved, mcpServers),
	}, nil
}

func prepareProviderSessionDefinition(cfg *config.City, body sessionCreateBody, providerName string) (*config.ResolvedProvider, map[string]string, error) {
	resolved, err := resolveProviderSessionConfig(cfg, providerName)
	if err != nil {
		return nil, nil, err
	}
	optMeta, err := resolveProviderSessionOptions(resolved, body.Options, providerName)
	if err != nil {
		return nil, nil, err
	}
	if err := validateProviderSessionAsync(body); err != nil {
		return nil, nil, err
	}
	return resolved, optMeta, nil
}

func (s *Server) prepareProviderSessionRuntime(body sessionCreateBody, resolved *config.ResolvedProvider, identity, transport string) (string, []runtime.MCPServerConfig, map[string]string, error) {
	launchCommand, err := config.BuildProviderLaunchCommand(s.state.CityPath(), resolved, body.Options, transport)
	if err != nil {
		return "", nil, nil, huma.Error400BadRequest(err.Error())
	}
	mcpServers, err := s.providerSessionMCPServers(resolved.Name, identity, s.state.CityPath(), transport)
	if err != nil {
		return "", nil, nil, huma.Error500InternalServerError(err.Error())
	}
	extraMeta := map[string]string{"session_origin": "manual"}
	if transport != "acp" {
		return launchCommand.Command, mcpServers, extraMeta, nil
	}
	extraMeta, err = session.WithStoredMCPMetadata(extraMeta, identity, mcpServers)
	if err != nil {
		return "", nil, nil, huma.Error500InternalServerError(err.Error())
	}
	return launchCommand.Command, mcpServers, extraMeta, nil
}

func resolveProviderSessionConfig(cfg *config.City, providerName string) (*config.ResolvedProvider, error) {
	resolved, err := config.ResolveProvider(&config.Agent{Provider: providerName}, &cfg.Workspace, cfg.Providers, exec.LookPath)
	if err == nil {
		return resolved, nil
	}
	if errors.Is(err, config.ErrProviderNotInPATH) {
		return nil, huma.Error503ServiceUnavailable(err.Error())
	}
	if errors.Is(err, config.ErrProviderNotFound) {
		return nil, huma.Error404NotFound("provider '" + providerName + "' not found")
	}
	return nil, huma.Error500InternalServerError(err.Error())
}

func resolveProviderSessionOptions(resolved *config.ResolvedProvider, options map[string]string, providerName string) (map[string]string, error) {
	if len(options) > 0 && len(resolved.OptionsSchema) == 0 {
		return nil, huma.Error400BadRequest("provider '" + providerName + "' does not accept options")
	}
	if len(resolved.OptionsSchema) == 0 {
		return nil, nil
	}
	_, metadata, err := config.ResolveOptions(resolved.OptionsSchema, options, resolved.EffectiveDefaults)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	return metadata, nil
}

func validateProviderSessionAsync(body sessionCreateBody) error {
	if body.Async && strings.TrimSpace(body.Message) != "" {
		return huma.Error400BadRequest("message is not supported with async session creation; create the session, then POST /v0/session/{id}/messages")
	}
	if body.Async {
		return huma.Error400BadRequest("async session creation is only supported for configured agent templates")
	}
	return nil
}

func providerSessionTitle(title, providerName string) string {
	if title != "" {
		return title
	}
	return providerName
}

func (s *Server) createProviderSessionFromPlan(ctx context.Context, store beads.Store, plan providerSessionPlan) (session.Info, error) {
	var info session.Info
	err := session.WithCitySessionAliasLock(s.state.CityPath(), plan.alias, func() error {
		if aliasErr := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), plan.alias, ""); aliasErr != nil {
			return aliasErr
		}
		var createErr error
		info, createErr = s.sessionManager(store).CreateAliasedNamedWithTransportAndMetadata(ctx, session.CreateRequest{
			Alias: plan.alias, Template: plan.template, Title: plan.title, Command: plan.command,
			WorkDir: plan.workDir, Provider: plan.resolved.Name, Transport: plan.transport,
			Env: plan.resolved.Env, Resume: plan.resume, Hints: plan.hints, ExtraMeta: plan.extraMeta,
		})
		return createErr
	})
	return info, err
}

func sessionTitleLogger(id string) func(string, ...any) {
	return func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "session %s: "+format+"\n", append([]any{id}, args...)...)
	}
}

func (s *Server) deliverProviderInitialMessage(ctx context.Context, store beads.Store, id, message string) error {
	if strings.TrimSpace(message) == "" {
		return nil
	}
	if _, err := s.submitMessageToSession(ctx, store, id, strings.TrimSpace(message), session.SubmitIntentDefault); err != nil {
		log.Printf("session %s: initial message delivery failed: %v", id, err)
		if rollbackErr := s.rollbackCreatedSession(store, id); rollbackErr != nil {
			return huma.Error500InternalServerError(fmt.Sprintf("initial message delivery failed: %v (rollback failed: %v)", err, rollbackErr))
		}
		return huma.Error500InternalServerError(fmt.Sprintf("initial message delivery failed: %v", err))
	}
	return nil
}

func (s *Server) providerSessionCreateResponse(store beads.Store, info session.Info) (*SessionCreateOutput, error) {
	resp := sessionToResponse(info, s.state.Config())
	resp.Kind = "provider"
	if caps, err := s.sessionManager(store).SubmissionCapabilities(info.ID); err == nil {
		resp.SubmissionCapabilities = caps
	}
	s.enrichSessionResponse(&resp, info, s.state.Config(), s.state.SessionProvider(), false, true, true)
	return &SessionCreateOutput{Status: http.StatusCreated, Body: resp}, nil
}

// --- Session Transcript ---

// sessionTranscriptGetResponse is the union of conversation/text and raw
// transcript response shapes. When Format is "conversation" or "text",
// Turns is populated. When Format is "raw", Messages carries pre-decoded
// provider-native frames as generic JSON values. The spec describes the
// items as arbitrary JSON (any) — clients interpret shapes based on the
// session's provider.
type sessionTranscriptGetResponse struct {
	ID         string                     `json:"id"`
	Template   string                     `json:"template"`
	Provider   string                     `json:"provider" doc:"Producing provider identifier (claude, codex, gemini, open-code, etc.). Consumers use this to dispatch per-provider frame parsing."`
	Format     string                     `json:"format" doc:"conversation, text, or raw."`
	Turns      []outputTurn               `json:"turns,omitempty" doc:"Populated for conversation/text formats."`
	Messages   []SessionRawMessageFrame   `json:"messages,omitempty" doc:"Populated for raw format; provider-native frames emitted verbatim as the provider wrote them."`
	Pagination *sessionlog.PaginationInfo `json:"pagination,omitempty"`
}

// humaHandleSessionTranscript is the Huma-typed handler for GET /v0/session/{id}/transcript.

func (s *Server) humaHandleSessionPatch(_ context.Context, input *SessionPatchInput) (*IndexOutput[sessionResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, b, err := s.loadSessionPatch(store, input)
	if err != nil {
		return nil, err
	}
	session.RepairEmptyType(store, &b)

	mgr := s.sessionManager(store)
	if err := s.updateSessionPresentation(store, mgr, id, b, input.Body.Title, input.Body.Alias); err != nil {
		if errors.Is(err, errControllerManagedAlias) {
			return nil, huma.Error403Forbidden("forbidden: alias is controller-managed for this session")
		}
		return nil, humaSessionManagerError(err)
	}

	info, err := mgr.Get(id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	updated, _ := store.Get(id)
	presp := sessionResponseWithReason(info, &updated, s.state.Config(), strings.TrimSpace(s.state.CityPath()) != "")
	return &IndexOutput[sessionResponse]{
		Index: s.latestIndex(),
		Body:  presp,
	}, nil
}

func (s *Server) loadSessionPatch(store beads.Store, input *SessionPatchInput) (string, beads.Bead, error) {
	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return "", beads.Bead{}, humaResolveError(err)
	}
	if input.Body.Title == nil && input.Body.Alias == nil {
		return "", beads.Bead{}, huma.Error422UnprocessableEntity("at least one of 'title' or 'alias' is required")
	}
	bead, err := store.Get(id)
	if err != nil {
		return "", beads.Bead{}, humaStoreError(err)
	}
	if !session.IsSessionBeadOrRepairable(bead) {
		return "", beads.Bead{}, huma.Error400BadRequest(id + " is not a session")
	}
	return id, bead, nil
}

var errControllerManagedAlias = errors.New("controller-managed alias")

func (s *Server) updateSessionPresentation(store beads.Store, mgr *session.Manager, id string, bead beads.Bead, title, alias *string) error {
	update := func() error { return mgr.UpdatePresentation(id, title, alias) }
	if alias == nil {
		return update()
	}
	if strings.TrimSpace(bead.Metadata["agent_name"]) != "" {
		return errControllerManagedAlias
	}
	return session.WithCitySessionAliasLock(s.state.CityPath(), *alias, func() error {
		if err := session.EnsureAliasAvailableWithConfig(store, s.state.Config(), *alias, id); err != nil {
			return err
		}
		return update()
	})
}

// --- Session Submit ---

// humaHandleSessionSubmit is the Huma-typed handler for POST /v0/session/{id}/submit.

func (s *Server) humaHandleSessionSubmit(ctx context.Context, input *SessionSubmitInput) (*SessionSubmitOutput, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	// Huma validates Body.Message (minLength:1) and Body.Intent (enum).
	// Handler-side guards are redundant; keep only the default-intent fill.
	intent := input.Body.Intent
	if intent == "" {
		intent = session.SubmitIntentDefault
	}

	id, err := s.resolveSessionIDMaterializingNamedWithContext(ctx, store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	outcome, err := s.submitMessageToSession(ctx, store, id, input.Body.Message, intent)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}

	out := &SessionSubmitOutput{}
	out.Body.Status = "accepted"
	out.Body.ID = id
	out.Body.Queued = outcome.Queued
	out.Body.Intent = string(intent)
	return out, nil
}

// --- Session Messages ---

// humaHandleSessionMessage is the Huma-typed handler for POST /v0/session/{id}/messages.

func (s *Server) humaHandleSessionMessage(ctx context.Context, input *SessionMessageInput) (*SessionMessageOutput, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	// Huma validates Body.Message (minLength:1); no handler guard needed.
	id, err := s.resolveSessionIDMaterializingNamedWithContext(ctx, store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	if err := s.sendUserMessageToSession(ctx, store, id, input.Body.Message); err != nil {
		return nil, humaSessionManagerError(err)
	}

	out := &SessionMessageOutput{}
	out.Body.Status = "accepted"
	out.Body.ID = id
	return out, nil
}

// --- Session Stop ---

// humaHandleSessionStop is the Huma-typed handler for POST /v0/session/{id}/stop.

func (s *Server) humaHandleSessionStop(_ context.Context, input *SessionIDInput) (*OKWithIDResponse, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	mgr := s.sessionManager(store)
	if err := mgr.StopTurn(id); err != nil {
		return nil, humaSessionManagerError(err)
	}
	out := &OKWithIDResponse{}
	out.Body.Status = "ok"
	out.Body.ID = id
	return out, nil
}

// --- Session Kill ---

// humaHandleSessionKill is the Huma-typed handler for POST /v0/session/{id}/kill.

func (s *Server) humaHandleSessionKill(_ context.Context, input *SessionIDInput) (*OKWithIDResponse, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	mgr := s.sessionManager(store)
	if err := mgr.Kill(id); err != nil {
		return nil, humaSessionManagerError(err)
	}
	out := &OKWithIDResponse{}
	out.Body.Status = "ok"
	out.Body.ID = id
	return out, nil
}

// --- Session Respond ---

// humaHandleSessionRespond is the Huma-typed handler for POST /v0/session/{id}/respond.

func (s *Server) humaHandleSessionRespond(_ context.Context, input *SessionRespondInput) (*SessionRespondOutput, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	// Huma validates Body.Action (minLength:1); no handler guard needed.
	mgr := s.sessionManager(store)
	if err := mgr.Respond(id, runtime.InteractionResponse{
		RequestID: input.Body.RequestID,
		Action:    input.Body.Action,
		Text:      input.Body.Text,
		Metadata:  input.Body.Metadata,
	}); err != nil {
		return nil, humaSessionManagerError(err)
	}

	out := &SessionRespondOutput{}
	out.Body.Status = "accepted"
	out.Body.ID = id
	return out, nil
}

// --- Session Suspend ---

// humaHandleSessionSuspend is the Huma-typed handler for POST /v0/session/{id}/suspend.

func (s *Server) humaHandleSessionSuspend(ctx context.Context, input *SessionIDInput) (*OKResponse, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}
	mgr := s.sessionManager(store)

	id, err := s.resolveSessionIDMaterializingNamedWithContext(ctx, store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}
	if err := mgr.Suspend(id); err != nil {
		return nil, humaSessionManagerError(err)
	}
	out := &OKResponse{}
	out.Body.Status = "ok"
	return out, nil
}

// --- Session Close ---

// humaHandleSessionClose is the Huma-typed handler for POST /v0/session/{id}/close.

func (s *Server) humaHandleSessionClose(_ context.Context, input *SessionCloseInput) (*OKResponse, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}
	mgr := s.sessionManager(store)

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	if s.isAlwaysOnNamedSession(store, id) {
		return nil, huma.Error409Conflict("configured always-on named sessions cannot be closed while config-managed")
	}
	nudgeIDs, err := session.WaitNudgeIDs(store, id)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	if err := mgr.Close(id); err != nil {
		return nil, humaSessionManagerError(err)
	}
	if err := withdrawQueuedWaitNudges(store, s.state.CityPath(), nudgeIDs); err != nil {
		log.Printf("gc api: withdrawing queued wait nudges after close %s: %v", id, err)
	}

	// Optional: permanently delete the bead after closing.
	if err := deleteClosedSession(store, id, input.Delete); err != nil {
		return nil, err
	}

	out := &OKResponse{}
	out.Body.Status = "ok"
	return out, nil
}

func (s *Server) isAlwaysOnNamedSession(store beads.Store, id string) bool {
	bead, err := store.Get(id)
	if err != nil {
		return false
	}
	return strings.TrimSpace(bead.Metadata[apiNamedSessionMetadataKey]) == "true" &&
		strings.TrimSpace(bead.Metadata[apiNamedSessionModeKey]) == "always" &&
		strings.Contains(strings.TrimSpace(bead.Metadata[apiNamedSessionIdentityKey]), "/")
}

func deleteClosedSession(store beads.Store, id string, deleteBead bool) error {
	if !deleteBead {
		return nil
	}
	if err := store.Delete(id); err != nil {
		log.Printf("gc api: deleting bead after close %s: %v", id, err)
		return huma.Error500InternalServerError("closed but delete failed: " + err.Error())
	}
	return nil
}

// --- Session Wake ---

// humaHandleSessionWake is the Huma-typed handler for POST /v0/session/{id}/wake.

func (s *Server) humaHandleSessionWake(ctx context.Context, input *SessionIDInput) (*OKWithIDResponse, error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDMaterializingNamedWithContext(ctx, store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	b, err := wakeSessionBead(store, id)
	if err != nil {
		return nil, err
	}

	nudgeIDs, err := session.WakeSession(store, b, time.Now().UTC())
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	if err := withdrawQueuedWaitNudges(store, s.state.CityPath(), nudgeIDs); err != nil {
		log.Printf("gc api: withdrawing queued wait nudges after wake %s: %v", id, err)
	}
	sessionName := b.Metadata["session_name"]
	if sessionName != "" {
		s.state.ClearCrashHistory(sessionName)
	}

	out := &OKWithIDResponse{}
	out.Body.Status = "ok"
	out.Body.ID = id
	return out, nil
}

func wakeSessionBead(store beads.Store, id string) (beads.Bead, error) {
	bead, err := store.Get(id)
	if err != nil {
		return beads.Bead{}, humaStoreError(err)
	}
	if !session.IsSessionBeadOrRepairable(bead) {
		return beads.Bead{}, huma.Error400BadRequest(id + " is not a session")
	}
	session.RepairEmptyType(store, &bead)
	if bead.Status == "closed" {
		return beads.Bead{}, huma.Error409Conflict("session " + id + " is closed")
	}
	return bead, nil
}

// --- Session Rename ---

// humaHandleSessionRename is the Huma-typed handler for POST /v0/session/{id}/rename.

func (s *Server) humaHandleSessionRename(_ context.Context, input *SessionRenameInput) (*IndexOutput[sessionResponse], error) {
	store := s.state.CityBeadStore()
	if store == nil {
		return nil, huma.Error503ServiceUnavailable("no bead store configured")
	}

	id, err := s.resolveSessionIDWithConfig(store, input.ID)
	if err != nil {
		return nil, humaResolveError(err)
	}

	// Huma validates Body.Title (minLength:1); no handler guard needed.
	b, err := store.Get(id)
	if err != nil {
		return nil, humaStoreError(err)
	}
	if !session.IsSessionBeadOrRepairable(b) {
		return nil, huma.Error400BadRequest(id + " is not a session")
	}
	session.RepairEmptyType(store, &b)

	mgr := s.sessionManager(store)
	if err := mgr.Rename(id, input.Body.Title); err != nil {
		return nil, humaSessionManagerError(err)
	}

	info, err := mgr.Get(id)
	if err != nil {
		return nil, humaSessionManagerError(err)
	}
	updated, _ := store.Get(id)
	rresp := sessionResponseWithReason(info, &updated, s.state.Config(), strings.TrimSpace(s.state.CityPath()) != "")
	return &IndexOutput[sessionResponse]{
		Index: s.latestIndex(),
		Body:  rresp,
	}, nil
}

// --- Session Agent List ---

// sessionAgentListResponse is the response for GET /v0/session/{id}/agents.
type sessionAgentListResponse struct {
	Agents []sessionlog.AgentMapping `json:"agents"`
}

// sessionAgentGetResponse is the response for GET /v0/session/{id}/agents/{agentId}.
// Messages carries pre-decoded provider-native transcript frames as
// generic JSON values (arbitrary JSON per spec). Same pattern as
// sessionTranscriptGetResponse.Messages.
type sessionAgentGetResponse struct {
	Messages []any                  `json:"messages"`
	Status   sessionlog.AgentStatus `json:"status,omitempty"`
}

// humaHandleSessionAgentList is the Huma-typed handler for GET /v0/session/{id}/agents.
