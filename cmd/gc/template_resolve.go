// template_resolve.go extracts a value-producing function for resolving
// agent config into session parameters. Most of the work is pure (provider
// resolution, dir expansion, env merging, prompt rendering).
//
// One side effect lives here by necessity: managed Claude settings are
// projected to .gc/settings.json via ensureClaudeSettingsArgs so that the
// --settings path is on disk before runtime fingerprints are captured.
// This is the single chokepoint for Claude projection — installAgentSideEffects
// skips the "claude" entry in its hook list to avoid duplicate work.
//
// Other side effects (ACP route registration, non-Claude hook installation)
// are handled by the caller (buildOneAgent → installAgentSideEffects).
//
// resolveTemplate returns TemplateParams — a value type suitable for
// session.Manager.CreateFromParams or for constructing runtime.Config.
package main

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func (p *agentBuildParams) sharedSkillCatalogSnapshotForAgent(agent *config.Agent) *materialize.CityCatalog {
	if p == nil || agent == nil {
		return nil
	}
	rigName := agentRigScopeName(agent, p.rigs)
	if rigName != "" && p.failedRigSkillCatalogs != nil && p.failedRigSkillCatalogs[rigName] {
		return nil
	}
	if p.rigSkillCatalogs != nil && rigName != "" {
		if cat := p.rigSkillCatalogs[rigName]; cat != nil {
			return cat
		}
	}
	return p.skillCatalog
}

const (
	startupPromptDeliveredEnv = "GC_STARTUP_PROMPT_DELIVERED"
	managedSessionHookEnv     = "GC_MANAGED_SESSION_HOOK"
)

// TemplateParams holds all resolved values needed to start a session.
// This is a pure data type — no side effects, no provider references.
type templateParamsSession struct {
	// RigName is the resolved rig association (empty if none).
	RigName string
	// RigRoot is the absolute path to the associated rig root (empty if none).
	RigRoot string
	// WakeMode controls whether the next wake resumes or starts fresh conversation state.
	WakeMode string
	// IsACP is true if session = "acp".
	IsACP bool
	// HookEnabled reports whether provider hooks are installed for this agent.
	// Hooks complement startup delivery but do not replace the initial
	// user-turn prompt. SessionStart hooks can add context, persist session
	// metadata, and start background helpers, but they do not initiate the
	// first model turn on their own.
	HookEnabled bool
	// DependencyOnly marks a realized cold slot kept only so dependency wake
	// has something concrete to wake even when pool check wants zero.
	DependencyOnly bool
	// ManualSession marks a discovered root created outside pool scale logic
	// (for example via `gc session new`). These sessions stay desired without
	// inflating poolDesired for config-managed slots.
	ManualSession bool
	// PoolSlot is the 1-based slot number within the pool. Set during
	// buildDesiredState for pool instances so syncSessionBeads can stamp
	// pool_slot metadata without reverse-engineering the slot from the name
	// (which fails for namepool-themed instances like "fenrir").
	PoolSlot int
	// EnvIdentityStamped reports whether setTemplateEnvIdentity has written
	// an authoritative GC_ALIAS/GC_AGENT identity into Env. resolveTemplate
	// always seeds GC_ALIAS=qualifiedName, so "Env has GC_ALIAS" is not a
	// sufficient signal on its own — callers use this flag to distinguish
	// identity-stamped templates (pool workers, dependency floors) from the
	// resolver's default stamping on ordinary sessions.
	EnvIdentityStamped bool
	// MCPServers is the effective ACP session/new MCP server set for this
	// concrete session context.
	MCPServers []runtime.MCPServerConfig
}

