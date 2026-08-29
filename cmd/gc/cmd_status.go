package main

import (
	"fmt"
	"io"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------------------
// gc rig status <name>
// ---------------------------------------------------------------------------

// newRigStatusCmd creates the "gc rig status <name>" subcommand.
func newRigStatusCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "status [name]",
		Short: "Show rig status and agent running state",
		Args:  cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdRigStatus(args, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

// cmdRigStatus is the CLI entry point for showing rig status.
func cmdRigStatus(args []string, stdout, stderr io.Writer) int {
	ctx, err := resolveContext()
	if err != nil {
		fmt.Fprintf(stderr, "gc rig status: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	rigName := ctx.RigName
	if len(args) > 0 {
		rigName = args[0]
	}
	if rigName == "" {
		fmt.Fprintln(stderr, "gc rig status: missing rig name") //nolint:errcheck // best-effort stderr
		return 1
	}
	cityPath := ctx.CityPath
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc rig status: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	rig, found := findRigByName(cfg, rigName)
	if !found {
		fmt.Fprintln(stderr, rigNotFoundMsg("gc rig status", rigName, cfg)) //nolint:errcheck // best-effort stderr
		return 1
	}

	rigAgents := agentsForRig(cfg, rigName)

	cityName := loadedCityName(cfg, cityPath)
	sp := newSessionProvider()
	dops := newDrainOps(sp)
	return doRigStatus(sp, dops, rig, rigAgents, cityPath, cityName, cfg.Workspace.SessionTemplate, stdout, stderr)
}

func findRigByName(cfg *config.City, rigName string) (config.Rig, bool) {
	for _, rig := range cfg.Rigs {
		if rig.Name == rigName {
			return rig, true
		}
	}
	return config.Rig{}, false
}

func agentsForRig(cfg *config.City, rigName string) []config.Agent {
	var agents []config.Agent
	for _, agent := range cfg.Agents {
		if agent.Dir == rigName {
			agents = append(agents, agent)
		}
	}
	return agents
}

// doRigStatus prints rig info and per-agent running state.
func doRigStatus(
	sp runtime.Provider,
	dops drainOps,
	rig config.Rig,
	agents []config.Agent,
	cityPath, cityName, sessionTemplate string,
	stdout, stderr io.Writer,
) int {
	_ = stderr // reserved for future error reporting
	var store beads.Store
	if cityPath != "" {
		if opened, err := openCityStoreAt(cityPath); err == nil {
			store = opened
		}
	}

	suspStr := "no"
	if rig.Suspended {
		suspStr = "yes"
	}

	fmt.Fprintf(stdout, "%s:\n", rig.Name)              //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "  Path:       %s\n", rig.Path) //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "  Suspended:  %s\n", suspStr)  //nolint:errcheck // best-effort stdout
	fmt.Fprintf(stdout, "  Agents:\n")                  //nolint:errcheck // best-effort stdout

	for _, a := range agents {
		sp0 := scaleParamsFor(&a)
		if !a.SupportsInstanceExpansion() {
			sn := cliSessionName(cityPath, cityName, a.QualifiedName(), sessionTemplate)
			obs := observeSessionTargetWithWarning("gc rig status", cityPath, store, sp, nil, sn, stderr)
			status := agentStatusLine(obs.Running, dops, sn, a.Suspended || obs.Suspended)
			fmt.Fprintf(stdout, "    %-12s%s\n", a.QualifiedName(), status) //nolint:errcheck // best-effort stdout
		} else {
			for _, qualifiedInstance := range discoverPoolInstances(a.Name, a.Dir, sp0, &a, cityName, sessionTemplate, sp) {
				sn := cliSessionName(cityPath, cityName, qualifiedInstance, sessionTemplate)
				obs := observeSessionTargetWithWarning("gc rig status", cityPath, store, sp, nil, sn, stderr)
				status := agentStatusLine(obs.Running, dops, sn, a.Suspended || obs.Suspended)
				fmt.Fprintf(stdout, "    %-12s%s\n", qualifiedInstance, status) //nolint:errcheck // best-effort stdout
			}
		}
	}
	return 0
}

// agentStatusLine returns a human-readable status string for an agent session.
func agentStatusLine(running bool, dops drainOps, sn string, suspended bool) string {
	draining, _ := dops.isDraining(sn)

	switch {
	case running && draining:
		return "running  (draining)"
	case running:
		return "running"
	case suspended:
		return "stopped  (suspended)"
	default:
		return "stopped"
	}
}
