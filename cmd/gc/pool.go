package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/telemetry"
	workdirutil "github.com/gastownhall/gascity/internal/workdir"
)

type poolSessionRef struct {
	qualifiedInstance string
	sessionName       string
}

// ScaleCheckRunner runs a scale_check command and returns stdout.
// dir specifies the working directory for the command (e.g., rig path
// for rig-scoped pools so bd queries the correct database). env, when
// non-nil, is merged into the subprocess environment after sanitizing
// inherited GC_DOLT_* and BEADS_* keys.
//
// Implementations MUST be safe to invoke concurrently from multiple
// goroutines. Both evaluatePendingPools and computeWorkSet dispatch
// runner calls in parallel, bounded by bdProbeConcurrency. The
// production implementation shellScaleCheck satisfies this trivially
// because it only reads its arguments and spawns an independent
// subprocess; test doubles should avoid shared mutable state or
// protect it explicitly.
type ScaleCheckRunner func(command, dir string, env map[string]string) (string, error)

// Default bd probe concurrency is config.DefaultProbeConcurrency (8).
// Override via [daemon] probe_concurrency in city.toml. Both
// evaluatePendingPools and computeWorkSet create independent
// semaphores from cfg.Daemon.ProbeConcurrencyOrDefault(); since they
// run sequentially within a single reconciler tick (buildDesiredState
// completes before beadReconcileTick), the effective concurrency never
// exceeds this limit at any given moment.

// bdProbeTimeout is the timeout for bd subprocess probes (scale_check,
// work_query). Generous to accommodate bd calls that serialize through
// a shared dolt sql-server when many pool probes run in parallel.
const bdProbeTimeout = 180 * time.Second

// hookTimeout is the timeout for lifecycle hook commands (on_death,
// on_boot). Kept shorter than probe timeout because hooks run
// synchronously in the reconciler loop and should not stall a tick.
const hookTimeout = 30 * time.Second

// shellCommand runs a command via sh -c with the given timeout and
// returns stdout. dir sets the command's working directory. When env is
// non-nil, it is merged into the subprocess environment after sanitizing
// inherited GC_DOLT_* and BEADS_* keys.
func shellCommand(command, dir string, timeout time.Duration, env map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.WaitDelay = 2 * time.Second
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = mergeRuntimeEnv(os.Environ(), env)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("running command %q: %w", command, err)
	}
	return string(out), nil
}

// shellScaleCheck runs a scale_check command via sh -c and returns stdout.
// dir sets the command's working directory. Uses bdProbeTimeout (180s).
func shellScaleCheck(command, dir string, env map[string]string) (string, error) {
	return shellCommand(command, dir, bdProbeTimeout, env)
}

// shellRunHook runs a lifecycle hook command (on_death, on_boot) via
// sh -c with the shorter hookTimeout (30s). Separated from
// shellScaleCheck so that hung hooks don't stall the reconciler for
// the full bd probe timeout.
func shellRunHook(command, dir string, env map[string]string) (string, error) {
	return shellCommand(command, dir, hookTimeout, env)
}

// scaleParams holds the resolved scaling parameters for an agent.
type scaleParams struct {
	Min   int
	Max   int    // -1 = unlimited
	Check string // scale_check command
}

// scaleParamsFor extracts scaling parameters from an Agent's fields.
func scaleParamsFor(a *config.Agent) scaleParams {
	sp := scaleParams{
		Min:   a.EffectiveMinActiveSessions(),
		Check: a.EffectiveScaleCheck(),
	}
	if m := a.EffectiveMaxActiveSessions(); m != nil {
		sp.Max = *m
	} else {
		sp.Max = -1 // unlimited
	}
	return sp
}

// evaluatePool runs check, parses the output as an integer, and clamps
// the result to [min, max]. Returns min on error (honors configured minimum).
func evaluatePool(agentName string, sp scaleParams, dir string, env map[string]string, runner ScaleCheckRunner) (int, error) {
	start := time.Now()
	out, err := runner(sp.Check, dir, env)
	durationMs := float64(time.Since(start).Milliseconds())
	if err != nil {
		telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, sp.Min, err)
		return sp.Min, fmt.Errorf("agent %q: %w", agentName, err)
	}
	n, err := parseScaleCheckCount(agentName, sp.Check, out)
	if err != nil {
		telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, sp.Min, err)
		return sp.Min, err
	}
	desired := n
	if desired < sp.Min {
		desired = sp.Min
	}
	if sp.Max >= 0 && desired > sp.Max {
		desired = sp.Max
	}
	telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, desired, nil)
	return desired, nil
}

