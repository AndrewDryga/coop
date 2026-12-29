package forkspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every forkspace function that writes HEAD in the real Git directory, in the state GitDetach got
// wrong: the view's HEAD is on another branch and newer than the real one, as right after a rebase
// run under the view, and the function writes the value the real HEAD already holds. Git leaves a
// HEAD file unwritten when `update-ref --no-deref HEAD <commit>` changes nothing, so the view's
// HEAD won and the reset that followed moved the view's branch. `symbolic-ref` writes the file
// every time, which the branch cases here pin. Each case must leave both branches where they were
// and HEAD where the function put it, also after the next command under the view.
func TestHeadWritersKeepTheirBranchesWhenTheWriteChangesNothing(t *testing.T) {
	ctx := context.Background()
	const detached = "HEAD"
	for _, tc := range []struct {
		name string
		head string // the branch HEAD ends on, or detached
		// write puts HEAD on main, or detached at start; it runs before and after the view's rebase.
		write func(t *testing.T, repo, start string) error
	}{
		{name: "GitDetach", head: detached, write: func(_ *testing.T, repo, start string) error {
			return GitDetach(ctx, repo, start)
		}},
		// As its callers in sessionsvc use it: the write, then their own reset under the view.
		{name: "GitDetachHead", head: detached, write: func(t *testing.T, repo, start string) error {
			return detachHeadThenReset(t, repo, start, nil)
		}},
		{name: "GitDetachHead with the caller's environment", head: detached, write: func(t *testing.T, repo, start string) error {
			return detachHeadThenReset(t, repo, start, append(withoutGitEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0"))
		}},
		{name: "CheckoutIndependent detached", head: detached, write: func(_ *testing.T, repo, start string) error {
			return CheckoutIndependent(ctx, repo, start, "")
		}},
		{name: "CheckoutIndependent on a branch", head: "main", write: func(_ *testing.T, repo, start string) error {
			return CheckoutIndependent(ctx, repo, start, "main")
		}},
		{name: "GitSwitchBranch", head: "main", write: func(_ *testing.T, repo, _ string) error {
			return GitSwitchBranch(ctx, repo, "main", os.Environ())
		}},
		{name: "checkoutStagedWritable", head: "main", write: func(t *testing.T, repo, start string) error {
			return stagedCheckoutOfMain(t, repo, start)
		}},
		{name: "checkoutStagedWritable with CRLF", head: "main", write: func(t *testing.T, repo, start string) error {
			// With a CRLF setting the staged checkout ends in reset --hard, which moves a branch.
			gitIn(t, repo, "config", "core.autocrlf", "true")
			return stagedCheckoutOfMain(t, repo, start)
		}},
		{name: "PrepareProjectedForkContext", head: "main", write: func(t *testing.T, repo, start string) error {
			return PrepareProjectedForkContext(ctx, projectFor(t, repo), repo, "main", start)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, start, tip := repoWithWorkBranch(t)
			if err := tc.write(t, repo, start); err != nil {
				t.Fatalf("the first write: %v", err)
			}
			viewHeadOnWorkAndNewer(t, repo, start)
			if err := tc.write(t, repo, start); err != nil {
				t.Fatalf("the write that changes nothing: %v", err)
			}
			if out, err := viewRun(t, repo, "rev-parse", "HEAD"); err != nil {
				t.Fatalf("the next command under the view: %v\n%s", err, out)
			}
			headWriteLeft(t, repo, tc.head, start, tip)
		})
	}
}

// gitCheckoutNewBranchContext makes its branch, so its HEAD write always changes the file: the
// real HEAD is then the newer one and stays on the new branch.
func TestNewBranchCheckoutWinsOverANewerViewHead(t *testing.T) {
	repo, start, tip := repoWithWorkBranch(t)
	viewHeadOnWorkAndNewer(t, repo, start)
	if err := gitCheckoutNewBranchContext(context.Background(), repo, "fresh"); err != nil {
		t.Fatal(err)
	}
	if out, err := viewRun(t, repo, "rev-parse", "HEAD"); err != nil {
		t.Fatalf("the next command under the view: %v\n%s", err, out)
	}
	headWriteLeft(t, repo, "fresh", start, tip)
}

// repoWithWorkBranch is a repository on main at start, with a branch work one commit ahead at tip.
func repoWithWorkBranch(t *testing.T) (repo, start, tip string) {
	t.Helper()
	repo, run := viewTestRepo(t)
	start = strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD")))
	run("checkout", "-q", "-b", "work")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("commit", "-qam", "work")
	tip = strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD")))
	run("checkout", "-q", "main")
	return repo, start, tip
}

// viewHeadOnWorkAndNewer rebases work under the view, which puts the view's HEAD on work and leaves
// the real HEAD as it was. It fails the test unless that is the state it leaves: a case that starts
// anywhere else proves nothing.
func viewHeadOnWorkAndNewer(t *testing.T, repo, start string) {
	t.Helper()
	gitDir, commonDir, err := gitDirsOf(repo)
	if err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(gitDir, "HEAD")
	before, err := os.ReadFile(realPath)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := viewRun(t, repo, "rebase", start, "work"); err != nil {
		t.Fatalf("rebase under the view: %v\n%s", err, out)
	}
	view, err := cachedGitView(gitDir, commonDir)
	if err != nil {
		t.Fatal(err)
	}
	viewPath := filepath.Join(view.dir, "HEAD")
	viewHead, err := os.ReadFile(viewPath)
	if err != nil {
		t.Fatal(err)
	}
	realHead, err := os.ReadFile(realPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(viewHead) != "ref: refs/heads/work\n" || string(realHead) != string(before) || string(realHead) == string(viewHead) {
		t.Fatalf("after the rebase the view's HEAD is %q and the real one %q (was %q); want the view on work and the real one unchanged",
			viewHead, realHead, before)
	}
	viewInfo, err := os.Stat(viewPath)
	if err != nil {
		t.Fatal(err)
	}
	realInfo, err := os.Stat(realPath)
	if err != nil {
		t.Fatal(err)
	}
	if !viewInfo.ModTime().After(realInfo.ModTime()) {
		t.Fatalf("the view's HEAD (%s) is not newer than the real one (%s)", viewInfo.ModTime(), realInfo.ModTime())
	}
}

// headWriteLeft checks the real Git directory: main and work where they were, and HEAD on branch,
// or detached at start.
func headWriteLeft(t *testing.T, repo, branch, start, tip string) {
	t.Helper()
	if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "refs/heads/work"))); got != tip {
		t.Errorf("branch work = %s; want it left on %s", got, tip)
	}
	if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "refs/heads/main"))); got != start {
		t.Errorf("branch main = %s; want it left on %s", got, start)
	}
	if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "--abbrev-ref", "HEAD"))); got != branch {
		t.Errorf("HEAD is on %q; want %q", got, branch)
	}
	if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD"))); got != start {
		t.Errorf("HEAD = %s; want %s", got, start)
	}
}