type TemplateParams struct {
	// Command is the resolved provider command string.
	Command string
	// Prompt is the fully rendered prompt (with beacon).
	Prompt string
	// Env is the merged environment (passthrough + provider + agent + passthrough vars).
	Env map[string]string
	// Hints contains startup behavior (pre_start, session_setup, etc.).
	Hints agent.StartupHints
	// WorkDir is the resolved absolute working directory.
	WorkDir string
	// SessionName is the computed tmux session name.
	SessionName string
	// Alias is the human-readable session identifier used for commands and mail.
	Alias string
	// ConfiguredNamedIdentity marks a canonical named session bead reserved in config.
	ConfiguredNamedIdentity string
	// ConfiguredNamedMode records the controller mode for canonical named sessions.
	ConfiguredNamedMode string
	// FPExtra carries additional fingerprint data (pool config, etc.).
	FPExtra map[string]string
	// ResolvedProvider is the resolved provider spec (for ACP routing, etc.).
	ResolvedProvider *config.ResolvedProvider
	// TemplateName is the config template name (pool base name or qualified name).
	// For pool instances this is the base template (e.g., "dog"), not the instance.
	TemplateName string
	// InstanceName is the qualified instance name used for display and events.
	// For non-expanding templates it equals TemplateName; for pool instances it's "dog-1".
	InstanceName string
	templateParamsSession
}

// DisplayName returns the name to use for log messages and event subjects.
// For pool instances this is the instance name (e.g., "dog-1"); for
// non-expanding templates it equals TemplateName.
func templateParamsFieldAnchor(tp TemplateParams) {
	_ = tp.templateParamsSession
}

func (tp TemplateParams) DisplayName() string {
	if tp.InstanceName != "" {
		return tp.InstanceName
	}
	return tp.TemplateName
}

type templateResolutionContext struct {
	resolved         *config.ResolvedProvider
	sessionTransport string
	workDir          string
	rigName          string
	rigRoot          string
	agentBase        string
	overlayDir       string
	sessName         string
	sessionBeadID    string
	agentEnv         map[string]string
	hasHooks         bool
}

