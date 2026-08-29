package doctor

import (
	"fmt"
	"io"
)

// Report summarizes the results of a doctor run.
type Report struct {
	// Passed is the number of checks with StatusOK.
	Passed int
	// Warned is the number of checks with StatusWarning.
	Warned int
	// Failed is the number of checks with StatusError.
	Failed int
	// Fixed is the number of checks remediated by --fix.
	Fixed int
}

// Doctor runs registered health checks and reports results.
type Doctor struct {
	checks []Check
}

// Register adds a check to the doctor's check list.
func (d *Doctor) Register(c Check) {
	d.checks = append(d.checks, c)
}

// Run executes all registered checks, streaming results to w as each
// completes. When fix is true, fixable checks that fail are remediated
// and re-run. Returns a summary report.
func (d *Doctor) Run(ctx *CheckContext, w io.Writer, fix bool) *Report {
	r := &Report{}
	for _, c := range d.checks {
		result := runCheck(c, ctx, fix)
		printResult(w, result, ctx.Verbose)
		addResultToReport(r, result)
	}
	return r
}

func runCheck(c Check, ctx *CheckContext, fix bool) *CheckResult {
	result := c.Run(ctx)
	if !fix || result.Status == StatusOK || !c.CanFix() {
		return result
	}
	return fixCheck(c, ctx, result)
}

func fixCheck(c Check, ctx *CheckContext, result *CheckResult) *CheckResult {
	if err := c.Fix(ctx); err != nil {
		result.FixError = err.Error()
		result.FixAttempted = true
		return result
	}
	result = c.Run(ctx)
	if result.Status == StatusOK {
		result.Fixed = true
		return result
	}
	result.FixAttempted = true
	return result
}

func addResultToReport(report *Report, result *CheckResult) {
	switch {
	case result.Fixed:
		report.Fixed++
		report.Passed++ // Fixed counts as passed.
	case result.Status == StatusOK:
		report.Passed++
	case result.Status == StatusWarning:
		report.Warned++
	case result.Status == StatusError:
		report.Failed++
	}
}

// printResult writes a single check result line to w.
func printResult(w io.Writer, r *CheckResult, verbose bool) {
	fmt.Fprintf(w, "  %s %s — %s%s\n", resultIcon(r), r.Name, r.Message, resultSuffix(r)) //nolint:errcheck // best-effort output
	printResultDetails(w, r, verbose)
	printFixOutcome(w, r)
}

func resultIcon(r *CheckResult) string {
	switch {
	case r.Fixed, r.Status == StatusOK:
		return "✓"
	case r.Status == StatusWarning:
		return "⚠"
	case r.Status == StatusError:
		return "✗"
	default:
		return ""
	}
}

func resultSuffix(r *CheckResult) string {
	if r.Fixed {
		return " (fixed)"
	}
	return ""
}

func printResultDetails(w io.Writer, r *CheckResult, verbose bool) {
	if verbose {
		for _, d := range r.Details {
			fmt.Fprintf(w, "      %s\n", d) //nolint:errcheck // best-effort output
		}
	}
}

func printFixOutcome(w io.Writer, r *CheckResult) {
	if !shouldPrintFixOutcome(r) {
		return
	}
	printFixFailure(w, r)
	if r.FixHint != "" {
		fmt.Fprintf(w, "      hint: %s\n", r.FixHint) //nolint:errcheck // best-effort output
	}
}

func shouldPrintFixOutcome(r *CheckResult) bool {
	return r.Status != StatusOK && !r.Fixed
}

func printFixFailure(w io.Writer, r *CheckResult) {
	switch {
	case r.FixError != "":
		fmt.Fprintf(w, "      fix failed: %s\n", r.FixError) //nolint:errcheck // best-effort output
	case r.FixAttempted:
		fmt.Fprintf(w, "      fix attempted; check still failing\n") //nolint:errcheck // best-effort output
	}
}

// PrintSummary writes the final summary line to w.
func PrintSummary(w io.Writer, r *Report) {
	parts := []string{}
	if r.Passed > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", r.Passed))
	}
	if r.Warned > 0 {
		parts = append(parts, fmt.Sprintf("%d warnings", r.Warned))
	}
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", r.Failed))
	}
	if r.Fixed > 0 {
		parts = append(parts, fmt.Sprintf("%d fixed", r.Fixed))
	}
	if len(parts) == 0 {
		fmt.Fprintln(w, "\nNo checks ran.") //nolint:errcheck // best-effort output
		return
	}
	fmt.Fprintf(w, "\n") //nolint:errcheck // best-effort output
	for i, p := range parts {
		if i > 0 {
			fmt.Fprintf(w, ", ") //nolint:errcheck // best-effort output
		}
		fmt.Fprintf(w, "%s", p) //nolint:errcheck // best-effort output
	}
	fmt.Fprintf(w, "\n") //nolint:errcheck // best-effort output
}
