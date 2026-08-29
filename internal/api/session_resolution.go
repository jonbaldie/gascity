package api

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
	"github.com/gastownhall/gascity/internal/worker"
)

const (
	apiTemplateTargetPrefix    = "template:"
	apiNamedSessionMetadataKey = session.NamedSessionMetadataKey
	apiNamedSessionIdentityKey = session.NamedSessionIdentityMetadata
	apiNamedSessionModeKey     = session.NamedSessionModeMetadata
)

var (
	errConfiguredNamedSessionConflict = errors.New("configured named session conflict")
	errSessionTargetRejectedByConfig  = errors.New("session target rejected by config")
)

type apiSessionTargetNotFoundError struct {
	identifier       string
	rejectedByConfig bool
	cause            error
}

func (e apiSessionTargetNotFoundError) Error() string {
	return fmt.Sprintf("%v: %q", e.cause, e.identifier)
}

func (e apiSessionTargetNotFoundError) Is(target error) bool {
	return target == e.cause || (e.rejectedByConfig && target == errSessionTargetRejectedByConfig)
}

func (e apiSessionTargetNotFoundError) Unwrap() error {
	return e.cause
}

func apiSessionTargetNotFound(identifier string) error {
	return apiSessionTargetNotFoundError{identifier: identifier, cause: session.ErrSessionNotFound}
}

func apiSessionTargetRejectedByConfig(identifier string) error {
	return apiSessionTargetNotFoundError{identifier: identifier, rejectedByConfig: true, cause: session.ErrSessionNotFound}
}

type apiSessionResolveOptions struct {
	allowClosed bool
	materialize bool
}

type apiNamedSessionSpec = session.NamedSessionSpec

func apiResolvedProviderFamilyMetadata(resolved *config.ResolvedProvider) string {
	if resolved == nil {
		return ""
	}
	name := strings.TrimSpace(resolved.Name)
	if family := strings.TrimSpace(resolved.BuiltinAncestor); family != "" && family != name {
		return family
	}
	return ""
}

func apiNormalizeSessionTarget(target string) string {
	return session.NormalizeNamedSessionTarget(target)
}

func apiCityName(cfg *config.City, cityPath string) string {
	return config.EffectiveCityName(cfg, filepath.Base(cityPath))
}

func apiIsNamedSessionBead(b beads.Bead) bool {
	return session.IsNamedSessionBead(b)
}

func apiNamedSessionIdentity(b beads.Bead) string {
	return session.NamedSessionIdentity(b)
}

func apiNamedSessionContinuityEligible(b beads.Bead) bool {
	return session.NamedSessionContinuityEligible(b)
}

func apiNamedSessionRigContext(cfg *config.City, target string) (string, int) {
	rigMatches := map[string]bool{}
	for i := range cfg.NamedSessions {
		ns := &cfg.NamedSessions[i]
		if ns == nil {
			continue
		}
		name := strings.TrimSpace(ns.Name)
		if name == "" {
			name = strings.TrimSpace(ns.Template)
		}
		if name == target {
			rigMatches[strings.TrimSpace(ns.Dir)] = true
		}
	}
	if len(rigMatches) != 1 {
		return "", len(rigMatches)
	}
	for rig := range rigMatches {
		return rig, 1
	}
	return "", 0
}

func (s *Server) findNamedSessionSpecForTarget(_ beads.Store, target string) (apiNamedSessionSpec, bool, error) {
	cfg := s.state.Config()
	target = apiNormalizeSessionTarget(target)
	if cfg == nil || target == "" {
		return apiNamedSessionSpec{}, false, nil
	}
	cityName := apiCityName(cfg, s.state.CityPath())
	spec, ok, err := session.FindNamedSessionSpecForTarget(cfg, cityName, target, "")
	if err != nil || ok || strings.Contains(target, "/") {
		return spec, ok, err
	}
	rigContext, rigCount := apiNamedSessionRigContext(cfg, target)
	switch rigCount {
	case 0:
		return apiNamedSessionSpec{}, false, nil
	case 1:
		return session.FindNamedSessionSpecForTarget(cfg, cityName, target, rigContext)
	default:
		return apiNamedSessionSpec{}, false, fmt.Errorf("%w: %q matches multiple configured named sessions", session.ErrAmbiguous, target)
	}
}

