package worker

import (
	"context"

	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

type runtimeHandleLifecycle struct{ owner *RuntimeHandle }

func (h *runtimeHandleLifecycle) Start(ctx context.Context) error {
	return runtimeHandleStart(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) StartResolved(ctx context.Context, command string, cfg runtime.Config) error {
	return runtimeHandleStartResolved(h.owner, ctx, command, cfg)
}

func (h *runtimeHandleLifecycle) Attach(ctx context.Context) error {
	return runtimeHandleAttach(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) Create(ctx context.Context, mode CreateMode) (sessionpkg.Info, error) {
	return runtimeHandleCreate(h.owner, ctx, mode)
}

func (h *runtimeHandleLifecycle) Reset(ctx context.Context) error {
	return runtimeHandleReset(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) Stop(ctx context.Context) error {
	return runtimeHandleStop(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) Kill(ctx context.Context) error {
	return runtimeHandleKill(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) Close(ctx context.Context) error {
	return runtimeHandleClose(h.owner, ctx)
}

func (h *runtimeHandleLifecycle) Rename(ctx context.Context, title string) error {
	return runtimeHandleRename(h.owner, ctx, title)
}

type runtimeHandleState struct{ owner *RuntimeHandle }

func (h *runtimeHandleState) State(ctx context.Context) (State, error) {
	return runtimeHandleStateView(h.owner, ctx)
}

type runtimeHandleMessaging struct{ owner *RuntimeHandle }

func (h *runtimeHandleMessaging) Message(ctx context.Context, req MessageRequest) (MessageResult, error) {
	return runtimeHandleMessage(h.owner, ctx, req)
}

func (h *runtimeHandleMessaging) Interrupt(ctx context.Context, req InterruptRequest) error {
	return runtimeHandleInterrupt(h.owner, ctx, req)
}

func (h *runtimeHandleMessaging) Nudge(ctx context.Context, req NudgeRequest) (NudgeResult, error) {
	return runtimeHandleNudge(h.owner, ctx, req)
}

type runtimeHandleTranscriptOps struct{ owner *RuntimeHandle }

func (h *runtimeHandleTranscriptOps) Transcript(ctx context.Context, req TranscriptRequest) (*TranscriptResult, error) {
	return runtimeHandleTranscript(ctx, req)
}

func (h *runtimeHandleTranscriptOps) TranscriptPath(ctx context.Context) (string, error) {
	return runtimeHandleTranscriptPath(ctx)
}

func (h *runtimeHandleTranscriptOps) AgentMappings(ctx context.Context) ([]AgentMapping, error) {
	return runtimeHandleAgentMappings(ctx)
}

func (h *runtimeHandleTranscriptOps) AgentTranscript(ctx context.Context, agent string) (*AgentTranscriptResult, error) {
	return runtimeHandleAgentTranscript(ctx, agent)
}

func (h *runtimeHandleTranscriptOps) History(ctx context.Context, req HistoryRequest) (*HistorySnapshot, error) {
	return runtimeHandleHistory(h.owner, ctx, req)
}

type runtimeHandleInteraction struct{ owner *RuntimeHandle }

func (h *runtimeHandleInteraction) Pending(ctx context.Context) (*PendingInteraction, error) {
	return runtimeHandlePending(h.owner, ctx)
}

func (h *runtimeHandleInteraction) PendingStatus(ctx context.Context) (*PendingInteraction, bool, error) {
	return runtimeHandlePendingStatus(h.owner, ctx)
}

func (h *runtimeHandleInteraction) Respond(ctx context.Context, req InteractionResponse) error {
	return runtimeHandleRespond(h.owner, ctx, req)
}

type runtimeHandlePeek struct{ owner *RuntimeHandle }

func (h *runtimeHandlePeek) Peek(ctx context.Context, lines int) (string, error) {
	return runtimeHandlePeekOutput(h.owner, ctx, lines)
}

type runtimeHandleObservation struct{ owner *RuntimeHandle }

func (h *runtimeHandleObservation) LiveObservation(ctx context.Context) (LiveObservation, error) {
	return runtimeHandleLiveObservation(h.owner, ctx)
}