func evaluatePoolNewDemand(agentName string, sp scaleParams, dir string, env map[string]string, runner ScaleCheckRunner) (int, error) {
	start := time.Now()
	out, err := runner(sp.Check, dir, env)
	durationMs := float64(time.Since(start).Milliseconds())
	if err != nil {
		telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, 0, err)
		return 0, fmt.Errorf("agent %q: %w", agentName, err)
	}
	n, err := parseScaleCheckCount(agentName, sp.Check, out)
	if err != nil {
		telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, 0, err)
		return 0, err
	}
	telemetry.RecordPoolCheck(context.Background(), agentName, durationMs, n, nil)
	return n, nil
}

func parseScaleCheckCount(agentName, check, out string) (int, error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return 0, fmt.Errorf("agent %q: check %q produced empty output", agentName, check)
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("agent %q: check output %q is not an integer", agentName, trimmed)
	}
	if n < 0 {
		return 0, fmt.Errorf("agent %q: check output %q is negative", agentName, trimmed)
	}
	return n, nil
}

// SessionSetupContext holds template variables for session_setup command expansion.
type SessionSetupContext struct {
	Session   string // tmux session name
	Agent     string // qualified agent name
	AgentBase string // unqualified agent name or pool instance name
	Rig       string // rig name (empty for city-scoped)
	RigRoot   string // absolute path to the rig root (empty for city-scoped)
	CityRoot  string // city directory path
	CityName  string // workspace name
	WorkDir   string // agent working directory
	ConfigDir string // source directory where agent config was defined
}

// expandSessionSetup expands Go text/template strings in session_setup commands.
// On parse or execute error, the raw command is kept (graceful fallback).
func expandSessionSetup(cmds []string, ctx SessionSetupContext) []string {
	if len(cmds) == 0 {
		return nil
	}
	result := make([]string, len(cmds))
	for i, raw := range cmds {
		tmpl, err := template.New("setup").Parse(raw)
		if err != nil {
			result[i] = raw
			continue
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, ctx); err != nil {
			result[i] = raw
			continue
		}
		result[i] = buf.String()
	}
	return result
}

// resolveSetupScript resolves a session_setup_script path for runtime use.
// Absolute paths pass through unchanged. "//" paths resolve against cityPath.
// Other relative paths resolve against sourceDir when present; otherwise they
// resolve against cityPath. City-root-relative strings produced by older
// composition code remain supported during the transition.
func resolveSetupScript(script, sourceDir, cityPath string) string {
	if strings.HasPrefix(script, "//") {
		return filepath.Join(cityPath, strings.TrimPrefix(script, "//"))
	}
	if script == "" || filepath.IsAbs(script) {
		return script
	}
	if sourceDir == "" {
		return filepath.Join(cityPath, script)
	}
	return resolveSetupScriptFromSource(script, sourceDir, cityPath)
}

