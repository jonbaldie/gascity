package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitOperationsReturnErrorsOutsideARepository(t *testing.T) {
	g := New(t.TempDir())
	tests := []struct {
		name string
		call func() error
	}{
		{name: "current branch", call: func() error { _, err := g.CurrentBranchCtx(context.Background()); return err }},
		{name: "worktree remove", call: func() error { return g.WorktreeRemove("missing", false) }},
		{name: "worktree list", call: func() error { _, err := g.WorktreeList(); return err }},
		{name: "worktree prune", call: func() error { return g.WorktreePrune() }},
		{name: "submodule init", call: func() error { return g.SubmoduleInit() }},
		{name: "fetch", call: func() error { return g.Fetch() }},
		{name: "stash", call: func() error { return g.Stash("coverage") }},
		{name: "stash pop", call: func() error { return g.StashPop() }},
		{name: "pull rebase", call: func() error { return g.PullRebase("origin", "main") }},
		{name: "status", call: func() error { _, err := g.StatusPorcelainCtx(context.Background()); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if err == nil {
				t.Fatal("operation succeeded outside a repository")
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("error = %v, want wrapped git exit error", err)
			}
		})
	}
}

func TestGitRunErrorPreservesExitCause(t *testing.T) {
	g := New(t.TempDir())
	_, err := g.runCtx(context.Background(), "status")
	if err == nil {
		t.Fatal("runCtx succeeded outside a repository")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("runCtx error = %v, want wrapped git exit error", err)
	}
}

func TestParseWorktreeListTrimsAndResolvesSymlink(t *testing.T) {
	root := t.TempDir()
	realPath := filepath.Join(root, "real")
	if err := os.Mkdir(realPath, 0o755); err != nil {
		t.Fatalf("Mkdir real path: %v", err)
	}
	linkPath := filepath.Join(root, "link")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	output := fmt.Sprintf("  worktree %s  \n  HEAD abc123  \n branch refs/heads/feature/x  ", linkPath)
	worktrees := parseWorktreeList(output)
	if len(worktrees) != 1 {
		t.Fatalf("parseWorktreeList returned %d entries, want 1", len(worktrees))
	}
	if worktrees[0].Path != canonicalWorktreePath(realPath) {
		t.Fatalf("resolved path = %q, want %q", worktrees[0].Path, canonicalWorktreePath(realPath))
	}
	if worktrees[0].Head != "abc123" || worktrees[0].Branch != "feature/x" {
		t.Fatalf("parsed worktree = %#v, want head and branch values", worktrees[0])
	}
}

func TestGitWorktreeHelpersCoverPathAndBranchContracts(t *testing.T) {
	root := t.TempDir()
	if !samePath(root, filepath.Join(root, ".")) {
		t.Fatal("samePath did not match equivalent cleaned paths")
	}
	if !isGitWorktree(root) {
		gitDir := filepath.Join(root, ".git")
		if err := os.Mkdir(gitDir, 0o755); err != nil {
			t.Fatalf("Mkdir .git: %v", err)
		}
		if !isGitWorktree(root) {
			t.Fatal("isGitWorktree did not accept a directory .git entry")
		}
	}
	branch := agentWorktreeBranch("agent", filepath.Join(root, "work"))
	if !strings.HasPrefix(branch, "gc-agent-") {
		t.Fatalf("branch = %q, want gc-agent prefix", branch)
	}
	suffix := strings.TrimPrefix(branch, "gc-agent-")
	if len(suffix) != 12 {
		t.Fatalf("branch hash length = %d, want 12", len(suffix))
	}
}

func TestEnsureAgentWorktreeTrimsInputs(t *testing.T) {
	repo := initTestRepo(t)
	workDir := filepath.Join(t.TempDir(), "work")
	if err := EnsureAgentWorktree(" "+repo+" ", " "+workDir+" ", " agent "); err != nil {
		t.Fatalf("EnsureAgentWorktree with surrounding spaces: %v", err)
	}
	if !isGitWorktree(workDir) {
		t.Fatalf("worktree was not created at trimmed path %q", workDir)
	}
	worktrees, err := New(repo).WorktreeList()
	if err != nil {
		t.Fatalf("WorktreeList: %v", err)
	}
	found := false
	for _, worktree := range worktrees {
		if worktree.Path == canonicalWorktreePath(workDir) {
			found = true
			if !strings.HasPrefix(worktree.Branch, "gc-agent-") {
				t.Fatalf("worktree branch = %q, want trimmed agent name", worktree.Branch)
			}
		}
	}
	if !found {
		t.Fatalf("worktree %q not found", workDir)
	}
}

