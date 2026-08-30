package telemetry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/metric"
)

type capturedMetric struct {
	name  string
	ctx   context.Context
	value float64
}

type metricSink struct {
	mu      sync.Mutex
	metrics []capturedMetric
}

func (s *metricSink) add(ctx context.Context, name string, value float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = append(s.metrics, capturedMetric{name: name, ctx: ctx, value: value})
}

type captureMeterProvider struct {
	metric.MeterProvider
	meter *captureMeter
}

func (p *captureMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return p.meter
}

type captureMeter struct {
	metric.Meter
	sink *metricSink
}

func (m *captureMeter) Int64Counter(name string, _ ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return &captureInt64Counter{name: name, sink: m.sink}, nil
}

func (m *captureMeter) Int64Gauge(name string, _ ...metric.Int64GaugeOption) (metric.Int64Gauge, error) {
	return &captureInt64Gauge{name: name, sink: m.sink}, nil
}

func (m *captureMeter) Float64Histogram(name string, _ ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return &captureFloat64Histogram{name: name, sink: m.sink}, nil
}

type captureInt64Counter struct {
	metric.Int64Counter
	name string
	sink *metricSink
}

func (c *captureInt64Counter) Add(ctx context.Context, incr int64, _ ...metric.AddOption) {
	c.sink.add(ctx, c.name, float64(incr))
}

type captureInt64Gauge struct {
	metric.Int64Gauge
	name string
	sink *metricSink
}

func (g *captureInt64Gauge) Record(ctx context.Context, value int64, _ ...metric.RecordOption) {
	g.sink.add(ctx, g.name, float64(value))
}

type captureFloat64Histogram struct {
	metric.Float64Histogram
	name string
	sink *metricSink
}

func (h *captureFloat64Histogram) Record(ctx context.Context, value float64, _ ...metric.RecordOption) {
	h.sink.add(ctx, h.name, value)
}

type capturedLog struct {
	ctx context.Context
	rec otellog.Record
}

type logSink struct {
	mu   sync.Mutex
	logs []capturedLog
}

type captureLoggerProvider struct {
	otellog.LoggerProvider
	logger *captureLogger
}

func (p *captureLoggerProvider) Logger(string, ...otellog.LoggerOption) otellog.Logger {
	return p.logger
}

type captureLogger struct {
	otellog.Logger
	sink *logSink
}

func (l *captureLogger) Emit(ctx context.Context, rec otellog.Record) {
	l.sink.mu.Lock()
	defer l.sink.mu.Unlock()
	l.sink.logs = append(l.sink.logs, capturedLog{ctx: ctx, rec: rec.Clone()})
}

func (l *captureLogger) Enabled(context.Context, otellog.EnabledParameters) bool {
	return true
}

