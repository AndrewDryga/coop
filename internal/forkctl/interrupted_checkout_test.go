package forkctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// Git killed during a merge's fast-forward leaves some of the fork's files on the old commit. The next
// merge says so and how to finish, never to commit or stash them, and following it completes the merge.
func TestInterruptedFastForwardIsNotThePersonsOwnEdit(t *testing.T) {
	repo := initRepo(t)
	for _, file := range []string{"a.txt", "b.txt", "mine.txt"} {
		writeTaskFile(t, filepath.Join(repo, file), "old\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	for _, file := range []string{"a.txt", "b.txt"} {
		writeTaskFile(t, filepath.Join(ws, file), "from the fork\n")
	}
	writeTaskFile(t, filepath.Join(ws, "new.txt"), "new\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}

	// What the killed merge left: its record, two files of three, and no new commit.
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "from the fork\n")
	writeTaskFile(t, filepath.Join(repo, "new.txt"), "new\n")
	lock := filepath.Join(repo, ".git", "index.lock")
	writeTaskFile(t, lock, "")

	code, err := c.ForkMerge([]string{"perf", "--yes"})
	block := requireBlock(t, code, err, ExitCheckoutChanged)
	text := block.Error()
	finish := "git reset --hard " + to
	for _, want := range []string{"An interrupted merge left files in your project", `fork's version: "a.txt". Committing`, "index.lock", finish, "coop fork merge perf"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "something else") {
		t.Errorf("the refusal names files that hold only the fork's work: %s", text)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	// An edit that is not the fork's, in a tracked file or at a path the fork adds, is named first.
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "my edit\n")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "my notes\n")
	code, err = c.ForkMerge([]string{"perf", "--yes"})
	if text := requireBlock(t, code, err, ExitCheckoutChanged).Error(); !strings.Contains(text, `replaces them: "mine.txt" and "perf.txt"`) {
		t.Errorf("the refusal does not name the person's files: %s", text)
	}
	git(t, repo, "checkout", "mine.txt")
	if err := os.Remove(filepath.Join(repo, "perf.txt")); err != nil {
		t.Fatal(err)
	}

	git(t, repo, strings.Fields(finish)[1:]...)
	if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil || pathExists(ws) {
		t.Fatalf("merge after finishing = (%d, %v), fork still there: %v", code, err, pathExists(ws))
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != to || gitDirty(repo) {
		t.Fatal("the finished merge did not leave the project on the fork's commit")
	}
}

// After the fork's commit is replaced, finishing the old move would put the replaced one on the branch.
// The files go back instead. A fork that only added commits still finishes with the recorded one.
func TestInterruptedMergeOfAReplacedCommitPutsTheFilesBack(t *testing.T) {
	repo := initRepo(t)
	for _, file := range []string{"a.txt", "b.txt", "mine.txt"} {
		writeTaskFile(t, filepath.Join(repo, file), "old\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
	writeTaskFile(t, filepath.Join(ws, "b.txt"), "first version\n")
	git(t, ws, "commit", "-qam", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "first version\n")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "perf\n")
	refuse := func() string {
		t.Helper()
		code, err := c.ForkMerge([]string{"perf", "--yes"})
		return requireBlock(t, code, err, ExitCheckoutChanged).Error()
	}

	writeTaskFile(t, filepath.Join(ws, "more.txt"), "more\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "more")
	if text := refuse(); !strings.Contains(text, "git reset --hard "+to) {
		t.Fatalf("a fork with one more commit cannot finish: %s", text)
	}

	git(t, ws, "reset", "-q", "--soft", from)
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "second version\n")
	git(t, ws, "commit", "-qam", "another way")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "my edit\n")
	text := refuse()
	for _, want := range []string{`since replaced: "a.txt".`, `files back replaces them: "mine.txt".`, "git reset --hard HEAD", "rm -- perf.txt", "coop fork merge perf"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, to) {
		t.Errorf("the refusal names the replaced commit: %s", text)
	}
	git(t, repo, "reset", "-q", "--hard", "HEAD")
	if err := os.Remove(filepath.Join(repo, "perf.txt")); err != nil {
		t.Fatal(err)
	}
	if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil {
		t.Fatalf("merge after putting the files back = (%d, %v)", code, err)
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != head || gitDirty(repo) {
		t.Fatal("the merge did not land the fork's present commit")
	}
}

// A record left behind never turns the person's own edit into a merge's.
func TestOwnEditAfterAMergeRecordIsStillTheirs(t *testing.T) {
	repo := initRepo(t)
	ws := setupMergeFork(t, repo, "perf")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "README.md"), "my edit\n")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	code, err := c.ForkMerge([]string{"perf", "--yes"})
	if block := requireBlock(t, code, err, ExitCheckoutChanged); block.Headline != "Your working tree has uncommitted changes" {
		t.Fatalf("headline = %q", block.Headline)
	}
}

// A fast-forward Git refuses by itself leaves no record: nothing was interrupted.
func TestRefusedFastForwardLeavesNoRecord(t *testing.T) {
	repo := initRepo(t)
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "my notes\n")
	if err := fastForward(repo, ws, "perf", from, to, forkspace.SparseCheckout{}); err == nil || !strings.Contains(err.Error(), "nothing landed") {
		t.Fatalf("fast-forward over an untracked file = %v", err)
	}
	if _, kept, err := forkspace.ReadMergeCheckout(repo, "perf"); kept || err != nil {
		t.Fatalf("the refused fast-forward left its record: %v, %v", kept, err)
	}
}
