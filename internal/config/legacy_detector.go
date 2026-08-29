package config

import (
	"fmt"
	"sort"
)

// DetectLegacyProviderInheritance emits one Phase A warning per custom
// provider that appears to be relying on the legacy name-match or
// command-match auto-inheritance. Users can silence the warning by
// setting `base` explicitly — either `base = "builtin:<name>"` to opt
// in, or `base = ""` to opt out (declare standalone).
//
// This function runs alongside ValidateSemantics during config load and
// contributes to Provenance.Warnings.
//
// The detector fires when BOTH of these are true:
//   - `base` is unset (nil) — i.e. the user has not opted in or out
//   - The provider's name OR command matches a built-in provider name
//
// Output ordering is deterministic (sorted by provider name) so warning
// text is stable across runs / caching.
func DetectLegacyProviderInheritance(cfg *City, source string) []string {
	if cfg == nil || len(cfg.Providers) == 0 {
		return nil
	}
	builtins := BuiltinProviders()
	names := sortedProviderNames(cfg.Providers)
	var warnings []string
	for _, name := range names {
		spec := cfg.Providers[name]
		if spec.Base != nil {
			continue // user declared something (opt-in or opt-out); no warning
		}
		suggest, reason, matched := legacyProviderMatch(name, spec.Command, builtins)
		if !matched {
			continue
		}
		warnings = append(warnings, formatLegacyInheritanceWarning(source, name, reason, suggest))
	}
	return warnings
}

func sortedProviderNames(providers map[string]ProviderSpec) []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func legacyProviderMatch(name, command string, builtins map[string]ProviderSpec) (string, string, bool) {
	_, nameMatch := builtins[name]
	cmdMatch := legacyCommandMatch(command, builtins)
	if !nameMatch && cmdMatch == "" {
		return "", "", false
	}
	suggest := name
	if !nameMatch {
		suggest = cmdMatch
	}
	return suggest, legacyProviderReason(name, command, nameMatch, cmdMatch), true
}

func legacyCommandMatch(command string, builtins map[string]ProviderSpec) string {
	if command == "" {
		return ""
	}
	if _, ok := builtins[command]; ok {
		return command
	}
	return ""
}

func legacyProviderReason(name, command string, nameMatch bool, cmdMatch string) string {
	switch {
	case nameMatch && cmdMatch != "" && cmdMatch != name:
		return fmt.Sprintf("name matches built-in %q and command %q matches built-in %q (name-match wins)", name, command, cmdMatch)
	case nameMatch:
		return fmt.Sprintf("name matches built-in %q", name)
	default:
		return fmt.Sprintf("command %q matches built-in %q", command, cmdMatch)
	}
}

func formatLegacyInheritanceWarning(source, name, reason, suggest string) string {
	return fmt.Sprintf(
		"%s: [providers.%s] relying on legacy auto-inheritance: %s. "+
			"This becomes a hard error in a future release. Fix: add "+
			"`base = \"builtin:%s\"` to the provider block. If this "+
			"provider should NOT inherit from the built-in, add "+
			"`base = \"\"` to explicitly opt out.",
		source, name, reason, suggest)
}

// HasLegacyInheritanceWarning reports whether any Provenance warning
// originated from DetectLegacyProviderInheritance. Useful for tests
// and migration tooling.
func HasLegacyInheritanceWarning(prov *Provenance) bool {
	if prov == nil {
		return false
	}
	for _, w := range prov.Warnings {
		if containsLegacyDetectorMarker(w) {
			return true
		}
	}
	return false
}

func containsLegacyDetectorMarker(s string) bool {
	return stringContains(s, "relying on legacy auto-inheritance")
}

// stringContains is a tiny helper to avoid importing strings just for Contains.
// (strings is already imported transitively; this stays focused.)
func stringContains(s, substr string) bool {
	return len(substr) == 0 || indexOf(s, substr) >= 0
}

func indexOf(s, substr string) int {
	substrLength := len(substr)
	if substrLength == 0 {
		return 0
	}
	stringLength := len(s)
	for i := 0; i+substrLength <= stringLength; i++ {
		if s[i:i+substrLength] == substr {
			return i
		}
	}
	return -1
}
