package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/spf13/cobra"
)

func newWorktreeCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worktree",
		Short: "Manage cross-rig worktrees (crew pattern)",
		Long:  `Manage git worktrees for working in other rigs.`,
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			_, _ = fmt.Fprintf(stderr, "gc worktree: unknown subcommand %q\n", args[0])
			return errExit
		},
	}
	cmd.AddCommand(
		newWorktreeAddCmd(stdout, stderr),
		newWorktreeRemoveCmd(stdout, stderr),
		newWorktreeListCmd(stdout, stderr),
	)
	return cmd
}

func newWorktreeAddCmd(stdout, stderr io.Writer) *cobra.Command {
	var agentFlag string
	var sourceRigFlag string
	cmd := &cobra.Command{
		Use:   "add <target-rig>",
		Short: "Add a cross-rig worktree",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return doWorktreeAdd(args[0], agentFlag, sourceRigFlag, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&agentFlag, "agent", "", "Agent name (defaults to GC_AGENT or GC_ALIAS)")
	cmd.Flags().StringVar(&sourceRigFlag, "source-rig", "", "Source rig name (defaults to GC_RIG)")
	return cmd
}

func newWorktreeRemoveCmd(stdout, stderr io.Writer) *cobra.Command {
	var agentFlag string
	var sourceRigFlag string
	cmd := &cobra.Command{
		Use:   "remove <target-rig>",
		Short: "Remove a cross-rig worktree",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return doWorktreeRemove(args[0], agentFlag, sourceRigFlag, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&agentFlag, "agent", "", "Agent name (defaults to GC_AGENT or GC_ALIAS)")
	cmd.Flags().StringVar(&sourceRigFlag, "source-rig", "", "Source rig name (defaults to GC_RIG)")
	return cmd
}

func newWorktreeListCmd(stdout, stderr io.Writer) *cobra.Command {
	var targetRigFlag string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List cross-rig worktrees",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return doWorktreeList(targetRigFlag, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&targetRigFlag, "target-rig", "", "Filter by target rig")
	return cmd
}

func currentAgentAndRig(agentFlag, sourceRigFlag string) (string, string) {
	agent := agentFlag
	if agent == "" {
		agent = os.Getenv("GC_AGENT")
		if agent == "" {
			agent = os.Getenv("GC_ALIAS")
		}
	}
	if strings.Contains(agent, "/") {
		parts := strings.Split(agent, "/")
		agent = parts[len(parts)-1]
	}

	sourceRig := sourceRigFlag
	if sourceRig == "" {
		sourceRig = os.Getenv("GC_RIG")
	}
	return agent, sourceRig
}

func resolveWorktreeIdentity(agentFlag, sourceRigFlag, command string, stderr io.Writer) (string, string, bool) {
	agent, sourceRig := currentAgentAndRig(agentFlag, sourceRigFlag)
	if agent == "" || sourceRig == "" {
		_, _ = fmt.Fprintf(stderr, "gc worktree %s: must specify agent and source-rig (or run within agent context)\n", command)
		return "", "", false
	}
	return agent, sourceRig, true
}

func resolveWorktreeCity(stderr io.Writer, command string) (string, *config.City, bool) {
	cityPath, err := resolveCity()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc worktree %s: %v\n", command, err)
		return "", nil, false
	}

	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gc worktree %s: %v\n", command, err)
		return "", nil, false
	}
	return cityPath, cfg, true
}

func resolveWorktreeTarget(targetRig string, stderr io.Writer, command string) (string, string, bool) {
	cityPath, cfg, ok := resolveWorktreeCity(stderr, command)
	if !ok {
		return "", "", false
	}
	targetPath, found := findWorktreeTargetPath(cityPath, cfg, targetRig)
	if !found {
		_, _ = fmt.Fprintf(stderr, "gc worktree %s: rig %q not found\n", command, targetRig)
		return "", "", false
	}
	return cityPath, targetPath, true
}

func findWorktreeTargetPath(cityPath string, cfg *config.City, targetRig string) (string, bool) {
	for _, rig := range cfg.Rigs {
		if rig.Name != targetRig {
			continue
		}
		targetPath := rig.Path
		if !filepath.IsAbs(targetPath) {
			targetPath = filepath.Join(cityPath, targetPath)
		}
		return targetPath, true
	}
	return "", false
}

