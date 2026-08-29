package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// Start ensures the worker exists and its runtime is live.
func (h *SessionHandle) Start(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationStart)
	defer func() { event.finish(err) }()

	id, err := h.ensureSessionID()
	if err != nil {
		return err
	}
	startCommand, err := h.startCommand(id)
	if err != nil {
		return err
	}
	err = h.manager.Start(ctx, id, startCommand, h.runtimeHints())
	return err
}

// StartResolved starts or resumes the worker using a caller-supplied runtime
// command and hints. This is a migration bridge for higher layers that already
// materialize provider-specific runtime config but should still delegate the
// provider-specific runtime bring-up through the worker boundary.
func (h *SessionHandle) StartResolved(ctx context.Context, startCommand string, hints runtime.Config) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationStartResolved)
	defer func() { event.finish(err) }()

	id, err := h.ensureSessionID()
	if err != nil {
		return err
	}
	command := strings.TrimSpace(startCommand)
	if command == "" {
		command, err = h.startCommand(id)
		if err != nil {
			return err
		}
	}
	startHints := hints
	if strings.TrimSpace(startHints.Command) == "" {
		startHints = h.runtimeHints()
	}
	err = h.manager.StartRuntimeOnly(ctx, id, command, startHints)
	return err
}

// Attach ensures the worker runtime is live and then attaches the caller's
// terminal using the underlying session transport.
func (h *SessionHandle) Attach(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationAttach)
	defer func() { event.finish(err) }()

	id, err := h.ensureSessionID()
	if err != nil {
		return err
	}
	resumeCommand, err := h.startCommand(id)
	if err != nil {
		return err
	}
	err = h.manager.Attach(ctx, id, resumeCommand, h.runtimeHints())
	return err
}

// Create materializes the worker session without requiring API callers to
// invoke session.Manager lifecycle methods directly.
func (h *SessionHandle) Create(ctx context.Context, mode CreateMode) (info sessionpkg.Info, err error) {
	event := h.beginOperationEvent(ctx, workerOperationCreate)
	defer func() { event.finish(err) }()

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.sessionID != "" {
		info, err = h.manager.Get(h.sessionID)
		return info, err
	}

	switch mode {
	case CreateModeDeferred:
		info, err = h.createDeferredLocked()
		return info, err
	case CreateModeStarted:
		info, err = h.createStartedLocked(ctx)
		return info, err
	default:
		err = fmt.Errorf("%w: unknown create mode %q", ErrHandleConfig, mode)
		return sessionpkg.Info{}, err
	}
}

// Reset requests a fresh restart for the worker while preserving the bead.
func (h *SessionHandle) Reset(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationReset)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		err = fmt.Errorf("%w: reset requires an existing bead-backed session", ErrOperationUnsupported)
		return err
	}
	err = h.manager.RequestFreshRestart(id)
	return err
}

// Stop suspends the worker runtime while preserving conversation state.
func (h *SessionHandle) Stop(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationStop)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		return nil
	}
	err = h.manager.Suspend(id)
	return err
}

// Kill terminates the live runtime without mutating the persisted lifecycle.
func (h *SessionHandle) Kill(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationKill)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		return nil
	}
	err = h.manager.Kill(id)
	return err
}

// Close permanently ends the worker session.
func (h *SessionHandle) Close(ctx context.Context) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationClose)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		return nil
	}
	err = h.manager.Close(id)
	return err
}

// Rename updates the user-facing session title.
func (h *SessionHandle) Rename(ctx context.Context, title string) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationRename)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		return nil
	}
	err = h.manager.Rename(id, strings.TrimSpace(title))
	return err
}

// Peek captures recent provider output without attaching.
func (h *SessionHandle) Peek(_ context.Context, lines int) (string, error) {
	id := h.currentSessionID()
	if id == "" {
		return "", sessionpkg.ErrSessionInactive
	}
	return h.manager.Peek(id, lines)
}

// State returns the worker-level lifecycle view.
func (h *SessionHandle) State(ctx context.Context) (State, error) {
	id := h.currentSessionID()
	if id == "" {
		return State{Phase: PhaseStopped, Provider: h.providerLabel()}, nil
	}

	info, err := h.manager.Get(id)
	if err != nil {
		return State{}, err
	}
	state := State{
		SessionID:   info.ID,
		SessionName: info.SessionName,
		Provider:    h.providerLabel(),
		Detail:      string(info.State),
	}
	return h.stateForInfo(ctx, id, info, state)
}

