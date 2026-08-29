package config

import (
	"fmt"
	"strings"
)

// ValidateSemantics checks cross-entity semantic constraints in the config
// and returns warnings for issues that cannot be caught by individual struct
// validation. Unlike ValidateAgents (which returns hard errors), semantic
// warnings are non-fatal — they indicate likely misconfigurations but don't
// prevent the system from starting.
func ValidateSemantics(cfg *City, source string) []string {
	knownProviders := semanticKnownProviders(cfg)
	var warnings []string
	warnings = append(warnings, semanticAgentProviderWarnings(cfg, source, knownProviders)...)
	warnings = append(warnings, semanticWorkspaceProviderWarnings(cfg, source, knownProviders)...)
	warnings = append(warnings, semanticSessionWarnings(cfg, source)...)
	warnings = append(warnings, semanticNamepoolWarnings(cfg, source)...)
	warnings = append(warnings, semanticIdleWarnings(cfg, source)...)
	warnings = append(warnings, semanticProviderNameWarnings(cfg, source)...)
	warnings = append(warnings, semanticBaseWarnings(cfg, source)...)
	warnings = append(warnings, semanticOptionsMergeWarnings(cfg, source)...)
	warnings = append(warnings, semanticPromptWarnings(cfg, source)...)
	return warnings
}

func semanticKnownProviders(cfg *City) map[string]bool {
	known := make(map[string]bool)
	for name := range BuiltinProviders() {
		known[name] = true
	}
	for name := range cfg.Providers {
		known[name] = true
	}
	return known
}

func semanticAgentProviderWarnings(cfg *City, source string, known map[string]bool) []string {
	var warnings []string
	for _, a := range cfg.Agents {
		if a.Provider == "" || a.StartCommand != "" {
			continue
		}
		if !known[a.Provider] {
			warnings = append(warnings, fmt.Sprintf(
				"%s: agent %q: provider %q is not a built-in or city-defined provider",
				source, a.QualifiedName(), a.Provider))
		}
	}
	return warnings
}

func semanticWorkspaceProviderWarnings(cfg *City, source string, known map[string]bool) []string {
	p := cfg.Workspace.Provider
	if p == "" || known[p] {
		return nil
	}
	return []string{fmt.Sprintf(
		"%s: [workspace] provider %q is not a built-in or city-defined provider",
		source, p)}
}

func semanticSessionWarnings(cfg *City, source string) []string {
	var warnings []string
	for _, a := range cfg.Agents {
		if a.Session != "" && a.Session != "acp" {
			warnings = append(warnings, fmt.Sprintf(
				"%s: agent %q: session %q is not a valid session transport (use \"acp\" or omit)",
				source, a.QualifiedName(), a.Session))
		}
	}
	return warnings
}

func semanticNamepoolWarnings(cfg *City, source string) []string {
	var warnings []string
	for _, a := range cfg.Agents {
		if a.Namepool != "" && a.MaxActiveSessions != nil && *a.MaxActiveSessions < 0 {
			warnings = append(warnings, fmt.Sprintf(
				"%s: agent %q: namepool requires bounded max_active_sessions (> 0); unlimited agents use prefix discovery which cannot find themed names",
				source, a.QualifiedName()))
		}
	}
	return warnings
}

func semanticIdleWarnings(cfg *City, source string) []string {
	var warnings []string
	for _, a := range cfg.Agents {
		if a.IdleTimeout != "" && a.SleepAfterIdle != "" {
			warnings = append(warnings, fmt.Sprintf(
				"%s: agent %q: idle_timeout and sleep_after_idle are both set; idle_timeout takes precedence and sleep_after_idle only applies when the session survives the idle_timeout check",
				source, a.QualifiedName()))
		}
	}
	return warnings
}

func semanticProviderNameWarnings(cfg *City, source string) []string {
	var warnings []string
	for name := range cfg.Providers {
		if strings.Contains(name, ":") {
			warnings = append(warnings, fmt.Sprintf(
				"%s: [providers.%s] custom provider name contains reserved character \":\" (used for \"builtin:\" / \"provider:\" namespace prefixes on base field)",
				source, name))
		}
	}
	return warnings
}

func semanticBaseWarnings(cfg *City, source string) []string {
	var warnings []string
	for name, spec := range cfg.Providers {
		if spec.Base == nil || *spec.Base == "" {
			continue
		}
		bv := *spec.Base
		switch {
		case strings.HasPrefix(bv, BasePrefixBuiltin):
			if strings.TrimPrefix(bv, BasePrefixBuiltin) == "" {
				warnings = append(warnings, fmt.Sprintf(
					"%s: [providers.%s] base %q has empty suffix after %q prefix",
					source, name, bv, BasePrefixBuiltin))
			}
		case strings.HasPrefix(bv, BasePrefixProvider):
			if strings.TrimPrefix(bv, BasePrefixProvider) == "" {
				warnings = append(warnings, fmt.Sprintf(
					"%s: [providers.%s] base %q has empty suffix after %q prefix",
					source, name, bv, BasePrefixProvider))
			}
		}
	}
	return warnings
}

func semanticOptionsMergeWarnings(cfg *City, source string) []string {
	var warnings []string
	for name, spec := range cfg.Providers {
		switch spec.OptionsSchemaMerge {
		case "", "replace", "by_key":
		default:
			warnings = append(warnings, fmt.Sprintf(
				"%s: [providers.%s] options_schema_merge must be \"replace\" or \"by_key\", got %q",
				source, name, spec.OptionsSchemaMerge))
		}
	}
	return warnings
}

func semanticPromptWarnings(cfg *City, source string) []string {
	var warnings []string
	for name, spec := range cfg.Providers {
		switch spec.PromptMode {
		case "", "arg", "flag", "none":
		default:
			warnings = append(warnings, fmt.Sprintf(
				"%s: [providers.%s] prompt_mode must be \"arg\", \"flag\", \"none\", or empty, got %q",
				source, name, spec.PromptMode))
		}
		if spec.PromptMode == "flag" && spec.PromptFlag == "" {
			warnings = append(warnings, fmt.Sprintf(
				"%s: [providers.%s] prompt_flag is required when prompt_mode = \"flag\"",
				source, name))
		}
	}
	return warnings
}
