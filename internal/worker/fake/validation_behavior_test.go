package fake

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadersRejectReadDecodeAndExtensionErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	for _, load := range []struct {
		name string
		fn   func(string) error
	}{
		{name: "profile", fn: func(path string) error { _, err := LoadProfile(path); return err }},
		{name: "scenario", fn: func(path string) error { _, err := LoadScenario(path); return err }},
		{name: "config", fn: func(path string) error { _, err := LoadHelperConfig(path); return err }},
	} {
		t.Run(load.name+" missing", func(t *testing.T) {
			err := load.fn(missing)
			if err == nil || !strings.Contains(err.Error(), "read "+missing) {
				t.Fatalf("error = %v, want read error", err)
			}
		})
	}

	dir := t.TempDir()
	unknown := filepath.Join(dir, "profile.toml")
	if err := os.WriteFile(unknown, []byte("name = 'x'"), 0o644); err != nil {
		t.Fatalf("write unknown extension: %v", err)
	}
	if _, err := LoadProfile(unknown); err == nil || !strings.Contains(err.Error(), "unsupported file extension") {
		t.Fatalf("unsupported extension error = %v", err)
	}

	invalid := filepath.Join(dir, "profile.JSON")
	if err := os.WriteFile(invalid, []byte("{"), 0o644); err != nil {
		t.Fatalf("write invalid JSON: %v", err)
	}
	if _, err := LoadProfile(invalid); err == nil || !strings.Contains(err.Error(), "decode "+invalid) {
		t.Fatalf("invalid JSON error = %v", err)
	}

	unknownField := filepath.Join(dir, "scenario.json")
	if err := os.WriteFile(unknownField, []byte(`{"name":"scenario","steps":[{"action":"startup"}],"extra":true}`), 0o644); err != nil {
		t.Fatalf("write unknown field JSON: %v", err)
	}
	if _, err := LoadScenario(unknownField); err == nil || !strings.Contains(err.Error(), "decode "+unknownField) {
		t.Fatalf("unknown field error = %v", err)
	}
}

func TestProfileValidateRejectsEachInvalidField(t *testing.T) {
	valid := func() Profile {
		return Profile{Name: "profile", Provider: "provider", Interactions: []InteractionSpec{{Kind: "approval"}}}
	}
	for _, tt := range []struct {
		name string
		mut  func(*Profile)
	}{
		{name: "name", mut: func(p *Profile) { p.Name = "" }},
		{name: "provider", mut: func(p *Profile) { p.Provider = "" }},
		{name: "outcome", mut: func(p *Profile) { p.Launch.Startup.Outcome = "unknown" }},
		{name: "ready duration", mut: func(p *Profile) { p.Launch.Startup.ReadyAfter = "soon" }},
		{name: "transcript format", mut: func(p *Profile) { p.Transcript.Format = "xml" }},
		{name: "continuation mode", mut: func(p *Profile) { p.Continuation.Mode = "fork" }},
		{name: "interaction kind", mut: func(p *Profile) { p.Interactions = []InteractionSpec{{}} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			profile := valid()
			tt.mut(&profile)
			err := profile.Validate()
			if err == nil || !errors.Is(err, ErrInvalidProfile) {
				t.Fatalf("Validate() = %v, want ErrInvalidProfile", err)
			}
		})
	}
	for _, outcome := range []string{"", "ready", "blocked", "failed"} {
		profile := valid()
		profile.Launch.Startup.Outcome = outcome
		if err := profile.Validate(); err != nil {
			t.Errorf("valid outcome %q: %v", outcome, err)
		}
	}
	for _, format := range []string{"", "jsonl", "text"} {
		profile := valid()
		profile.Transcript.Format = format
		if err := profile.Validate(); err != nil {
			t.Errorf("valid transcript format %q: %v", format, err)
		}
	}
	for _, mode := range []string{"", "ephemeral", "handle", "same-session"} {
		profile := valid()
		profile.Continuation.Mode = mode
		if err := profile.Validate(); err != nil {
			t.Errorf("valid continuation mode %q: %v", mode, err)
		}
	}
}

func TestScenarioAndHelperConfigValidationBranches(t *testing.T) {
	for _, tt := range []struct {
		name string
		s    Scenario
		want error
	}{
		{name: "missing name", s: Scenario{Steps: []Step{{Action: "startup"}}}, want: ErrInvalidScenario},
		{name: "missing steps", s: Scenario{Name: "empty"}, want: ErrInvalidScenario},
		{name: "invalid embedded profile", s: Scenario{Name: "embedded", Profile: &Profile{}, Steps: []Step{{Action: "startup"}}}, want: ErrInvalidProfile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.s.Validate(); err == nil || !errors.Is(err, tt.want) {
				t.Fatalf("Validate() = %v, want %v", err, tt.want)
			}
		})
	}

	validProfile := &Profile{Name: "profile", Provider: "provider"}
	validScenario := Scenario{Name: "scenario", Steps: []Step{{Action: "startup"}}}
	for _, tt := range []struct {
		name string
		cfg  HelperConfig
		want error
	}{
		{name: "no profile", cfg: HelperConfig{Scenario: validScenario}, want: ErrInvalidConfig},
		{name: "invalid profile", cfg: HelperConfig{Profile: &Profile{}, Scenario: validScenario}, want: ErrInvalidProfile},
		{name: "invalid scenario", cfg: HelperConfig{Profile: validProfile, Scenario: Scenario{}}, want: ErrInvalidScenario},
		{name: "invalid startup timeout", cfg: HelperConfig{Profile: validProfile, Scenario: validScenario, Control: ControlSpec{StartupTimeout: "soon"}}, want: ErrInvalidConfig},
		{name: "invalid poll interval", cfg: HelperConfig{Profile: validProfile, Scenario: validScenario, Control: ControlSpec{PollInterval: "often"}}, want: ErrInvalidConfig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); err == nil || !errors.Is(err, tt.want) {
				t.Fatalf("Validate() = %v, want %v", err, tt.want)
			}
		})
	}
	if err := (HelperConfig{Profile: validProfile, Scenario: Scenario{Name: "scenario", Profile: validProfile, Steps: []Step{{Action: "startup"}}}}).Validate(); err != nil {
		t.Fatalf("scenario profile validation: %v", err)
	}
}

func TestStepValidationCoversActionsAndFields(t *testing.T) {
	valid := []Step{
		{Action: "startup"},
		{Action: "emit_state"},
		{Action: "append_transcript", Transcript: TranscriptEvent{Text: "text"}},
		{Action: "emit_interaction", Interaction: InteractionEvent{Kind: "approval"}},
		{Action: "input", Input: InputEvent{Path: "input", Expect: "ready"}},
		{Action: "write_file", Path: "out"},
		{Action: "wait_for_control", Path: "control"},
		{Action: "sleep", Delay: "1ns"},
		{Action: "exit"},
	}
	for i, step := range valid {
		if err := step.validate(i); err != nil {
			t.Errorf("step %q validation: %v", step.Action, err)
		}
	}
	for _, step := range []Step{
		{Delay: "bad"},
		{Action: "unknown"},
		{Action: "append_transcript"},
		{Action: "emit_interaction"},
		{Action: "input", Input: InputEvent{Expect: "x"}},
		{Action: "input", Input: InputEvent{Path: "x"}},
		{Action: "write_file"},
		{Action: "wait_for_control"},
		{Action: "sleep"},
	} {
		if err := step.validate(3); err == nil || !errors.Is(err, ErrInvalidScenario) {
			t.Errorf("invalid step %#v error = %v, want ErrInvalidScenario", step, err)
		}
	}
}
