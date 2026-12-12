//go:build providere2e

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

// A person reopens a finished task with feedback through the real CLI. The next loop's worker gets
// the feedback first, repairs with one commit without the trailer, ticks the round's subtask, and
// the task closes again past its final review with its one binding.
func TestProviderScriptedLoopFeedbackReopen(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })
	id := "feedback-task"
	seedLoopProcessTask(t, suite.layout.Repo, id)
	target := "claude:loop-model@work"
	writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{target}, nil, 1)
	loopProcessGit(t, suite, "add", ".agent/loop.yaml")
	loopProcessGit(t, suite, "commit", "-m", "fixture review configuration")
	runLoop := func(attempts []loopProcessAttempt) procharness.Result {
		t.Helper()
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: id, Attempts: attempts},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		defer cancel()
		return procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
	}
	done := filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)

	first := runLoop([]loopProcessAttempt{{Target: target, Stage: "work", Result: "complete"}, {Target: target, Stage: "signoff", Result: "pass"}})
	if first.ExitCode != 0 || !pathExists(done) {
		t.Fatalf("first loop = %+v", first)
	}
	bound := loopProcessGit(t, suite, "rev-parse", "HEAD")

	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	reopen := procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: []string{"tasks", "reopen", id, "FIXTURE FEEDBACK: stop retrying after a 401.", "--json"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	cancel()
	if reopen.ExitCode != 0 || !strings.Contains(reopen.Stdout, `"state": "todo"`) || !strings.Contains(reopen.Stdout, `"round": 1`) {
		t.Fatalf("coop tasks reopen = %+v", reopen)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, id)) {
		t.Fatal("the reopened task is not in todo")
	}

	second := runLoop([]loopProcessAttempt{{Target: target, Stage: "work", Result: "feedback-repair"}, {Target: target, Stage: "signoff", Result: "pass"}})
	if second.ExitCode != 0 || !pathExists(done) {
		t.Fatalf("loop after the reopen = %+v", second)
	}
	if commits := tasks.CommitsForTask(suite.layout.Repo, "", id); len(commits) != 1 {
		t.Fatalf("the task's bindings after the repair = %v, want its one commit", commits)
	}
	if parent := loopProcessGit(t, suite, "rev-parse", "HEAD^"); parent != bound {
		t.Fatalf("the repair is not one commit on top of the task's commit: HEAD^ = %s, want %s", parent, bound)
	}
	if body := loopProcessGit(t, suite, "log", "-1", "--format=%B"); strings.Contains(body, "Coop-Task:") || !strings.Contains(body, id) {
		t.Fatalf("repair message = %q", body)
	}
	task := readProcessFile(t, filepath.Join(done, "task.md"))
	if !strings.Contains(task, "> FIXTURE FEEDBACK: stop retrying after a 401.") || !strings.Contains(task, "- [x] "+tasks.FeedbackSubtask(1)) {
		t.Fatalf("task.md after the repair:\n%s", task)
	}
	assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
}
