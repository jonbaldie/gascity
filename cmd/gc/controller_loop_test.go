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

// controllerLoop keeps the legacy test entry point while CityRuntime owns the
// production loop. It is test-only because no production caller needs the
// compatibility signature.
func controllerLoop(
	ctx context.Context,
	interval time.Duration,
	cfg *config.City,
	cityName string,
	tomlPath string,
	watchTargets []config.WatchTarget,
	buildFn func(*config.City, runtime.Provider, beads.Store) DesiredStateResult,
	sp runtime.Provider,
	dops drainOps,
	ct crashTracker,
	it idleTracker,
	wg wispGC,
	od orderDispatcher,
	rec events.Recorder,
	poolSessions map[string]time.Duration,
	poolDeathHandlers map[string]poolDeathInfo,
	suspendedNames map[string]bool,
	cs *controllerState,
	stdout, stderr io.Writer,
) {
	var cityPath string
	if tomlPath != "" {
		cityPath = filepath.Dir(tomlPath)
	}
	loopCfg := cfg
	if interval > 0 {
		cfgCopy := *cfg
		cfgCopy.Daemon.PatrolInterval = interval.String()
		loopCfg = &cfgCopy
	}
	cr := func() *CityRuntime {
		cr := &CityRuntime{}
		cr.cityPath = cityPath
		cr.cityName = cityName
		cr.tomlPath = tomlPath
		cr.watchTargets = watchTargets
		cr.cfg = loopCfg
		cr.sp = sp
		cr.buildFn = buildFn
		cr.dops = dops
		cr.ct = ct
		cr.it = it
		cr.wg = wg
		cr.od = od
		cr.rec = rec
		cr.cs = cs
		cr.poolSessions = poolSessions
		cr.poolDeathHandlers = poolDeathHandlers
		cr.suspendedNames = suspendedNames
		cr.pokeCh = make(chan struct{}, 1)
		cr.controlDispatcherCh = make(chan struct{}, 1)
		cr.logPrefix = "gc start"
		cr.stdout = stdout
		cr.stderr = stderr
		return cr
	}()
	cr.run(ctx)
}

func runController(
	cityPath string,
	tomlPath string,
	cfg *config.City,
	configRev string,
	buildFn func(*config.City, runtime.Provider, beads.Store) DesiredStateResult,
	buildFnWithSessionBeads func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult,
	sp runtime.Provider,
	dops drainOps,
	poolSessions map[string]time.Duration,
	poolDeathHandlers map[string]poolDeathInfo,
	initialWatchTargets []config.WatchTarget,
	rec events.Recorder,
	eventProv events.Provider,
	stdout, stderr io.Writer,
) int {
	return runControllerWithParams(controllerRunParams{
		cityPath:  cityPath,
		tomlPath:  tomlPath,
		cfg:       cfg,
		configRev: configRev,
		build: controllerRunBuild{
			buildFn:                 buildFn,
			buildFnWithSessionBeads: buildFnWithSessionBeads,
		},
		runtime: controllerRunRuntime{
			sp:                sp,
			dops:              dops,
			poolSessions:      poolSessions,
			poolDeathHandlers: poolDeathHandlers,
			watchTargets:      initialWatchTargets,
			rec:               rec,
			eventProv:         eventProv,
		},
		output: controllerRunOutput{stdout: stdout, stderr: stderr},
	})
}
