// Package formula provides condition evaluation for gates and loops.
//
// Conditions are intentionally limited to keep evaluation decidable:
//   - Step status checks: step.status == 'complete'
//   - Step output access: step.output.approved == true
//   - Aggregates: children(step).all(status == 'complete')
//   - External checks: file.exists('go.mod'), env.CI == 'true'
//
// No arbitrary code execution is allowed.
package formula

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// ConditionResult represents the result of evaluating a condition.
type ConditionResult struct {
	// Satisfied is true if the condition is met.
	Satisfied bool

	// Reason explains why the condition is satisfied or not.
	Reason string
}

// StepState represents the runtime state of a step for condition evaluation.
type StepState struct {
	// ID is the step identifier.
	ID string

	// Status is the step status: pending, in_progress, complete, failed.
	Status string

	// Output is the structured output from the step (if complete).
	// Keys are dot-separated paths, values are the output values.
	Output map[string]interface{}

	// Children are the child step states (for aggregate conditions).
	Children []*StepState
}

// ConditionContext provides the evaluation context for conditions.
type ConditionContext struct {
	// Steps maps step ID to step state.
	Steps map[string]*StepState

	// CurrentStep is the step being gated (for relative references).
	CurrentStep string

	// Vars are the formula variables (for variable substitution).
	Vars map[string]string
}

// Operator represents a comparison operator.
type Operator string

// Comparison operators for condition expressions.
const (
	OpEqual        Operator = "=="
	OpNotEqual     Operator = "!="
	OpGreater      Operator = ">"
	OpGreaterEqual Operator = ">="
	OpLess         Operator = "<"
	OpLessEqual    Operator = "<="
)

// Condition represents a parsed condition expression.
type Condition struct {
	// Raw is the original condition string.
	Raw string

	// Type is the condition type: field, aggregate, external.
	Type ConditionType

	// For field conditions:
	StepRef  string   // Step ID reference (e.g., "review", "step" for current)
	Field    string   // Field path (e.g., "status", "output.approved")
	Operator Operator // Comparison operator
	Value    string   // Expected value

	// For aggregate conditions:
	AggregateFunc string // Function: all, any, count
	AggregateOver string // What to aggregate: children, descendants, steps

	// For external conditions:
	ExternalType string // file.exists, env
	ExternalArg  string // Argument (path or env var name)
}

// ConditionType categorizes conditions.
type ConditionType string

// Condition type categories.
const (
	ConditionTypeField     ConditionType = "field"
	ConditionTypeAggregate ConditionType = "aggregate"
	ConditionTypeExternal  ConditionType = "external"
)

// Patterns for parsing conditions.
var (
	// step.status == 'complete' or review.output.approved == true or test.output.errors.count == 0
	fieldPattern = regexp.MustCompile(`^(\w+(?:\.\w+)*)\s*([=!<>]+)\s*(.+)$`)

	// children(step).all(status == 'complete')
	aggregatePattern = regexp.MustCompile(`^(children|descendants|steps)\((\w+)\)\.(all|any|count)\((.+)\)(.*)$`)

	// file.exists('go.mod')
	fileExistsPattern = regexp.MustCompile(`^file\.exists\(['"](.+)['"]\)$`)

	// env.CI == 'true'
	envPattern = regexp.MustCompile(`^env\.(\w+)\s*([=!<>]+)\s*(.+)$`)

	// steps.complete >= 3
	stepsStatPattern = regexp.MustCompile(`^steps\.(\w+)\s*([=!<>]+)\s*(\d+)$`)

	// children(x).count(...) >= 3 (trailing comparison)
	countComparePattern = regexp.MustCompile(`\s*([=!<>]+)\s*(\d+)$`)
)

// ParseCondition parses a condition string into a Condition struct.
func ParseCondition(expr string) (*Condition, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, fmt.Errorf("empty condition")
	}
	for _, parse := range []func(string) (*Condition, bool, error){
		parseFileExistsCondition,
		parseEnvironmentCondition,
		parseAggregateCondition,
		parseStepsStatisticCondition,
		parseFieldCondition,
	} {
		condition, matched, err := parse(expr)
		if err != nil {
			return nil, err
		}
		if matched {
			return condition, nil
		}
	}
	return nil, fmt.Errorf("unrecognized condition format: %s", expr)
}

func parseFileExistsCondition(expr string) (*Condition, bool, error) {
	m := fileExistsPattern.FindStringSubmatch(expr)
	if m == nil {
		return nil, false, nil
	}
	return &Condition{Raw: expr, Type: ConditionTypeExternal, ExternalType: "file.exists", ExternalArg: m[1]}, true, nil
}