func TestRecordersPreserveContextAndEmitPayloads(t *testing.T) {
	metricSink := &metricSink{}
	logSink := &logSink{}
	oldMeterProvider := otel.GetMeterProvider()
	oldLoggerProvider := global.GetLoggerProvider()
	otel.SetMeterProvider(&captureMeterProvider{meter: &captureMeter{sink: metricSink}})
	global.SetLoggerProvider(&captureLoggerProvider{logger: &captureLogger{sink: logSink}})
	t.Cleanup(func() {
		otel.SetMeterProvider(oldMeterProvider)
		global.SetLoggerProvider(oldLoggerProvider)
	})
	resetInstruments(t)

	type contextKey struct{}
	marker := &struct{}{}
	ctx := context.WithValue(context.Background(), contextKey{}, marker)
	boom := errors.New("boom")

	t.Setenv("GC_LOG_BD_OUTPUT", "true")
	cases := []struct {
		name       string
		body       string
		severity   otellog.Severity
		metricName string
		metricVal  float64
		attrs      map[string]otellog.Value
		call       func(context.Context)
	}{
		{
			name: "agent start", body: "agent.start", severity: otellog.SeverityInfo, metricName: "gc.agent.starts.total", metricVal: 1,
			attrs: map[string]otellog.Value{"session": otellog.StringValue("session"), "agent": otellog.StringValue("agent"), "status": otellog.StringValue("ok"), "error": otellog.StringValue("")},
			call:  func(ctx context.Context) { RecordAgentStart(ctx, "session", "agent", nil) },
		},
		{
			name: "agent stop", body: "agent.stop", severity: otellog.SeverityError, metricName: "gc.agent.stops.total", metricVal: 1,
			attrs: map[string]otellog.Value{"session": otellog.StringValue("session"), "reason": otellog.StringValue("reason"), "status": otellog.StringValue("error"), "error": otellog.StringValue("boom")},
			call:  func(ctx context.Context) { RecordAgentStop(ctx, "session", "reason", boom) },
		},
		{
			name: "agent crash", body: "agent.crash", severity: otellog.SeverityWarn, metricName: "gc.agent.crashes.total", metricVal: 1,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent"), "last_output": otellog.StringValue("output")},
			call:  func(ctx context.Context) { RecordAgentCrash(ctx, "agent", "output") },
		},
		{
			name: "agent quarantine", body: "agent.quarantine", severity: otellog.SeverityWarn, metricName: "gc.agent.quarantines.total", metricVal: 1,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent")},
			call:  func(ctx context.Context) { RecordAgentQuarantine(ctx, "agent") },
		},
		{
			name: "agent idle kill", body: "agent.idle_kill", severity: otellog.SeverityInfo, metricName: "gc.agent.idle_kills.total", metricVal: 1,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent")},
			call:  func(ctx context.Context) { RecordAgentIdleKill(ctx, "agent") },
		},
		{
			name: "reconcile", body: "reconcile.cycle", severity: otellog.SeverityInfo, metricName: "gc.reconcile.cycles.total", metricVal: 1,
			attrs: map[string]otellog.Value{"started": otellog.IntValue(2), "stopped": otellog.IntValue(3), "skipped": otellog.IntValue(4)},
			call:  func(ctx context.Context) { RecordReconcileCycle(ctx, 2, 3, 4) },
		},
		{
			name: "nudge", body: "session.nudge", severity: otellog.SeverityError, metricName: "gc.session.nudges.total", metricVal: 1,
			attrs: map[string]otellog.Value{"target": otellog.StringValue("agent"), "status": otellog.StringValue("error"), "error": otellog.StringValue("boom")},
			call:  func(ctx context.Context) { RecordNudge(ctx, "agent", boom) },
		},
		{
			name: "config reload", body: "config.reload", severity: otellog.SeverityInfo, metricName: "gc.config.reloads.total", metricVal: 1,
			attrs: map[string]otellog.Value{"revision": otellog.StringValue("rev"), "status": otellog.StringValue("ok"), "source": otellog.StringValue("source"), "outcome": otellog.StringValue("applied"), "warning_count": otellog.IntValue(2), "error": otellog.StringValue("")},
			call:  func(ctx context.Context) { RecordConfigReload(ctx, "rev", "source", "applied", 2, nil) },
		},
		{
			name: "controller", body: "controller.lifecycle", severity: otellog.SeverityInfo, metricName: "gc.controller.lifecycle.total", metricVal: 1,
			attrs: map[string]otellog.Value{"event": otellog.StringValue("started")},
			call:  func(ctx context.Context) { RecordControllerLifecycle(ctx, "started") },
		},
		{
			name: "sling", body: "sling.dispatch", severity: otellog.SeverityInfo, metricName: "gc.sling.dispatches.total", metricVal: 1,
			attrs: map[string]otellog.Value{"target": otellog.StringValue("agent"), "target_type": otellog.StringValue("worker"), "method": otellog.StringValue("bead"), "status": otellog.StringValue("ok"), "error": otellog.StringValue("")},
			call:  func(ctx context.Context) { RecordSling(ctx, "agent", "worker", "bead", nil) },
		},
		{
			name: "bead health", body: "", severity: otellog.SeverityUndefined, metricName: "gc.bead_store.healthy", metricVal: 1,
			call: func(ctx context.Context) { RecordBeadStoreHealth(ctx, "city", true) },
		},
		{
			name: "bd call", body: "bd.call", severity: otellog.SeverityInfo, metricName: "gc.bd.calls.total", metricVal: 1,
			attrs: map[string]otellog.Value{"subcommand": otellog.StringValue("list"), "args": otellog.StringValue("list --all"), "duration_ms": otellog.Float64Value(12.5), "status": otellog.StringValue("ok"), "error": otellog.StringValue(""), "stdout": otellog.StringValue("stdout"), "stderr": otellog.StringValue("stderr")},
			call: func(ctx context.Context) {
				RecordBDCall(ctx, []string{"list", "--all"}, 12.5, nil, []byte("stdout"), "stderr")
			},
		},
		{
			name: "pool spawn", body: "pool.spawn", severity: otellog.SeverityInfo, metricName: "gc.pool.spawns.total", metricVal: 1,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent"), "instance": otellog.IntValue(2)},
			call:  func(ctx context.Context) { RecordPoolSpawn(ctx, "agent", 2) },
		},
		{
			name: "pool remove", body: "pool.remove", severity: otellog.SeverityInfo, metricName: "gc.pool.removes.total", metricVal: 1,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent"), "reason": otellog.StringValue("drain")},
			call:  func(ctx context.Context) { RecordPoolRemove(ctx, "agent", "drain") },
		},
		{
			name: "pool check", body: "pool.check", severity: otellog.SeverityError, metricName: "gc.pool.check.duration_ms", metricVal: 12.5,
			attrs: map[string]otellog.Value{"agent": otellog.StringValue("agent"), "duration_ms": otellog.Float64Value(12.5), "desired": otellog.IntValue(2), "status": otellog.StringValue("error"), "error": otellog.StringValue("boom")},
			call:  func(ctx context.Context) { RecordPoolCheck(ctx, "agent", 12.5, 2, boom) },
		},
		{
			name: "mail", body: "mail.operation", severity: otellog.SeverityInfo, metricName: "gc.mail.operations.total", metricVal: 1,
			attrs: map[string]otellog.Value{"operation": otellog.StringValue("send"), "status": otellog.StringValue("ok"), "error": otellog.StringValue("")},
			call:  func(ctx context.Context) { RecordMailOp(ctx, "send", nil) },
		},
		{
			name: "http fast", body: "http.request", severity: otellog.SeverityInfo, metricName: "gc.http.requests.total", metricVal: 1,
			attrs: map[string]otellog.Value{"method": otellog.StringValue("GET"), "route": otellog.StringValue("/health"), "status": otellog.IntValue(200), "duration_ms": otellog.Float64Value(5), "data_source": otellog.StringValue("memory"), "status_class": otellog.StringValue("ok")},
			call:  func(ctx context.Context) { RecordHTTPRequest(ctx, "GET", "/health", 200, 5, "memory") },
		},
		{
			name: "http slow error", body: "http.request", severity: otellog.SeverityWarn, metricName: "gc.http.requests.total", metricVal: 1,
			attrs: map[string]otellog.Value{"method": otellog.StringValue("POST"), "route": otellog.StringValue("/api"), "status": otellog.IntValue(500), "duration_ms": otellog.Float64Value(1001), "data_source": otellog.StringValue("bd"), "status_class": otellog.StringValue("error")},
			call:  func(ctx context.Context) { RecordHTTPRequest(ctx, "POST", "/api", 500, 1001, "bd") },
		},
		{
			name: "drain", body: "drain.transition", severity: otellog.SeverityInfo, metricName: "gc.drain.transitions.total", metricVal: 1,
			attrs: map[string]otellog.Value{"session": otellog.StringValue("session"), "reason": otellog.StringValue("timeout"), "transition": otellog.StringValue("begin")},
			call:  func(ctx context.Context) { RecordDrainTransition(ctx, "session", "timeout", "begin") },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metricSink.mu.Lock()
			metricBefore := len(metricSink.metrics)
			logSink.mu.Lock()
			logBefore := len(logSink.logs)
			logSink.mu.Unlock()
			metricSink.mu.Unlock()

			tc.call(ctx)

			metricSink.mu.Lock()
			if len(metricSink.metrics) != metricBefore+1 && tc.name != "bd call" && tc.name != "http fast" && tc.name != "http slow error" {
				t.Fatalf("metric observations = %d, want %d", len(metricSink.metrics)-metricBefore, 1)
			}
			metricAfter := append([]capturedMetric(nil), metricSink.metrics[metricBefore:]...)
			metricSink.mu.Unlock()
			if tc.name == "bd call" || tc.name == "http fast" || tc.name == "http slow error" {
				if len(metricAfter) != 2 {
					t.Fatalf("metric observations = %d, want 2", len(metricAfter))
				}
			}
			for _, observation := range metricAfter {
				if observation.name == tc.metricName && math.Abs(observation.value-tc.metricVal) < 1e-9 {
					if observation.ctx == nil || observation.ctx.Value(contextKey{}) != marker {
						t.Fatalf("metric %q did not preserve context", observation.name)
					}
				}
			}
			foundMetric := false
			for _, observation := range metricAfter {
				if observation.name == tc.metricName && math.Abs(observation.value-tc.metricVal) < 1e-9 {
					foundMetric = true
				}
			}
			if !foundMetric {
				t.Fatalf("metric %q with value %v not recorded: %#v", tc.metricName, tc.metricVal, metricAfter)
			}

			logSink.mu.Lock()
			logs := append([]capturedLog(nil), logSink.logs[logBefore:]...)
			logSink.mu.Unlock()
			if tc.body == "" {
				if len(logs) != 0 {
					t.Fatalf("health recorder emitted %d logs", len(logs))
				}
				return
			}
			if len(logs) != 1 {
				t.Fatalf("log records = %d, want 1", len(logs))
			}
			if logs[0].ctx == nil || logs[0].ctx.Value(contextKey{}) != marker {
				t.Fatal("log recorder did not preserve context")
			}
			assertCapturedRecord(t, logs[0].rec, tc.body, tc.severity, tc.attrs)
		})
	}
}

