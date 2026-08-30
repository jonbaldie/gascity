package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunnerRunExecutesAllStepKinds(t *testing.T) {
	dir := t.TempDir()
	eventPath := filepath.Join(dir, "events.jsonl")
	transcriptPath := filepath.Join(dir, "transcript.jsonl")
	statePath := filepath.Join(dir, "state.txt")
	outputPath := filepath.Join(dir, "nested", "output.txt")
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	cfg := HelperConfig{
		Profile: &Profile{
			Name:     "run-profile",
			Provider: "run-provider",
			Launch:   LaunchSpec{Startup: StartupSpec{Outcome: "ready"}},
		},
		Scenario: Scenario{
			Name: "all-actions",
			Steps: []Step{
				{Action: "startup", Message: "booted", Metadata: map[string]string{"phase": "boot"}},
				{ID: "state", Action: "emit_state", State: "busy", Message: "working"},
				{ID: "transcript", Action: "append_transcript", Message: "turn", Transcript: TranscriptEvent{
					Role: "assistant", Type: "tool_result", Text: "done", ToolUseID: "tool-1", ToolName: "Read",
					Content: "content", IsError: true, Metadata: map[string]string{"source": "test"},
				}},
				{ID: "interaction", Action: "emit_interaction", State: "step-state", Message: "approval", Metadata: map[string]string{"step": "yes"}, Interaction: InteractionEvent{
					Kind: "approval", RequestID: "req-1", Prompt: "continue?", Response: "yes", State: "interaction-state",
					Options: []string{"yes", "no"}, Metadata: map[string]string{"source": "interaction"},
				}},
				{ID: "write", Action: "write_file", Path: outputPath, Content: "first", Message: "write", Metadata: map[string]string{"kind": "file"}},
				{ID: "append", Action: "write_file", Path: outputPath, Content: "+second", Append: true},
				{ID: "sleep", Action: "sleep", Delay: "1ns"},
				{ID: "exit", Action: "exit", Message: "finished"},
			},
		},
		Output: OutputSpec{EventLogPath: eventPath, TranscriptPath: transcriptPath, StatePath: statePath},
	}

	var stdout bytes.Buffer
	if err := (Runner{Now: func() time.Time { return now }}).Run(context.Background(), cfg, &stdout); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, err := os.ReadFile(outputPath); err != nil {
		t.Fatalf("read output: %v", err)
	} else if string(got) != "first+second" {
		t.Fatalf("output = %q, want first+second", got)
	}
	if got, err := os.ReadFile(statePath); err != nil {
		t.Fatalf("read state: %v", err)
	} else if string(got) != "interaction-state\n" {
		t.Fatalf("state = %q, want interaction-state", got)
	}

	stdoutEvents := decodeEventLines(t, stdout.String())
	logEvents := readEvents(t, eventPath)
	if len(stdoutEvents) != 7 || len(logEvents) != 7 {
		t.Fatalf("event counts stdout=%d log=%d, want 7", len(stdoutEvents), len(logEvents))
	}
	wantKinds := []string{"state_transition", "state_transition", "transcript_append", "interaction", "file_write", "file_write", "exit"}
	for i, want := range wantKinds {
		if i >= len(stdoutEvents) || stdoutEvents[i].Kind != want {
			t.Errorf("event %d kind = %q, want %q", i, stdoutEvents[i].Kind, want)
		}
	}
	if stdoutEvents[0].Provider != "run-provider" || stdoutEvents[0].Scenario != "all-actions" || stdoutEvents[0].Step != "step-01" || stdoutEvents[0].State != "ready" {
		t.Fatalf("startup event = %+v", stdoutEvents[0])
	}
	if !stdoutEvents[0].Time.Equal(now) {
		t.Fatalf("startup time = %s, want %s", stdoutEvents[0].Time, now)
	}
	if stdoutEvents[0].Metadata["phase"] != "boot" || stdoutEvents[0].Message != "booted" {
		t.Fatalf("startup event metadata/message = %+v %q", stdoutEvents[0].Metadata, stdoutEvents[0].Message)
	}
	if got := stdoutEvents[1]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "state" || got.State != "busy" || got.Message != "working" || !got.Time.Equal(now) {
		t.Fatalf("state event = %+v", got)
	}
	if got := stdoutEvents[2]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "transcript" || got.Message != "turn" || !got.Time.Equal(now) || got.Sequence != 1 || got.Transcript == nil || got.Transcript.Role != "assistant" || got.Transcript.Type != "tool_result" || got.Transcript.Text != "done" || got.Transcript.ToolName != "Read" || got.Transcript.ToolUseID != "tool-1" || got.Transcript.Content != "content" || got.Transcript.IsError != true || got.Transcript.Metadata["source"] != "test" {
		t.Fatalf("transcript event = %+v", got)
	}
	if got := stdoutEvents[3]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "interaction" || got.State != "interaction-state" || got.Message != "approval" || !got.Time.Equal(now) || got.Interaction == nil || got.Interaction.Kind != "approval" || got.Interaction.RequestID != "req-1" || got.Interaction.Prompt != "continue?" || got.Interaction.Response != "yes" || got.Interaction.State != "interaction-state" || len(got.Interaction.Options) != 2 || got.Interaction.Options[0] != "yes" || got.Interaction.Options[1] != "no" || got.Interaction.Metadata["source"] != "interaction" || got.Metadata["step"] != "yes" || got.Metadata["source"] != "interaction" {
		t.Fatalf("interaction event = %+v", got)
	}
	if got := stdoutEvents[4]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "write" || got.Path != outputPath || got.Message != "write" || !got.Time.Equal(now) || got.Metadata["kind"] != "file" {
		t.Fatalf("file event = %+v", got)
	}
	if got := stdoutEvents[5]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "append" || got.Path != outputPath || got.Message != "" || !got.Time.Equal(now) {
		t.Fatalf("append file event = %+v", got)
	}
	if got := stdoutEvents[6]; got.Provider != "run-provider" || got.Scenario != "all-actions" || got.Step != "exit" || got.Message != "finished" || !got.Time.Equal(now) {
		t.Fatalf("exit event = %+v", got)
	}

	transcript := decodeJSONLines(t, transcriptPath)
	if len(transcript) != 1 {
		t.Fatalf("transcript records = %d, want 1", len(transcript))
	}
	for key, want := range map[string]any{
		"time": now.Format(time.RFC3339Nano), "sequence": float64(1),
		"role": "assistant", "type": "tool_result", "text": "done", "tool_use_id": "tool-1", "tool_name": "Read",
		"content": "content", "is_error": true,
	} {
		if transcript[0][key] != want {
			t.Errorf("transcript[%q] = %#v, want %#v", key, transcript[0][key], want)
		}
	}
	metadata, ok := transcript[0]["metadata"].(map[string]any)
	if !ok || metadata["source"] != "test" {
		t.Fatalf("transcript metadata = %#v", transcript[0]["metadata"])
	}
}

