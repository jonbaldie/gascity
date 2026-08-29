package config

import (
	"strings"
	"testing"
)

func TestValidateDurationsAllValid(t *testing.T) {
	cfg := func() *City {
		cfg := &City{}
		cfg.Session = SessionConfig{
			SetupTimeout:       "10s",
			NudgeReadyTimeout:  "10s",
			NudgeRetryInterval: "500ms",
			NudgeLockTimeout:   "30s",
			StartupTimeout:     "60s",
		}
		cfg.Daemon = DaemonConfig{
			PatrolInterval:    "30s",
			RestartWindow:     "1h",
			ShutdownTimeout:   "5s",
			DriftDrainTimeout: "2m",
		}
		cfg.Agents = []Agent{
			func() Agent {
				agent := Agent{}
				agent.Name = "mayor"
				agent.IdleTimeout = "15m"
				return agent
			}(),
			func() Agent {
				agent := Agent{}
				agent.Name = "worker"
				agent.DrainTimeout = "5m"
				return agent
			}(),
		}
		return cfg
	}()
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 0 {
		t.Errorf("expected no warnings for valid config, got: %v", warnings)
	}
}

func TestValidateDurationsEmptyFieldsOK(t *testing.T) {
	cfg := &City{}
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 0 {
		t.Errorf("expected no warnings for empty config, got: %v", warnings)
	}
}

func TestValidateDurationsBadAgentIdleTimeout(t *testing.T) {
	cfg := &City{
		Agents: []Agent{
			func() Agent {
				agent := Agent{}
				agent.Name = "mayor"
				agent.IdleTimeout = "5mins"
				return agent
			}(),
		},
	}
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "mayor") {
		t.Errorf("warning should mention agent name: %s", warnings[0])
	}
	if !strings.Contains(warnings[0], "idle_timeout") {
		t.Errorf("warning should mention field name: %s", warnings[0])
	}
	if !strings.Contains(warnings[0], "5mins") {
		t.Errorf("warning should mention bad value: %s", warnings[0])
	}
}

func TestValidateDurationsBadSessionTimeout(t *testing.T) {
	cfg := func() *City {
		cfg := &City{}
		cfg.Session = SessionConfig{SetupTimeout: "ten seconds"}
		return cfg
	}()
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "[session]") {
		t.Errorf("warning should mention section: %s", warnings[0])
	}
	if !strings.Contains(warnings[0], "setup_timeout") {
		t.Errorf("warning should mention field: %s", warnings[0])
	}
}

func TestValidateDurationsBadDaemonFields(t *testing.T) {
	cfg := func() *City {
		cfg := &City{}
		cfg.Daemon = DaemonConfig{
			PatrolInterval:  "30sec",
			RestartWindow:   "one hour",
			ShutdownTimeout: "5 seconds",
		}
		return cfg
	}()
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 3 {
		t.Fatalf("expected 3 warnings, got %d: %v", len(warnings), warnings)
	}
}

func TestValidateDurationsBadPoolDrainTimeout(t *testing.T) {
	cfg := &City{
		Agents: []Agent{
			func() Agent {
				agent := Agent{}
				agent.Name = "worker"
				agent.Dir = "hw"
				agent.DrainTimeout = "5min"
				return agent
			}(),
		},
	}
	warnings := ValidateDurations(cfg, "city.toml")
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "hw/worker") {
		t.Errorf("warning should mention qualified name: %s", warnings[0])
	}
	if !strings.Contains(warnings[0], "drain_timeout") {
		t.Errorf("warning should mention field: %s", warnings[0])
	}
}

func TestValidateDurationsMultipleIssues(t *testing.T) {
	cfg := func() *City {
		cfg := &City{}
		cfg.Session = SessionConfig{NudgeReadyTimeout: "bad1"}
		cfg.Daemon = DaemonConfig{WispGCInterval: "bad2", WispTTL: "bad3"}
		cfg.Orders = OrdersConfig{MaxTimeout: "bad4"}
		cfg.Agents = []Agent{
			func() Agent {
				agent := Agent{}
				agent.Name = "a1"
				agent.IdleTimeout = "bad5"
				return agent
			}(),
		}
		return cfg
	}()
	warnings := ValidateDurations(cfg, "test.toml")
	if len(warnings) != 5 {
		t.Fatalf("expected 5 warnings, got %d: %v", len(warnings), warnings)
	}
}

func TestValidateDurationsIncludesSource(t *testing.T) {
	cfg := func() *City {
		cfg := &City{}
		cfg.Session = SessionConfig{SetupTimeout: "invalid"}
		return cfg
	}()
	warnings := ValidateDurations(cfg, "/path/to/city.toml")
	if len(warnings) == 0 {
		t.Fatal("expected warning")
	}
	if !strings.Contains(warnings[0], "/path/to/city.toml") {
		t.Errorf("warning should include source path: %s", warnings[0])
	}
}
