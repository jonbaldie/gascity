// Package orders provides parsing, scanning, and trigger evaluation for Gas City
// orders. Orders are discovered from top-level orders/<name>.toml files, with
// deprecated fallback support for older flat and directory layouts.
package orders

import (
	"fmt"
	"time"

	"github.com/BurntSushi/toml"
)

// Order is a parsed order definition from a discovered order file.
type Order struct {
	// Name is derived from the discovered filename or directory name (not from TOML).
	Name string `toml:"-"`
	// Description explains what this order does.
	Description string `toml:"description,omitempty"`
	// Formula is the formula name to dispatch when the trigger fires.
	// Mutually exclusive with Exec.
	Formula string `toml:"formula,omitempty"`
	// Exec is a shell command run directly by the controller, bypassing
	// the agent pipeline. Mutually exclusive with Formula.
	Exec string `toml:"exec,omitempty"`
	// Trigger is the order scheduler selector: "cooldown", "cron",
	// "condition", "event", or "manual". This is distinct from the
	// separate "gate" concepts used elsewhere in the system.
	Trigger string `toml:"trigger"`
	// Interval is the minimum time between runs (for cooldown triggers). Go duration string.
	Interval string `toml:"interval,omitempty"`
	// Schedule is a cron-like expression (for cron triggers).
	Schedule string `toml:"schedule,omitempty"`
	// Check is a shell command that returns exit 0 when the formula should run (for condition triggers).
	Check string `toml:"check,omitempty"`
	// On is the event type to match (for event triggers). E.g., "bead.closed".
	On string `toml:"on,omitempty"`
	// Pool is the target agent/pool for dispatching the wisp.
	Pool string `toml:"pool,omitempty"`
	// Timeout is the per-order timeout. Go duration string (e.g., "90s").
	// Defaults to 60s for exec, 30s for formula.
	Timeout string `toml:"timeout,omitempty"`
	// Enabled controls whether the order is active. Defaults to true.
	Enabled *bool `toml:"enabled,omitempty"`
	// Source is the absolute file path to the discovered order file (set by scanner, not from TOML).
	Source string `toml:"-"`
	// FormulaLayer is the formula layer directory this order was
	// scanned from (set by scanner, not from TOML).
	FormulaLayer string `toml:"-"`
	// Rig is the rig name this order is scoped to. Empty for city-level orders.
	// Set by the scanning caller, not from TOML.
	Rig string `toml:"-"`
}

// ScopedName returns a rig-qualified key for label scoping.
// City-level: "dolt-health". Rig-level: "dolt-health:rig:demo-repo".
func (a *Order) ScopedName() string {
	return scopedOrderName(a)
}

func scopedOrderName(a *Order) string {
	if a.Rig == "" {
		return a.Name
	}
	return a.Name + ":rig:" + a.Rig
}

type orderDecode struct {
	Description string `toml:"description,omitempty"`
	Formula     string `toml:"formula,omitempty"`
	Exec        string `toml:"exec,omitempty"`
	Trigger     string `toml:"trigger,omitempty"`
	Gate        string `toml:"gate,omitempty"`
	Interval    string `toml:"interval,omitempty"`
	Schedule    string `toml:"schedule,omitempty"`
	Check       string `toml:"check,omitempty"`
	On          string `toml:"on,omitempty"`
	Pool        string `toml:"pool,omitempty"`
	Timeout     string `toml:"timeout,omitempty"`
	Enabled     *bool  `toml:"enabled,omitempty"`
}

func (d orderDecode) normalized() Order {
	trigger := d.Trigger
	if trigger == "" {
		trigger = d.Gate
	}
	return Order{
		Description: d.Description,
		Formula:     d.Formula,
		Exec:        d.Exec,
		Trigger:     trigger,
		Interval:    d.Interval,
		Schedule:    d.Schedule,
		Check:       d.Check,
		On:          d.On,
		Pool:        d.Pool,
		Timeout:     d.Timeout,
		Enabled:     d.Enabled,
	}
}