// resolveTemplate computes all session parameters from a config.Agent.
// It also reconciles managed Claude settings before wiring the active
// --settings path so runtime fingerprinting sees the current projected file.
//
// qualifiedName is the agent's canonical identity. fpExtra carries additional
// fingerprint data (e.g., pool bounds); pass nil for pool instances.
func resolveTemplate(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, fpExtra map[string]string) (TemplateParams, error) {
	ctx, err := resolveTemplateBase(p, cfgAgent, qualifiedName)
	if err != nil {
		return TemplateParams{}, err
	}
	resolved := ctx.resolved
	sessionTransport := ctx.sessionTransport
	workDir := ctx.workDir
	rigName := ctx.rigName
	rigRoot := ctx.rigRoot
	overlayDir := ctx.overlayDir

	command, copyFiles, err := resolveTemplateCommandAndFiles(p, qualifiedName, ctx)
	if err != nil {
		return TemplateParams{}, err
	}

	sessName, sessionBeadID := resolveTemplateSessionIdentity(p, cfgAgent, qualifiedName)

	agentEnv := buildTemplateAgentEnv(p, cfgAgent, qualifiedName, sessName, sessionBeadID, workDir, rigName, rigRoot)

	hasHooks := config.AgentHasHooks(cfgAgent, p.workspace, resolved.Name, p.providers)
	ctx.sessName = sessName
	ctx.sessionBeadID = sessionBeadID
	ctx.agentEnv = agentEnv
	ctx.hasHooks = hasHooks
	prompt := renderResolvedTemplatePrompt(p, cfgAgent, qualifiedName, ctx)

	prompt = appendTemplateAssignedSkillsPrompt(p, cfgAgent, ctx, prompt)

	env := convergence.ScrubTokenEnv(mergeEnv(passthroughEnv(), expandEnvMap(resolved.Env), expandEnvMap(cfgAgent.Env), agentEnv))

	setup := resolveTemplateSetup(p, cfgAgent, qualifiedName, ctx, command)
	command = setup.command
	expandedSetup := setup.expandedSetup
	resolvedScript := setup.resolvedScript
	expandedPreStart := setup.expandedPreStart
	expandedLive := setup.expandedLive

	// Step 11b: Skill materialization integration (per engdocs
	// skill-materialization.md § "When FingerprintExtra[\"skills:*\"]
	// is populated" and § "Stage 2 runtime gate"). Stage-2 eligible
	// runtimes (tmux for v0.15.1) get a PreStart entry for per-session
	// materialization into non-scope-root workdirs, and every eligible
	// agent gets per-skill fingerprint entries so catalog edits drain.
	// Stage-2 ineligible runtimes (subprocess/acp/k8s/hybrid/...) get
	// neither — the materializer cannot reach them, so spurious
	// fingerprint drift would cause pointless drain-restart cycles.
	fpExtra, expandedPreStart = applyTemplateSkillMaterialization(p, cfgAgent, qualifiedName, ctx, fpExtra, expandedPreStart)

	// Step 11c: MCP projection integration. Provider-native MCP config is
	// session/runtime state rather than passive content, so every deliverable
	// target contributes a projection hash to the runtime fingerprint. When the
	// session workdir differs from the scope root, tmux sessions reconcile the
	// workdir-local target via a hidden PreStart command before launch.
	mcpServers, fpExtra, expandedPreStart, err := resolveTemplateMCPProjection(p, cfgAgent, qualifiedName, ctx, sessionTransport, fpExtra, expandedPreStart)
	if err != nil {
		return TemplateParams{}, err
	}

	// Step 12: Build startup hints.
	hints := agent.StartupHints{
		ReadyPromptPrefix:      resolved.ReadyPromptPrefix,
		ReadyDelayMs:           resolved.ReadyDelayMs,
		ProcessNames:           resolved.ProcessNames,
		EmitsPermissionWarning: resolved.EmitsPermissionWarning,
		Nudge:                  cfgAgent.Nudge,
		PreStart:               expandedPreStart,
		SessionSetup:           expandedSetup,
		SessionSetupScript:     resolvedScript,
		SessionLive:            expandedLive,
		ProviderName:           resolvedProviderLaunchFamily(resolved),
		InstallAgentHooks:      config.ResolveInstallHooks(cfgAgent, p.workspace),
		PackOverlayDirs:        effectiveOverlayDirs(p.packOverlayDirs, p.rigOverlayDirs, rigName),
		OverlayDir:             overlayDir,
		CopyFiles:              copyFiles,
	}

	tp := TemplateParams{
		Command:          command,
		Prompt:           prompt,
		Env:              env,
		Hints:            hints,
		WorkDir:          workDir,
		SessionName:      sessName,
		Alias:            qualifiedName,
		FPExtra:          fpExtra,
		ResolvedProvider: resolved,
		TemplateName:     templateNameFor(cfgAgent, qualifiedName),
		InstanceName:     qualifiedName,
	}
	tp.RigName = rigName
	tp.RigRoot = rigRoot
	tp.WakeMode = cfgAgent.WakeMode
	tp.IsACP = sessionTransport == "acp"
	tp.HookEnabled = hasHooks
	tp.MCPServers = mcpServers
	return tp, nil
}

func resolveTemplateBase(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string) (templateResolutionContext, error) {
	resolved, err := config.ResolveProvider(cfgAgent, p.workspace, p.providers, p.lookPath)
	if err != nil {
		return templateResolutionContext{}, fmt.Errorf("agent %q: %w", qualifiedName, err)
	}
	sessionTransport := config.ResolveSessionCreateTransport(cfgAgent.Session, resolved)
	if sessionTransport == "acp" && !resolved.SupportsACP {
		return templateResolutionContext{}, fmt.Errorf("agent %q: session = \"acp\" but provider %q does not support ACP (set supports_acp = true on the provider)", qualifiedName, resolved.Name)
	}
	dirCtx := sessionSetupContextForAgent(p.cityPath, p.cityName, qualifiedName, cfgAgent, p.rigs)
	workDir, err := resolveConfiguredWorkDir(p.cityPath, p.cityName, qualifiedName, cfgAgent, p.rigs)
	if err != nil {
		return templateResolutionContext{}, fmt.Errorf("agent %q: %w", qualifiedName, err)
	}
	return templateResolutionContext{
		resolved:         resolved,
		sessionTransport: sessionTransport,
		workDir:          workDir,
		rigName:          dirCtx.Rig,
		rigRoot:          dirCtx.RigRoot,
		agentBase:        dirCtx.AgentBase,
		overlayDir:       resolveOverlayDir(cfgAgent.OverlayDir, p.cityPath),
	}, nil
}

