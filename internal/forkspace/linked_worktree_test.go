package forkspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// linkedWorktreeFork makes fork name the way older Coop builds did: a linked worktree of repo,
// whose .git is a `gitdir:` file naming repo's .git/worktrees/<name>.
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

func worktreeList(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v\n%s", err, out)
	}
	return string(out)
}

// coop fork rm of an older fork that is a linked worktree once failed with "lstat
// <fork>/.git/coop-primary-snapshot.json: not a directory". It removes the folder and the
// worktree entry git keeps for it, so git lists no dangling worktree after.
func TestDestroyRemovesAnOlderLinkedWorktreeFork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Cleanup(CloseGitViews)
	repo := committedSetupRepo(t)
	ws := linkedWorktreeFork(t, repo, "old")
	admin := filepath.Join(repo, ".git", "worktrees", "old")
	if _, err := os.Stat(admin); err != nil {
		t.Fatal(err)
	}
	if err := Destroy(repo, "old", pinnedWorkspace(t, repo, "old")); err != nil {
		t.Fatalf("Destroy of a linked worktree fork: %v", err)
	}
	if _, err := os.Lstat(ws); !os.IsNotExist(err) {
		t.Fatalf("the fork's folder is still there: %v", err)
	}
	if _, err := os.Lstat(admin); !os.IsNotExist(err) {
		t.Fatalf("git's worktree entry for the fork is still there: %v", err)
	}
	if list := worktreeList(t, repo); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("git still lists the removed fork:\n%s", list)
	}
	if staged, err := StagedDiscards(repo, ""); err != nil || len(staged) != 0 {
		t.Fatalf("staged discards = %v, %v", staged, err)
	}
}

// A box can rewrite its fork's .git file. One that points at another repository's worktree entry,
// even one whose gitdir file names the fork back, or at another worktree of this project, does not
// make the removal delete anything outside the fork's folder.
func TestDestroyIgnoresALinkedWorktreePointerElsewhere(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, tc := range []struct {
		name   string
		target func(t *testing.T, repo, ws string) string // the admin folder the crafted .git names
	}{
		{"another repository", func(t *testing.T, repo, ws string) string {
			other := committedSetupRepo(t)
			gitIn(t, other, "worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "old"))
			admin := filepath.Join(other, ".git", "worktrees", "old")
			// The other repository's entry names the fork back, as a box with access could make it.
			if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(ws, ".git")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return admin
		}},
		{"another worktree of the project", func(t *testing.T, repo, ws string) string {
			gitIn(t, repo, "worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "kept"))
			return filepath.Join(repo, ".git", "worktrees", "kept")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(CloseGitViews)
			repo := committedSetupRepo(t)
			ws := linkedWorktreeFork(t, repo, "old")
			target := tc.target(t, repo, ws)
			if err := os.WriteFile(filepath.Join(ws, ".git"), []byte("gitdir: "+target+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := Destroy(repo, "old", pinnedWorkspace(t, repo, "old")); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			if _, err := os.Lstat(ws); !os.IsNotExist(err) {
				t.Fatalf("the fork's folder is still there: %v", err)
			}
			for _, kept := range []string{target, filepath.Join(target, "HEAD"), filepath.Join(target, "gitdir")} {
				if _, err := os.Lstat(kept); err != nil {
					t.Fatalf("the crafted pointer's target lost %s: %v", kept, err)
				}
			}
		})
	}
}

func TestWorktreeParent(t *testing.T) {
	repo := committedSetupRepo(t)
	if parent := WorktreeParent(repo); parent != "" {
		t.Fatalf("independent checkout inherited %q", parent)
	}
	if parent := WorktreeParent(linkedWorktreeFork(t, repo, "legacy")); parent != "" {
		t.Fatalf("legacy fork inherited %q", parent)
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