// orderFile wraps the TOML structure with an [order] header.
type orderFile struct {
	Order orderDecode `toml:"order"`
}

// IsEnabled reports whether the order is enabled. Defaults to true if not set.
func (a *Order) IsEnabled() bool {
	return isOrderEnabled(a)
}

func isOrderEnabled(a *Order) bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

// IsExec reports whether this order uses exec (script) dispatch
// rather than formula (wisp) dispatch.
func (a *Order) IsExec() bool {
	return isExecOrder(a)
}

func isExecOrder(a *Order) bool {
	return a.Exec != ""
}

// TimeoutOrDefault returns the order's configured timeout, or the
// default: 300s for exec orders, 30s for formula orders.
func (a *Order) TimeoutOrDefault() time.Duration {
	return orderTimeoutOrDefault(a)
}

func orderTimeoutOrDefault(a *Order) time.Duration {
	if a.Timeout != "" {
		if d, err := time.ParseDuration(a.Timeout); err == nil {
			return d
		}
	}
	if isExecOrder(a) {
		return 300 * time.Second
	}
	return 30 * time.Second
}

// Parse decodes TOML data into an Order.
func Parse(data []byte) (Order, error) {
	var af orderFile
	if _, err := toml.Decode(string(data), &af); err != nil {
		return Order{}, fmt.Errorf("parsing order: %w", err)
	}
	return af.Order.normalized(), nil
}

// Validate checks an Order for structural correctness based on its trigger type.
func Validate(a Order) error {
	if err := validateExecution(a); err != nil {
		return err
	}
	if err := validateOrderTimeout(a); err != nil {
		return err
	}
	return validateTrigger(a)
}

func validateExecution(a Order) error {
	if a.Formula == "" && a.Exec == "" {
		return fmt.Errorf("order %q: formula or exec is required", a.Name)
	}
	if a.Formula != "" && a.Exec != "" {
		return fmt.Errorf("order %q: formula and exec are mutually exclusive", a.Name)
	}
	if a.Exec != "" && a.Pool != "" {
		return fmt.Errorf("order %q: exec orders cannot have a pool", a.Name)
	}
	return nil
}

func validateOrderTimeout(a Order) error {
	if a.Timeout == "" {
		return nil
	}
	if _, err := time.ParseDuration(a.Timeout); err != nil {
		return fmt.Errorf("order %q: invalid timeout %q: %w", a.Name, a.Timeout, err)
	}
	return nil
}

func validateTrigger(a Order) error {
	switch a.Trigger {
	case "cooldown":
		return validateCooldownTrigger(a)
	case "cron":
		return validateRequiredTriggerField(a, a.Schedule, "cron")
	case "condition":
		return validateRequiredTriggerField(a, a.Check, "condition")
	case "event":
		return validateRequiredTriggerField(a, a.On, "event")
	case "manual":
		return nil
	case "":
		return fmt.Errorf("order %q: trigger is required", a.Name)
	default:
		return fmt.Errorf("order %q: unknown trigger type %q", a.Name, a.Trigger)
	}
}

func validateCooldownTrigger(a Order) error {
	if a.Interval == "" {
		return fmt.Errorf("order %q: cooldown trigger requires interval", a.Name)
	}
	if _, err := time.ParseDuration(a.Interval); err != nil {
		return fmt.Errorf("order %q: invalid interval %q: %w", a.Name, a.Interval, err)
	}
	return nil
}

func validateRequiredTriggerField(a Order, value, trigger string) error {
	if value != "" {
		return nil
	}
	switch trigger {
	case "cron":
		return fmt.Errorf("order %q: cron trigger requires schedule", a.Name)
	case "condition":
		return fmt.Errorf("order %q: condition trigger requires check command", a.Name)
	default:
		return fmt.Errorf("order %q: event trigger requires on (event type)", a.Name)
	}
}
