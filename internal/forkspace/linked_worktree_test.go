package forkspace

import (
	"os"
	"path/filepath"
	"testing"
)

// linkedWorktreeFork makes a linked worktree of repo at fork name's folder, whose .git is a
// `gitdir:` file naming repo's .git/worktrees/<name>.
func linkedWorktreeFork(t *testing.T, repo, name string) string {
	t.Helper()
	ws := Workspace(repo, name)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "add", "-q", "--detach", ws)
	if info, err := os.Lstat(filepath.Join(ws, ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the fork's .git is not a file: %v", err)
	}
	return ws
}

func TestWorktreeParent(t *testing.T) {
	repo := committedSetupRepo(t)
	if parent := WorktreeParent(repo); parent != "" {
		t.Fatalf("independent checkout inherited %q", parent)
	}
	if parent := WorktreeParent(linkedWorktreeFork(t, repo, "perf")); parent != "" {
		t.Fatalf("a worktree in the forks folder inherited %q", parent)
	}
	tree := filepath.Join(t.TempDir(), "tree")
	gitIn(t, repo, "worktree", "add", "-q", "--detach", tree)
	if parent := WorktreeParent(tree); !sameFile(parent, repo) {
		t.Fatalf("got %q, want %q", parent, repo)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "commondir"), []byte("elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if parent := WorktreeParent(tree); parent != "" {
		t.Fatalf("redirected parent %q", parent)
	}
}