func (s *Server) findCanonicalNamedSession(store beads.Store, spec apiNamedSessionSpec) (beads.Bead, bool, error) {
	if store == nil {
		return beads.Bead{}, false, nil
	}
	candidates, err := session.NamedSessionResolutionCandidates(store, spec)
	if err != nil {
		return beads.Bead{}, false, fmt.Errorf("listing named session candidates: %w", err)
	}
	bead, ok := session.FindCanonicalNamedSessionBead(candidates, spec)
	return bead, ok, nil
}

func (s *Server) retireContinuityIneligibleNamedSessionIdentifiers(store beads.Store, spec apiNamedSessionSpec) ([]beads.Bead, error) {
	if store == nil {
		return nil, nil
	}
	all, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{
		session.NamedSessionIdentityMetadata: spec.Identity,
	})
	if err != nil {
		return nil, fmt.Errorf("listing named session candidates: %w", err)
	}
	retired := make([]beads.Bead, 0)
	now := time.Now().UTC()
	for _, b := range all {
		wasRetired, err := s.retireContinuityIneligibleNamedSession(store, spec, b, now)
		if err != nil {
			return nil, err
		}
		if wasRetired {
			retired = append(retired, b)
		}
	}
	return retired, nil
}

func (s *Server) retireContinuityIneligibleNamedSession(store beads.Store, spec apiNamedSessionSpec, b beads.Bead, now time.Time) (bool, error) {
	if !apiContinuityRetirementCandidate(spec, b) {
		return false, nil
	}
	if session.LifecycleIdentityReleased(b.Status, b.Metadata) {
		return true, nil
	}
	s.killContinuityIneligibleSession(store, b)
	patch := session.RetireNamedSessionPatch(now, "continuity-ineligible-replacement", spec.Identity)
	patch["alias_history"] = ""
	if err := store.SetMetadataBatch(b.ID, patch); err != nil {
		return false, fmt.Errorf("retiring continuity-ineligible named session identifiers on %s: %w", b.ID, err)
	}
	return true, nil
}

func apiContinuityRetirementCandidate(spec apiNamedSessionSpec, b beads.Bead) bool {
	if b.Status == "closed" {
		return false
	}
	if !apiIsNamedSessionBead(b) {
		return false
	}
	if apiNamedSessionIdentity(b) != spec.Identity {
		return false
	}
	return !apiNamedSessionContinuityEligible(b)
}

func (s *Server) killContinuityIneligibleSession(store beads.Store, b beads.Bead) {
	if strings.TrimSpace(b.Metadata["session_name"]) == "" || s.state.SessionProvider() == nil {
		return
	}
	handle, err := s.workerHandleForSession(store, b.ID)
	if err != nil {
		return
	}
	_ = handle.Kill(context.Background())
}

func (s *Server) reassignContinuityIneligibleNamedSessionState(ctx context.Context, store beads.Store, retired []beads.Bead, replacementID string) error {
	if store == nil || strings.TrimSpace(replacementID) == "" {
		return nil
	}
	now := time.Now().UTC()
	for _, b := range retired {
		if err := reassignOpenWorkAssignedToSession(store, b.ID, replacementID); err != nil {
			return err
		}
		if err := session.ReassignWaits(store, b.ID, replacementID); err != nil {
			return fmt.Errorf("reassign waits from retired session %s to %s: %w", b.ID, replacementID, err)
		}
		if err := extmsg.ReassignSessionBindings(ctx, store, b.ID, replacementID, now); err != nil {
			return fmt.Errorf("reassign external message bindings from retired session %s to %s: %w", b.ID, replacementID, err)
		}
	}
	return nil
}

func reassignOpenWorkAssignedToSession(store beads.Store, oldID, newID string) error {
	if store == nil || strings.TrimSpace(oldID) == "" || strings.TrimSpace(newID) == "" {
		return nil
	}
	for _, status := range []string{"open", "in_progress"} {
		work, err := store.List(beads.ListQuery{Assignee: oldID, Status: status, Live: true})
		if err != nil {
			return fmt.Errorf("listing work assigned to retired session %s: %w", oldID, err)
		}
		for _, item := range work {
			if session.IsSessionBeadOrRepairable(item) {
				continue
			}
			if err := store.Update(item.ID, beads.UpdateOpts{Assignee: &newID}); err != nil {
				return fmt.Errorf("reassign work %s from retired session %s to %s: %w", item.ID, oldID, newID, err)
			}
		}
	}
	return nil
}