func TestRunnerStartupControlAndStepControl(t *testing.T) {
	dir := t.TempDir()
	startPath := filepath.Join(dir, "start")
	stepPath := filepath.Join(dir, "step")
	if err := os.WriteFile(startPath, []byte("started"), 0o644); err != nil {
		t.Fatalf("write start control: %v", err)
	}
	if err := os.WriteFile(stepPath, []byte("ignore\nproceed\n"), 0o644); err != nil {
		t.Fatalf("write step control: %v", err)
	}
	cfg := HelperConfig{
		Profile: &Profile{
			Name:     "controlled",
			Provider: "provider",
			Launch:   LaunchSpec{Startup: StartupSpec{RequireControlFile: true}},
		},
		Scenario: Scenario{Name: "controlled-run", Steps: []Step{
			{ID: "wait", Action: "wait_for_control", Path: stepPath, ExpectControl: "proceed", Message: "go"},
		}},
		Output:  OutputSpec{},
		Control: ControlSpec{StartFile: startPath, StartupTimeout: "100ms", PollInterval: "1ms"},
	}
	var stdout bytes.Buffer
	if err := (Runner{Now: func() time.Time { return time.Unix(0, 0) }}).Run(context.Background(), cfg, &stdout); err != nil {
		t.Fatalf("Run: %v", err)
	}
	events := decodeEventLines(t, stdout.String())
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3", len(events))
	}
	for i, want := range []string{"control_waiting", "control_observed", "control_observed"} {
		if events[i].Kind != want {
			t.Errorf("event %d kind = %q, want %q", i, events[i].Kind, want)
		}
	}
	for i, event := range events {
		if event.Provider != "provider" || event.Scenario != "controlled-run" || event.Time.IsZero() {
			t.Errorf("event %d identity/time = %+v", i, event)
		}
	}
	if events[0].Path != startPath || events[0].Message != "waiting for startup control" ||
		events[1].Path != startPath || events[1].Message != "startup control observed" ||
		events[2].Path != stepPath || events[2].Step != "wait" || events[2].Message != "go" {
		t.Fatalf("control events = %+v", events)
	}
}

