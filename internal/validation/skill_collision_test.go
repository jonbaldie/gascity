package validation

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

// writeAgentSkill creates a skill directory under baseSkillsDir with the
// given name and a minimal SKILL.md file. Returns the path to the
// agent's skills dir (mkdir -p'd) so tests can reuse it.
func writeAgentSkill(t *testing.T, baseSkillsDir, skillName string) {
	t.Helper()
	path := filepath.Join(baseSkillsDir, skillName)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("# "+skillName), 0o644); err != nil {
		t.Fatalf("WriteFile(SKILL.md): %v", err)
	}
}

// makeAgentSkillsDir returns <root>/<agentName>/skills after ensuring the
// directory exists.
func skillCollisionAgent(name, provider, scope, dir, skillsDir string) config.Agent {
	a := config.Agent{Name: name, Provider: provider, Dir: dir}
	a.Scope = scope
	a.SkillsDir = skillsDir
	return a
}

func makeAgentSkillsDir(t *testing.T, root, agentName string) string {
	t.Helper()
	dir := filepath.Join(root, agentName, "skills")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	return dir
}

func testValidateSkillCollisionsNoAgentsReturnsNil(t *testing.T) {
	if got := ValidateSkillCollisions(&config.City{}); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func testValidateSkillCollisionsNilCfgReturnsNil(t *testing.T) {
	if got := ValidateSkillCollisions(nil); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func testValidateSkillCollisionsSingleAgentNoCollision(t *testing.T) {
	tmp := t.TempDir()
	skills := makeAgentSkillsDir(t, tmp, "mayor")
	writeAgentSkill(t, skills, "plan")

	cfg := &config.City{
		Agents: []config.Agent{skillCollisionAgent("mayor", "claude", "city", "", skills)},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func testValidateSkillCollisionsSameScopeAndVendorCollide(t *testing.T) {
	tmp := t.TempDir()
	mayorSkills := makeAgentSkillsDir(t, tmp, "mayor")
	supervisorSkills := makeAgentSkillsDir(t, tmp, "supervisor")
	writeAgentSkill(t, mayorSkills, "plan")
	writeAgentSkill(t, supervisorSkills, "plan")

	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("mayor", "claude", "city", "", mayorSkills),
			skillCollisionAgent("supervisor", "claude", "city", "", supervisorSkills),
		},
	}
	got := ValidateSkillCollisions(cfg)
	want := []SkillCollision{{
		ScopeRoot:  "<city>",
		Vendor:     "claude",
		SkillName:  "plan",
		AgentNames: []string{"mayor", "supervisor"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func testValidateSkillCollisionsDifferentVendorsDoNotCollide(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	writeAgentSkill(t, aSkills, "plan")
	writeAgentSkill(t, bSkills, "plan")

	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("a", "claude", "city", "", aSkills),
			skillCollisionAgent("b", "codex", "city", "", bSkills),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func testValidateSkillCollisionsDifferentScopesDoNotCollide(t *testing.T) {
	tmp := t.TempDir()
	citySkills := makeAgentSkillsDir(t, tmp, "city-agent")
	rigSkills := makeAgentSkillsDir(t, tmp, "rig-agent")
	writeAgentSkill(t, citySkills, "plan")
	writeAgentSkill(t, rigSkills, "plan")

	cfg := &config.City{
		Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
		Agents: []config.Agent{
			skillCollisionAgent("city-agent", "claude", "city", "", citySkills),
			skillCollisionAgent("rig-agent", "claude", "rig", "pit", rigSkills),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func testValidateSkillCollisionsThreeAgentsOneCollidingPair(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	cSkills := makeAgentSkillsDir(t, tmp, "c")
	writeAgentSkill(t, aSkills, "A")
	writeAgentSkill(t, bSkills, "A")
	writeAgentSkill(t, cSkills, "B")

	cfg := &config.City{
		Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
		Agents: []config.Agent{
			skillCollisionAgent("a", "claude", "rig", "pit", aSkills),
			skillCollisionAgent("b", "claude", "rig", "pit", bSkills),
			skillCollisionAgent("c", "claude", "rig", "pit", cSkills),
		},
	}
	got := ValidateSkillCollisions(cfg)
	want := []SkillCollision{{
		ScopeRoot:  "/path/to/rig",
		Vendor:     "claude",
		SkillName:  "A",
		AgentNames: []string{"pit/a", "pit/b"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func testValidateSkillCollisionsAgentsWithoutProviderAreSkipped(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	writeAgentSkill(t, aSkills, "plan")
	writeAgentSkill(t, bSkills, "plan")

	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("a", "", "city", "", aSkills),
			skillCollisionAgent("b", "", "city", "", bSkills),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil (no provider → no sink → no collision), got %+v", got)
	}
}

func testValidateSkillCollisionsNonSkillSinkProviderIsSkipped(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	writeAgentSkill(t, aSkills, "plan")
	writeAgentSkill(t, bSkills, "plan")

	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("a", "copilot", "city", "", aSkills),
			skillCollisionAgent("b", "copilot", "city", "", bSkills),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil (copilot has no sink), got %+v", got)
	}
}

func testValidateSkillCollisionsEmptyScopeTreatedAsRig(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	writeAgentSkill(t, aSkills, "plan")
	writeAgentSkill(t, bSkills, "plan")

	cfg := &config.City{
		Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
		Agents: []config.Agent{
			skillCollisionAgent("a", "claude", "", "pit", aSkills),
			skillCollisionAgent("b", "claude", "", "pit", bSkills),
		},
	}
	got := ValidateSkillCollisions(cfg)
	want := []SkillCollision{{
		ScopeRoot:  "/path/to/rig",
		Vendor:     "claude",
		SkillName:  "plan",
		AgentNames: []string{"pit/a", "pit/b"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func testValidateSkillCollisionsSkillsDirWithoutSKILLMdIsIgnored(t *testing.T) {
	tmp := t.TempDir()
	aSkills := makeAgentSkillsDir(t, tmp, "a")
	bSkills := makeAgentSkillsDir(t, tmp, "b")
	// Agent a has a real skill.
	writeAgentSkill(t, aSkills, "plan")
	// Agent b has a directory named "plan" but no SKILL.md (not a skill).
	if err := os.MkdirAll(filepath.Join(bSkills, "plan"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("a", "claude", "city", "", aSkills),
			skillCollisionAgent("b", "claude", "city", "", bSkills),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil (b's plan/ has no SKILL.md), got %+v", got)
	}
}

func testValidateSkillCollisionsAgentSkillsDirMissingFromDiskIsANoOp(t *testing.T) {
	cfg := &config.City{
		Agents: []config.Agent{
			skillCollisionAgent("a", "claude", "city", "", "/nonexistent"),
			skillCollisionAgent("b", "claude", "city", "", "/also-nonexistent"),
		},
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}

func TestValidateSkillCollisions(t *testing.T) {
	t.Run("no agents returns nil", testValidateSkillCollisionsNoAgentsReturnsNil)
	t.Run("nil cfg returns nil", testValidateSkillCollisionsNilCfgReturnsNil)
	t.Run("single agent no collision", testValidateSkillCollisionsSingleAgentNoCollision)
	t.Run("same scope and vendor collide", testValidateSkillCollisionsSameScopeAndVendorCollide)
	t.Run("different vendors do not collide", testValidateSkillCollisionsDifferentVendorsDoNotCollide)
	t.Run("different scopes do not collide", testValidateSkillCollisionsDifferentScopesDoNotCollide)
	t.Run("three agents one colliding pair", testValidateSkillCollisionsThreeAgentsOneCollidingPair)
	t.Run("agents without provider are skipped", testValidateSkillCollisionsAgentsWithoutProviderAreSkipped)
	t.Run("non-skill-sink provider is skipped", testValidateSkillCollisionsNonSkillSinkProviderIsSkipped)
	t.Run("empty scope treated as rig", testValidateSkillCollisionsEmptyScopeTreatedAsRig)
	t.Run("skills dir without SKILL.md is ignored", testValidateSkillCollisionsSkillsDirWithoutSKILLMdIsIgnored)
	t.Run("agent SkillsDir missing from disk is a no-op", testValidateSkillCollisionsAgentSkillsDirMissingFromDiskIsANoOp)
}