func resolveSetupScriptFromSource(script, sourceDir, cityPath string) string {
	relSource, err := filepath.Rel(cityPath, sourceDir)
	if err == nil {
		relSource = filepath.Clean(relSource)
		cleanScript := filepath.Clean(script)
		if relSource != "." && relSource != "" && !strings.HasPrefix(relSource, "..") &&
			(cleanScript == relSource || strings.HasPrefix(cleanScript, relSource+string(os.PathSeparator))) {
			return filepath.Join(cityPath, cleanScript)
		}
	}
	sourceCandidate := filepath.Join(sourceDir, script)
	cityCandidate := filepath.Join(cityPath, filepath.Clean(script))
	if fileExists(cityCandidate) && !fileExists(sourceCandidate) {
		return cityCandidate
	}
	return sourceCandidate
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// deepCopyAgent creates a deep copy of a config.Agent with a new name and dir.
// Slice and map fields are independently allocated so mutations to the copy
// don't affect the original.
func deepCopyAgent(src *config.Agent, name, dir string) config.Agent {
	dst := config.Agent{
		Name:              name,
		Dir:               dir,
		WorkDir:           src.WorkDir,
		Scope:             src.Scope,
		Provider:          src.Provider,
		PromptTemplate:    src.PromptTemplate,
		StartCommand:      src.StartCommand,
		Suspended:         src.Suspended,
		MaxActiveSessions: clonePointer(src.MaxActiveSessions),
		MinActiveSessions: clonePointer(src.MinActiveSessions),
	}
	dst.Description = src.Description
	dst.Session = src.Session
	dst.Nudge = src.Nudge
	dst.PromptMode = src.PromptMode
	dst.PromptFlag = src.PromptFlag
	dst.ReadyPromptPrefix = src.ReadyPromptPrefix
	dst.WorkQuery = src.WorkQuery
	dst.SlingQuery = src.SlingQuery
	dst.SessionSetupScript = src.SessionSetupScript
	dst.OverlayDir = src.OverlayDir
	dst.SourceDir = src.SourceDir
	dst.Fallback = src.Fallback
	dst.IdleTimeout = src.IdleTimeout
	dst.SleepAfterIdle = src.SleepAfterIdle
	dst.SleepAfterIdleSource = src.SleepAfterIdleSource
	dst.ResumeCommand = src.ResumeCommand
	dst.WakeMode = src.WakeMode
	dst.PoolName = src.QualifiedName()
	dst.Implicit = src.Implicit
	dst.ScaleCheck = src.ScaleCheck
	dst.DrainTimeout = src.DrainTimeout
	dst.OnBoot = src.OnBoot
	dst.OnDeath = src.OnDeath
	dst.Namepool = src.Namepool
	dst.BindingName = src.BindingName
	dst.PackName = src.PackName
	dst.DependsOn = cloneStrings(src.DependsOn)
	dst.Args = cloneStrings(src.Args)
	dst.ProcessNames = cloneStrings(src.ProcessNames)
	dst.Env = cloneStringMap(src.Env)
	dst.PreStart = cloneStrings(src.PreStart)
	dst.SessionSetup = cloneStrings(src.SessionSetup)
	dst.SessionLive = cloneStrings(src.SessionLive)
	dst.InjectFragments = cloneStrings(src.InjectFragments)
	dst.AppendFragments = cloneStrings(src.AppendFragments)
	dst.InheritedAppendFragments = cloneStrings(src.InheritedAppendFragments)
	dst.InstallAgentHooks = cloneStrings(src.InstallAgentHooks)
	dst.SkillsDir = src.SkillsDir
	dst.MCPDir = src.MCPDir
	dst.NamepoolNames = cloneStrings(src.NamepoolNames)
	dst.ReadyDelayMs = clonePointer(src.ReadyDelayMs)
	dst.EmitsPermissionWarning = clonePointer(src.EmitsPermissionWarning)
	dst.HooksInstalled = clonePointer(src.HooksInstalled)
	dst.InjectAssignedSkills = clonePointer(src.InjectAssignedSkills)
	dst.DefaultSlingFormula = clonePointer(src.DefaultSlingFormula)
	dst.InheritedDefaultSlingFormula = clonePointer(src.InheritedDefaultSlingFormula)
	dst.Attach = clonePointer(src.Attach)
	dst.OptionDefaults = cloneStringMap(src.OptionDefaults)
	return dst
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), values...)
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// runPoolOnBoot runs on_boot commands for all pool agents at controller startup.
// Errors are logged but not fatal — the controller continues regardless.
func runPoolOnBoot(cfg *config.City, cityPath string, runner ScaleCheckRunner, stderr io.Writer) {
	cityName := workdirutil.CityName(cityPath, cfg)
	for _, a := range cfg.Agents {
		if !a.SupportsInstanceExpansion() || a.Implicit {
			continue
		}
		cmd := a.EffectiveOnBoot()
		if cmd == "" {
			continue
		}
		cmd = expandAgentCommandTemplate(cityPath, cityName, &a, cfg.Rigs, "on_boot", cmd, stderr)
		dir := agentCommandDir(cityPath, &a, cfg.Rigs)
		if _, err := runner(cmd, dir, controllerQueryRuntimeEnv(cityPath, cfg, &a)); err != nil {
			fmt.Fprintf(stderr, "on_boot %s: %v\n", a.QualifiedName(), err) //nolint:errcheck // best-effort stderr
		}
	}
}

// discoverPoolInstances returns qualified instance names for a multi-instance pool.
// For bounded pools (max > 1), generates static names {name}-1..{name}-{max}.
// For unlimited pools (max < 0), discovers running instances via session provider
// prefix matching.
func discoverPoolInstances(agentName, agentDir string, sp0 scaleParams, a *config.Agent,
	cityName, st string, sp runtime.Provider,
) []string {
	if sp0.Max >= 0 {
		return enumeratePoolInstances(agentName, agentDir, sp0.Max, a)
	}
	return discoverRunningPoolInstances(agentName, agentDir, cityName, st, sp)
}

func enumeratePoolInstances(agentName, agentDir string, max int, a *config.Agent) []string {
	var names []string
	for i := 1; i <= max; i++ {
		instanceName := poolInstanceName(agentName, i, a)
		if agentDir != "" {
			instanceName = agentDir + "/" + instanceName
		}
		names = append(names, instanceName)
	}
	return names
}

