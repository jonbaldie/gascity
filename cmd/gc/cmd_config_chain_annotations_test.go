package main

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func TestRenderProviderChainAnnotations_Empty(t *testing.T) {
	if got := renderProviderChainAnnotations(nil); got != "" {
		t.Errorf("nil city: expected empty, got %q", got)
	}
	cfg := &config.City{}
	if got := renderProviderChainAnnotations(cfg); got != "" {
		t.Errorf("empty city: expected empty, got %q", got)
	}
}

func TestRenderProviderChainAnnotations_BuiltinChain(t *testing.T) {
	cfg := func() *config.City {
		cfg := &config.City{}
		cfg.ResolvedProviders = map[string]config.ResolvedProvider{
			"codex-max": {
				ResolvedProviderTransport: config.ResolvedProviderTransport{
					Name:            "codex-max",
					BuiltinAncestor: "codex",
				},
				ResolvedProviderState: config.ResolvedProviderState{
					Chain: []config.HopIdentity{
						{Kind: "custom", Name: "codex-max"},
						{Kind: "builtin", Name: "codex"},
					},
				},
			},
		}
		return cfg
	}()
	got := renderProviderChainAnnotations(cfg)
	if !strings.Contains(got, "codex-max") {
		t.Errorf("missing provider name: %q", got)
	}
	if !strings.Contains(got, "builtin:codex") {
		t.Errorf("missing builtin prefix: %q", got)
	}
	if !strings.Contains(got, "→") {
		t.Errorf("missing chain arrow: %q", got)
	}
}

func TestRenderProviderChainAnnotations_NoInheritance(t *testing.T) {
	cfg := func() *config.City {
		cfg := &config.City{}
		cfg.ResolvedProviders = map[string]config.ResolvedProvider{
			"standalone": {
				ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "standalone"},
				ResolvedProviderState: config.ResolvedProviderState{
					Chain: []config.HopIdentity{
						{Kind: "custom", Name: "standalone"},
					},
				},
			},
		}
		return cfg
	}()
	got := renderProviderChainAnnotations(cfg)
	if !strings.Contains(got, "(no inheritance)") {
		t.Errorf("expected '(no inheritance)', got %q", got)
	}
}

func TestRenderProviderChainAnnotations_CustomRootedNoBuiltin(t *testing.T) {
	cfg := func() *config.City {
		cfg := &config.City{}
		cfg.ResolvedProviders = map[string]config.ResolvedProvider{
			"leaf": {
				ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "leaf"},
				ResolvedProviderState: config.ResolvedProviderState{
					Chain: []config.HopIdentity{
						{Kind: "custom", Name: "leaf"},
						{Kind: "custom", Name: "root"},
					},
				},
			},
		}
		return cfg
	}()
	got := renderProviderChainAnnotations(cfg)
	if !strings.Contains(got, "(no built-in ancestor)") {
		t.Errorf("expected '(no built-in ancestor)', got %q", got)
	}
}

func TestRenderProviderChainAnnotations_SortedDeterministic(t *testing.T) {
	cfg := func() *config.City {
		cfg := &config.City{}
		cfg.ResolvedProviders = map[string]config.ResolvedProvider{
			"zebra": {ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "zebra"}, ResolvedProviderState: config.ResolvedProviderState{Chain: []config.HopIdentity{{Kind: "custom", Name: "zebra"}}}},
			"alpha": {ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "alpha"}, ResolvedProviderState: config.ResolvedProviderState{Chain: []config.HopIdentity{{Kind: "custom", Name: "alpha"}}}},
			"mid":   {ResolvedProviderTransport: config.ResolvedProviderTransport{Name: "mid"}, ResolvedProviderState: config.ResolvedProviderState{Chain: []config.HopIdentity{{Kind: "custom", Name: "mid"}}}},
		}
		return cfg
	}()
	got := renderProviderChainAnnotations(cfg)
	ai := strings.Index(got, "alpha")
	mi := strings.Index(got, "mid")
	zi := strings.Index(got, "zebra")
	if ai >= mi || mi >= zi {
		t.Errorf("expected alphabetical ordering, got: %q", got)
	}
}
