package forkctl

import (
	"os"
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

// A fork's alternates file, which its box can write, lends it the project's objects, so every commit
// of the project looks like one the fork made. It must not let co:op move a person's branch.
func TestForkThatBorrowsObjectsNeverTakesAPersonsReviewBranch(t *testing.T) {
	commit := func(t *testing.T, dir, file string) string {
		t.Helper()
		writeFile(t, filepath.Join(dir, file), file+"\n")
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
		return forkspace.GitOut(dir, "rev-parse", "HEAD")
	}
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	commit(t, ws, "one.txt")
	git(t, repo, "checkout", "-qb", "review/api")
	mine := commit(t, repo, "mine.txt")
	git(t, repo, "checkout", "-q", "main")
	writeFile(t, filepath.Join(ws, ".git", "objects", "info", "alternates"), filepath.Join(repo, ".git", "objects")+"\n")

	if err := gitFetchInto(repo, ws, "api"); err == nil || !strings.Contains(err.Error(), "has commits of its own") {
		t.Fatalf("fetch over a person's branch = %v", err)
	}
	if now := forkspace.GitOut(repo, "rev-parse", "refs/heads/review/api"); now != mine {
		t.Fatalf("the person's branch moved to %s", now)
	}
}

// Git takes any file at an object's path for the object, and follows a link there. A box that learned
// the ID of a commit on a person's review branch must not make it look like one the fork made.
func TestForkWithAPlantedObjectNeverTakesAPersonsReviewBranch(t *testing.T) {
	object := func(dir, id string) string { return filepath.Join(dir, ".git", "objects", id[:2], id[2:]) }
	for name, plant := range map[string]func(t *testing.T, repo, ws, mine string){
		"a link to the project's object": func(t *testing.T, repo, ws, mine string) {
			if err := os.Symlink(object(repo, mine), object(ws, mine)); err != nil {
				t.Fatal(err)
			}
		},
		"another commit under its ID": func(t *testing.T, _, ws, mine string) {
			data, err := os.ReadFile(object(ws, forkspace.GitOut(ws, "rev-parse", "HEAD")))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, object(ws, mine), string(data))
		},
		"an empty file": func(t *testing.T, _, ws, mine string) { writeFile(t, object(ws, mine), "") },
		"garbage":       func(t *testing.T, _, ws, mine string) { writeFile(t, object(ws, mine), "garbage") },
		"a link to all of the project's objects": func(t *testing.T, repo, ws, _ string) {
			objects := filepath.Join(ws, ".git", "objects")
			if err := os.RemoveAll(objects); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(repo, ".git", "objects"), objects); err != nil {
				t.Fatal(err)
			}
		},
		"a folder": func(t *testing.T, _, ws, mine string) {
			if err := os.Mkdir(object(ws, mine), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			ws, err := forkspace.Setup(repo, "api")
			if err != nil {
				t.Fatal(err)
			}
			git(t, ws, "commit", "-q", "--allow-empty", "-m", "the fork's")
			git(t, repo, "checkout", "-qb", "review/api")
			git(t, repo, "commit", "-q", "--allow-empty", "-m", "mine")
			mine := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git(t, repo, "checkout", "-q", "main")
			if err := os.MkdirAll(filepath.Dir(object(ws, mine)), 0o755); err != nil {
				t.Fatal(err)
			}
			plant(t, repo, ws, mine)

			if own, err := forkspace.ReviewBranchHasOwnCommits(t.Context(), repo, ws, mine); err != nil || !own {
				t.Fatalf("a person's commit = own %v, %v", own, err)
			}
			if err := gitFetchInto(repo, ws, "api"); err == nil {
				t.Fatal("the fetch moved a person's branch")
			}
			if now := forkspace.GitOut(repo, "rev-parse", "refs/heads/review/api"); now != mine {
				t.Fatalf("the person's branch moved to %s", now)
			}
		})
	}
}

// A project cloned with --shared has an alternates file of its own, and Git gives a clone of it the
// same one. Its forks are reviewed again after they rewrite a commit, as any fork is.
func TestForkOfASharedCloneIsReviewedAgain(t *testing.T) {
	source, repo := initRepo(t), filepath.Join(t.TempDir(), "shared")
	git(t, source, "clone", "-q", "--shared", source, repo)
	ws, err := forkspace.Setup(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(ws, ".git", "objects", "info", "alternates")) {
		t.Skip("this Git gives the fork a store of its own")
	}
	for range 2 {
		git(t, ws, "commit", "-q", "--allow-empty", "--amend", "-m", "again "+t.TempDir())
		if err := gitFetchInto(repo, ws, "api"); err != nil {
			t.Fatal(err)
		}
	}
}