func resolveTemplateCommandAndFiles(p *agentBuildParams, qualifiedName string, ctx templateResolutionContext) (string, []runtime.CopyEntry, error) {
	var copyFiles []runtime.CopyEntry
	command := ctx.resolved.CommandString()
	if ctx.sessionTransport == "acp" {
		command = ctx.resolved.ACPCommandString()
	}
	if defaultArgs := ctx.resolved.ResolveDefaultArgs(); len(defaultArgs) > 0 {
		command = command + " " + shellquote.Join(defaultArgs)
	}
	sa, err := ensureClaudeSettingsArgs(p.fs, p.cityPath, resolvedProviderLaunchFamily(ctx.resolved), p.stderr)
	if err != nil {
		return "", nil, fmt.Errorf("agent %q: %w", qualifiedName, err)
	}
	if sa != "" {
		command = command + " " + sa
		if settingsFile, relDst := claudeSettingsSource(p.cityPath); settingsFile != "" {
			copyFiles = append(copyFiles, runtime.CopyEntry{
				Src: settingsFile, RelDst: relDst,
				Probed: true, ContentHash: runtime.HashPathContent(settingsFile),
			})
		}
	}
	scriptsDir := citylayout.ScriptsPath(p.cityPath)
	if info, statErr := os.Stat(scriptsDir); statErr == nil && info.IsDir() {
		copyFiles = append(copyFiles, runtime.CopyEntry{
			Src: scriptsDir, RelDst: path.Join(".gc", "scripts"),
			Probed: true, ContentHash: runtime.HashPathContent(scriptsDir),
		})
	}
	return command, stageHookFiles(copyFiles, p.cityPath, ctx.workDir), nil
}

func resolveTemplateSessionIdentity(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string) (string, string) {
	tmplName := templateNameFor(cfgAgent, qualifiedName)
	sessName := p.resolveSessionName(qualifiedName, tmplName)
	return sessName, resolveTemplateSessionBeadID(p, sessName, qualifiedName)
}

func resolveTemplateSessionBeadID(p *agentBuildParams, sessName, qualifiedName string) string {
	if p.sessionBeads != nil {
		for _, b := range p.sessionBeads.Open() {
			if b.Metadata["session_name"] == sessName {
				return b.ID
			}
		}
	}
	if p.beadStore != nil {
		if id := resolveTemplateSessionBeadIDFromStore(p.beadStore, sessName); id != "" {
			return id
		}
	}
	return qualifiedName
}

func resolveTemplateSessionBeadIDFromStore(store beads.Store, sessName string) string {
	all, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"session_name": sessName})
	if err != nil {
		return ""
	}
	for _, b := range all {
		if !session.IsSessionBeadOrRepairable(b) || b.Status == "closed" {
			continue
		}
		if b.Metadata["session_name"] == sessName {
			return b.ID
		}
	}
	return ""
}

func buildTemplateAgentEnv(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName, sessName, sessionBeadID, workDir, rigName, rigRoot string) map[string]string {
	agentEnv := map[string]string{
		"GC_SESSION_NAME":     sessName,
		"GC_SESSION_ID":       sessionBeadID,
		"GC_TEMPLATE":         templateNameFor(cfgAgent, qualifiedName),
		"GC_SESSION_ORIGIN":   "ephemeral",
		"GC_AGENT":            sessName,
		"GC_ALIAS":            qualifiedName,
		"BEADS_ACTOR":         sessName,
		"GC_DIR":              workDir,
		"GC_BEADS_SCOPE_ROOT": p.cityPath,
		"GC_RIG":              "",
		"GC_RIG_ROOT":         "",
		"BEADS_DIR":           "",
		"GT_ROOT":             p.cityPath,
	}
	for key, value := range citylayout.CityRuntimeEnvMap(p.cityPath) {
		agentEnv[key] = value
	}
	agentEnv["GC_BEADS"] = rawBeadsProviderForScope(rigRoot, p.cityPath)
	if exe, err := os.Executable(); err == nil && exe != "" {
		agentEnv["GC_BIN"] = exe
	}
	for key, value := range sessionDoltEnv(p.cityPath, rigRoot, p.rigs) {
		agentEnv[key] = value
	}
	if rigName != "" {
		agentEnv["GC_RIG"] = rigName
		agentEnv["GC_RIG_ROOT"] = rigRoot
		agentEnv["BEADS_DIR"] = filepath.Join(rigRoot, ".beads")
		agentEnv["GC_BEADS_SCOPE_ROOT"] = rigRoot
	}
	return agentEnv
}