func TestRunnerUsesScenarioProfileAndEnvironmentOverrides(t *testing.T) {
	dir := t.TempDir()
	envEventPath := filepath.Join(dir, "env-events.jsonl")
	outputEventPath := filepath.Join(dir, "output-events.jsonl")
	startPath := filepath.Join(dir, "configured-start")
	envStartPath := filepath.Join(dir, "env-start")
	if err := os.WriteFile(startPath, nil, 0o644); err != nil {
		t.Fatalf("write configured start: %v", err)
	}
	if err := os.WriteFile(envStartPath, nil, 0o644); err != nil {
		t.Fatalf("write env start: %v", err)
	}
	t.Setenv("GC_FAKE_WORKER_EVENT_LOG_PATH", envEventPath)
	t.Setenv("GC_FAKE_WORKER_START_FILE", envStartPath)
	cfg := HelperConfig{
		Profile: &Profile{Name: "outer", Provider: "outer", Launch: LaunchSpec{Startup: StartupSpec{RequireControlFile: true}}},
		Scenario: Scenario{
			Name:    "scenario-profile",
			Profile: &Profile{Name: "inner", Provider: "inner", Launch: LaunchSpec{Startup: StartupSpec{RequireControlFile: true}}},
			Steps:   []Step{{Action: "startup"}},
		},
		Output:  OutputSpec{EventLogPath: outputEventPath},
		Control: ControlSpec{StartFile: startPath, StartupTimeout: "100ms", PollInterval: "1ms"},
	}
	var stdout bytes.Buffer
	if err := (Runner{}).Run(context.Background(), cfg, &stdout); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(envEventPath); err != nil {
		t.Fatalf("environment event log was not used: %v", err)
	}
	if _, err := os.Stat(outputEventPath); !os.IsNotExist(err) {
		t.Fatalf("configured event log exists, stat error=%v", err)
	}
	events := readEvents(t, envEventPath)
	if len(events) != 3 || events[0].Provider != "inner" || events[0].Path != envStartPath {
		t.Fatalf("environment override events = %+v", events)
	}
	if events[2].State != "ready" {
		t.Fatalf("startup state = %q, want ready", events[2].State)
	}
}