func parseEnvironmentCondition(expr string) (*Condition, bool, error) {
	m := envPattern.FindStringSubmatch(expr)
	if m == nil {
		return nil, false, nil
	}
	return &Condition{Raw: expr, Type: ConditionTypeExternal, ExternalType: "env", ExternalArg: m[1], Operator: Operator(m[2]), Value: unquote(m[3])}, true, nil
}

func parseAggregateCondition(expr string) (*Condition, bool, error) {
	m := aggregatePattern.FindStringSubmatch(expr)
	if m == nil {
		return nil, false, nil
	}
	inner, err := ParseCondition(m[4])
	if err != nil {
		return nil, true, fmt.Errorf("parsing aggregate inner condition: %w", err)
	}
	condition := &Condition{Raw: expr, Type: ConditionTypeAggregate, AggregateOver: m[1], StepRef: m[2], AggregateFunc: m[3], Field: inner.Field, Operator: inner.Operator, Value: inner.Value}
	applyCountComparison(condition, m[5])
	return condition, true, nil
}

func applyCountComparison(condition *Condition, trailing string) {
	if countMatch := countComparePattern.FindStringSubmatch(trailing); countMatch != nil {
		condition.AggregateFunc = "count"
		condition.Operator = Operator(countMatch[1])
		condition.Value = countMatch[2]
	}
}

func parseStepsStatisticCondition(expr string) (*Condition, bool, error) {
	m := stepsStatPattern.FindStringSubmatch(expr)
	if m == nil {
		return nil, false, nil
	}
	return &Condition{Raw: expr, Type: ConditionTypeAggregate, AggregateOver: "steps", AggregateFunc: "count", Field: m[1], Operator: Operator(m[2]), Value: m[3]}, true, nil
}

func parseFieldCondition(expr string) (*Condition, bool, error) {
	m := fieldPattern.FindStringSubmatch(expr)
	if m == nil {
		return nil, false, nil
	}
	stepRef, field := conditionFieldReference(m[1])
	return &Condition{Raw: expr, Type: ConditionTypeField, StepRef: stepRef, Field: field, Operator: Operator(m[2]), Value: unquote(m[3])}, true, nil
}

func conditionFieldReference(fieldPath string) (string, string) {
	parts := strings.SplitN(fieldPath, ".", 2)
	if len(parts) < 2 {
		return "step", fieldPath
	}
	switch parts[0] {
	case "step":
		return "step", parts[1]
	case "output":
		return "step", fieldPath
	default:
		return parts[0], parts[1]
	}
}

// Evaluate evaluates the condition against the given context.
func (c *Condition) Evaluate(ctx *ConditionContext) (*ConditionResult, error) {
	switch c.Type {
	case ConditionTypeField:
		return c.evaluateField(ctx)
	case ConditionTypeAggregate:
		return c.evaluateAggregate(ctx)
	case ConditionTypeExternal:
		return c.evaluateExternal(ctx)
	default:
		return nil, fmt.Errorf("unknown condition type: %s", c.Type)
	}
}

func (c *Condition) evaluateField(ctx *ConditionContext) (*ConditionResult, error) {
	// Resolve step reference
	stepID := c.StepRef
	if stepID == "step" {
		stepID = ctx.CurrentStep
	}

	step, ok := ctx.Steps[stepID]
	if !ok {
		return &ConditionResult{
			Satisfied: false,
			Reason:    fmt.Sprintf("step %q not found", stepID),
		}, nil
	}

	// Get the field value
	var actual interface{}
	switch {
	case c.Field == "status":
		actual = step.Status
	case strings.HasPrefix(c.Field, "output."):
		path := strings.TrimPrefix(c.Field, "output.")
		actual = getNestedValue(step.Output, path)
	default:
		return nil, fmt.Errorf("unknown field: %s", c.Field)
	}

	// Compare
	satisfied, reason := compare(actual, c.Operator, c.Value)
	return &ConditionResult{
		Satisfied: satisfied,
		Reason:    reason,
	}, nil
}

func (c *Condition) evaluateAggregate(ctx *ConditionContext) (*ConditionResult, error) {
	steps, missing := c.aggregateSteps(ctx)
	if missing != nil {
		return missing, nil
	}
	switch c.AggregateFunc {
	case "all":
		return c.evaluateAggregateAll(steps), nil
	case "any":
		return c.evaluateAggregateAny(steps), nil
	case "count":
		return c.evaluateAggregateCount(steps)
	}
	return nil, fmt.Errorf("unknown aggregate function: %s", c.AggregateFunc)
}

func (c *Condition) aggregateSteps(ctx *ConditionContext) ([]*StepState, *ConditionResult) {
	switch c.AggregateOver {
	case "children":
		return aggregateChildren(ctx, c.StepRef)
	case "steps":
		steps := make([]*StepState, 0, len(ctx.Steps))
		for _, step := range ctx.Steps {
			steps = append(steps, step)
		}
		return steps, nil
	case "descendants":
		return aggregateDescendants(ctx, c.StepRef)
	default:
		return nil, nil
	}
}

