//go:build providere2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	taskpkg "github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestProviderScriptedLoopKeepsCompletionAfterForeignMove(t *testing.T) {
	suite := newLoopProcessSuite(t)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	for _, tt := range []struct {
		name         string
		foreignState string
		editArchive  bool
	}{
		{name: "foreign blocked move", foreignState: stateBlocked},
		{name: "changed baseline archive", foreignState: stateDone, editArchive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetLoopProcessRepo(t, suite)

			const taskID = "assigned-completion-survives-foreign-move"
			releasePath := filepath.Join(suite.layout.State, "loop-release-"+taskID)
			if err := os.Remove(releasePath); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			foreignID, hostID := "foreign-blocked-move", taskID+"-host"
			seedLoopProcessTask(t, suite.layout.Repo, taskID)
			seedLoopProcessTaskIn(t, suite.layout.Repo, tt.foreignState, foreignID)
			seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)

			work := loopRecoveryTarget("claude", "work-model", "work")
			signoff := loopRecoveryTarget("claude", "signoff-model", "work")
			writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
			attempts := []loopProcessAttempt{
				{Target: work, Stage: "work", Result: "complete-gated"},
			}
			suite.reset(t, loopProcessScenario{
				Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
				Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
			})

			process, err := procharness.Start(loopRecoveryCommand(suite, work))
			if err != nil {
				t.Fatal(err)
			}
			defer process.Cleanup()
			awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")

			root := filepath.Join(suite.layout.Repo, tasksRoot)
			doneTask := filepath.Join(root, stateDone, taskID)
			inProgressTask := filepath.Join(root, stateInProgress, taskID)
			if !pathExists(doneTask) || pathExists(inProgressTask) {
				t.Fatal("the assigned task was not done while its gated work attempt waited")
			}
			if got := taskpkg.CommitsForTask(suite.layout.Repo, "", taskID); len(got) != 0 {
				t.Fatal("unaccepted work on host", got)
			}
			draft := lastLoopWorker(t, suite)
			assignedCommits := taskpkg.CommitsForTask(draft, "", taskID)
			if len(assignedCommits) != 1 {
				t.Fatalf("assigned task bindings before the foreign change = %v, want exactly one", assignedCommits)
			}
			original := loopProcessGit(t, suite, "-C", draft, "diff-tree", "--no-commit-id", "-r", "--raw", "HEAD^", "HEAD")
			assignedHead := loopProcessGit(t, suite, "rev-parse", "HEAD")

			foreignDir := filepath.Join(root, tt.foreignState, foreignID)
			if tt.editArchive {
				foreignLog := filepath.Join(foreignDir, "log.md")
				file, err := os.OpenFile(foreignLog, os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString("\nHarmless archive edit while work ran.\n"); err != nil {
					_ = file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(foreignDir, filepath.Join(root, stateDone, foreignID)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte("accepted host work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			loopProcessGit(t, suite, "add", "host.txt")
			loopProcessGit(t, suite, "commit", "-q", "-m", "outside agent work", "-m", "Coop-Task: "+hostID)
			hostHead := loopProcessGit(t, suite, "rev-parse", "HEAD")
			if hostHead == assignedHead {
				t.Fatal("host completion did not add a commit after the assigned binding")
			}
			loopProcessGit(t, suite, "merge-base", "--is-ancestor", assignedHead, hostHead)
			hostDone := runQueueCommand(t, suite, "tasks", "done", hostID)
			if hostDone.Err != nil || hostDone.ExitCode != 0 {
				t.Fatalf("host completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", hostDone.ExitCode, hostDone.Err, hostDone.Stdout, hostDone.Stderr)
			}
			if !pathExists(filepath.Join(root, stateDone, hostID)) {
				t.Fatal("the host task's accepted descendant commit did not complete it")
			}
			if got := taskpkg.CommitsForTask(suite.layout.Repo, "", foreignID); len(got) != 0 {
				t.Fatalf("foreign task unexpectedly has a commit: %v", got)
			}

			if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
			first := process.Wait(firstCtx)
			firstCancel()
			firstTrace := readProcessTrace(t, suite.layout.Trace)
			assertProcessTraceGone(t, firstTrace)
			firstOutput := visibleProcessText(first.Stdout + first.Stderr)
			warning := "Completion rejected for unleased task(s) " + foreignID + "; restored to in progress. Continuing with " + taskID + "."
			if first.Err != nil || first.ExitCode != 0 || !strings.Contains(firstOutput, "Final review remains pending") || !strings.Contains(firstOutput, warning) {
				t.Fatalf("work close after the foreign change = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
			}
			if !pathExists(doneTask) || pathExists(inProgressTask) {
				t.Fatal("the assigned task did not remain done after the foreign change")
			}
			if !pathExists(filepath.Join(root, stateInProgress, foreignID)) || pathExists(filepath.Join(root, stateDone, foreignID)) {
				t.Fatal("the foreign task changed without a receipt was not restored to in progress")
			}
			if tt.editArchive {
				foreignLog, err := os.ReadFile(filepath.Join(root, stateInProgress, foreignID, "log.md"))
				if err != nil || !strings.Contains(string(foreignLog), "Harmless archive edit while work ran.") {
					t.Fatalf("restored archive log = %q, err %v; want the harmless edit retained", foreignLog, err)
				}
			}
			bindings := taskpkg.CommitsForTask(suite.layout.Repo, "", taskID)
			if len(bindings) != 1 || loopProcessGit(t, suite, "rev-parse", "HEAD^") != hostHead ||
				loopProcessGit(t, suite, "diff-tree", "--no-commit-id", "-r", "--raw", "HEAD^", "HEAD") != original {
				t.Fatalf("expected the assigned delta on top of the host close, bindings %v", bindings)
			}
			assignedCommit := bindings[0]
			preReviewHead := loopProcessGit(t, suite, "rev-parse", assignedCommit)
			assignedLog, err := os.ReadFile(filepath.Join(doneTask, "log.md"))
			if err != nil || !strings.Contains(string(assignedLog), warning) {
				t.Fatalf("assigned task log = %q, err %v; want its foreign rejection note", assignedLog, err)
			}
			if got := loopProcessGit(t, suite, "rev-parse", "HEAD"); got != preReviewHead {
				t.Fatalf("work close changed HEAD from %s to %s", preReviewHead, got)
			}
			if pathExists(filepath.Join(doneTask, "decision.md")) {
				t.Fatal("the assigned task was blocked for a decision after the foreign change")
			}

			reviewAttempts := []loopProcessAttempt{{Target: signoff, Stage: "signoff", Result: "pass"}}
			suite.reset(t, loopProcessScenario{
				Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
				Loop: loopProcessPlan{TaskID: taskID, Attempts: reviewAttempts},
			})
			reviewOnly := loopReviewCommand(suite, work)
			reviewOnly.Args = []string{"loop", work, "--review-only", "--no-preflight", "--no-mcp"}
			reviewCtx, reviewCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
			review := procharness.Run(reviewCtx, reviewOnly)
			reviewCancel()
			reviewOutput := visibleProcessText(review.Stdout + review.Stderr)
			if review.Err != nil || review.ExitCode != 0 || !strings.Contains(reviewOutput, "Final review passed") {
				t.Fatalf("review-only after the foreign change = exit %d err %v\nstdout:\n%s\nstderr:\n%s", review.ExitCode, review.Err, review.Stdout, review.Stderr)
			}
			reviewTrace := readProcessTrace(t, suite.layout.Trace)
			assertLoopReviewContracts(t, suite, reviewTrace, taskID, reviewAttempts)
			assertProcessTraceGone(t, reviewTrace)
			if starts := processEvents(reviewTrace, "provider", "start"); len(starts) != 1 {
				t.Fatalf("review-only started %d providers, want only the signoff reviewer", len(starts))
			}
			if !pathExists(doneTask) || pathExists(inProgressTask) ||
				!pathExists(filepath.Join(root, stateInProgress, foreignID)) || pathExists(filepath.Join(root, stateDone, foreignID)) ||
				!pathExists(filepath.Join(root, stateDone, hostID)) {
				t.Fatal("review-only changed the assigned task or finished the foreign task")
			}
			if got := taskpkg.CommitsForTask(suite.layout.Repo, "", taskID); len(got) != 1 || got[0] != assignedCommit {
				t.Fatalf("assigned task bindings after review-only = %v, want unchanged %s", got, assignedCommit)
			}
			if got := loopProcessGit(t, suite, "rev-parse", "HEAD"); got != preReviewHead {
				t.Fatalf("review-only changed HEAD from %s to %s", preReviewHead, got)
			}
			if pathExists(filepath.Join(doneTask, "decision.md")) {
				t.Fatal("the assigned task gained a decision.md after review-only")
			}
		})
	}
}