// detachHeadThenReset is GitDetachHead followed by the reset its caller runs under the view.
func detachHeadThenReset(t *testing.T, repo, start string, env []string) error {
	t.Helper()
	if err := GitDetachHead(context.Background(), repo, start, env); err != nil {
		return err
	}
	if out, err := viewRun(t, repo, "reset", "--hard", "--quiet", start); err != nil {
		t.Fatalf("reset under the view: %v\n%s", err, out)
	}
	return nil
}

// stagedCheckoutOfMain runs the staged checkout as fork creation does, in a workspace with no
// files yet, against a source that holds none to borrow.
func stagedCheckoutOfMain(t *testing.T, repo, start string) error {
	t.Helper()
	if err := os.Remove(filepath.Join(repo, "tracked.txt")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return checkoutStagedWritable(context.Background(), t.TempDir(), repo, "main", start)
}

// projectFor is a folder beside repo that stands for the project a projected fork belongs to.
func projectFor(t *testing.T, repo string) string {
	t.Helper()
	project := filepath.Join(filepath.Dir(repo), "project-of-"+filepath.Base(repo))
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.RemoveAll(project)
		os.RemoveAll(Home(project))
	})
	return project
}

// A clock adjustment can date the cached HEAD after a later symbolic-ref.
// A reset on the wrong branch would also move its tip.
func TestBranchSelectionAcrossClockAdjustment(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		selectMain func(*testing.T, string, string) error
	}{
		{"staged", stagedCheckoutOfMain},
		{"switch", func(_ *testing.T, repo, _ string) error { return GitSwitchBranch(ctx, repo, "main", os.Environ()) }},
		{"independent", func(_ *testing.T, repo, start string) error { return CheckoutIndependent(ctx, repo, start, "main") }},
	} {
		for _, delta := range []time.Duration{-time.Minute, time.Minute} {
			t.Run(tc.name+"/"+delta.String(), func(t *testing.T) {
				repo, start, tip := repoWithWorkBranch(t)
				if err := GitSwitchBranch(ctx, repo, "work", os.Environ()); err != nil {
					t.Fatal(err)
				}
				other := filepath.Join(repo, "untracked")
				if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
				v, _, err := openGitView(ctx, repo, nil)
				if err != nil {
					t.Fatal(err)
				}
				ts := time.Now().Add(delta)
				if err := os.Chtimes(filepath.Join(v.dir, "HEAD"), ts, ts); err != nil {
					t.Fatal(err)
				}
				if err := tc.selectMain(t, repo, start); err != nil {
					t.Fatal(err)
				}
				if got, err := gitOutputContext(ctx, repo, "symbolic-ref", "HEAD"); err != nil || got != "refs/heads/main" {
					t.Errorf("view HEAD = %q, %v", got, err)
				}
				if got, err := gitOutputContext(ctx, repo, "rev-parse", "HEAD"); err != nil || got != start {
					t.Errorf("view commit = %q, %v", got, err)
				}
				headWriteLeft(t, repo, "main", start, tip)
				if data, err := os.ReadFile(other); err != nil || string(data) != "keep" {
					t.Errorf("unrelated file = %q, %v", data, err)
				}
			})
		}
	}
}