func TestRunnerAndOutputHelpersReturnErrors(t *testing.T) {
	if err := (Runner{}).Run(context.Background(), HelperConfig{}, io.Discard); err == nil || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid Run error = %v, want ErrInvalidConfig", err)
	}

	dir := t.TempDir()
	parentFile := filepath.Join(dir, "parent")
	if err := os.WriteFile(parentFile, []byte("file"), 0o644); err != nil {
		t.Fatalf("write parent file: %v", err)
	}
	if _, err := openOutputs(OutputSpec{EventLogPath: filepath.Join(parentFile, "events")}); err == nil {
		t.Fatal("openOutputs succeeded below a regular file")
	}
	if err := writeState(filepath.Join(parentFile, "state"), "ready"); err == nil {
		t.Fatal("writeState succeeded below a regular file")
	}
	if err := writeFile(filepath.Join(parentFile, "out"), "content", false); err == nil {
		t.Fatal("writeFile succeeded below a regular file")
	}
	if err := appendTranscript(filepath.Join(parentFile, "transcript"), 1, time.Time{}, TranscriptEvent{}); err == nil {
		t.Fatal("appendTranscript succeeded below a regular file")
	}

	var writer errorWriter
	if err := writeEvent(&writer, Event{Kind: "error"}); err == nil {
		t.Fatal("writeEvent swallowed writer error")
	}
	if err := writeEvent(nil, Event{}); err != nil {
		t.Fatalf("writeEvent(nil): %v", err)
	}

	if got, err := openAppendFile(filepath.Join(dir, "logs", "events")); err != nil {
		t.Fatalf("openAppendFile: %v", err)
	} else {
		if err := got.Close(); err != nil {
			t.Fatalf("close append file: %v", err)
		}
	}
	if err := appendTranscript("", 1, time.Time{}, TranscriptEvent{}); err != nil {
		t.Fatalf("appendTranscript empty path: %v", err)
	}
	if err := writeState("", ""); err != nil {
		t.Fatalf("writeState empty path: %v", err)
	}
}

