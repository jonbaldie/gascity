package builtin

import (
	"reflect"
	"testing"
)

func TestBuiltinProvidersAndOrder(t *testing.T) {
	providers := BuiltinProviders()
	order := BuiltinProviderOrder()

	if len(providers) != 10 {
		t.Fatalf("len(BuiltinProviders()) = %d, want 10", len(providers))
	}
	if len(order) != 10 {
		t.Fatalf("len(BuiltinProviderOrder()) = %d, want 10", len(order))
	}

	for _, name := range order {
		spec, ok := providers[name]
		if !ok {
			t.Fatalf("BuiltinProviders() missing %q", name)
		}
		if spec.Command == "" {
			t.Fatalf("provider %q has empty Command", name)
		}
		if spec.DisplayName == "" {
			t.Fatalf("provider %q has empty DisplayName", name)
		}
	}
}

func TestBuiltinProvidersReturnClonedData(t *testing.T) {
	a := BuiltinProviders()
	b := BuiltinProviders()

	a["claude"] = BuiltinProviderSpec{
		builtinProviderLaunch: builtinProviderLaunch{Command: "mutated"},
	}
	if b["claude"].Command == "mutated" {
		t.Fatal("BuiltinProviders() should return a cloned map")
	}

	claude := a["codex"]
	claude.ProcessNames[0] = "mutated"
	a["codex"] = claude
	if b["codex"].ProcessNames[0] == "mutated" {
		t.Fatal("BuiltinProviders() should clone nested slices")
	}
}

func TestBuiltinProvidersPreserveCatalogContracts(t *testing.T) {
	type expectation struct {
		displayName      string
		command          string
		args             []string
		promptMode       string
		readyDelayMs     int
		readyPrompt      string
		processNames     []string
		emitsWarning     bool
		supportsACP      bool
		supportsHooks    bool
		instructionsFile string
		resumeFlag       string
		resumeStyle      string
		sessionIDFlag    string
		permissionModes  map[string]string
		optionDefaults   map[string]string
		options          []string
		printArgs        []string
		titleModel       string
		env              map[string]string
		acpArgs          []string
	}
	want := map[string]expectation{
		"claude": {
			displayName: "Claude Code", command: "claude", promptMode: "arg", readyDelayMs: 10000,
			readyPrompt: "❯ ", processNames: []string{"node", "claude"}, emitsWarning: true, supportsACP: true,
			supportsHooks: true, instructionsFile: "CLAUDE.md", resumeFlag: "--resume", resumeStyle: "flag",
			sessionIDFlag: "--session-id", permissionModes: map[string]string{
				"unrestricted": "--dangerously-skip-permissions", "plan": "--permission-mode plan",
				"auto-edit": "--permission-mode auto-edit", "full-auto": "--permission-mode full-auto",
			}, optionDefaults: map[string]string{"permission_mode": "unrestricted", "effort": "max"},
			options: []string{"permission_mode", "effort", "model"}, printArgs: []string{"-p"}, titleModel: "haiku",
		},
		"codex": {
			displayName: "Codex CLI", command: "codex", promptMode: "arg", readyDelayMs: 3000,
			readyPrompt: "› ", processNames: []string{"codex"}, supportsHooks: true, instructionsFile: "AGENTS.md",
			resumeFlag: "resume", resumeStyle: "subcommand", permissionModes: map[string]string{
				"suggest": "--ask-for-approval untrusted --sandbox read-only", "auto-edit": "--full-auto",
				"unrestricted": "--dangerously-bypass-approvals-and-sandbox",
			}, optionDefaults: map[string]string{"permission_mode": "unrestricted", "model": "gpt-5.5", "effort": "xhigh"},
			options: []string{"permission_mode", "model", "sandbox", "effort"}, printArgs: []string{"exec"}, titleModel: "o4-mini",
		},
		"gemini": {
			displayName: "Gemini CLI", command: "gemini", promptMode: "arg", readyDelayMs: 5000,
			readyPrompt: "> ", processNames: []string{"gemini", "node"}, supportsHooks: true, instructionsFile: "AGENTS.md",
			resumeFlag: "--resume", resumeStyle: "flag", permissionModes: map[string]string{
				"default": "--approval-mode default", "auto-edit": "--approval-mode auto_edit",
				"plan": "--approval-mode plan", "unrestricted": "--approval-mode yolo",
			}, optionDefaults: map[string]string{"permission_mode": "unrestricted"},
			options: []string{"permission_mode", "model"}, printArgs: []string{"-p"}, titleModel: "gemini-2.5-flash",
		},
		"cursor": {
			displayName: "Cursor Agent", command: "cursor-agent", args: []string{"-f"}, promptMode: "arg", readyDelayMs: 10000,
			readyPrompt: "→ ", processNames: []string{"cursor-agent"}, supportsHooks: true, instructionsFile: "AGENTS.md",
		},
		"copilot": {
			displayName: "GitHub Copilot", command: "copilot", args: []string{"--yolo"}, promptMode: "none", readyDelayMs: 5000,
			readyPrompt: "❯ ", processNames: []string{"copilot"}, supportsHooks: true, instructionsFile: "AGENTS.md",
		},
		"amp": {
			displayName: "Sourcegraph AMP", command: "amp", args: []string{"--dangerously-allow-all", "--no-ide"}, promptMode: "arg",
			processNames: []string{"amp"}, instructionsFile: "AGENTS.md",
		},
		"opencode": {
			displayName: "OpenCode", command: "opencode", args: []string{}, promptMode: "none", readyDelayMs: 8000,
			processNames: []string{"opencode", "node", "bun"}, supportsACP: true, supportsHooks: true, instructionsFile: "AGENTS.md",
			env: map[string]string{"OPENCODE_PERMISSION": `{"*":"allow"}`}, acpArgs: []string{"acp"},
		},
		"auggie": {
			displayName: "Auggie CLI", command: "auggie", args: []string{"--allow-indexing"}, promptMode: "arg",
			processNames: []string{"auggie"}, instructionsFile: "AGENTS.md",
		},
		"pi": {
			displayName: "Pi Coding Agent", command: "pi", args: []string{"-e", ".pi/extensions/gc-hooks.js"}, promptMode: "arg", readyDelayMs: 8000,
			processNames: []string{"pi", "node", "bun"}, supportsHooks: true, instructionsFile: "AGENTS.md",
		},
		"omp": {
			displayName: "Oh My Pi (OMP)", command: "omp", args: []string{"--hook", ".omp/hooks/gc-hook.ts"}, promptMode: "arg",
			processNames: []string{"omp", "node", "bun"}, supportsHooks: true, instructionsFile: "AGENTS.md",
		},
	}
	providers := BuiltinProviders()
	for _, name := range BuiltinProviderOrder() {
		spec := providers[name]
		exp, ok := want[name]
		if !ok {
			t.Fatalf("missing expectation for %q", name)
		}
		if spec.DisplayName != exp.displayName || spec.Command != exp.command || !reflect.DeepEqual(spec.Args, exp.args) ||
			spec.PromptMode != exp.promptMode || spec.ReadyDelayMs != exp.readyDelayMs || spec.ReadyPromptPrefix != exp.readyPrompt ||
			!reflect.DeepEqual(spec.ProcessNames, exp.processNames) || spec.EmitsPermissionWarning != exp.emitsWarning ||
			spec.SupportsACP != exp.supportsACP || spec.SupportsHooks != exp.supportsHooks || spec.InstructionsFile != exp.instructionsFile ||
			spec.ResumeFlag != exp.resumeFlag || spec.ResumeStyle != exp.resumeStyle || spec.SessionIDFlag != exp.sessionIDFlag ||
			!reflect.DeepEqual(spec.PermissionModes, exp.permissionModes) || !reflect.DeepEqual(spec.OptionDefaults, exp.optionDefaults) ||
			!reflect.DeepEqual(spec.PrintArgs, exp.printArgs) || spec.TitleModel != exp.titleModel || !reflect.DeepEqual(spec.Env, exp.env) ||
			!reflect.DeepEqual(spec.ACPArgs, exp.acpArgs) {
			t.Errorf("provider %q does not match its catalog contract: %#v", name, spec)
		}
		if len(spec.OptionsSchema) != len(exp.options) {
			t.Errorf("provider %q has %d options, want %d", name, len(spec.OptionsSchema), len(exp.options))
		}
		for i, option := range spec.OptionsSchema {
			if i >= len(exp.options) {
				break
			}
			if option.Key != exp.options[i] || option.Label == "" || option.Type == "" {
				t.Errorf("provider %q option %d = %#v, want key %q with label and type", name, i, option, exp.options[i])
			}
			for _, choice := range option.Choices {
				if choice.Label == "" {
					t.Errorf("provider %q option %q has an empty choice label", name, option.Key)
				}
				if choice.Value != "" && len(choice.FlagArgs) == 0 {
					t.Errorf("provider %q option %q choice %q has no flag args", name, option.Key, choice.Value)
				}
				for _, args := range choice.FlagAliases {
					if len(args) == 0 {
						t.Errorf("provider %q option %q choice %q has an empty alias", name, option.Key, choice.Value)
					}
				}
			}
		}
	}
}

