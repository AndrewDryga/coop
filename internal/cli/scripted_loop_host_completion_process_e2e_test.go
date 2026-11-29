//go:build providere2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestProviderScriptedLoopAcceptsConcurrentHostCompletion(t *testing.T) {
	suite := newDirectProcessSuite(t)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	run := func(t *testing.T, taskID string, receipt bool) procharness.Result {
		t.Helper()
		resetLoopProcessRepo(t, suite)
		hostID := taskID + "-host"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
		writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{signoff}, nil, 3)
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
				{Target: work, Stage: "work", Result: "complete-gated"},
				{Target: signoff, Stage: "signoff", Result: "pass-with-subject-and-host"},
			}},
		})

		process, err := procharness.Start(loopReviewCommand(suite, work))
		if err != nil {
			t.Fatal(err)
		}
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")

		if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte("concurrent host work\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "host.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "outside agent work", "-m", "Coop-Task: "+hostID)
		if receipt {
			ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
			done := procharness.Run(ctx, procharness.Command{
				Path: suite.coopBin, Args: []string{"tasks", "done", hostID},
				Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
			})
			cancel()
			if done.Err != nil || done.ExitCode != 0 {
				t.Fatalf("host completion during work = exit %d err %v\nstdout:\n%s\nstderr:\n%s", done.ExitCode, done.Err, done.Stdout, done.Stderr)
			}
		} else if err := os.Rename(
			filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, hostID),
			filepath.Join(suite.layout.Repo, tasksRoot, stateDone, hostID),
		); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(2))
		result := process.Wait(ctx)
		cancel()
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
		return result
	}

	t.Run("host receipt keeps the work attempt moving", func(t *testing.T) {
		const taskID = "work-with-host-completion"
		result := run(t, taskID, true)
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "All tasks passed final review") {
			t.Fatalf("work with concurrent host completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		for _, rejected := range []string{"completion rejected", "Task wait rejected"} {
			if strings.Contains(output, rejected) {
				t.Fatalf("work with concurrent host completion reported %q:\n%s", rejected, output)
			}
		}
		assertLoopOutputOnce(t, output, "completed by another host session")
		for _, id := range []string{taskID, taskID + "-host"} {
			if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
				t.Fatalf("task %s did not remain done", id)
			}
		}
	})

	t.Run("completion without a host receipt is still rejected", func(t *testing.T) {
		const taskID = "work-with-unreceipted-completion"
		result := run(t, taskID, false)
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode == 0 || !strings.Contains(output, taskID+"-host") ||
			!strings.Contains(output, "completion rejected for unleased task(s) "+taskID+"-host") {
			t.Fatalf("work with unreceipted completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		for _, id := range []string{taskID, taskID + "-host"} {
			if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, id)) ||
				pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
				t.Fatalf("rejected task %s was not restored to in progress", id)
			}
		}
	})
}