func discoverRunningPoolInstances(agentName, agentDir, cityName, st string, sp runtime.Provider) []string {
	// Unlimited pool: discover running instances via session prefix.
	// TODO(Phase 2): This uses legacy SessionNameFor for prefix matching.
	// When bead-derived session names ("s-{beadID}") are active, this prefix
	// match will fail. Migrate to bead store query by template metadata.
	qnPrefix := agentName + "-"
	if agentDir != "" {
		qnPrefix = agentDir + "/" + agentName + "-"
	}
	// Build the session name prefix to match against running sessions.
	snPrefix := agent.SessionNameFor(cityName, qnPrefix, st)
	running, err := sp.ListRunning("")
	if err != nil {
		return nil
	}
	var names []string
	for _, sn := range running {
		if strings.HasPrefix(sn, snPrefix) {
			// Reverse the session name construction to extract the qualified name.
			// SessionNameFor replaces "/" with "--"; reverse that.
			qnSanitized := sn
			// Strip the template prefix: for default template (empty), the
			// session name IS the sanitized agent name. For custom templates,
			// we need to compute the prefix from the template.
			templatePrefix := agent.SessionNameFor(cityName, "", st)
			if templatePrefix != "" && strings.HasPrefix(qnSanitized, templatePrefix) {
				qnSanitized = qnSanitized[len(templatePrefix):]
			}
			qn := agent.UnsanitizeQualifiedNameFromSession(qnSanitized)
			names = append(names, qn)
		}
	}
	return names
}

func resolvePoolSessionRefs(
	store beads.Store,
	agentName, agentDir string,
	sp0 scaleParams, a *config.Agent,
	cityName, sessionTemplate string,
	sp runtime.Provider,
	stderr io.Writer,
) []poolSessionRef {
	template := agentName
	if agentDir != "" {
		template = agentDir + "/" + agentName
	}
	poolSessions, err := lookupPoolSessionNames(store, template)
	if err != nil && stderr != nil {
		fmt.Fprintf(stderr, "gc lifecycle: pool bead lookup for %s returned error (legacy discovery also runs): %v\n", template, err) //nolint:errcheck
	}
	refs := poolSessionRefs(poolSessions)
	return appendLegacyPoolSessionRefs(refs, seenPoolSessionNames(refs), poolSessionDiscovery{
		store:           store,
		agentName:       agentName,
		agentDir:        agentDir,
		scale:           sp0,
		agent:           a,
		cityName:        cityName,
		sessionTemplate: sessionTemplate,
		provider:        sp,
	})
}

func poolSessionRefs(poolSessions map[string]string) []poolSessionRef {
	poolInstances := make([]string, 0, len(poolSessions))
	for qualifiedInstance := range poolSessions {
		poolInstances = append(poolInstances, qualifiedInstance)
	}
	sort.Strings(poolInstances)
	refs := make([]poolSessionRef, 0, len(poolInstances))
	seen := make(map[string]bool, len(poolInstances))
	for _, qualifiedInstance := range poolInstances {
		sessionName := poolSessions[qualifiedInstance]
		if sessionName == "" || seen[sessionName] {
			continue
		}
		seen[sessionName] = true
		refs = append(refs, poolSessionRef{
			qualifiedInstance: qualifiedInstance,
			sessionName:       sessionName,
		})
	}
	return refs
}

func seenPoolSessionNames(refs []poolSessionRef) map[string]bool {
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		seen[ref.sessionName] = true
	}
	return seen
}

type poolSessionDiscovery struct {
	store           beads.Store
	agentName       string
	agentDir        string
	scale           scaleParams
	agent           *config.Agent
	cityName        string
	sessionTemplate string
	provider        runtime.Provider
}

func appendLegacyPoolSessionRefs(refs []poolSessionRef, seenSessions map[string]bool, discovery poolSessionDiscovery) []poolSessionRef {
	for _, qualifiedInstance := range discoverPoolInstances(discovery.agentName, discovery.agentDir, discovery.scale, discovery.agent, discovery.cityName, discovery.sessionTemplate, discovery.provider) {
		sessionName := lookupSessionNameOrLegacy(discovery.store, discovery.cityName, qualifiedInstance, discovery.sessionTemplate)
		if sessionName == "" || seenSessions[sessionName] {
			continue
		}
		seenSessions[sessionName] = true
		refs = append(refs, poolSessionRef{
			qualifiedInstance: qualifiedInstance,
			sessionName:       sessionName,
		})
	}
	return refs
}