func renderResolvedTemplatePrompt(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, ctx templateResolutionContext) string {
	fragments := effectivePromptFragments(
		p.globalFragments,
		cfgAgent.InjectFragments,
		cfgAgent.AppendFragments,
		cfgAgent.InheritedAppendFragments,
		p.appendFragments,
	)
	prompt := renderPromptWithOptions(p.fs, p.cityPath, p.cityName, cfgAgent.PromptTemplate, PromptContext{
		CityRoot:      p.cityPath,
		AgentName:     qualifiedName,
		TemplateName:  cfgAgent.Name,
		RigName:       ctx.rigName,
		RigRoot:       ctx.rigRoot,
		WorkDir:       ctx.workDir,
		IssuePrefix:   findRigPrefix(ctx.rigName, p.rigs),
		DefaultBranch: defaultBranchFor(ctx.workDir),
		WorkQuery:     expandAgentCommandTemplate(p.cityPath, p.cityName, cfgAgent, p.rigs, "work_query", cfgAgent.EffectiveWorkQuery(), p.stderr),
		SlingQuery:    expandAgentCommandTemplate(p.cityPath, p.cityName, cfgAgent, p.rigs, "sling_query", cfgAgent.EffectiveSlingQuery(), p.stderr),
		Env:           cfgAgent.Env,
	}, promptRenderOptions{
		sessionTemplate: p.sessionTemplate,
		stderr:          p.stderr,
		packDirs:        p.packDirs,
		injectFragments: fragments,
		store:           p.beadStore,
	})
	beacon := runtime.FormatBeaconAt(p.cityName, qualifiedName, !ctx.hasHooks, p.beaconTime)
	if prompt == "" {
		return beacon
	}
	return beacon + "\n\n" + prompt
}

func appendTemplateAssignedSkillsPrompt(p *agentBuildParams, cfgAgent *config.Agent, ctx templateResolutionContext, prompt string) string {
	frag := templateAssignedSkillsFragment(p, cfgAgent, ctx)
	if frag == "" {
		return prompt
	}
	return prompt + "\n\n" + frag
}

func templateAssignedSkillsFragment(p *agentBuildParams, cfgAgent *config.Agent, ctx templateResolutionContext) string {
	if !effectiveInjectAssignedSkills(cfgAgent) {
		return ""
	}
	wsProvider := ""
	if p.workspace != nil {
		wsProvider = p.workspace.Provider
	}
	provider := effectiveAgentProviderFamily(cfgAgent, wsProvider, p.providers)
	if _, ok := materialize.VendorSink(provider); !ok {
		return ""
	}
	scopeRoot := agentScopeRoot(cfgAgent, p.cityPath, p.rigs)
	canonWorkDir := canonicaliseFilePath(ctx.workDir, p.cityPath)
	stage1Delivers := canStage1Materialize(p.sessionProvider, cfgAgent) && canonWorkDir == scopeRoot
	stage2Delivers := isStage2EligibleSession(p.sessionProvider, cfgAgent)
	if !stage1Delivers && !stage2Delivers {
		return ""
	}
	return buildAssignedSkillsPromptFragment(cfgAgent, p.sharedSkillCatalogSnapshotForAgent(cfgAgent), loadTemplateAgentCatalog(cfgAgent))
}

