package loop

import (
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Under a task's attempt the loop lists the Git state that changed while its box ran and that no
// commit shows: a deleted branch with the command that restores it, and a rebase left with a
// command for `git rebase --continue` to run, whose text a box wrote. An attempt that only
// committed prints nothing.
func TestTaskAttemptListsGitStateItsBoxChanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal")) // the reads under test run git too
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	commit := func(name string) {
		t.Helper()
		writeTaskFile(t, filepath.Join(repo, name), name+"\n")
		git("add", "-A")
		git("commit", "-qm", name)
	}
	commit("one")
	git("branch", "topic")
	topic := forkspace.GitOut(repo, "rev-parse", "topic")

	before, err := forkspace.CaptureGitFacts(repo)
	if err != nil || before == nil {
		t.Fatalf("CaptureGitFacts = %v, %v", before, err)
	}
	commit("two")
	if got := captureStderr(t, func() { printTaskGitChanges(before.Changes()) }); got != "" {
		t.Fatalf("an attempt that only committed printed %q, want nothing", got)
	}
	git("branch", "-D", "topic")
	writeTaskFile(t, filepath.Join(repo, ".git", "rebase-merge", "git-rebase-todo"), "exec make \x1b[2Jinstall\n")
	want := "" +
		"  Git state changed while this box ran\n" +
		"    refs/heads/topic · gone, was " + topic[:7] + ", old commit exists\n" +
		"      git update-ref refs/heads/topic " + topic + "\n" +
		"    rebase · git rebase --continue runs 1 exec line · first: exec make \\u001B[2Jinstall\n" +
		"      git rebase --abort\n"
	if got := captureStderr(t, func() { printTaskGitChanges(before.Changes()) }); got != want {
		t.Errorf("the attempt printed\n%q\nwant\n%q", got, want)
	}

}

// A work attempt that stops the run still lists what changed while it ran: its box left the list
// to the loop, so nothing else would print it.
func TestStoppedWorkAttemptStillListsGitState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	git("branch", "topic")
	topic := forkspace.GitOut(repo, "rev-parse", "topic")
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "next", "task.md"), "# Next\n- [ ] work\n")
	cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
	c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
	refusal := &box.LaunchRefused{Err: errors.New("stop after the box ran")}
	var flagged []bool
	c.boxRun = func(spec box.RunSpec) (int, error) {
		flagged = append(flagged, spec.GitChangesByCaller)
		runWorkerGit(git, spec.Repo, "branch", "-D", "topic")
		return -1, refusal
	}
	var err error
	output := captureStderr(t, func() {
		_, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if !errors.Is(err, refusal) {
		t.Fatalf("loop = %v; want it stopped at the work attempt\n%s", err, output)
	}
	if len(flagged) != 1 || !flagged[0] {
		t.Fatalf("launches left the list to the loop: %v, want the one work attempt", flagged)
	}
	want := "  " + forkspace.GitChangesHeading + "\n" +
		"    refs/heads/topic · gone, was " + topic[:7] + ", old commit exists\n" +
		"      git update-ref refs/heads/topic " + topic + "\n"
	if strings.Count(output, want) != 1 || !strings.Contains(output, "only to the task’s private checkout") {
		t.Errorf("the stopped attempt printed\n%s\nwant once\n%s", output, want)
	}
}
