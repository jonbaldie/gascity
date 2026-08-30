package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/configedit"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

type controllerStateCore struct {
	mu            sync.RWMutex
	cfg           *config.City
	sp            runtime.Provider
	cacheCtx      context.Context
	beadStores    map[string]beads.Store
	cityBeadStore beads.Store   // city-level store for session beads
	cityMailProv  mail.Provider // city-level mail provider (all mail is city-scoped)
	eventProv     events.Provider
	editor        *configedit.Editor
	cityName      string
	cityPath      string
	version       string
	startedAt     time.Time
}

type controllerStateControl struct {
	ct          crashTracker  // nil if crash tracking disabled
	pokeCh      chan struct{} // nil when poke is not available; triggers immediate reconciler tick
	configDirty *atomic.Bool  // optional dirty flag shared with the reconciler reload path
	services    workspacesvc.Registry
	extmsgSvc   *extmsg.Services
	adapterReg  *extmsg.AdapterRegistry
	updateMu    sync.Mutex // serializes rebuild+swap so stale reloads cannot overtake newer mutations

	// True after an API config mutation refreshes controller state ahead of the
	// runtime reload loop. Runtime reloads that would drop newly bound rigs are
	// ignored until the loop observes and applies the same or a newer config.
	configMutationPending atomic.Bool
}

// controllerState implements api.State and api.StateMutator.
// Protected by an RWMutex for hot-reload: readers take RLock,
// the controller loop takes Lock when updating cfg/sp/stores.
type controllerState struct {
	controllerStateCore
	controllerStateControl
}

func controllerStateFieldAnchor(cs *controllerState) {
	if cs == nil {
		return
	}
	_ = &cs.controllerStateCore
	_ = &cs.controllerStateControl
	_ = &cs.mu
	_ = cs.cfg
	_ = cs.sp
	_ = cs.cacheCtx
	_ = cs.beadStores
	_ = cs.cityBeadStore
	_ = cs.cityMailProv
	_ = cs.eventProv
	_ = cs.editor
	_ = cs.cityName
	_ = cs.cityPath
	_ = cs.version
	_ = cs.startedAt
	_ = cs.ct
	_ = cs.pokeCh
	_ = cs.configDirty
	_ = cs.services
	_ = cs.extmsgSvc
	_ = cs.adapterReg
	_ = &cs.updateMu
	_ = &cs.configMutationPending
}