func loadTemplateAgentCatalog(cfgAgent *config.Agent) materialize.AgentCatalog {
	if cfgAgent.SkillsDir == "" {
		return materialize.AgentCatalog{}
	}
	if catalog, err := materialize.LoadAgentCatalog(cfgAgent.SkillsDir); err == nil {
		return catalog
	}
	return materialize.AgentCatalog{}
}

func resolveTemplateSetup(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, ctx templateResolutionContext, command string) templateSetupValues {
	configDir := p.cityPath
	if cfgAgent.SourceDir != "" {
		configDir = cfgAgent.SourceDir
	}
	setupCtx := SessionSetupContext{
		Session:   ctx.sessName,
		Agent:     qualifiedName,
		AgentBase: ctx.agentBase,
		Rig:       ctx.rigName,
		RigRoot:   ctx.rigRoot,
		CityRoot:  p.cityPath,
		CityName:  p.cityName,
		WorkDir:   ctx.workDir,
		ConfigDir: configDir,
	}
	if strings.Contains(command, "{{") {
		command = expandSessionSetup([]string{command}, setupCtx)[0]
	}
	return templateSetupValues{
		command:          command,
		expandedSetup:    expandSessionSetup(cfgAgent.SessionSetup, setupCtx),
		resolvedScript:   resolveSetupScript(cfgAgent.SessionSetupScript, cfgAgent.SourceDir, p.cityPath),
		expandedPreStart: expandSessionSetup(cfgAgent.PreStart, setupCtx),
		expandedLive:     expandSessionSetup(cfgAgent.SessionLive, setupCtx),
	}
}

type templateSetupValues struct {
	command          string
	expandedSetup    []string
	resolvedScript   string
	expandedPreStart []string
	expandedLive     []string
}

func applyTemplateSkillMaterialization(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, ctx templateResolutionContext, fpExtra map[string]string, expandedPreStart []string) (map[string]string, []string) {
	if !isStage2EligibleSession(p.sessionProvider, cfgAgent) {
		return fpExtra, expandedPreStart
	}
	scopeRoot := agentScopeRoot(cfgAgent, p.cityPath, p.rigs)
	canonWorkDir := canonicaliseFilePath(ctx.workDir, p.cityPath)
	wsProvider := ""
	if p.workspace != nil {
		wsProvider = p.workspace.Provider
	}
	sharedCatalog := p.sharedSkillCatalogSnapshotForAgent(cfgAgent)
	desired := effectiveSkillsForAgent(sharedCatalog, cfgAgent, wsProvider, p.providers, p.stderr)
	if len(desired) == 0 {
		return fpExtra, expandedPreStart
	}
	fpExtra = mergeSkillFingerprintEntries(fpExtra, desired)
	if canonWorkDir == scopeRoot {
		return fpExtra, expandedPreStart
	}
	materializeAgent := templateNameFor(cfgAgent, qualifiedName)
	writeTemplateSkillSnapshot(ctx.workDir, materializeAgent, sharedCatalog)
	return fpExtra, appendMaterializeSkillsPreStart(expandedPreStart, materializeAgent, ctx.workDir)
}

func writeTemplateSkillSnapshot(workDir, materializeAgent string, sharedCatalog *materialize.CityCatalog) {
	if sharedCatalog == nil {
		removeSkillSnapshotFile(workDir, materializeAgent)
		return
	}
	snapshot, err := encodeSharedCatalogSnapshot(*sharedCatalog)
	if err != nil {
		removeSkillSnapshotFile(workDir, materializeAgent)
		return
	}
	if writeSkillSnapshotFile(workDir, materializeAgent, snapshot) == "" {
		removeSkillSnapshotFile(workDir, materializeAgent)
	}
}

