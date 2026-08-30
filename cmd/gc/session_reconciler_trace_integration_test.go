package main

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

func setupTraceLifecycleTick(t *testing.T) (cityDir string, cfg *config.City, bead beads.Bead, tracer *SessionReconcilerTracer, armNow time.Time, cr *CityRuntime) {
	t.Helper()
	var err error
	cityDir = t.TempDir()
	writeCityTOML(t, cityDir, "trace-town", "mayor")

	cfg = func() *config.City {
		cfg := &config.City{}
		cfg.Workspace = config.Workspace{Name: "trace-town"}
		cfg.Session = config.SessionConfig{Provider: "fake"}
		cfg.Agents = []config.Agent{
			agentFixture(config.Agent{
				Name:              "polecat",
				Dir:               "repo",
				MinActiveSessions: intPtr(1),
				MaxActiveSessions: intPtr(1),
				ScaleCheck:        "",
				WorkQuery:         "",
			}, agentFixtureOptions{slingQuery: ""}),
		}
		return cfg
	}()

	store := beads.NewMemStore()
	bead, err = store.Create(beads.Bead{
		Title: "polecat",
		Metadata: map[string]string{
			"session_name":       "polecat-1",
			"template":           "repo/polecat",
			"agent_name":         "polecat",
			"state":              "active",
			"generation":         "1",
			"continuation_epoch": "1",
		},
	})
	if err != nil {
		t.Fatalf("Create bead: %v", err)
	}

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), bead.Metadata["session_name"], runtime.Config{}); err != nil {
		t.Fatalf("seed provider session: %v", err)
	}

	tracer = newSessionReconcilerTracer(cityDir, "trace-town", io.Discard)
	if !tracer.Enabled() {
		t.Fatal("tracer should be enabled")
	}
	armNow = time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
	if _, err := tracer.armStore.upsertArm(TraceArm{
		ScopeType:      TraceArmScopeTemplate,
		ScopeValue:     "repo/polecat",
		Source:         TraceArmSourceManual,
		Level:          TraceModeDetail,
		ArmedAt:        armNow,
		ExpiresAt:      armNow.Add(15 * time.Minute),
		LastExtendedAt: armNow,
		UpdatedAt:      armNow,
	}); err != nil {
		t.Fatalf("upsert arm: %v", err)
	}

	cr = func() *CityRuntime {
		cr := &CityRuntime{}
		cr.cityPath = cityDir
		cr.cityName = "trace-town"
		cr.cfg = cfg
		cr.sp = sp
		cr.trace = tracer
		cr.standaloneCityStore = store
		cr.sessionDrains = newDrainTracker()
		cr.rec = events.NewFake()
		cr.stdout = io.Discard
		cr.stderr = io.Discard
		return cr
	}()

	return cityDir, cfg, bead, tracer, armNow, cr
}

type traceLifecycleTickFlags struct {
	haveCycleStart        bool
	haveCycleResult       bool
	haveTraceControlStart bool
	haveInputSnapshot     bool
	haveTemplateConfig    bool
	haveTemplateSummary   bool
	haveSessionBaseline   bool
	haveSessionResult     bool
	cycleResult           SessionReconcilerTraceRecord
}