func (h *SessionHandle) stateForInfo(ctx context.Context, id string, info sessionpkg.Info, state State) (State, error) {
	switch info.State {
	case sessionpkg.StateCreating:
		state.Phase = PhaseStarting
		return state, nil
	case sessionpkg.StateDraining:
		state.Phase = PhaseStopping
		return state, nil
	case sessionpkg.StateAsleep, sessionpkg.StateSuspended, sessionpkg.StateDrained, sessionpkg.StateArchived:
		state.Phase = PhaseStopped
		return state, nil
	case sessionpkg.StateQuarantined:
		return h.quarantinedState(ctx, state)
	case sessionpkg.StateActive, sessionpkg.StateAwake:
		return h.activeState(ctx, id, info, state)
	default:
		return unknownState(info, state), nil
	}
}

func (h *SessionHandle) quarantinedState(ctx context.Context, state State) (State, error) {
	pending, err := h.Pending(ctx)
	if err != nil {
		return State{}, err
	}
	state.Phase = PhaseBlocked
	state.Pending = pending
	return state, nil
}

func (h *SessionHandle) activeState(ctx context.Context, id string, info sessionpkg.Info, state State) (State, error) {
	pending, err := h.Pending(ctx)
	if err != nil {
		return State{}, err
	}
	if pending != nil {
		state.Phase = PhaseBlocked
		state.Pending = pending
		return state, nil
	}
	state.Phase = PhaseReady
	if strings.TrimSpace(info.SessionKey) == "" {
		return h.activeStateWithoutSessionKey(state)
	}
	return h.activeStateWithSessionKey(id, state)
}

func (h *SessionHandle) activeStateWithoutSessionKey(state State) (State, error) {
	history, err := h.historyWithRequest(HistoryRequest{TailCompactions: 1})
	if err == nil && history != nil && history.TailState.Activity == TailActivityInTurn {
		state.Phase = PhaseBusy
	}
	return state, nil
}

func (h *SessionHandle) activeStateWithSessionKey(id string, state State) (State, error) {
	path, err := h.manager.TranscriptPath(id, h.adapter.SearchPaths)
	if err != nil || strings.TrimSpace(path) == "" {
		return state, nil
	}
	activity, err := h.adapter.TailActivity(path)
	if err == nil && activity == TailActivityInTurn {
		state.Phase = PhaseBusy
	}
	return state, nil
}

func unknownState(info sessionpkg.Info, state State) State {
	if info.Closed {
		state.Phase = PhaseStopped
		return state
	}
	state.Phase = PhaseUnknown
	return state
}

// Message sends a user turn to the worker.
func (h *SessionHandle) Message(ctx context.Context, req MessageRequest) (result MessageResult, err error) {
	event := h.beginOperationEvent(ctx, workerOperationMessage)
	defer func() {
		event.payload.Queued = boolPointer(result.Queued)
		event.finish(err)
	}()

	if strings.TrimSpace(req.Text) == "" {
		err = fmt.Errorf("message text is required")
		return MessageResult{}, err
	}
	id, err := h.ensureSessionID()
	if err != nil {
		return MessageResult{}, err
	}
	resumeCommand, err := h.startCommand(id)
	if err != nil {
		return MessageResult{}, err
	}
	outcome, err := h.manager.Submit(ctx, id, req.Text, resumeCommand, h.runtimeHints(), submitIntent(req.Delivery))
	if err != nil {
		return MessageResult{}, err
	}
	result = MessageResult{Queued: outcome.Queued}
	return result, nil
}

// Interrupt soft-stops any in-flight worker turn.
func (h *SessionHandle) Interrupt(ctx context.Context, _ InterruptRequest) (err error) {
	event := h.beginOperationEvent(ctx, workerOperationInterrupt)
	defer func() { event.finish(err) }()

	id := h.currentSessionID()
	if id == "" {
		return nil
	}
	err = h.manager.StopTurn(id)
	return err
}

