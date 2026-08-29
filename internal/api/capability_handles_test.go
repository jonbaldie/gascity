package api

import (
	"context"

	"github.com/gastownhall/gascity/internal/worker"
)

func (h sessionResponseCapabilityHandle) State(context.Context) (worker.State, error) {
	return h.state, nil
}

func (h sessionResponseCapabilityHandle) Peek(context.Context, int) (string, error) {
	return h.output, nil
}

func (h agentOutputCapabilityHandle) State(context.Context) (worker.State, error) {
	return h.state, nil
}

func (h agentOutputCapabilityHandle) LiveObservation(context.Context) (worker.LiveObservation, error) {
	return worker.LiveObservation{Running: true}, nil
}

func (h agentOutputCapabilityHandle) Peek(context.Context, int) (string, error) {
	return h.output, nil
}
