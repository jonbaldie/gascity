package main

import (
	"context"
	"io"
	"path/filepath"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

type controllerLoopDeps struct {
	dops              drainOps
	ct                crashTracker
	it                idleTracker
	wg                wispGC
	od                orderDispatcher
	rec               events.Recorder
	poolSessions      map[string]time.Duration
	poolDeathHandlers map[string]poolDeathInfo
	suspendedNames    map[string]bool
	cs                *controllerState
}

type controllerLoopParams struct {
	ctx          context.Context
	interval     time.Duration
	cfg          *config.City
	cityName     string
	tomlPath     string
	watchTargets []config.WatchTarget
	buildFn      func(*config.City, runtime.Provider, beads.Store) DesiredStateResult
	sp           runtime.Provider
	deps         controllerLoopDeps
	stdout       io.Writer
	stderr       io.Writer
}

func controllerLoop(p controllerLoopParams) {
	var cityPath string
	if p.tomlPath != "" {
		cityPath = filepath.Dir(p.tomlPath)
	}
	loopCfg := p.cfg
	if p.interval > 0 {
		cfgCopy := *p.cfg
		cfgCopy.Daemon.PatrolInterval = p.interval.String()
		loopCfg = &cfgCopy
	}
	cr := func() *CityRuntime {
		cr := &CityRuntime{}
		cr.cityPath = cityPath
		cr.cityName = p.cityName
		cr.tomlPath = p.tomlPath
		cr.watchTargets = p.watchTargets
		cr.cfg = loopCfg
		cr.sp = p.sp
		cr.buildFn = p.buildFn
		cr.dops = p.deps.dops
		cr.ct = p.deps.ct
		cr.it = p.deps.it
		cr.wg = p.deps.wg
		cr.od = p.deps.od
		cr.rec = p.deps.rec
		cr.cs = p.deps.cs
		cr.poolSessions = p.deps.poolSessions
		cr.poolDeathHandlers = p.deps.poolDeathHandlers
		cr.suspendedNames = p.deps.suspendedNames
		cr.pokeCh = make(chan struct{}, 1)
		cr.controlDispatcherCh = make(chan struct{}, 1)
		cr.logPrefix = "gc start"
		cr.stdout = p.stdout
		cr.stderr = p.stderr
		return cr
	}()
	cr.run(p.ctx)
}

func runController(params controllerRunParams) int {
	return runControllerWithParams(params)
}