func (s *Server) resolveConfiguredNamedSessionIDWithContext(ctx context.Context, store beads.Store, identifier string, opts apiSessionResolveOptions) (string, bool, error) {
	spec, ok, err := s.findNamedSessionSpecForTarget(store, identifier)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	bead, hasCanonical, err := s.findCanonicalNamedSession(store, spec)
	if err != nil {
		return "", true, err
	}
	if hasCanonical {
		return bead.ID, true, nil
	}

	all, err := session.NamedSessionResolutionCandidates(store, spec)
	if err != nil {
		return "", true, fmt.Errorf("listing named session candidates: %w", err)
	}
	if bead, conflict := session.FindNamedSessionConflict(all, spec); conflict {
		return "", true, fmt.Errorf("%w: %q conflicts with configured named session %q via live bead %s", errConfiguredNamedSessionConflict, identifier, spec.Identity, bead.ID)
	}

	if !opts.materialize {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	id, err := s.materializeNamedSessionWithContext(ctx, store, spec)
	return id, true, err
}

func parseAPITemplateTarget(identifier string) (string, bool) {
	identifier = strings.TrimSpace(identifier)
	if !strings.HasPrefix(identifier, apiTemplateTargetPrefix) {
		return "", false
	}
	name := apiNormalizeSessionTarget(strings.TrimSpace(strings.TrimPrefix(identifier, apiTemplateTargetPrefix)))
	if name == "" {
		return "", false
	}
	return name, true
}

func (s *Server) namedSessionCreateRequest(spec apiNamedSessionSpec) (session.CreateRequest, error) {
	launch, err := s.namedSessionLaunch(spec)
	if err != nil {
		return session.CreateRequest{}, err
	}
	extraMeta := apiNamedSessionMetadata(spec, launch.resolved)
	mcpServers, err := s.namedSessionMCPMetadata(launch, spec.Identity, extraMeta)
	if err != nil {
		return session.CreateRequest{}, err
	}
	return session.CreateRequest{
		Alias:        spec.Identity,
		ExplicitName: spec.SessionName,
		Template:     launch.qualifiedTemplate,
		Title:        spec.Identity,
		Command:      launch.command.Command,
		WorkDir:      launch.workDir,
		Provider:     launch.resolved.Name,
		Transport:    launch.transport,
		Env:          launch.resolved.Env,
		Resume:       launch.resume,
		Hints:        sessionCreateHints(launch.resolved, mcpServers),
		ExtraMeta:    extraMeta,
	}, nil
}

type apiNamedSessionLaunch struct {
	resolved          *config.ResolvedProvider
	transport         string
	qualifiedTemplate string
	workDir           string
	command           config.ProviderLaunchCommand
	resume            session.ProviderResume
}

func (s *Server) namedSessionLaunch(spec apiNamedSessionSpec) (apiNamedSessionLaunch, error) {
	resolved, _, transport, qualifiedTemplate, err := s.resolveSessionTemplateForCreate(spec.Agent.QualifiedName())
	if err != nil {
		return apiNamedSessionLaunch{}, err
	}
	transport, err = validateSessionTransport(resolved, transport, s.state.SessionProvider())
	if err != nil {
		return apiNamedSessionLaunch{}, err
	}
	workDirQualifiedName := workdirutil.SessionQualifiedName(s.state.CityPath(), *spec.Agent, s.state.Config().Rigs, spec.Identity, "")
	workDir, err := s.resolveSessionWorkDir(*spec.Agent, workDirQualifiedName)
	if err != nil {
		return apiNamedSessionLaunch{}, err
	}
	command, err := config.BuildProviderLaunchCommand(s.state.CityPath(), resolved, nil, transport)
	if err != nil {
		return apiNamedSessionLaunch{}, err
	}
	return apiNamedSessionLaunch{
		resolved:          resolved,
		transport:         transport,
		qualifiedTemplate: qualifiedTemplate,
		workDir:           workDir,
		command:           command,
		resume: session.ProviderResume{
			ResumeFlag:    resolved.ResumeFlag,
			ResumeStyle:   resolved.ResumeStyle,
			ResumeCommand: resolved.ResumeCommand,
			SessionIDFlag: resolved.SessionIDFlag,
		},
	}, nil
}

func apiNamedSessionMetadata(spec apiNamedSessionSpec, resolved *config.ResolvedProvider) map[string]string {
	extraMeta := map[string]string{
		apiNamedSessionMetadataKey: "true",
		apiNamedSessionIdentityKey: spec.Identity,
		apiNamedSessionModeKey:     spec.Mode,
		"session_origin":           "named",
	}
	if family := apiResolvedProviderFamilyMetadata(resolved); family != "" {
		extraMeta["provider_kind"] = family
	}
	if resolved.BuiltinAncestor != "" && resolved.BuiltinAncestor != resolved.Name {
		extraMeta["builtin_ancestor"] = resolved.BuiltinAncestor
	}
	return extraMeta
}

func (s *Server) namedSessionMCPMetadata(launch apiNamedSessionLaunch, identity string, extraMeta map[string]string) ([]runtime.MCPServerConfig, error) {
	mcpServers, err := s.sessionMCPServers(launch.qualifiedTemplate, launch.resolved.Name, identity, launch.workDir, launch.transport, "")
	if err != nil {
		return nil, err
	}
	if launch.transport != "acp" {
		return mcpServers, nil
	}
	updatedMeta, err := session.WithStoredMCPMetadata(extraMeta, identity, mcpServers)
	if err != nil {
		return nil, err
	}
	for key, value := range updatedMeta {
		extraMeta[key] = value
	}
	return mcpServers, nil
}

func (s *Server) materializeNamedSessionCreate(ctx context.Context, store beads.Store, spec apiNamedSessionSpec, req session.CreateRequest) (session.Info, error) {
	mgr := s.sessionManager(store)
	var info session.Info
	err := session.WithCitySessionIdentifierLocks(s.state.CityPath(), []string{spec.Identity, spec.SessionName}, func() error {
		if err := session.EnsureAliasAvailableWithConfigForOwner(store, s.state.Config(), spec.Identity, "", spec.Identity); err != nil {
			return err
		}
		if err := session.EnsureSessionNameAvailableWithConfigForOwner(store, s.state.Config(), spec.SessionName, "", spec.Identity); err != nil {
			return err
		}
		var err error
		info, err = mgr.CreateAliasedNamedWithTransportAndMetadata(ctx, req)
		return err
	})
	return info, err
}

func (s *Server) materializeNamedSessionWithContext(ctx context.Context, store beads.Store, spec apiNamedSessionSpec) (string, error) {
	canonicalID, ok, err := s.canonicalNamedSessionID(store, spec)
	if err != nil {
		return "", err
	}
	if ok {
		return canonicalID, nil
	}
	retired, err := s.retireContinuityIneligibleNamedSessionIdentifiers(store, spec)
	if err != nil {
		return "", err
	}
	req, err := s.namedSessionCreateRequest(spec)
	if err != nil {
		return "", err
	}
	return s.materializeNamedSessionReplacement(ctx, store, spec, retired, req)
}

func (s *Server) canonicalNamedSessionID(store beads.Store, spec apiNamedSessionSpec) (string, bool, error) {
	bead, ok, err := s.findCanonicalNamedSession(store, spec)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	return bead.ID, true, nil
}

func (s *Server) materializeNamedSessionReplacement(ctx context.Context, store beads.Store, spec apiNamedSessionSpec, retired []beads.Bead, req session.CreateRequest) (string, error) {
	info, err := s.materializeNamedSessionCreate(ctx, store, spec, req)
	if err == nil {
		return s.finishMaterializedNamedSession(ctx, store, retired, info)
	}
	return s.recoverMaterializedNamedSession(ctx, store, spec, retired, err)
}

func (s *Server) finishMaterializedNamedSession(ctx context.Context, store beads.Store, retired []beads.Bead, info session.Info) (string, error) {
	if err := s.reassignContinuityIneligibleNamedSessionState(ctx, store, retired, info.ID); err != nil {
		return "", err
	}
	s.state.Poke()
	return info.ID, nil
}

func (s *Server) recoverMaterializedNamedSession(ctx context.Context, store beads.Store, spec apiNamedSessionSpec, retired []beads.Bead, createErr error) (string, error) {
	canonicalID, ok, err := s.canonicalNamedSessionID(store, spec)
	if err != nil || !ok {
		return "", createErr
	}
	if err := s.reassignContinuityIneligibleNamedSessionState(ctx, store, retired, canonicalID); err != nil {
		return "", err
	}
	return canonicalID, nil
}

func (s *Server) materializeNamedSession(store beads.Store, spec apiNamedSessionSpec) (string, error) {
	return s.materializeNamedSessionWithContext(context.Background(), store, spec)
}

func (s *Server) resolveLiveSessionTarget(store beads.Store, identifier string) (string, error) {
	id, err := session.ResolveSessionID(store, identifier)
	if err != nil {
		return "", err
	}
	cfg := s.state.Config()
	if cfg == nil {
		return id, nil
	}
	bead, err := store.Get(id)
	if err != nil || !apiIsNamedSessionBead(bead) {
		return id, nil
	}
	identity := apiNamedSessionIdentity(bead)
	if identity != "" && config.FindNamedSession(cfg, identity) == nil {
		return "", apiSessionTargetRejectedByConfig(identifier)
	}
	return id, nil
}

func (s *Server) resolveClosedSessionTarget(store beads.Store, identifier string) (string, error) {
	if _, ok, err := s.findNamedSessionSpecForTarget(store, identifier); err != nil {
		return "", err
	} else if ok {
		return "", apiSessionTargetNotFound(identifier)
	}
	id, err := session.ResolveSessionIDAllowClosed(store, identifier)
	if err != nil {
		return "", err
	}
	return id, nil
}

func resolveExactSessionTarget(store beads.Store, identifier string) (string, bool, error) {
	id, err := session.ResolveSessionIDByExactID(store, identifier)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, session.ErrSessionNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *Server) resolveConfiguredSessionTarget(ctx context.Context, store beads.Store, identifier string, opts apiSessionResolveOptions) (string, bool, error) {
	id, matched, err := s.resolveConfiguredNamedSessionIDWithContext(ctx, store, identifier, opts)
	if err == nil {
		return id, true, nil
	}
	if matched || !errors.Is(err, session.ErrSessionNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *Server) resolveLiveTarget(store beads.Store, identifier string) (string, bool, error) {
	id, err := s.resolveLiveSessionTarget(store, identifier)
	if err == nil {
		return id, true, nil
	}
	if errors.Is(err, errSessionTargetRejectedByConfig) {
		return "", false, err
	}
	if !errors.Is(err, session.ErrSessionNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *Server) resolveClosedTarget(store beads.Store, identifier string) (string, bool, error) {
	id, err := s.resolveClosedSessionTarget(store, identifier)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, session.ErrSessionNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *Server) resolveOpenSessionTargetStages(ctx context.Context, store beads.Store, identifier string, opts apiSessionResolveOptions) (string, bool, error) {
	if id, found, err := resolveExactSessionTarget(store, identifier); err != nil {
		return "", false, err
	} else if found {
		return id, true, nil
	}
	if id, found, err := s.resolveConfiguredSessionTarget(ctx, store, identifier, opts); err != nil {
		return "", false, err
	} else if found {
		return id, true, nil
	}
	if id, found, err := s.resolveLiveTarget(store, identifier); err != nil {
		return "", false, err
	} else if found {
		return id, true, nil
	}
	return "", false, nil
}

func (s *Server) resolveSessionTargetStages(ctx context.Context, store beads.Store, identifier string, opts apiSessionResolveOptions) (string, bool, error) {
	if id, found, err := s.resolveOpenSessionTargetStages(ctx, store, identifier, opts); err != nil {
		return "", false, err
	} else if found {
		return id, true, nil
	}
	if !opts.allowClosed {
		return "", false, nil
	}
	if id, found, err := s.resolveClosedTarget(store, identifier); err != nil {
		return "", false, err
	} else if found {
		return id, true, nil
	}
	return "", false, nil
}

func (s *Server) resolveSessionTargetIDWithContext(ctx context.Context, store beads.Store, identifier string, opts apiSessionResolveOptions) (string, error) {
	if store == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	if _, ok := parseAPITemplateTarget(identifier); ok {
		return "", apiSessionTargetNotFound(identifier)
	}
	id, found, err := s.resolveSessionTargetStages(ctx, store, identifier, opts)
	if err != nil {
		return "", err
	}
	if found {
		return id, nil
	}
	return "", apiSessionTargetNotFound(identifier)
}

func (s *Server) resolveSessionTargetID(store beads.Store, identifier string, opts apiSessionResolveOptions) (string, error) {
	return s.resolveSessionTargetIDWithContext(context.Background(), store, identifier, opts)
}

func (s *Server) resolveSessionIDWithConfig(store beads.Store, identifier string) (string, error) {
	return s.resolveSessionTargetID(store, identifier, apiSessionResolveOptions{})
}

func (s *Server) resolveSessionIDAllowClosedWithConfig(store beads.Store, identifier string) (string, error) {
	return s.resolveSessionTargetID(store, identifier, apiSessionResolveOptions{allowClosed: true})
}

func (s *Server) resolveSessionIDMaterializingNamed(store beads.Store, identifier string) (string, error) {
	return s.resolveSessionTargetID(store, identifier, apiSessionResolveOptions{materialize: true})
}

func (s *Server) resolveSessionIDMaterializingNamedWithContext(ctx context.Context, store beads.Store, identifier string) (string, error) {
	return s.resolveSessionTargetIDWithContext(ctx, store, identifier, apiSessionResolveOptions{materialize: true})
}

func (s *Server) submitMessageToSession(ctx context.Context, store beads.Store, id, message string, intent session.SubmitIntent) (session.SubmitOutcome, error) {
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		return session.SubmitOutcome{}, err
	}
	result, err := handle.Message(ctx, worker.MessageRequest{
		Text:     message,
		Delivery: workerDeliveryIntent(intent),
	})
	if err != nil {
		return session.SubmitOutcome{}, err
	}
	return session.SubmitOutcome{Queued: result.Queued}, nil
}

// sendBackgroundMessageToSession preserves the default provider nudge semantics
// for system-driven messages that should respect wait-idle behavior when the
// runtime supports it.
func (s *Server) sendBackgroundMessageToSession(ctx context.Context, store beads.Store, id, message string) error {
	handle, err := s.workerHandleForSession(store, id)
	if err != nil {
		return err
	}
	_, err = handle.Nudge(ctx, worker.NudgeRequest{Text: message})
	return err
}

// sendUserMessageToSession keeps POST /messages as a compatibility alias for
// the semantic default submit path.
func (s *Server) sendUserMessageToSession(ctx context.Context, store beads.Store, id, message string) error {
	_, err := s.submitMessageToSession(ctx, store, id, message, session.SubmitIntentDefault)
	return err
}

func (s *Server) workerHandleForSession(store beads.Store, id string) (worker.Handle, error) {
	factory, err := s.workerFactory(store)
	if err != nil {
		return nil, err
	}
	return factory.SessionByID(id)
}

func (s *Server) workerHandleForSessionTarget(store beads.Store, target string) (worker.Handle, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, session.ErrSessionNotFound
	}
	factory, err := s.workerFactory(store)
	if err != nil {
		return nil, err
	}
	if store != nil {
		if id, err := s.resolveSessionIDWithConfig(store, target); err == nil {
			return factory.SessionByID(id)
		} else if !errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, errSessionTargetRejectedByConfig) {
			return nil, err
		}
	}
	return factory.HandleForTarget(target, nil)
}

func (s *Server) newResolvedWorkerSessionHandle(store beads.Store, cfg worker.ResolvedSessionConfig) (worker.Handle, error) {
	factory, err := s.workerFactory(store)
	if err != nil {
		return nil, err
	}
	return factory.SessionForResolvedRuntime(cfg)
}

func workerDeliveryIntent(intent session.SubmitIntent) worker.DeliveryIntent {
	switch intent {
	case session.SubmitIntentFollowUp:
		return worker.DeliveryIntentFollowUp
	case session.SubmitIntentInterruptNow:
		return worker.DeliveryIntentInterruptNow
	default:
		return worker.DeliveryIntentDefault
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
