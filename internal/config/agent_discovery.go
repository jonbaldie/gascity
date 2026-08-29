package config

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/fsys"
)

var agentPromptConventionFilenames = []string{
	"prompt.template.md",
	"prompt.md.tmpl",
	"prompt.md",
}

// DiscoverPackAgents scans a pack's agents/ tree and returns
// convention-discovered agents. Each immediate subdirectory is an agent.
// agent.toml provides optional per-agent config, prompt.template.md is
// canonical, prompt.md.tmpl remains temporarily supported, and prompt.md is
// the plain-markdown fallback.
func DiscoverPackAgents(fs fsys.FS, packDir, _ string, skipNames map[string]bool) ([]Agent, error) {
	agentsDir := filepath.Join(packDir, "agents")
	entries, err := fs.ReadDir(agentsDir)
	if err != nil {
		return nil, nil
	}

	var discovered []Agent
	for _, entry := range entries {
		if skipDiscoveredAgent(entry.Name(), entry.IsDir(), skipNames) {
			continue
		}
		agent, err := loadDiscoveredAgent(fs, packDir, entry.Name())
		if err != nil {
			return nil, err
		}
		discovered = append(discovered, agent)
	}

	return discovered, nil
}

func skipDiscoveredAgent(name string, isDir bool, skipNames map[string]bool) bool {
	return !isDir || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || skipNames[name]
}

func loadDiscoveredAgent(fs fsys.FS, packDir, name string) (Agent, error) {
	agentDir := filepath.Join(packDir, "agents", name)
	agent := Agent{Name: name}
	data, err := fs.ReadFile(filepath.Join(agentDir, "agent.toml"))
	if err == nil {
		if _, err := toml.Decode(string(data), &agent); err != nil {
			return Agent{}, fmt.Errorf("agents/%s/agent.toml: %w", name, err)
		}
		agent.Name = name
	}
	applyAgentConventionDefaults(fs, packDir, &agent)
	return agent, nil
}

// DiscoverPackAttachmentRoots reports the shared attachment catalog roots
// for the current city pack if they exist.
func DiscoverPackAttachmentRoots(fs fsys.FS, packDir string) (skillsDir, mcpDir string) {
	skillsPath := filepath.Join(packDir, "skills")
	if info, err := fs.Stat(skillsPath); err == nil && info.IsDir() {
		skillsDir = skillsPath
	}

	mcpPath := filepath.Join(packDir, "mcp")
	if info, err := fs.Stat(mcpPath); err == nil && info.IsDir() {
		mcpDir = mcpPath
	}

	return skillsDir, mcpDir
}

func applyAgentConventionDefaults(fs fsys.FS, packDir string, agent *Agent) {
	if agent == nil || strings.TrimSpace(agent.Name) == "" {
		return
	}

	agentDir := filepath.Join(packDir, "agents", agent.Name)
	info, err := fs.Stat(agentDir)
	if err != nil || !info.IsDir() {
		return
	}

	applyAgentFileDefault(fs, agentDir, &agent.PromptTemplate, agentPromptConventionFilenames...)
	applyAgentFileDefault(fs, agentDir, &agent.Namepool, "namepool.txt")
	applyAgentDirectoryDefault(fs, agentDir, &agent.OverlayDir, "overlay")
	applyAgentDirectoryDefault(fs, agentDir, &agent.SkillsDir, "skills")
	applyAgentDirectoryDefault(fs, agentDir, &agent.MCPDir, "mcp")
}

func applyAgentFileDefault(fs fsys.FS, agentDir string, value *string, names ...string) {
	if *value != "" {
		return
	}
	for _, name := range names {
		path := filepath.Join(agentDir, name)
		if _, err := fs.Stat(path); err == nil {
			*value = path
			return
		}
	}
}

func applyAgentDirectoryDefault(fs fsys.FS, agentDir string, value *string, name string) {
	if *value != "" {
		return
	}
	path := filepath.Join(agentDir, name)
	if info, err := fs.Stat(path); err == nil && info.IsDir() {
		*value = path
	}
}