func worktreePathFor(cityPath, targetRig, agent, sourceRig string) string {
	worktreeName := fmt.Sprintf("%s-from-%s", agent, sourceRig)
	return filepath.Join(cityPath, ".gc", "worktrees", targetRig, "crew", worktreeName)
}

func addGitWorktree(targetPath, worktreePath, branchName string, stdout, stderr io.Writer) error {
	cmd := exec.Command("git", "-C", targetPath, "worktree", "add", worktreePath, "-b", branchName)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err == nil {
		return nil
	}
	return addGitWorktreeExistingBranch(targetPath, worktreePath, branchName, stdout, stderr)
}

func addGitWorktreeExistingBranch(targetPath, worktreePath, branchName string, stdout, stderr io.Writer) error {
	cmd := exec.Command("git", "-C", targetPath, "worktree", "add", worktreePath, branchName)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

func doWorktreeAdd(targetRig, agentFlag, sourceRigFlag string, stdout, stderr io.Writer) error {
	agent, sourceRig, ok := resolveWorktreeIdentity(agentFlag, sourceRigFlag, "add", stderr)
	if !ok {
		return errExit
	}
	cityPath, targetPath, ok := resolveWorktreeTarget(targetRig, stderr, "add")
	if !ok {
		return errExit
	}
	worktreePath := worktreePathFor(cityPath, targetRig, agent, sourceRig)
	if worktreePathExists(worktreePath, stderr, "add") {
		return errExit
	}
	branchName := fmt.Sprintf("%s-%s", targetRig, agent)
	if err := addGitWorktree(targetPath, worktreePath, branchName, stdout, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "gc worktree add: failed to add worktree: %v\n", err)
		return errExit
	}
	_, _ = fmt.Fprintf(stdout, "Added worktree at %s\n", worktreePath)
	return nil
}

func doWorktreeRemove(targetRig, agentFlag, sourceRigFlag string, stdout, stderr io.Writer) error {
	agent, sourceRig, ok := resolveWorktreeIdentity(agentFlag, sourceRigFlag, "remove", stderr)
	if !ok {
		return errExit
	}
	cityPath, targetPath, ok := resolveWorktreeTarget(targetRig, stderr, "remove")
	if !ok {
		return errExit
	}
	worktreePath := worktreePathFor(cityPath, targetRig, agent, sourceRig)
	if !worktreePathExistsForRemove(worktreePath) {
		_, _ = fmt.Fprintf(stderr, "gc worktree remove: worktree not found at %s\n", worktreePath)
		return errExit
	}

	if err := removeGitWorktree(targetPath, worktreePath, stdout, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "gc worktree remove: failed to remove worktree: %v\n", err)
		return errExit
	}

	_, _ = fmt.Fprintf(stdout, "Removed worktree at %s\n", worktreePath)
	return nil
}

func worktreePathExists(path string, stderr io.Writer, command string) bool {
	if _, err := os.Stat(path); err == nil {
		_, _ = fmt.Fprintf(stderr, "gc worktree %s: worktree already exists at %s\n", command, path)
		return true
	}
	return false
}

func worktreePathExistsForRemove(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

func removeGitWorktree(targetPath, worktreePath string, stdout, stderr io.Writer) error {
	cmd := exec.Command("git", "-C", targetPath, "worktree", "remove", "--force", worktreePath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func doWorktreeList(targetRigFlag string, stdout, stderr io.Writer) error {
	cityPath, cfg, ok := resolveWorktreeCity(stderr, "list")
	if !ok {
		return errExit
	}

	for _, rig := range cfg.Rigs {
		if targetRigFlag != "" && rig.Name != targetRigFlag {
			continue
		}
		listWorktreeRig(cityPath, rig.Name, stdout, stderr)
	}

	return nil
}

func listWorktreeRig(cityPath, rigName string, stdout, stderr io.Writer) {
	crewDir := filepath.Join(cityPath, ".gc", "worktrees", rigName, "crew")
	entries, err := os.ReadDir(crewDir)
	if err != nil {
		if !os.IsNotExist(err) {
			_, _ = fmt.Fprintf(stderr, "gc worktree list: error reading %s: %v\n", crewDir, err)
		}
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			_, _ = fmt.Fprintf(stdout, "%s\t%s\n", rigName, filepath.Join(crewDir, entry.Name()))
		}
	}
}