func resolveTemplateMCPProjection(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, ctx templateResolutionContext, sessionTransport string, fpExtra map[string]string, expandedPreStart []string) ([]runtime.MCPServerConfig, map[string]string, []string, error) {
	scopeRoot := agentScopeRoot(cfgAgent, p.cityPath, p.rigs)
	canonWorkDir := canonicaliseFilePath(ctx.workDir, p.cityPath)
	mcpCity, synthetic := templateMCPConfig(p)
	mcpCatalog, mcpProjection, err := resolveAgentMCPProjection(
		p.cityPath,
		mcpCity,
		cfgAgent,
		qualifiedName,
		ctx.workDir,
		resolvedProviderLaunchFamily(ctx.resolved),
	)
	if err != nil {
		return nil, fpExtra, expandedPreStart, fmt.Errorf("agent %q: %w", qualifiedName, err)
	}
	if synthetic && len(mcpCatalog.Servers) > 0 {
		return nil, fpExtra, expandedPreStart, fmt.Errorf(
			"agent %q: resolveTemplate invoked without config.City but resolved %d MCP server(s) - "+
				"tests exercising MCP must construct a real config.City (the synthetic fallback "+
				"cannot see import/implicit/bootstrap layers and would diverge from production)",
			qualifiedName, len(mcpCatalog.Servers),
		)
	}
	delivery := templateMCPDeliveryContext{
		workDir:      ctx.workDir,
		scopeRoot:    scopeRoot,
		canonWorkDir: canonWorkDir,
	}
	if fpExtra, expandedPreStart, err = applyTemplateMCPDelivery(p, cfgAgent, qualifiedName, delivery, mcpCatalog, mcpProjection, fpExtra, expandedPreStart); err != nil {
		return nil, fpExtra, expandedPreStart, err
	}
	var mcpServers []runtime.MCPServerConfig
	if sessionTransport == "acp" {
		mcpServers = materialize.RuntimeMCPServers(mcpCatalog.Servers)
	}
	return mcpServers, fpExtra, expandedPreStart, nil
}

type templateMCPDeliveryContext struct {
	workDir      string
	scopeRoot    string
	canonWorkDir string
}

func applyTemplateMCPDelivery(p *agentBuildParams, cfgAgent *config.Agent, qualifiedName string, delivery templateMCPDeliveryContext, catalog materialize.MCPCatalog, projection materialize.MCPProjection, fpExtra map[string]string, expandedPreStart []string) (map[string]string, []string, error) {
	if projection.Provider == "" || len(catalog.Servers) == 0 {
		return fpExtra, expandedPreStart, nil
	}
	stage1Delivers := canStage1Materialize(p.sessionProvider, cfgAgent) && delivery.canonWorkDir == delivery.scopeRoot
	stage2Delivers := isStage2EligibleSession(p.sessionProvider, cfgAgent) && delivery.canonWorkDir != delivery.scopeRoot
	if !stage1Delivers && !stage2Delivers {
		return fpExtra, expandedPreStart, fmt.Errorf(
			"agent %q: effective MCP cannot be delivered to workdir %q with session provider %q",
			qualifiedName, delivery.workDir, p.sessionProvider,
		)
	}
	fpExtra = mergeMCPFingerprintEntry(fpExtra, projection)
	if stage2Delivers {
		projectAgent := templateNameFor(cfgAgent, qualifiedName)
		expandedPreStart = appendProjectMCPPreStart(expandedPreStart, projectAgent, qualifiedName, delivery.workDir)
	}
	return fpExtra, expandedPreStart, nil
}

func templateMCPConfig(p *agentBuildParams) (*config.City, bool) {
	if p.city != nil {
		return p.city, false
	}
	mcpCity := &config.City{
		Providers: p.providers,
		Rigs:      p.rigs,
	}
	mcpCity.PackGraphOnlyDirs = append([]string(nil), p.packDirs...)
	if p.workspace != nil {
		mcpCity.Workspace = *p.workspace
	}
	cityMCPDir := filepath.Join(p.cityPath, "mcp")
	if info, err := os.Stat(cityMCPDir); err == nil && info.IsDir() {
		mcpCity.PackMCPDir = cityMCPDir
	}
	return mcpCity, true
}