func aggregateChildren(ctx *ConditionContext, stepRef string) ([]*StepState, *ConditionResult) {
	parent, ok := aggregateParent(ctx, stepRef)
	if !ok {
		stepID := stepRef
		if stepID == "step" {
			stepID = ctx.CurrentStep
		}
		return nil, &ConditionResult{Satisfied: false, Reason: fmt.Sprintf("step %q not found", stepID)}
	}
	return parent.Children, nil
}

func aggregateDescendants(ctx *ConditionContext, stepRef string) ([]*StepState, *ConditionResult) {
	parent, ok := aggregateParent(ctx, stepRef)
	if !ok {
		stepID := stepRef
		if stepID == "step" {
			stepID = ctx.CurrentStep
		}
		return nil, &ConditionResult{Satisfied: false, Reason: fmt.Sprintf("step %q not found", stepID)}
	}
	return collectDescendants(parent), nil
}

func aggregateParent(ctx *ConditionContext, stepRef string) (*StepState, bool) {
	stepID := stepRef
	if stepID == "step" {
		stepID = ctx.CurrentStep
	}
	parent, ok := ctx.Steps[stepID]
	return parent, ok
}

func (c *Condition) evaluateAggregateAll(steps []*StepState) *ConditionResult {
	if len(steps) == 0 {
		return &ConditionResult{Satisfied: false, Reason: fmt.Sprintf("no %s to evaluate", c.AggregateOver)}
	}
	for _, step := range steps {
		satisfied, _ := matchStep(step, c.Field, c.Operator, c.Value)
		if !satisfied {
			return &ConditionResult{Satisfied: false, Reason: fmt.Sprintf("step %q does not match: %s %s %s", step.ID, c.Field, c.Operator, c.Value)}
		}
	}
	return &ConditionResult{Satisfied: true, Reason: fmt.Sprintf("all %d %s match", len(steps), c.AggregateOver)}
}

func (c *Condition) evaluateAggregateAny(steps []*StepState) *ConditionResult {
	for _, step := range steps {
		satisfied, _ := matchStep(step, c.Field, c.Operator, c.Value)
		if satisfied {
			return &ConditionResult{Satisfied: true, Reason: fmt.Sprintf("step %q matches: %s %s %s", step.ID, c.Field, c.Operator, c.Value)}
		}
	}
	return &ConditionResult{Satisfied: false, Reason: fmt.Sprintf("no steps match: %s %s %s", c.Field, c.Operator, c.Value)}
}

func (c *Condition) evaluateAggregateCount(steps []*StepState) (*ConditionResult, error) {
	count := countAggregateMatches(steps, c)
	expected, err := strconv.Atoi(c.Value)
	if err != nil {
		return nil, fmt.Errorf("count comparison requires integer value, got %q: %w", c.Value, err)
	}
	satisfied, reason := compareInt(count, c.Operator, expected)
	return &ConditionResult{Satisfied: satisfied, Reason: reason}, nil
}

func countAggregateMatches(steps []*StepState, condition *Condition) int {
	count := 0
	for _, step := range steps {
		if aggregateStatusMatch(step, condition) {
			count++
		}
	}
	return count
}

func aggregateStatusMatch(step *StepState, condition *Condition) bool {
	if condition.AggregateOver == "steps" && isStepStatusField(condition.Field) {
		return step.Status == condition.Field
	}
	satisfied, _ := matchStep(step, condition.Field, OpEqual, condition.Value)
	return satisfied
}

func isStepStatusField(field string) bool {
	switch field {
	case "complete", "failed", "pending", "in_progress":
		return true
	default:
		return false
	}
}

func (c *Condition) evaluateExternal(ctx *ConditionContext) (*ConditionResult, error) {
	switch c.ExternalType {
	case "file.exists":
		path := c.ExternalArg
		// Substitute variables
		for k, v := range ctx.Vars {
			path = strings.ReplaceAll(path, "{{"+k+"}}", v)
		}
		_, err := os.Stat(path)
		exists := err == nil
		return &ConditionResult{
			Satisfied: exists,
			Reason:    fmt.Sprintf("file %q exists: %v", path, exists),
		}, nil

	case "env":
		actual := os.Getenv(c.ExternalArg)
		satisfied, reason := compare(actual, c.Operator, c.Value)
		return &ConditionResult{
			Satisfied: satisfied,
			Reason:    reason,
		}, nil
	}

	return nil, fmt.Errorf("unknown external type: %s", c.ExternalType)
}

