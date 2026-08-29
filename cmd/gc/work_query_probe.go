package main

import (
	"io"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func controllerQueryRuntimeEnv(cityPath string, cfg *config.City, agentCfg *config.Agent) map[string]string {
	if strings.TrimSpace(cityPath) == "" || cfg == nil || agentCfg == nil {
		return nil
	}
	rigRoot, rigScoped, ok := controllerQueryRuntimeScope(cityPath, cfg, agentCfg)
	if !ok {
		return nil
	}
	var source map[string]string
	if rigScoped {
		source = bdRuntimeEnvForRig(cityPath, cfg, rigRoot)
	} else {
		source = bdRuntimeEnv(cityPath)
	}
	if len(source) == 0 {
		return nil
	}
	env := make(map[string]string, len(source))
	for key, value := range source {
		env[key] = value
	}
	return env
}

func controllerQueryRuntimeScope(cityPath string, cfg *config.City, agentCfg *config.Agent) (string, bool, bool) {
	rigName := configuredRigName(cityPath, agentCfg, cfg.Rigs)
	if rigName == "" {
		return cityPath, false, scopeUsesManagedBdStoreContract(cityPath, cityPath)
	}
	rigRoot := rigRootForName(rigName, cfg.Rigs)
	if rigRoot == "" {
		return cityPath, false, scopeUsesManagedBdStoreContract(cityPath, cityPath)
	}
	return rigRoot, true, scopeUsesManagedBdStoreContract(cityPath, rigRoot)
}

func controllerWorkQueryEnv(cityPath string, cfg *config.City, agentCfg *config.Agent) map[string]string {
	if strings.TrimSpace(cityPath) == "" || cfg == nil || agentCfg == nil {
		return nil
	}
	env := citylayout.CityRuntimeEnvMap(cityPath)
	env["GC_STORE_ROOT"] = cityPath
	env["GC_STORE_SCOPE"] = "city"
	env["GC_BEADS_PREFIX"] = config.EffectiveHQPrefix(cfg)
	env["GC_RIG"] = ""
	env["GC_RIG_ROOT"] = ""
	if rigName := configuredRigName(cityPath, agentCfg, cfg.Rigs); rigName != "" {
		if rigRoot := rigRootForName(rigName, cfg.Rigs); rigRoot != "" {
			env["GC_STORE_ROOT"] = rigRoot
			env["GC_STORE_SCOPE"] = "rig"
			env["GC_RIG"] = rigName
			env["GC_RIG_ROOT"] = rigRoot
			if rig, ok := rigByName(cfg, rigName); ok {
				env["GC_BEADS_PREFIX"] = rig.EffectivePrefix()
				env["GC_RIG"] = rig.Name
			}
		}
	}
	for key, value := range controllerQueryRuntimeEnv(cityPath, cfg, agentCfg) {
		env[key] = value
	}
	return env
}

func controllerQueryPrefixEnv(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	env := map[string]string{}
	// Only include connection coordinates (host/port) in the shell prefix —
	// NOT credentials. Passwords serialized into the command string would be
	// visible in process listings. Full canonical probe env is supplied via the
	// subprocess environment by the controller probe runners.
	for _, key := range []string{
		"GC_DOLT_HOST", "GC_DOLT_PORT",
	} {
		if value := strings.TrimSpace(source[key]); value != "" {
			env[key] = value
		}
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

func controllerQueryEnv(cityPath string, cfg *config.City, agentCfg *config.Agent) map[string]string {
	return controllerQueryPrefixEnv(controllerQueryRuntimeEnv(cityPath, cfg, agentCfg))
}

func prefixedWorkQueryForProbe(
	cfg *config.City,
	cityPath string,
	cityName string,
	store beads.Store,
	sessionBeads *sessionBeadSnapshot,
	agentCfg *config.Agent,
	stderr io.Writer,
) string {
	return prefixedWorkQueryForProbeWithEnv(controllerQueryEnv(cityPath, cfg, agentCfg), cfg, cityPath, cityName, store, sessionBeads, agentCfg, stderr)
}

func prefixedWorkQueryForProbeWithEnv(
	queryEnv map[string]string,
	cfg *config.City,
	cityPath string,
	cityName string,
	store beads.Store,
	sessionBeads *sessionBeadSnapshot,
	agentCfg *config.Agent,
	stderr io.Writer,
) string {
	if agentCfg == nil {
		return ""
	}
	command := strings.TrimSpace(agentCfg.EffectiveWorkQuery())
	// Expand {{.Rig}}/{{.AgentBase}} so rig-scoped agents probe with
	// rig-specific metadata. Mirrors the scale_check expansion in
	// build_desired_state.go; #793. Malformed templates are logged to
	// stderr (when supplied) and fall back to the raw command.
	command = expandAgentCommandTemplate(cityPath, cityName, agentCfg, cfg.Rigs, "work_query", command, stderr)
	if command == "" || agentCfg.SupportsMultipleSessions() {
		return prefixShellEnv(queryEnv, command)
	}
	sessionName := probeSessionNameForTemplate(cfg, cityName, store, sessionBeads, agentCfg.QualifiedName())
	if sessionName == "" {
		return prefixShellEnv(queryEnv, command)
	}
	env := cloneStringMap(queryEnv)
	if env == nil {
		env = map[string]string{}
	}
	env["GC_AGENT"] = agentCfg.QualifiedName()
	env["GC_SESSION_NAME"] = sessionName
	env["GC_TEMPLATE"] = agentCfg.QualifiedName()
	return prefixShellEnv(env, command)
}

func probeSessionNameForTemplate(
	cfg *config.City,
	cityName string,
	store beads.Store,
	sessionBeads *sessionBeadSnapshot,
	identity string,
) string {
	identity = normalizeNamedSessionTarget(identity)
	if identity == "" {
		return ""
	}
	if sessionName, ok := probeConfiguredNamedSession(cfg, cityName, identity, sessionBeads); ok {
		return sessionName
	}
	if sessionName := probeSessionBeadName(sessionBeads, identity); sessionName != "" {
		return sessionName
	}
	if sessionName := probeStoredSessionName(store, identity); sessionName != "" {
		return sessionName
	}
	sessionTemplate := ""
	if cfg != nil {
		sessionTemplate = cfg.Workspace.SessionTemplate
	}
	return agent.SessionNameFor(cityName, identity, sessionTemplate)
}

func probeConfiguredNamedSession(cfg *config.City, cityName, identity string, sessionBeads *sessionBeadSnapshot) (string, bool) {
	if cfg == nil {
		return "", false
	}
	spec, ok := findNamedSessionSpec(cfg, cityName, identity)
	if !ok {
		return "", false
	}
	if sessionBeads != nil {
		if bead, ok := findCanonicalNamedSessionBead(sessionBeads, spec); ok {
			if sessionName := strings.TrimSpace(bead.Metadata["session_name"]); sessionName != "" {
				return sessionName, true
			}
		}
	}
	return spec.SessionName, true
}

func probeSessionBeadName(sessionBeads *sessionBeadSnapshot, identity string) string {
	if sessionBeads == nil {
		return ""
	}
	return sessionBeads.FindSessionNameByTemplate(identity)
}

func probeStoredSessionName(store beads.Store, identity string) string {
	if store == nil {
		return ""
	}
	sessionName, ok := lookupSessionName(store, identity)
	if !ok {
		return ""
	}
	return sessionName
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func prefixShellEnv(env map[string]string, command string) string {
	command = strings.TrimSpace(command)
	if command == "" || len(env) == 0 {
		return command
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		if strings.TrimSpace(key) == "" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return command
	}
	parts := make([]string, 0, len(keys)+1)
	for _, key := range keys {
		parts = append(parts, key+"="+shellquote.Quote(env[key]))
	}
	parts = append(parts, command)
	return strings.Join(parts, " ")
}