func scanTraceLifecycleTickRecords(t *testing.T, records []SessionReconcilerTraceRecord, cycle *sessionReconcilerTraceCycle) traceLifecycleTickFlags {
	t.Helper()
	var flags traceLifecycleTickFlags
	for _, rec := range records {
		if rec.TraceID != cycle.traceID {
			t.Fatalf("trace_id = %q, want %q", rec.TraceID, cycle.traceID)
		}
		if rec.TickID != cycle.tickID {
			t.Fatalf("tick_id = %q, want %q", rec.TickID, cycle.tickID)
		}
		if rec.TraceSchemaVersion != sessionReconcilerTraceSchemaVersion {
			t.Fatalf("trace_schema_version = %d, want %d", rec.TraceSchemaVersion, sessionReconcilerTraceSchemaVersion)
		}
		switch rec.RecordType {
		case TraceRecordCycleStart:
			flags.haveCycleStart = true
		case TraceRecordTraceControl:
			if rec.Fields["action"] == "start" && rec.Fields["scope_value"] == "repo/polecat" {
				flags.haveTraceControlStart = true
				if rec.TraceMode != TraceModeBaseline {
					t.Fatalf("trace_control trace_mode = %q, want baseline", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceAlwaysOn {
					t.Fatalf("trace_control trace_source = %q, want always_on", rec.TraceSource)
				}
			}
		case TraceRecordCycleInputSnapshot:
			flags.haveInputSnapshot = true
			if got := traceFieldInt(rec.Fields["desired_session_count"]); got != 1 {
				t.Fatalf("desired_session_count = %#v, want 1", rec.Fields["desired_session_count"])
			}
			if got := traceFieldInt(rec.Fields["open_session_count"]); got != 1 {
				t.Fatalf("open_session_count = %#v, want 1", rec.Fields["open_session_count"])
			}
		case TraceRecordTemplateConfig:
			if rec.Template == "repo/polecat" {
				flags.haveTemplateConfig = true
				if rec.TraceMode != TraceModeDetail {
					t.Fatalf("template config trace_mode = %q, want detail", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceManual {
					t.Fatalf("template config trace_source = %q, want manual", rec.TraceSource)
				}
			}
		case TraceRecordTemplateTickSummary:
			if rec.Template == "repo/polecat" {
				flags.haveTemplateSummary = true
				if rec.TraceMode != TraceModeBaseline {
					t.Fatalf("template summary trace_mode = %q, want baseline", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceAlwaysOn {
					t.Fatalf("template summary trace_source = %q, want always_on", rec.TraceSource)
				}
				if rec.EvaluationStatus != TraceEvaluationEligible {
					t.Fatalf("template summary evaluation_status = %q, want eligible", rec.EvaluationStatus)
				}
			}
		case TraceRecordSessionBaseline:
			if rec.Template == "repo/polecat" {
				flags.haveSessionBaseline = true
				if rec.TraceMode != TraceModeBaseline {
					t.Fatalf("session baseline trace_mode = %q, want baseline", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceAlwaysOn {
					t.Fatalf("session baseline trace_source = %q, want always_on", rec.TraceSource)
				}
			}
		case TraceRecordSessionResult:
			if rec.Template == "repo/polecat" {
				flags.haveSessionResult = true
				if rec.CompletenessStatus != TraceCompletenessComplete {
					t.Fatalf("session result completeness_status = %q, want complete", rec.CompletenessStatus)
				}
			}
		case TraceRecordCycleResult:
			flags.haveCycleResult = true
			flags.cycleResult = rec
		}
	}

	return flags
}

func requireTraceLifecycleTickFlags(t *testing.T, flags traceLifecycleTickFlags, records []SessionReconcilerTraceRecord) {
	t.Helper()
	if !flags.haveCycleStart {
		t.Fatal("missing cycle_start record")
	}
	if !flags.haveCycleResult {
		t.Fatal("missing cycle_result record")
	}
	if !flags.haveTraceControlStart {
		t.Fatal("missing trace_control start record")
	}
	if !flags.haveInputSnapshot {
		t.Fatal("missing cycle_input_snapshot record")
	}
	if !flags.haveTemplateConfig {
		t.Fatal("missing template_config_snapshot record")
	}
	if !flags.haveTemplateSummary {
		t.Fatal("missing template_tick_summary record")
	}
	if !flags.haveSessionBaseline {
		t.Fatal("missing session_baseline record")
	}
	if !flags.haveSessionResult {
		t.Fatal("missing session_result record")
	}
	if flags.cycleResult.CompletionStatus != TraceCompletionCompleted {
		t.Fatalf("cycle_result completion_status = %q, want completed", flags.cycleResult.CompletionStatus)
	}
	if got, want := flags.cycleResult.RecordCount, len(records)-1; got != want {
		t.Fatalf("cycle_result record_count = %d, want %d", got, want)
	}
	if got := flags.cycleResult.ConfigRevision; got != "rev-trace-1" {
		t.Fatalf("cycle_result config_revision = %q, want rev-trace-1", got)
	}
}

func TestSessionReconcilerTraceLifecycleRecordsTick(t *testing.T) {
	cityDir, cfg, bead, tracer, armNow, cr := setupTraceLifecycleTick(t)
	sessionBeads := newSessionBeadSnapshot([]beads.Bead{bead})
	cycle := tracer.BeginCycle(TraceTickTriggerPatrol, "controller_tick", armNow, cfg)
	if cycle == nil {
		t.Fatal("BeginCycle returned nil")
	}
	cycle.configRevision = "rev-trace-1"
	cycle.syncArms(armNow, cfg)

	result := DesiredStateResult{
		State: map[string]TemplateParams{
			"polecat-1": {
				TemplateName: "repo/polecat",
				SessionName:  "polecat-1",
				InstanceName: "polecat-1",
			},
		},
		ScaleCheckCounts: map[string]int{"repo/polecat": 1},
	}
	cr.beadReconcileTick(context.Background(), result, sessionBeads, cycle)
	if err := cycle.End(TraceCompletionCompleted, traceRecordPayload{"phase": "tick"}); err != nil {
		t.Fatalf("cycle.End: %v", err)
	}
	if err := tracer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records, err := ReadTraceRecords(traceCityRuntimeDir(cityDir), TraceFilter{TraceID: cycle.traceID})
	if err != nil {
		t.Fatalf("ReadTraceRecords: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("expected trace records, got none")
	}

	flags := scanTraceLifecycleTickRecords(t, records, cycle)
	requireTraceLifecycleTickFlags(t, flags, records)
}

type traceStartDrainWorld struct {
	cityDir   string
	cfg       *config.City
	store     *beads.MemStore
	startBead beads.Bead
	drainBead beads.Bead
	sp        *runtime.Fake
	tracer    *SessionReconcilerTracer
	armNow    time.Time
}

func setupTraceStartDrainWorld(t *testing.T) traceStartDrainWorld {
	t.Helper()
	cityDir := t.TempDir()
	writeCityTOML(t, cityDir, "trace-town", "mayor")

	cfg := func() *config.City {
		cfg := &config.City{}
		cfg.Workspace = config.Workspace{Name: "trace-town"}
		cfg.Session = config.SessionConfig{Provider: "fake"}
		cfg.Agents = []config.Agent{
			{Name: "worker", Dir: "repo", MaxActiveSessions: intPtr(1)},
			{Name: "db", Dir: "repo", MaxActiveSessions: intPtr(1)},
		}
		return cfg
	}()

	store := beads.NewMemStore()
	startBead, err := store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":       "worker-1",
			"template":           "repo/worker",
			"agent_name":         "worker",
			"provider":           "claude",
			"work_dir":           filepath.Join(cityDir, "repos", "worker"),
			"state":              "asleep",
			"generation":         "1",
			"continuation_epoch": "1",
		},
	})
	if err != nil {
		t.Fatalf("Create start bead: %v", err)
	}
	drainBead, err := store.Create(beads.Bead{
		Title:  "db",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":       "db-1",
			"template":           "repo/db",
			"agent_name":         "db",
			"provider":           "claude",
			"work_dir":           filepath.Join(cityDir, "repos", "db"),
			"state":              "active",
			"generation":         "1",
			"continuation_epoch": "1",
		},
	})
	if err != nil {
		t.Fatalf("Create drain bead: %v", err)
	}

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), drainBead.Metadata["session_name"], runtime.Config{}); err != nil {
		t.Fatalf("seed drain session: %v", err)
	}

	tracer := newSessionReconcilerTracer(cityDir, "trace-town", io.Discard)
	if !tracer.Enabled() {
		t.Fatal("tracer should be enabled")
	}
	armNow := time.Date(2026, 3, 8, 12, 10, 0, 0, time.UTC)
	for _, template := range []string{"repo/worker", "repo/db"} {
		if _, err := tracer.armStore.upsertArm(TraceArm{
			ScopeType:      TraceArmScopeTemplate,
			ScopeValue:     template,
			Source:         TraceArmSourceManual,
			Level:          TraceModeDetail,
			ArmedAt:        armNow,
			ExpiresAt:      armNow.Add(15 * time.Minute),
			LastExtendedAt: armNow,
			UpdatedAt:      armNow,
		}); err != nil {
			t.Fatalf("upsert arm %s: %v", template, err)
		}
	}

	return traceStartDrainWorld{cityDir: cityDir, cfg: cfg, store: store, startBead: startBead, drainBead: drainBead, sp: sp, tracer: tracer, armNow: armNow}
}

func runTraceStartDrainOps(t *testing.T, world traceStartDrainWorld) *sessionReconcilerTraceCycle {
	t.Helper()
	cfg := world.cfg
	store := world.store
	startBead := world.startBead
	drainBead := world.drainBead
	sp := world.sp
	tracer := world.tracer
	armNow := world.armNow
	cycle := tracer.BeginCycle(TraceTickTriggerPatrol, "controller_tick", armNow, cfg)
	if cycle == nil {
		t.Fatal("BeginCycle returned nil")
	}
	cycle.configRevision = "rev-trace-2"
	cycle.syncArms(armNow, cfg)

	startCand := startCandidate{
		session: &startBead,
		tp: TemplateParams{
			TemplateName: "repo/worker",
			SessionName:  "worker-1",
			InstanceName: "worker-1",
			Command:      "trace-worker --resume",
		},
	}
	wakeCount := executePlannedStartsTracedTest(context.Background(), []startCandidate{startCand}, cfg, map[string]TemplateParams{
		"worker-1": startCand.tp,
	}, plannedStartExecution{
		environment: plannedStartEnvironment{sp: sp, store: store, cityName: "trace-town", cityPath: ""},
		reporting:   plannedStartReporting{clk: clock.Real{}, rec: events.NewFake(), startupTimeout: 5 * time.Second, stdout: io.Discard, stderr: io.Discard, trace: cycle},
	})
	if wakeCount != 1 {
		t.Fatalf("wakeCount = %d, want 1", wakeCount)
	}

	drainTracker := newDrainTracker()
	drainTracker.set(drainBead.ID, &drainState{
		startedAt:  armNow.Add(-time.Minute),
		deadline:   armNow.Add(time.Minute),
		reason:     "idle",
		generation: 1,
	})
	drainLookup := func(id string) *beads.Bead {
		switch id {
		case drainBead.ID:
			clone := drainBead
			return &clone
		case startBead.ID:
			clone := startBead
			return &clone
		default:
			return nil
		}
	}
	wakeEvals := map[string]wakeEvaluation{
		drainBead.ID: {Reasons: nil},
	}
	advanceSessionDrainsWithSessionsTraced(
		drainTracker,
		sessionDrainAdvanceRequest{
			sp:            sp,
			store:         store,
			sessionLookup: drainLookup,
			sessions:      []beads.Bead{drainBead},
			wakeEvals:     wakeEvals,
			cfg:           cfg,
			poolDesired:   map[string]int{},
			clk:           clock.Real{},
			trace:         cycle,
		},
	)

	return cycle
}

func TestSessionReconcilerTraceStartAndDrainSubOps(t *testing.T) {
	world := setupTraceStartDrainWorld(t)
	cycle := runTraceStartDrainOps(t, world)
	if err := cycle.End(TraceCompletionCompleted, traceRecordPayload{"phase": "start-drain"}); err != nil {
		t.Fatalf("cycle.End: %v", err)
	}
	if err := world.tracer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records, err := ReadTraceRecords(traceCityRuntimeDir(world.cityDir), TraceFilter{TraceID: cycle.traceID})
	if err != nil {
		t.Fatalf("ReadTraceRecords: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("expected trace records, got none")
	}

	var haveStartOp, haveStartMutation, haveDrainMutation, haveCycleResult bool
	for _, rec := range records {
		switch rec.RecordType {
		case TraceRecordOperation:
			if rec.SiteCode == TraceSiteLifecycleStartRun {
				haveStartOp = true
				if rec.TraceMode != TraceModeDetail {
					t.Fatalf("start operation trace_mode = %q, want detail", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceManual {
					t.Fatalf("start operation trace_source = %q, want manual", rec.TraceSource)
				}
				if rec.OutcomeCode != TraceOutcomeSuccess {
					t.Fatalf("start operation outcome = %q, want success", rec.OutcomeCode)
				}
			}
		case TraceRecordMutation:
			if rec.SiteCode == TraceSiteMutationBeadMetadata && rec.Fields["template"] == "repo/worker" {
				haveStartMutation = true
			}
			if rec.SiteCode == TraceSiteMutationRuntimeMeta && rec.Fields["template"] == "repo/db" && rec.Fields["field"] == "GC_DRAIN_ACK" {
				haveDrainMutation = true
				if rec.TraceMode != TraceModeDetail {
					t.Fatalf("drain mutation trace_mode = %q, want detail", rec.TraceMode)
				}
				if rec.TraceSource != TraceSourceManual {
					t.Fatalf("drain mutation trace_source = %q, want manual", rec.TraceSource)
				}
				if rec.OutcomeCode != TraceOutcomeSuccess {
					t.Fatalf("drain mutation outcome = %q, want success", rec.OutcomeCode)
				}
			}
		case TraceRecordCycleResult:
			haveCycleResult = true
			if rec.CompletionStatus != TraceCompletionCompleted {
				t.Fatalf("cycle_result completion_status = %q, want completed", rec.CompletionStatus)
			}
		}
	}

	if !haveStartOp {
		t.Fatal("missing start execute operation record")
	}
	if !haveStartMutation {
		t.Fatal("missing start mutation record")
	}
	if !haveDrainMutation {
		t.Fatal("missing drain GC_DRAIN_ACK mutation record")
	}
	if !haveCycleResult {
		t.Fatal("missing cycle_result record")
	}
}

func traceFieldInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int8:
		return int(n)
	case int16:
		return int(n)
	case int32:
		return int(n)
	case int64:
		return int(n)
	case uint:
		return int(n)
	case uint8:
		return int(n)
	case uint16:
		return int(n)
	case uint32:
		return int(n)
	case uint64:
		return int(n)
	case float32:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}