// Helper functions

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func getNestedValue(m map[string]interface{}, path string) interface{} {
	if m == nil {
		return nil
	}
	parts := strings.Split(path, ".")
	var current interface{} = m
	for _, part := range parts {
		if cm, ok := current.(map[string]interface{}); ok {
			current = cm[part]
		} else {
			return nil
		}
	}
	return current
}

func compare(actual interface{}, op Operator, expected string) (bool, string) {
	if actual == nil {
		return compareNil(op, expected)
	}
	if b, ok := actual.(bool); ok {
		return compareBool(b, op, expected)
	}
	return compareStringValue(fmt.Sprintf("%v", actual), op, expected)
}

func compareNil(op Operator, expected string) (bool, string) {
	switch op {
	case OpEqual:
		satisfied := expected == ""
		return satisfied, fmt.Sprintf("nil %s %q: %v", op, expected, satisfied)
	case OpNotEqual:
		satisfied := expected != ""
		return satisfied, fmt.Sprintf("nil %s %q: %v", op, expected, satisfied)
	default:
		return false, fmt.Sprintf("nil cannot be compared with %s", op)
	}
}

func compareBool(actual bool, op Operator, expected string) (bool, string) {
	actualString := strconv.FormatBool(actual)
	satisfied := actualString == expected
	if op == OpNotEqual {
		satisfied = actualString != expected
	}
	return satisfied, fmt.Sprintf("%v %s %q: %v", actual, op, expected, satisfied)
}

func compareStringValue(actual string, op Operator, expected string) (bool, string) {
	switch op {
	case OpEqual:
		satisfied := actual == expected
		return satisfied, fmt.Sprintf("%q %s %q: %v", actual, op, expected, satisfied)
	case OpNotEqual:
		satisfied := actual != expected
		return satisfied, fmt.Sprintf("%q %s %q: %v", actual, op, expected, satisfied)
	case OpGreater, OpGreaterEqual, OpLess, OpLessEqual:
		actualNum, err1 := strconv.ParseFloat(actual, 64)
		expectedNum, err2 := strconv.ParseFloat(expected, 64)
		if err1 == nil && err2 == nil {
			return compareFloat(actualNum, op, expectedNum)
		}
		return compareString(actual, op, expected)
	}
	return false, fmt.Sprintf("unknown operator: %s", op)
}

func compareInt(actual int, op Operator, expected int) (bool, string) {
	var satisfied bool
	switch op {
	case OpEqual:
		satisfied = actual == expected
	case OpNotEqual:
		satisfied = actual != expected
	case OpGreater:
		satisfied = actual > expected
	case OpGreaterEqual:
		satisfied = actual >= expected
	case OpLess:
		satisfied = actual < expected
	case OpLessEqual:
		satisfied = actual <= expected
	}
	return satisfied, fmt.Sprintf("%d %s %d: %v", actual, op, expected, satisfied)
}

func compareFloat(actual float64, op Operator, expected float64) (bool, string) {
	var satisfied bool
	switch op {
	case OpEqual:
		satisfied = actual == expected
	case OpNotEqual:
		satisfied = actual != expected
	case OpGreater:
		satisfied = actual > expected
	case OpGreaterEqual:
		satisfied = actual >= expected
	case OpLess:
		satisfied = actual < expected
	case OpLessEqual:
		satisfied = actual <= expected
	}
	return satisfied, fmt.Sprintf("%v %s %v: %v", actual, op, expected, satisfied)
}

func compareString(actual string, op Operator, expected string) (bool, string) {
	var satisfied bool
	switch op {
	case OpEqual:
		satisfied = actual == expected
	case OpNotEqual:
		satisfied = actual != expected
	case OpGreater:
		satisfied = actual > expected
	case OpGreaterEqual:
		satisfied = actual >= expected
	case OpLess:
		satisfied = actual < expected
	case OpLessEqual:
		satisfied = actual <= expected
	}
	return satisfied, fmt.Sprintf("%q %s %q: %v", actual, op, expected, satisfied)
}

func matchStep(s *StepState, field string, op Operator, expected string) (bool, string) {
	var actual interface{}
	switch {
	case field == "status":
		actual = s.Status
	case strings.HasPrefix(field, "output."):
		path := strings.TrimPrefix(field, "output.")
		actual = getNestedValue(s.Output, path)
	default:
		// Direct field name might be a status shorthand
		actual = s.Status
	}
	return compare(actual, op, expected)
}

func collectDescendants(s *StepState) []*StepState {
	var result []*StepState
	for _, child := range s.Children {
		result = append(result, child)
		result = append(result, collectDescendants(child)...)
	}
	return result
}

// EvaluateCondition is a convenience function that parses and evaluates a condition.
func EvaluateCondition(expr string, ctx *ConditionContext) (*ConditionResult, error) {
	cond, err := ParseCondition(expr)
	if err != nil {
		return nil, err
	}
	return cond.Evaluate(ctx)
}
