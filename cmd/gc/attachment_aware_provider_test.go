package main

import (
	"github.com/gastownhall/gascity/internal/runtime"
)

func (p *attachmentAwareProvider) SleepCapability(string) runtime.SessionSleepCapability {
	return p.sleepCapability
}

func (p *attachmentAwareProvider) Pending(string) (*runtime.PendingInteraction, error) {
	if p.pendingErr != nil {
		return nil, p.pendingErr
	}
	if p.pending == nil {
		return nil, nil
	}
	pendingCopy := *p.pending
	return &pendingCopy, nil
}

func (p *attachmentAwareProvider) Respond(_ string, response runtime.InteractionResponse) error {
	if p.respondErr != nil {
		return p.respondErr
	}
	p.responded = response
	return nil
}
