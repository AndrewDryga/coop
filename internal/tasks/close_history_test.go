package tasks

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A close walks the trailer history once (closeHistory): the binding count and the host's proof of
// the binding read the same walk, and the project's HEAD is found once. Before, a close walked it
// twice and ran nine Git commands where five do.
func TestACloseWalksTheTrailerHistoryOnce(t *testing.T) {
	repo := initRepo(t)
	root := filepath.Join(repo, TasksRoot)
	task := taskWithCompletedChecklist(t, root, StateInProgress, "2026-01-01-closing")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "work.txt"}, {"commit", "-qm", "work\n\nCoop-Task: " + task.ID}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	binding := strings.TrimSpace(string(head))
	calls := gitCalls(t)

	if code, err := CmdTasksFolder(repo, root, []string{"done", task.ID}); code != 0 || err != nil {
		t.Fatalf("coop tasks done = (%d, %v)", code, err)
	}
	ran := calls()
	if walks, heads := strings.Count(ran, "cat-file --batch"), strings.Count(ran, "rev-parse --show-toplevel"); walks != 1 || heads != 1 {
		t.Fatalf("a close walked the history %d times and found the project %d times; want once each. Git ran:\n%s", walks, heads, ran)
	}
	// The one walk still gives the host its proof of the binding.
	if receipt, ok := taskCompletionReceipt(root, mustCurrentTaskValue(t, root, task.ID)); !ok || receipt.HostCommit != binding {
		t.Fatalf("receipt = %+v, %v; want host commit %s", receipt, ok, binding)
	}
}

// A claim of a task no commit names asks Git for one, and leaves the rest of the history unread:
// the walk reads every commit, and almost every claim is of such a task.
func TestAClaimOfAnUnboundTaskReadsNoHistory(t *testing.T) {
	repo := initRepo(t)
	root := filepath.Join(repo, TasksRoot)
	taskForLease(t, root, StateTodo, "2026-01-01-fresh")
	calls := gitCalls(t)
	if code, err := CmdTasksFolder(repo, root, []string{"claim", "2026-01-01-fresh"}); code != 0 || err != nil {
		t.Fatalf("coop tasks claim = (%d, %v)", code, err)
	}
	ran := calls()
	if walks, heads, searches := strings.Count(ran, "cat-file --batch"), strings.Count(ran, " rev-parse "), strings.Count(ran, " log -1 "); walks != 0 || heads != 1 || searches != 1 {
		t.Fatalf("a claim walked the history %d times, ran git rev-parse %d times and searched for the ID %d times; want 0, 1 and 1. Git ran:\n%s", walks, heads, searches, ran)
	}
}

// gitCalls puts a git first on PATH that logs each run's arguments, one line a run, and then runs
// the real one. The function it returns reads that log.
func gitCalls(t *testing.T) func() string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\nexec '%s' \"$@\"\n", calls, git)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		t.Helper()
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}