func assertCapturedRecord(t *testing.T, rec otellog.Record, body string, severity otellog.Severity, expected map[string]otellog.Value) {
	t.Helper()
	if got := rec.Body().AsString(); got != body {
		t.Errorf("record body = %q, want %q", got, body)
	}
	if got := rec.Severity(); got != severity {
		t.Errorf("record severity = %v, want %v", got, severity)
	}
	attrs := make(map[string]otellog.Value)
	rec.WalkAttributes(func(kv otellog.KeyValue) bool {
		attrs[kv.Key] = kv.Value
		return true
	})
	if len(attrs) != len(expected) {
		t.Errorf("record attributes = %v, want %v", formatValues(attrs), formatValues(expected))
	}
	for key, want := range expected {
		got, ok := attrs[key]
		if !ok {
			t.Errorf("record is missing attribute %q", key)
			continue
		}
		if !got.Equal(want) {
			t.Errorf("record attribute %q = %v, want %v", key, got, want)
		}
	}
}

func formatValues(values map[string]otellog.Value) map[string]string {
	formatted := make(map[string]string, len(values))
	for key, value := range values {
		formatted[key] = valueString(value)
	}
	return formatted
}

func valueString(value otellog.Value) string {
	switch value.Kind() {
	case otellog.KindString:
		return value.AsString()
	case otellog.KindInt64:
		return strconv.FormatInt(value.AsInt64(), 10)
	case otellog.KindFloat64:
		return fmt.Sprintf("%g", value.AsFloat64())
	default:
		return value.String()
	}
}