func TestRunAndFileHelpersCoverBoundaries(t *testing.T) {
	if got := stepIdentifier(Step{ID: "explicit"}, 4); got != "explicit" {
		t.Fatalf("explicit step identifier = %q", got)
	}
	if got := stepIdentifier(Step{}, 4); got != "step-05" {
		t.Fatalf("generated step identifier = %q", got)
	}

	for _, tt := range []struct {
		name string
		cfg  ControlSpec
		want time.Duration
	}{
		{name: "timeout default", cfg: ControlSpec{}, want: DefaultStartupTimeout},
		{name: "timeout valid", cfg: ControlSpec{StartupTimeout: "2ms"}, want: 2 * time.Millisecond},
		{name: "timeout zero", cfg: ControlSpec{StartupTimeout: "0s"}, want: DefaultStartupTimeout},
		{name: "timeout negative", cfg: ControlSpec{StartupTimeout: "-1ms"}, want: DefaultStartupTimeout},
	} {
		if got := tt.cfg.timeout(); got != tt.want {
			t.Errorf("%s = %s, want %s", tt.name, got, tt.want)
		}
	}
	for _, tt := range []struct {
		name string
		cfg  ControlSpec
		want time.Duration
	}{
		{name: "poll default", cfg: ControlSpec{}, want: DefaultPollInterval},
		{name: "poll valid", cfg: ControlSpec{PollInterval: "2ms"}, want: 2 * time.Millisecond},
		{name: "poll zero", cfg: ControlSpec{PollInterval: "0s"}, want: DefaultPollInterval},
		{name: "poll negative", cfg: ControlSpec{PollInterval: "-1ms"}, want: DefaultPollInterval},
	} {
		if got := tt.cfg.pollInterval(); got != tt.want {
			t.Errorf("%s = %s, want %s", tt.name, got, tt.want)
		}
	}

	profile := Profile{Name: "outer", Provider: "outer"}
	inner := Profile{Name: "inner", Provider: "inner"}
	if got := (HelperConfig{Profile: &profile, Scenario: Scenario{Profile: &inner}}).resolvedProfile(); got.Name != "inner" {
		t.Fatalf("scenario profile = %+v, want inner", got)
	}
	if got := (HelperConfig{Profile: &profile}).resolvedProfile(); got.Name != "outer" {
		t.Fatalf("top-level profile = %+v, want outer", got)
	}

	if got := mergeMetadata(nil, nil); got != nil {
		t.Fatalf("mergeMetadata empty = %#v, want nil", got)
	}
	got := mergeMetadata(map[string]string{"same": "first", "keep": "yes"}, map[string]string{"same": "second"})
	if got["same"] != "second" || got["keep"] != "yes" {
		t.Fatalf("mergeMetadata = %#v", got)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "file")
	if err := writeFile(path, "one", false); err != nil {
		t.Fatalf("writeFile overwrite: %v", err)
	}
	if err := writeFile(path, "two", true); err != nil {
		t.Fatalf("writeFile append: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "onetwo" {
		t.Fatalf("writeFile result = %q, err=%v", data, err)
	}
	if err := writeState(filepath.Join(dir, "state", "value"), "ready"); err != nil {
		t.Fatalf("writeState: %v", err)
	}

	controlPath := filepath.Join(dir, "control")
	if data, ok, err := fileContentSatisfied(controlPath, "", "control"); err != nil || ok || data != "" {
		t.Fatalf("missing file result = %q, %v, %v", data, ok, err)
	}
	if err := os.WriteFile(controlPath, []byte("ignore\n expected \n"), 0o644); err != nil {
		t.Fatalf("write control: %v", err)
	}
	if data, ok, err := fileContentSatisfied(controlPath, "expected", "control"); err != nil || !ok || data == "" {
		t.Fatalf("matching file result = %q, %v, %v", data, ok, err)
	}
	if _, ok, err := fileContentSatisfied(controlPath, "missing", "control"); err != nil || ok {
		t.Fatalf("nonmatching file result = %v, %v", ok, err)
	}
	if data, ok, err := fileContentSatisfied(controlPath, "", "control"); err != nil || !ok || data != "ignore\n expected \n" {
		t.Fatalf("empty expectation result = %q, %v, %v", data, ok, err)
	}
	if _, _, err := fileContentSatisfied(dir, "", "control"); err == nil || !strings.Contains(err.Error(), "read control file") {
		t.Fatalf("directory read error = %v", err)
	}
	longPath := filepath.Join(dir, "long")
	if err := os.WriteFile(longPath, []byte(strings.Repeat("x", 70*1024)), 0o644); err != nil {
		t.Fatalf("write long control: %v", err)
	}
	if _, _, err := fileContentSatisfied(longPath, "missing", "control"); err == nil || !strings.Contains(err.Error(), "scan control file") {
		t.Fatalf("scanner error = %v", err)
	}

	if _, err := waitForInput(context.Background(), controlPath, "", time.Millisecond, time.Millisecond); err == nil || !strings.Contains(err.Error(), "input expect is required") {
		t.Fatalf("empty input expectation error = %v", err)
	}
	if _, err := waitForFileMatch(context.Background(), "", "", time.Millisecond, time.Millisecond, "custom"); err == nil || !strings.Contains(err.Error(), "custom path is required") {
		t.Fatalf("empty match path error = %v", err)
	}
	if err := waitForControl(context.Background(), controlPath, "expected", time.Millisecond, time.Millisecond); err != nil {
		t.Fatalf("waitForControl: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := waitForFileMatch(canceled, filepath.Join(dir, "never"), "value", time.Second, time.Millisecond, "control"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait error = %v", err)
	}
	if _, err := waitForFileMatch(context.Background(), filepath.Join(dir, "never"), "value", time.Millisecond, time.Millisecond, "control"); err == nil || !strings.Contains(err.Error(), "timeout waiting for control file") {
		t.Fatalf("timed out wait error = %v", err)
	}

	if err := sleepContext(context.Background(), ""); err != nil {
		t.Fatalf("empty sleep: %v", err)
	}
	if err := sleepContext(context.Background(), "bad"); err == nil {
		t.Fatal("invalid sleep duration succeeded")
	}
	canceled, cancel = context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(canceled, "1s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sleep error = %v", err)
	}
	if err := sleepContext(context.Background(), "1ns"); err != nil {
		t.Fatalf("short sleep: %v", err)
	}
}

func decodeEventLines(t *testing.T, data string) []Event {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(data), "\n")
	events := make([]Event, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode event %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

func decodeJSONLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read JSON lines: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	objects := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var object map[string]any
		if err := json.Unmarshal([]byte(line), &object); err != nil {
			t.Fatalf("decode JSON line: %v", err)
		}
		objects = append(objects, object)
	}
	return objects
}

type errorWriter struct{}

func (*errorWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
