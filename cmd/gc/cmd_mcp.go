package main

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/shellquote"
	"github.com/spf13/cobra"
)

func newMcpCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Inspect projected MCP config",
		Long: `Inspect the projected MCP catalog for a concrete target.

Projected MCP is target-specific. Use "gc mcp list --agent <name>" when
the agent has a single deterministic projection target from config, or
"gc mcp list --session <id>" for a live session target.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			fmt.Fprintf(stderr, "gc mcp: unknown subcommand %q\n", args[0]) //nolint:errcheck // best-effort stderr
			return errExit
		},
	}
	cmd.AddCommand(newMcpListCmd(stdout, stderr))
	return cmd
}

func newMcpListCmd(stdout, stderr io.Writer) *cobra.Command {
	var agentName string
	var sessionID string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show projected MCP servers",
		Long:  "Show the precedence-resolved MCP servers that Gas City would project into the provider-native config for one agent or session target.",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runMcpList(stdout, stderr, agentName, sessionID)
		},
	}
	cmd.Flags().StringVar(&agentName, "agent", "", "show the projected MCP config for this agent")
	cmd.Flags().StringVar(&sessionID, "session", "", "show the projected MCP config for this session")
	return cmd
}

func runMcpList(stdout, stderr io.Writer, agentName, sessionID string) error {
	agentName = strings.TrimSpace(agentName)
	sessionID = strings.TrimSpace(sessionID)
	if message := mcpListTargetError(agentName, sessionID); message != "" {
		fmt.Fprintf(stderr, "gc mcp list: %s\n", message) //nolint:errcheck // best-effort stderr
		return errExit
	}
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc mcp list: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc mcp list: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	view, err := resolveMcpListView(cityPath, cfg, agentName, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "gc mcp list: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	writeProjectedMCPView(stdout, cityPath, view)
	return nil
}

func mcpListTargetError(agentName, sessionID string) string {
	if agentName != "" && sessionID != "" {
		return "--agent and --session are mutually exclusive"
	}
	if agentName == "" && sessionID == "" {
		return "projected MCP is target-specific; pass --agent or --session"
	}
	return ""
}

func resolveMcpListView(cityPath string, cfg *config.City, agentName, sessionID string) (resolvedMCPProjection, error) {
	if sessionID != "" {
		store, err := openCityStoreAt(cityPath)
		if err != nil {
			return resolvedMCPProjection{}, err
		}
		return resolveSessionMCPProjection(cityPath, cfg, store, sessionID, exec.LookPath)
	}
	return resolveMcpAgentView(cityPath, cfg, agentName)
}

func resolveMcpAgentView(cityPath string, cfg *config.City, agentName string) (resolvedMCPProjection, error) {
	agent, ok := resolveAgentIdentity(cfg, agentName, currentRigContext(cfg))
	if !ok {
		return resolvedMCPProjection{}, fmt.Errorf("unknown agent %q", agentName)
	}
	template := resolveAgentTemplate(agent.QualifiedName(), cfg)
	cfgAgent := findAgentByTemplate(cfg, template)
	if cfgAgent == nil {
		return resolvedMCPProjection{}, fmt.Errorf("unknown agent %q", agentName)
	}
	return resolveDeterministicAgentMCPProjection(cityPath, cfg, cfgAgent, exec.LookPath)
}

func writeProjectedMCPView(w io.Writer, cityPath string, view resolvedMCPProjection) {
	fmt.Fprintf(w, "Provider: %s\n", view.Projection.Provider) //nolint:errcheck // best-effort
	fmt.Fprintf(w, "Target: %s\n", view.Projection.Target)     //nolint:errcheck // best-effort
	if view.WorkDir != "" {
		fmt.Fprintf(w, "Workdir: %s\n", view.WorkDir) //nolint:errcheck // best-effort
	}
	if view.Delivery != "" {
		fmt.Fprintf(w, "Delivery: %s\n", view.Delivery) //nolint:errcheck // best-effort
	}
	if len(view.Catalog.Servers) == 0 {
		fmt.Fprintln(w, "No projected MCP servers.") //nolint:errcheck // best-effort
		return
	}
	fmt.Fprintln(w) //nolint:errcheck // best-effort

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTRANSPORT\tCOMMAND/URL\tSOURCE\tENV\tHEADERS") //nolint:errcheck // best-effort
	for _, server := range view.Catalog.Servers {
		_, _ = fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			server.Name,
			server.Transport,
			mcpCommandOrURL(server),
			displayMCPSourcePath(cityPath, server.SourceFile),
			formatMCPKeyNames(server.Env),
			formatMCPKeyNames(server.Headers),
		)
	}
	_ = tw.Flush()
}

func mcpCommandOrURL(server materialize.MCPServer) string {
	if server.Transport == materialize.MCPTransportHTTP {
		return server.URL
	}
	parts := make([]string, 0, 1+len(server.Args))
	if strings.TrimSpace(server.Command) != "" {
		parts = append(parts, server.Command)
	}
	parts = append(parts, server.Args...)
	if len(parts) == 0 {
		return ""
	}
	return shellquote.Join(parts)
}

func formatMCPKeyNames(values map[string]string) string {
	if len(values) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func displayMCPSourcePath(cityPath, path string) string {
	path = filepath.Clean(path)
	if rel, err := filepath.Rel(cityPath, path); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}
