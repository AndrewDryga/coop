package forkctl

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// co:op moves review/<name> to a fork's commits and deletes it with the fork. A commit a person put
// on that branch is nowhere else.
func TestForkNeverDiscardsAPersonsReviewBranch(t *testing.T) {
	commit := func(t *testing.T, dir, file string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
	}
	review := func(repo string) string {
		return forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/api")
	}
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	commit(t, ws, "one.txt")
	if err := gitFetchInto(repo, ws, "api"); err != nil {
		t.Fatal(err)
	}
	// The fork rewrote its commit: the branch moves, since the fork made the old one too.
	git(t, ws, "commit", "-q", "--amend", "-m", "again")
	if err := gitFetchInto(repo, ws, "api"); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "checkout", "-q", "review/api")
	commit(t, repo, "mine.txt")
	git(t, repo, "checkout", "-q", "main")
	mine := review(repo)

	c := &Control{cfg: &config.Config{}}
	landed, err := mergeOneForTest(t, c, repo, "", "api", false)
	if landed || err == nil || !strings.Contains(err.Error(), "git branch -m review/api api-mine") || review(repo) != mine {
		t.Fatalf("merge = %v, %v; branch %s, want %s", landed, err, review(repo), mine)
	}
	pinned, info, err := forkspace.Pin(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	out := captureStderr(t, func() { err = destroyForkWorkspace(runtime.Runtime{}, repo, "api", info) })
	if err != nil || pathExists(ws) || review(repo) != mine || !strings.Contains(out, "Kept the branch review/api") || !strings.Contains(out, "git branch -m review/api api-mine") {
		t.Fatalf("rm = %v, branch %s, want %s\n%s", err, review(repo), mine, out)
	}
	if err := RefuseOwnReviewBranch(repo, "api", ""); err == nil {
		t.Fatal("a new fork would take over the branch")
	}
	git(t, repo, "merge", "-q", "review/api")
	if err := RefuseOwnReviewBranch(repo, "api", ""); err != nil {
		t.Fatalf("a merged branch blocks a new fork: %v", err)
	}
}

func TestForkFetchNamesTheBranchInItsWay(t *testing.T) {
	for _, branch := range []string{"review", "review/api/old"} {
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "api")
		if err != nil {
			t.Fatal(err)
		}
		git(t, repo, "branch", branch)
		err = gitFetchInto(repo, ws, "api")
		want := "git branch -m " + branch + " " + strings.ReplaceAll(branch, "/", "-") + "-mine"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("fetch beside %s = %v, want %q", branch, err, want)
		}
		git(t, repo, "branch", "-m", branch, strings.ReplaceAll(branch, "/", "-")+"-mine")
		if err := gitFetchInto(repo, ws, "api"); err != nil {
			t.Fatal(err)
		}
	}
}
