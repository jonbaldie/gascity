package main

import (
	"context"
	"io"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

func reconcileSessionBeads(
	ctx context.Context,
	sessions []beads.Bead,
	desiredState map[string]TemplateParams,
	configuredNames map[string]bool,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	dops drainOps,
	assignedWorkBeads []beads.Bead,
	readyWaitSet map[string]bool,
	dt *drainTracker,
	poolDesired map[string]int,
	storeQueryPartial bool,
	workSet map[string]bool,
	cityName string,
	it idleTracker,
	clk clock.Clock,
	rec events.Recorder,
	startupTimeout time.Duration,
	driftDrainTimeout time.Duration,
	stdout, stderr io.Writer,
) int {
	return reconcileSessionBeadsAtPath(
		ctx, "", sessions, desiredState, configuredNames, cfg, sp, store, dops, assignedWorkBeads, nil, readyWaitSet, dt,
		poolDesired, storeQueryPartial, workSet, cityName, it, clk, rec, startupTimeout, driftDrainTimeout, stdout, stderr,
	)
}

func reconcileSessionBeadsAtPath(
	ctx context.Context,
	_ string,
	sessions []beads.Bead,
	desiredState map[string]TemplateParams,
	configuredNames map[string]bool,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	dops drainOps,
	assignedWorkBeads []beads.Bead,
	rigStores map[string]beads.Store,
	readyWaitSet map[string]bool,
	dt *drainTracker,
	poolDesired map[string]int,
	storeQueryPartial bool,
	workSet map[string]bool,
	cityName string,
	it idleTracker,
	clk clock.Clock,
	rec events.Recorder,
	startupTimeout time.Duration,
	driftDrainTimeout time.Duration,
	stdout, stderr io.Writer,
) int {
	return runSessionReconciler(reconcileSessionRequest{
		inputs: reconcileSessionInputs{
			ctx: ctx, cityPath: "", sessions: sessions, desiredState: desiredState,
			configuredNames: configuredNames, assignedWorkBeads: assignedWorkBeads,
			rigStores: rigStores, readyWaitSet: readyWaitSet, poolDesired: poolDesired,
			storeQueryPartial: storeQueryPartial, workSet: workSet, cityName: cityName,
		},
		services: reconcileSessionServices{
			cfg: cfg, sp: sp, store: store, dops: dops, dt: dt, it: it, clk: clk, rec: rec,
		},
		output: reconcileSessionOutput{
			startupTimeout: startupTimeout, driftDrainTimeout: driftDrainTimeout,
			stdout: stdout, stderr: stderr,
		},
	})
}