func sessionDoltEnv(cityPath, rigRoot string, rigs []config.Rig) map[string]string {
	env := map[string]string{
		// Suppress bd's built-in Dolt auto-start. The gc controller manages
		// the server; bd's CLI auto-start launches rogue servers from the
		// agent's cwd with the wrong data_dir.
		"BEADS_DOLT_AUTO_START": "0",
	}
	// Explicit empty values let tmux unset stale Dolt vars inherited from
	// the server environment when the current city/rig does not use them.
	setProjectedDoltEnvEmpty(env)

	// Session env projection must not trigger provider recovery. Session setup
	// only publishes the currently resolved target; store operations use the
	// bd runtime env when recovery is allowed.
	if rigRoot == "" {
		if err := applyResolvedCityDoltEnv(env, cityPath, false); err != nil {
			mirrorBeadsDoltEnv(env)
		}
		return env
	}

	if err := applyResolvedRigDoltEnv(env, cityPath, rigRoot, rigConfigForScopeRoot(cityPath, rigRoot, rigs), false); err != nil {
		mirrorBeadsDoltEnv(env)
	}
	return env
}

// templateParamsToConfig converts TemplateParams to the runtime.Config
// needed by Provider.Start. When it materializes the rendered prompt into the
// launch or nudge path, it marks the runtime env so SessionStart hooks can add
// context without repeating the full startup prompt.
func templateParamsToConfig(tp TemplateParams) runtime.Config {
	promptSuffix, promptFlag, nudge, startupPromptDelivered := templatePromptDelivery(tp)
	env := maps.Clone(tp.Env)
	if startupPromptDelivered {
		if env == nil {
			env = map[string]string{}
		}
		env[startupPromptDeliveredEnv] = "1"
	}
	cfg := runtime.Config{
		Command:                tp.Command,
		PromptSuffix:           promptSuffix,
		Env:                    env,
		MCPServers:             templateMCPServers(tp),
		WorkDir:                tp.WorkDir,
		ReadyPromptPrefix:      tp.Hints.ReadyPromptPrefix,
		ReadyDelayMs:           tp.Hints.ReadyDelayMs,
		ProcessNames:           tp.Hints.ProcessNames,
		EmitsPermissionWarning: tp.Hints.EmitsPermissionWarning,
	}
	cfg.PromptFlag = promptFlag
	cfg.Nudge = nudge
	cfg.PreStart = tp.Hints.PreStart
	cfg.SessionSetup = tp.Hints.SessionSetup
	cfg.SessionSetupScript = tp.Hints.SessionSetupScript
	cfg.SessionLive = tp.Hints.SessionLive
	cfg.ProviderName = tp.Hints.ProviderName
	cfg.InstallAgentHooks = tp.Hints.InstallAgentHooks
	cfg.PackOverlayDirs = tp.Hints.PackOverlayDirs
	cfg.OverlayDir = tp.Hints.OverlayDir
	cfg.CopyFiles = tp.Hints.CopyFiles
	cfg.FingerprintExtra = tp.FPExtra
	return cfg
}

func templatePromptDelivery(tp TemplateParams) (promptSuffix, promptFlag, nudge string, delivered bool) {
	nudge = tp.Hints.Nudge
	if tp.Prompt == "" {
		return "", "", nudge, false
	}
	// SessionStart hooks can enrich context, but the startup prompt still
	// needs a first-turn delivery mechanism. Without argv/flag/nudge
	// delivery, freshly spawned workers sit idle at the provider prompt.
	if tp.ResolvedProvider != nil && tp.ResolvedProvider.PromptMode == "none" {
		if nudge != "" {
			nudge = tp.Prompt + "\n\n---\n\n" + nudge
		} else {
			nudge = tp.Prompt
		}
		return "", "", nudge, true
	}
	promptSuffix = shellquote.Quote(tp.Prompt)
	delivered = promptSuffix != ""
	if tp.ResolvedProvider == nil || tp.ResolvedProvider.PromptMode != "flag" {
		return promptSuffix, "", nudge, delivered
	}
	if tp.ResolvedProvider.PromptFlag == "" {
		return promptSuffix, "", nudge, false
	}
	return promptSuffix, tp.ResolvedProvider.PromptFlag, nudge, delivered
}

func templateMCPServers(tp TemplateParams) []runtime.MCPServerConfig {
	if tp.IsACP {
		return tp.MCPServers
	}
	return nil
}