// Nudge sends a best-effort redirect message to the worker.
func (h *SessionHandle) Nudge(ctx context.Context, req NudgeRequest) (result NudgeResult, err error) {
	event := h.beginOperationEvent(ctx, workerOperationNudge)
	defer func() {
		event.payload.Delivered = boolPointer(result.Delivered)
		event.finish(err)
	}()

	if strings.TrimSpace(req.Text) == "" {
		err = fmt.Errorf("nudge text is required")
		return NudgeResult{}, err
	}
	id, err := h.ensureSessionID()
	if err != nil {
		return NudgeResult{}, err
	}
	resumeCommand, err := h.startCommand(id)
	if err != nil {
		return NudgeResult{}, err
	}
	return h.deliverNudge(ctx, id, resumeCommand, req)
}

func (h *SessionHandle) deliverNudge(ctx context.Context, id, resumeCommand string, req NudgeRequest) (NudgeResult, error) {
	switch req.Delivery {
	case "", NudgeDeliveryDefault:
		return h.deliverDefaultNudge(ctx, id, resumeCommand, req)
	case NudgeDeliveryImmediate:
		return h.deliverImmediateNudge(ctx, id, resumeCommand, req)
	case NudgeDeliveryWaitIdle:
		return h.deliverWaitIdleNudge(ctx, id, resumeCommand, req)
	default:
		return NudgeResult{}, fmt.Errorf("unknown nudge delivery %q", req.Delivery)
	}
}

func (h *SessionHandle) deliverDefaultNudge(ctx context.Context, id, resumeCommand string, req NudgeRequest) (NudgeResult, error) {
	if normalizeNudgeWakePolicy(req.Wake) == NudgeWakeLiveOnly {
		delivered, err := h.manager.SendLiveOnly(ctx, id, req.Text)
		if err != nil {
			return NudgeResult{}, err
		}
		return NudgeResult{Delivered: delivered}, nil
	}
	if err := h.manager.Send(ctx, id, req.Text, resumeCommand, h.runtimeHints()); err != nil {
		return NudgeResult{}, err
	}
	return NudgeResult{Delivered: true}, nil
}

func (h *SessionHandle) deliverImmediateNudge(ctx context.Context, id, resumeCommand string, req NudgeRequest) (NudgeResult, error) {
	if normalizeNudgeWakePolicy(req.Wake) == NudgeWakeLiveOnly {
		delivered, err := h.manager.SendImmediateLiveOnly(ctx, id, req.Text)
		if err != nil {
			return NudgeResult{}, err
		}
		return NudgeResult{Delivered: delivered}, nil
	}
	if err := h.manager.SendImmediate(ctx, id, req.Text, resumeCommand, h.runtimeHints()); err != nil {
		return NudgeResult{}, err
	}
	return NudgeResult{Delivered: true}, nil
}

func (h *SessionHandle) deliverWaitIdleNudge(ctx context.Context, id, resumeCommand string, req NudgeRequest) (NudgeResult, error) {
	if normalizeNudgeWakePolicy(req.Wake) == NudgeWakeLiveOnly {
		delivered, err := h.manager.TryWaitIdleNudgeLiveOnly(ctx, id, req.Source, req.Text)
		if err != nil {
			return NudgeResult{}, err
		}
		return NudgeResult{Delivered: delivered}, nil
	}
	delivered, err := h.manager.TryWaitIdleNudge(ctx, id, req.Source, req.Text, resumeCommand, h.runtimeHints())
	if err != nil {
		return NudgeResult{}, err
	}
	return NudgeResult{Delivered: delivered}, nil
}

func (h *SessionHandle) ensureSessionID() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessionID != "" {
		return h.sessionID, nil
	}
	info, err := h.createDeferredLocked()
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

func (h *SessionHandle) createDeferredLocked() (sessionpkg.Info, error) {
	info, err := h.manager.CreateAliasedBeadOnlyNamedWithMetadata(
		sessionpkg.BeadOnlyCreateRequest{
			Alias:        h.session.Alias,
			ExplicitName: h.session.ExplicitName,
			Template:     h.session.Template,
			Title:        h.session.Title,
			Command:      h.session.Command,
			WorkDir:      h.session.WorkDir,
			Provider:     h.session.Provider,
			Transport:    h.session.Transport,
			Resume:       h.session.Resume,
			ExtraMeta:    cloneStringMap(h.session.Metadata),
		},
	)
	if err != nil {
		return sessionpkg.Info{}, err
	}
	h.sessionID = info.ID
	return info, nil
}

