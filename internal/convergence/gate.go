package convergence

import (
	"fmt"
	"time"
)

// DefaultGateTimeout is the default timeout for gate condition scripts.
// Set to 5 minutes to accommodate build/test commands (e.g., make check)
// that commonly exceed the previous 60-second default.
const DefaultGateTimeout = 5 * time.Minute

// MaxGateRetries is the maximum number of retries for gate_timeout_action=retry.
const MaxGateRetries = 3

// GateConfig holds the immutable gate configuration for a convergence loop.
type GateConfig struct {
	Mode          string        // "manual", "condition", "hybrid"
	Condition     string        // path to gate condition script (empty for manual-only)
	Timeout       time.Duration // gate script timeout (default 5m)
	TimeoutAction string        // "iterate", "retry", "manual", "terminate"
}

// GateResult holds the outcome of a gate evaluation.
type GateResult struct {
	Outcome    string        // "pass", "fail", "timeout", "error" (use GateOutcome constants)
	ExitCode   *int          // nil if not applicable (manual mode, timeout)
	RetryCount int           // number of retries before final result
	Stdout     string        // captured stdout (truncated to MaxOutputBytes)
	Stderr     string        // captured stderr (truncated to MaxOutputBytes)
	Duration   time.Duration // wall-clock execution time
	Truncated  bool          // true if stdout or stderr was truncated
}

// GateManualResult returns a GateResult for manual mode (no script execution).
func GateManualResult() GateResult {
	return GateResult{
		Outcome: GatePass,
	}
}

// ParseGateConfig extracts gate configuration from convergence metadata.
// Uses defaults for missing fields: timeout=5m, timeout_action=iterate.
func ParseGateConfig(meta map[string]string) (GateConfig, error) {
	mode, err := gateMode(meta[FieldGateMode])
	if err != nil {
		return GateConfig{}, err
	}
	timeout, err := gateTimeout(meta[FieldGateTimeout])
	if err != nil {
		return GateConfig{}, err
	}
	timeoutAction, err := gateTimeoutAction(meta[FieldGateTimeoutAction])
	if err != nil {
		return GateConfig{}, err
	}

	return GateConfig{
		Mode:          mode,
		Condition:     meta[FieldGateCondition],
		Timeout:       timeout,
		TimeoutAction: timeoutAction,
	}, nil
}

func gateMode(raw string) (string, error) {
	if raw == "" {
		return GateModeManual, nil
	}
	switch raw {
	case GateModeManual, GateModeCondition, GateModeHybrid:
		return raw, nil
	default:
		return "", fmt.Errorf("parsing gate config: invalid gate mode %q", raw)
	}
}

func gateTimeout(raw string) (time.Duration, error) {
	if raw == "" {
		return DefaultGateTimeout, nil
	}
	timeout, valid := DecodeDuration(raw)
	if !valid {
		return 0, fmt.Errorf("parsing gate config: invalid gate timeout %q", raw)
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("parsing gate config: gate timeout must be positive, got %v", timeout)
	}
	return timeout, nil
}

func gateTimeoutAction(raw string) (string, error) {
	if raw == "" {
		return TimeoutActionIterate, nil
	}
	switch raw {
	case TimeoutActionIterate, TimeoutActionRetry, TimeoutActionManual, TimeoutActionTerminate:
		return raw, nil
	default:
		return "", fmt.Errorf("parsing gate config: invalid gate timeout action %q", raw)
	}
}

// NeedsConditionExecution returns true if the gate mode requires running
// a condition script. Manual mode never runs scripts. Condition and hybrid
// modes run scripts only when a condition path is configured.
func (gc GateConfig) NeedsConditionExecution() bool {
	switch gc.Mode {
	case GateModeManual:
		return false
	case GateModeCondition, GateModeHybrid:
		return gc.Condition != ""
	default:
		return false
	}
}