func TestEnsureAgentWorktreeFilesystemErrors(t *testing.T) {
	rig := t.TempDir()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if err := EnsureAgentWorktree(rig, filepath.Join(blocker, "child"), "agent"); err == nil || !strings.Contains(err.Error(), "creating non-git work dir") {
		t.Fatalf("non-git parent error = %v, want creating non-git work dir", err)
	}

	repo := initTestRepo(t)
	if err := EnsureAgentWorktree(repo, filepath.Join(blocker, "child"), "agent"); err == nil || !strings.Contains(err.Error(), "creating worktree parent") {
		t.Fatalf("git parent error = %v, want creating worktree parent", err)
	}

	nonEmpty := filepath.Join(t.TempDir(), "non-empty")
	if err := os.Mkdir(nonEmpty, 0o755); err != nil {
		t.Fatalf("Mkdir non-empty: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "file"), []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFile non-empty: %v", err)
	}
	if err := EnsureAgentWorktree(repo, nonEmpty, "agent"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("non-empty worktree error = %v, want refusal", err)
	}
}

func TestWriteBeadsRedirectFilesystemErrors(t *testing.T) {
	rig := t.TempDir()
	workDir := t.TempDir()
	beadsPath := filepath.Join(workDir, ".beads")
	if err := os.WriteFile(beadsPath, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile .beads blocker: %v", err)
	}
	if err := writeBeadsRedirect(rig, workDir); err == nil || !strings.Contains(err.Error(), "creating .beads") {
		t.Fatalf(".beads parent error = %v, want creating .beads", err)
	}

	if err := os.Remove(beadsPath); err != nil {
		t.Fatalf("Remove .beads blocker: %v", err)
	}
	if err := os.Mkdir(beadsPath, 0o755); err != nil {
		t.Fatalf("Mkdir .beads: %v", err)
	}
	if err := os.Mkdir(filepath.Join(beadsPath, "redirect"), 0o755); err != nil {
		t.Fatalf("Mkdir redirect blocker: %v", err)
	}
	if err := writeBeadsRedirect(rig, workDir); err == nil || !strings.Contains(err.Error(), "writing .beads/redirect") {
		t.Fatalf("redirect write error = %v, want writing error", err)
	}
}

func TestEnsureAgentWorktreeUsesExistingBranch(t *testing.T) {
	repo := initTestRepo(t)
	workDir := filepath.Join(t.TempDir(), "work")
	branch := agentWorktreeBranch("agent", workDir)
	runGit(t, repo, "branch", branch)
	if err := EnsureAgentWorktree(repo, workDir, "agent"); err != nil {
		t.Fatalf("EnsureAgentWorktree existing branch: %v", err)
	}
	worktrees, err := New(repo).WorktreeList()
	if err != nil {
		t.Fatalf("WorktreeList: %v", err)
	}
	for _, worktree := range worktrees {
		if worktree.Path == canonicalWorktreePath(workDir) {
			if worktree.Branch != branch {
				t.Fatalf("worktree branch = %q, want %q", worktree.Branch, branch)
			}
			return
		}
	}
	t.Fatalf("worktree %q not found", workDir)
}

func TestRunWorktreeAddReportsGitFailure(t *testing.T) {
	repo := initTestRepo(t)
	g := New(repo)
	path := filepath.Join(t.TempDir(), "existing")
	if err := os.WriteFile(path, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile existing path: %v", err)
	}
	err := g.runWorktreeAdd(path, "agent-branch", true)
	if err == nil || !strings.Contains(err.Error(), "git worktree add") {
		t.Fatalf("runWorktreeAdd error = %v, want git command context", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("runWorktreeAdd error = %v, want wrapped exit error", err)
	}
}
