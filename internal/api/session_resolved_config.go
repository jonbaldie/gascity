package api

import (
	"fmt"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

type resolvedSessionConfigInput struct {
	Alias, ExplicitName, Template, Title, Transport string
	Metadata                                        map[string]string
	Resolved                                        *config.ResolvedProvider
	Command, WorkDir                                string
	MCPServers                                      []runtime.MCPServerConfig
}

func resolvedSessionConfigForProvider(input resolvedSessionConfigInput) (worker.ResolvedSessionConfig, error) {
	if input.Resolved == nil {
		return worker.ResolvedSessionConfig{}, fmt.Errorf("%w: resolved provider is required", worker.ErrHandleConfig)
	}
	if input.Transport == "acp" {
		var err error
		input.Metadata, err = session.WithStoredMCPMetadata(
			input.Metadata,
			firstNonEmptyString(input.Metadata[session.MCPIdentityMetadataKey], input.Metadata["agent_name"]),
			input.MCPServers,
		)
		if err != nil {
			return worker.ResolvedSessionConfig{}, err
		}
	}
	// Use the ACP-specific command when the session uses ACP transport,
	// falling back to the default command for tmux sessions.
	resolvedCommand := input.Resolved.CommandString()
	if input.Transport == "acp" {
		resolvedCommand = input.Resolved.ACPCommandString()
	}
	return worker.NormalizeResolvedSessionConfig(worker.ResolvedSessionConfig{
		Alias:        input.Alias,
		ExplicitName: input.ExplicitName,
		Template:     input.Template,
		Title:        input.Title,
		Transport:    input.Transport,
		Metadata:     input.Metadata,
		Runtime: worker.ResolvedRuntime{
			Command:    firstNonEmptyString(input.Command, resolvedCommand, input.Resolved.Name),
			WorkDir:    input.WorkDir,
			Provider:   input.Resolved.Name,
			SessionEnv: input.Resolved.Env,
			Resume: session.ProviderResume{
				ResumeFlag:    input.Resolved.ResumeFlag,
				ResumeStyle:   input.Resolved.ResumeStyle,
				ResumeCommand: input.Resolved.ResumeCommand,
				SessionIDFlag: input.Resolved.SessionIDFlag,
			},
			Hints: sessionCreateHints(input.Resolved, input.MCPServers),
		},
	})
}