func (h *SessionHandle) createStartedLocked(ctx context.Context) (sessionpkg.Info, error) {
	info, err := h.manager.CreateAliasedNamedWithTransportAndMetadata(
		ctx,
		sessionpkg.CreateRequest{
			Alias:        h.session.Alias,
			ExplicitName: h.session.ExplicitName,
			Template:     h.session.Template,
			Title:        h.session.Title,
			Command:      h.session.Command,
			WorkDir:      h.session.WorkDir,
			Provider:     h.session.Provider,
			Transport:    h.session.Transport,
			Env:          cloneStringMap(h.session.Env),
			Resume:       h.session.Resume,
			Hints:        cloneRuntimeConfig(h.session.Hints),
			ExtraMeta:    cloneStringMap(h.session.Metadata),
		},
	)
	if err != nil {
		return sessionpkg.Info{}, err
	}
	h.sessionID = info.ID
	return info, nil
}

func (h *SessionHandle) currentSessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionID
}

func (h *SessionHandle) startCommand(id string) (string, error) {
	info, err := h.manager.Get(id)
	if err != nil {
		return "", err
	}
	if command, ok, err := h.firstStartCommand(info); ok || err != nil {
		return command, err
	}
	return sessionpkg.BuildResumeCommand(applyResumeOverrides(info, h.session)), nil
}

func (h *SessionHandle) firstStartCommand(info sessionpkg.Info) (string, bool, error) {
	if info.State != sessionpkg.StateCreating || h.session.Resume.SessionIDFlag == "" || strings.TrimSpace(info.SessionKey) == "" {
		return "", false, nil
	}
	command := firstNonEmptyCommand(info.Command, h.session.Command, info.Provider, h.session.Provider)
	if command == "" {
		return "", true, fmt.Errorf("%w: command is required for first start", ErrHandleConfig)
	}
	return command + " " + h.session.Resume.SessionIDFlag + " " + info.SessionKey, true, nil
}

func firstNonEmptyCommand(commands ...string) string {
	for _, command := range commands {
		if command = strings.TrimSpace(command); command != "" {
			return command
		}
	}
	return ""
}

func applyResumeOverrides(info sessionpkg.Info, spec SessionSpec) sessionpkg.Info {
	resumeInfo := info
	if command := strings.TrimSpace(spec.Command); command != "" {
		resumeInfo.Command = command
	}
	if provider := strings.TrimSpace(spec.Provider); provider != "" {
		resumeInfo.Provider = provider
	}
	if resumeFlag := strings.TrimSpace(spec.Resume.ResumeFlag); resumeFlag != "" {
		resumeInfo.ResumeFlag = resumeFlag
	}
	if resumeStyle := strings.TrimSpace(spec.Resume.ResumeStyle); resumeStyle != "" {
		resumeInfo.ResumeStyle = resumeStyle
	}
	if resumeCommand := strings.TrimSpace(spec.Resume.ResumeCommand); resumeCommand != "" {
		resumeInfo.ResumeCommand = resumeCommand
	}
	return resumeInfo
}

func (h *SessionHandle) providerLabel() string {
	if h.session.Profile != "" {
		return string(h.session.Profile)
	}
	return h.session.Provider
}

func (h *SessionHandle) historyProvider(info sessionpkg.Info) string {
	if h.session.Profile != "" {
		return string(h.session.Profile)
	}
	if strings.TrimSpace(info.Provider) != "" {
		return info.Provider
	}
	return h.session.Provider
}

func (h *SessionHandle) runtimeHints() runtime.Config {
	cfg := cloneRuntimeConfig(h.session.Hints)
	cfg.Env = mergeStringMaps(cfg.Env, h.session.Env)
	return cfg
}

func submitIntent(intent DeliveryIntent) sessionpkg.SubmitIntent {
	switch intent {
	case DeliveryIntentFollowUp:
		return sessionpkg.SubmitIntentFollowUp
	case DeliveryIntentInterruptNow:
		return sessionpkg.SubmitIntentInterruptNow
	default:
		return sessionpkg.SubmitIntentDefault
	}
}
