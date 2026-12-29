package forkctl

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// A merge takes the fork's own branch and then deletes the fork, so whatever else the fork holds
// must keep it: an agent that makes a branch of its own is an everyday case.
func TestMergeKeepsAForkWithCommitsItDidNotTake(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	for _, tc := range []struct {
		name string
		work func(t *testing.T, repo, ws string)
		kept string // what the merge names, "" for a fork it deletes
	}{
		{"nothing else", func(t *testing.T, _, ws string) { commit(t, ws, "own.txt") }, ""},
		{"another branch checked out", func(t *testing.T, _, ws string) {
			git(t, ws, "checkout", "-qb", "agent/feature")
			commit(t, ws, "feature.txt")
		}, "branch agent/feature"},
		{"a branch already merged under other names", func(t *testing.T, repo, ws string) {
			git(t, ws, "checkout", "-qb", "agent")
			commit(t, ws, "feature.txt")
			git(t, ws, "checkout", "-q", "api")
			git(t, ws, "merge", "-q", "agent")
			commit(t, repo, "parent.txt") // so the merge rebases the commit into another
		}, ""},
		{"a stash", func(t *testing.T, _, ws string) {
			commit(t, ws, "own.txt")
			writeFile(t, filepath.Join(ws, "own.txt"), "later\n")
			git(t, ws, "stash", "-q")
		}, "a stash"},
		{"a submodule commit", func(t *testing.T, _, ws string) {
			git(t, ws, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")
			commit(t, filepath.Join(ws, "lib"), "library.txt")
			git(t, ws, "commit", "-qam", "bump")
		}, "submodule lib"},
		{"an untouched submodule", func(t *testing.T, _, ws string) {
			git(t, ws, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")
			commit(t, ws, "own.txt")
		}, ""},
		{"a commit under a tag", func(t *testing.T, _, ws string) {
			commit(t, ws, "own.txt")
			git(t, ws, "checkout", "-q", "--detach")
			commit(t, ws, "tagged.txt")
			git(t, ws, "tag", "-am", "keep", "keep")
			git(t, ws, "checkout", "-q", "api")
		}, "tag keep"},
		{"the project's own tags", func(t *testing.T, repo, ws string) {
			git(t, ws, "tag", "mine") // on a commit the project has
			commit(t, ws, "own.txt")
		}, ""},
		{"a commit in a linked worktree", func(t *testing.T, _, ws string) {
			commit(t, ws, "own.txt")
			tree := filepath.Join(t.TempDir(), "tree")
			git(t, ws, "worktree", "add", "-q", "--detach", tree)
			commit(t, tree, "aside.txt")
		}, "worktree "},
		{"a linked worktree with nothing of its own", func(t *testing.T, _, ws string) {
			commit(t, ws, "own.txt")
			git(t, ws, "worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "tree"))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib, repo := initRepo(t), initRepo(t)
			git(t, repo, "checkout", "-q", "--detach")
			commit(t, repo, "side.txt")
			git(t, repo, "tag", "-am", "side", "side") // on a commit its branch does not have
			git(t, repo, "checkout", "-q", "main")
			git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", lib, "lib")
			git(t, repo, "commit", "-qm", "lib")
			ws, err := forkspace.Setup(repo, "api")
			if err != nil {
				t.Fatal(err)
			}
			tc.work(t, repo, ws)
			c := &Control{cfg: &config.Config{RepoOverride: repo}}
			var code int
			out := captureStderr(t, func() { code, err = c.ForkMerge([]string{"api", "--yes"}) })
			if code != 0 || err != nil {
				t.Fatalf("merge = %d, %v\n%s", code, err, out)
			}
			if tc.kept == "" {
				if pathExists(ws) {
					t.Fatalf("a fully merged fork was kept:\n%s", out)
				}
				return
			}
			if !pathExists(ws) || !strings.Contains(out, "Not merged: "+tc.kept) {
				t.Fatalf("the merge did not keep the fork and name %s:\n%s", tc.kept, out)
			}
			code, err = c.ForkRm([]string{"api", "--yes"})
			if code != 1 || err == nil || !strings.Contains(err.Error(), tc.kept) || !pathExists(ws) {
				t.Fatalf("rm without --force = %d, %v", code, err)
			}
		})
	}
}

func TestMergeRefusesCommitsOnADetachedHead(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	git(t, ws, "checkout", "-q", "--detach")
	c := &Control{cfg: &config.Config{}}
	writeFile(t, filepath.Join(ws, "work.txt"), "work\n")
	git(t, ws, "add", "work.txt")
	git(t, ws, "commit", "-qm", "work")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", "api", false)
	if landed || err == nil || !strings.Contains(err.Error(), "on no branch") {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if now := forkspace.GitOut(ws, "rev-parse", "HEAD"); now != head {
		t.Fatalf("the refused merge moved the fork from %s to %s", head, now)
	}
	// Once the branch holds them the merge takes them, detached or not.
	git(t, ws, "branch", "-f", "api", "HEAD")
	if landed, err := mergeOneForTest(t, c, repo, "", "api", false); err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if !pathExists(filepath.Join(repo, "work.txt")) {
		t.Fatal("the detached commit did not land")
	}
}

func TestIsolatedMergeKeepsAForkWithAnotherBranch(t *testing.T) {
	for _, landed := range []bool{false, true} {
		repo, ws, identity, c := isolatedTestFork(t)
		git(t, ws, "checkout", "-qb", "agent")
		writeFile(t, filepath.Join(ws, "feature.txt"), "feature\n")
		git(t, ws, "add", "feature.txt")
		git(t, ws, "commit", "-qm", "feature")
		git(t, ws, "checkout", "-q", identity.Name)
		if landed {
			git(t, ws, "merge", "-q", "agent")
		} else {
			writeFile(t, filepath.Join(ws, "own.txt"), "own\n")
			git(t, ws, "add", "own.txt")
			git(t, ws, "commit", "-qm", "own")
		}
		writeFile(t, filepath.Join(repo, "parent.txt"), "parent\n")
		git(t, repo, "add", "parent.txt")
		git(t, repo, "commit", "-qm", "parent")
		var code int
		var err error
		out := captureStderr(t, func() { code, err = c.ForkMerge([]string{identity.Name, "--yes"}) })
		if code != 0 || err != nil {
			t.Fatalf("merge = %d, %v\n%s", code, err, out)
		}
		if pathExists(ws) == landed || strings.Contains(out, "branch agent") == landed {
			t.Fatalf("branch merged %v, fork kept %v:\n%s", landed, pathExists(ws), out)
		}
	}
}

// The project can name a submodule commit that is on no branch of the submodule's remote. A fork that
// only checked it out made nothing there, though a commit it adds on top is its own.
func TestMergeDeletesAForkWithAPinnedSubmoduleCommit(t *testing.T) {
	for _, own := range []bool{false, true} {
		lib, repo := initRepo(t), initRepo(t)
		git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", lib, "lib")
		git(t, filepath.Join(repo, "lib"), "commit", "-q", "--allow-empty", "-m", "pinned")
		pinned := nativeGitOut(t, filepath.Join(repo, "lib"), "rev-parse", "HEAD")
		git(t, repo, "add", "lib")
		git(t, repo, "commit", "-qm", "pin lib")
		git(t, lib, "config", "uploadpack.allowAnySHA1InWant", "true")
		git(t, lib, "fetch", "-q", filepath.Join(repo, "lib"), pinned)
		git(t, repo, "submodule", "deinit", "-f", "lib")

		ws, err := forkspace.Setup(repo, "api")
		if err != nil {
			t.Fatal(err)
		}
		git(t, ws, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")
		if own {
			git(t, filepath.Join(ws, "lib"), "commit", "-q", "--allow-empty", "-m", "own")
			git(t, ws, "commit", "-qam", "bump")
		} else {
			git(t, ws, "commit", "-q", "--allow-empty", "-m", "own")
		}
		c := &Control{cfg: &config.Config{RepoOverride: repo}}
		var code int
		out := captureStderr(t, func() { code, err = c.ForkMerge([]string{"api", "--yes"}) })
		if code != 0 || err != nil || pathExists(ws) != own || strings.Contains(out, "Not merged: submodule lib") != own {
			t.Fatalf("own commit %v: merge = %d, %v; fork kept: %v\n%s", own, code, err, pathExists(ws), out)
		}
	}
}
