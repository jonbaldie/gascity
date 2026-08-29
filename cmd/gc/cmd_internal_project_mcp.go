package main

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/spf13/cobra"
)

func newInternalProjectMCPCmd(stdout, stderr io.Writer) *cobra.Command {
	var agentName, identity, workdir string
	cmd := &cobra.Command{
		Use:    "project-mcp",
		Short:  "Project MCP for one agent into one workdir",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runInternalProjectMCP(agentName, identity, workdir, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&agentName, "agent", "", "qualified template identity (dir/name or name)")
	cmd.Flags().StringVar(&identity, "identity", "", "concrete agent/session identity for template expansion")
	cmd.Flags().StringVar(&workdir, "workdir", "", "workdir whose native provider config should be reconciled")
	return cmd
}

func validateInternalProjectMCPFlags(agentName, workdir string) error {
	if strings.TrimSpace(agentName) == "" {
		return fmt.Errorf("--agent is required")
	}
	if strings.TrimSpace(workdir) == "" {
		return fmt.Errorf("--workdir is required")
	}
	return nil
}

type internalProjectMCPContext struct {
	cityPath   string
	cfg        *config.City
	agent      config.Agent
	identity   string
	workdirAbs string
}

func loadInternalProjectMCPContext(agentName, identity, workdir string, stderr io.Writer) (internalProjectMCPContext, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return internalProjectMCPContext{}, err
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return internalProjectMCPContext{}, err
	}
	agent, ok := resolveAgentIdentity(cfg, agentName, currentRigContext(cfg))
	if !ok {
		return internalProjectMCPContext{}, fmt.Errorf("unknown agent %q", agentName)
	}
	if strings.TrimSpace(identity) == "" {
		identity = agent.QualifiedName()
	}
	workdirAbs, err := filepath.Abs(workdir)
	if err != nil {
		return internalProjectMCPContext{}, fmt.Errorf("resolving workdir %q: %w", workdir, err)
	}
	return internalProjectMCPContext{cityPath: cityPath, cfg: cfg, agent: agent, identity: identity, workdirAbs: workdirAbs}, nil
}

func resolveInternalProjectMCPView(ctx internalProjectMCPContext) (materialize.MCPCatalog, materialize.MCPProjection, error) {
	resolved, err := config.ResolveProvider(&ctx.agent, &ctx.cfg.Workspace, ctx.cfg.Providers, exec.LookPath)
	if err != nil {
		// A provider-resolution failure only blocks projection when this agent
		// actually has effective MCP to project. Empty catalogs are a no-op.
		catalog, loadErr := loadEffectiveMCPForAgent(ctx.cityPath, ctx.cfg, &ctx.agent, ctx.identity, ctx.workdirAbs)
		if loadErr != nil {
			return materialize.MCPCatalog{}, materialize.MCPProjection{}, loadErr
		}
		if len(catalog.Servers) == 0 {
			return catalog, materialize.MCPProjection{}, nil
		}
		return materialize.MCPCatalog{}, materialize.MCPProjection{}, err
	}
	return resolveAgentMCPProjection(ctx.cityPath, ctx.cfg, &ctx.agent, ctx.identity, ctx.workdirAbs, resolvedProviderLaunchFamily(resolved))
}

func applyInternalProjectMCP(ctx internalProjectMCPContext, stdout, stderr io.Writer) error {
	catalog, projection, err := resolveInternalProjectMCPView(ctx)
	if err != nil {
		return err
	}
	if projection.Provider == "" {
		return nil
	}
	if err := validateStage2TargetClaimants(ctx.cityPath, ctx.cfg, &ctx.agent, projection, exec.LookPath); err != nil {
		return err
	}
	if err := projection.ApplyWithStderr(fsys.OSFS{}, stderr); err != nil {
		return err
	}
	if len(catalog.Servers) > 0 {
		ensureMCPGitignoreBestEffort(ctx.workdirAbs, stderr)
		fmt.Fprintf(stdout, "projected %d MCP server(s) into %s\n", len(catalog.Servers), projection.Target) //nolint:errcheck // best-effort stdout
	}
	return nil
}

func runInternalProjectMCP(agentName, identity, workdir string, stdout, stderr io.Writer) error {
	if err := validateInternalProjectMCPFlags(agentName, workdir); err != nil {
		fmt.Fprintf(stderr, "gc internal project-mcp: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	ctx, err := loadInternalProjectMCPContext(agentName, identity, workdir, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc internal project-mcp: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	if err := applyInternalProjectMCP(ctx, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "gc internal project-mcp: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	return nil
}