func TestCloneBuiltinProviderSpecCopiesEveryField(t *testing.T) {
	spec := BuiltinProviderSpec{
		builtinProviderLaunch: builtinProviderLaunch{
			DisplayName: "display", Command: "command", Args: []string{"arg"}, PromptMode: "arg", PromptFlag: "--prompt",
			ReadyDelayMs: 42, ReadyPromptPrefix: "> ", ProcessNames: []string{"process"}, EmitsPermissionWarning: true,
			Env: map[string]string{"env": "value"}, PathCheck: "path",
		},
		builtinProviderCaps: builtinProviderCaps{
			SupportsACP: true, SupportsHooks: true, InstructionsFile: "AGENTS.md", ResumeFlag: "resume", ResumeStyle: "flag",
			ResumeCommand: "resume-command", SessionIDFlag: "session", PermissionModes: map[string]string{"mode": "flag"},
			OptionDefaults: map[string]string{"option": "default"}, OptionsSchema: []BuiltinProviderOption{{
				Key: "key", Label: "label", Type: "select", Default: "default", Choices: []BuiltinOptionChoice{{
					Value: "value", Label: "value label", FlagArgs: []string{"--value"}, FlagAliases: [][]string{{"-v"}},
				}},
			}}, PrintArgs: []string{"-p"}, TitleModel: "model", ACPCommand: "acp", ACPArgs: []string{"arg"},
		},
	}
	clone := cloneBuiltinProviderSpec(spec)
	if !reflect.DeepEqual(clone, spec) {
		t.Fatalf("clone = %#v, want %#v", clone, spec)
	}
	clone.Args[0] = "changed"
	clone.ProcessNames[0] = "changed"
	clone.Env["env"] = "changed"
	clone.PermissionModes["mode"] = "changed"
	clone.OptionDefaults["option"] = "changed"
	clone.PrintArgs[0] = "changed"
	clone.ACPArgs[0] = "changed"
	clone.OptionsSchema[0].Choices[0].FlagArgs[0] = "changed"
	clone.OptionsSchema[0].Choices[0].FlagAliases[0][0] = "changed"
	if reflect.DeepEqual(clone, spec) {
		t.Fatal("clone shares nested mutable data with the source")
	}
}
