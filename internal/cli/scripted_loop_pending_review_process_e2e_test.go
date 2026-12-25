//go:build providere2e

package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/loop"
	taskpkg "github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestProviderScriptedLoopPendingReviewResumeProcess(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-review-restart"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete"}}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	if err := os.Remove(filepath.Join(suite.layout.Repo, "loop-claude.txt")); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", "-u")
	loopProcessGit(t, suite, "commit", "-qm", "reset fixture work file between cohorts")
	freshID := "fresh-after-pending-review"
	seedLoopProcessTask(t, suite.layout.Repo, freshID)
	currentSignoff := loopRecoveryTarget("claude", "current-signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{currentSignoff}, nil, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
			{TaskID: freshID, Target: work, Stage: "work", Result: "complete"},
			{TaskID: freshID, Target: currentSignoff, Stage: "signoff", Result: "pass"},
		}},
	})
	second := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(second.Stderr, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(second.Stdout+second.Stderr, "All tasks passed final review") {
		t.Fatalf("review resume = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID},
	})
	thirdCtx, thirdCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	third := procharness.Run(thirdCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	thirdCancel()
	if third.Err != nil || third.ExitCode != 0 || strings.Contains(third.Stderr, "Resuming final review") {
		t.Fatalf("third no-repeat process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
	}
	if trace := readProcessTrace(t, suite.layout.Trace); len(trace) != 0 {
		t.Fatalf("third process launched a provider: %#v", trace)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatal("reviewed task did not remain archived")
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, freshID)) {
		t.Fatal("second process did not continue with fresh queue work after settling prior review")
	}
}

// `coop loop --review-only` settles the review a --max-tasks pause left and stops. It reworks the
// task that review reopens and reviews it again, as a full loop does, but the task beside it is
// still in todo, pre-flight does not run though asked for, and a second run finds nothing pending
// and says so before it starts anything.
func TestProviderScriptedLoopPendingReviewOnlySettlesAndStops(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID, queuedID := "a-review-only-subject", "b-left-in-todo"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	seedLoopProcessTask(t, suite.layout.Repo, queuedID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{TaskID: taskID, Target: work, Stage: "work", Result: "complete"}}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	reviewOnly := func(scenario loopProcessPlan) procharness.Result {
		t.Helper()
		suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: scenario})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		defer cancel()
		return procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", work, "--review-only", "--preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
	}
	leftInTodo := func(when string) {
		t.Helper()
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, queuedID)) {
			t.Fatalf("%s: the task the review did not cover left todo", when)
		}
	}
	// The review reopens its task, so settling it takes the rework and a second round, as in a full loop.
	second := reviewOnly(loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
		{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "reopen"},
		{TaskID: taskID, Target: work, Stage: "work", Result: "repair-review-binding"},
		{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
	}})
	output := visibleProcessText(second.Stdout + second.Stderr)
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(output, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(output, "✓ Final review passed") {
		t.Fatalf("review-only settle = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	for _, never := range []string{"Continuing with the current queue", "pre-flight", "left to finish", "All tasks passed"} {
		if strings.Contains(output, never) {
			t.Fatalf("review-only settle says %q:\n%s", never, output)
		}
	}
	var models []string
	for _, start := range processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start") {
		models = append(models, processEnvironmentValue(start.Environment, "ANTHROPIC_MODEL"))
	}
	if !slices.Equal(models, []string{"signoff-model", "work-model", "signoff-model"}) {
		t.Fatalf("review-only attempts ran on %v, want the stored signoff, the rework, then the signoff again", models)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatal("the reviewed task did not stay archived")
	}
	leftInTodo("after the review settled")

	// The answer is the whole output: the loop's own "Using" line above it would mean the run went on
	// to the runtime and the image before it answered.
	third := reviewOnly(loopProcessPlan{TaskID: taskID})
	if third.Err != nil || third.ExitCode != 0 || third.Stdout != "" || third.Stderr != "No final review is pending.\n" {
		t.Fatalf("review-only with nothing pending = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
	}
	if trace := readProcessTrace(t, suite.layout.Trace); len(trace) != 0 {
		t.Fatalf("review-only with nothing pending started something: %#v", trace)
	}
	leftInTodo("with nothing pending")
}

// The 2026-09-12 incident: a graceful Ctrl-C after the loop accepted a task, before its final
// review, and the next run treated the task as reviewed history. The review must resume, after a
// `coop sign` that replaced the task's commit in between, and under the review settings it started
// with rather than today's loop.yaml.
func TestProviderScriptedLoopPendingReviewSurvivesCtrlCAndSigning(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-review-ctrl-c"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	base := loopProcessGit(t, suite, "rev-parse", "HEAD")
	suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete-gated"}}))
	process, err := procharness.Start(terminalLoopCommand(t, loopReviewCommand(suite, work)))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
	coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
	if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(1))
	first := process.Wait(ctx)
	cancel()
	if first.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(first.Stdout+first.Stderr, "Final review remains pending") ||
		!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatalf("Ctrl-C after the task = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	accepted := taskpkg.CommitsForTask(suite.layout.Repo, base+"..HEAD", taskID)
	if len(accepted) != 1 {
		t.Fatalf("accepted task commits = %v, want one", accepted)
	}

	key := filepath.Join(t.TempDir(), "signing-key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-f", key, "-N", "", "-C", "coop-e2e").CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen is required to sign between the runs: %v\n%s", err, out)
	}
	signingConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(signingConfig, []byte("[gpg]\n\tformat = ssh\n[user]\n\tsigningkey = "+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signEnv := slices.Clone(suite.env)
	for i, entry := range signEnv {
		if strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") {
			signEnv[i] = "GIT_CONFIG_GLOBAL=" + signingConfig
		}
	}
	ctx, cancel = context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	signed := procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: []string{"sign", "--from", base},
		Dir: suite.layout.Repo, Env: signEnv, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	cancel()
	resigned := taskpkg.CommitsForTask(suite.layout.Repo, base+"..HEAD", taskID)
	if signed.Err != nil || signed.ExitCode != 0 || len(resigned) != 1 || resigned[0] == accepted[0] ||
		!strings.Contains(loopProcessGit(t, suite, "cat-file", "commit", resigned[0]), "\ngpgsig ") {
		t.Fatalf("coop sign = exit %d err %v, commits %v -> %v\nstderr:\n%s", signed.ExitCode, signed.Err, accepted, resigned, signed.Stderr)
	}

	// Today's loop.yaml adds a final check; the resumed review keeps the settings it started with.
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{loopRecoveryTarget("claude", "verify-model", "work")}, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: signoff, Stage: "signoff", Result: "pass"}}},
	})
	second := runLoopReview(t, suite, work, loopReviewBudget(1))
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(second.Stderr, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(second.Stdout+second.Stderr, "All tasks passed final review") {
		t.Fatalf("review resume after signing = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start")
	if len(starts) != 1 || processEnvironmentValue(starts[0].Environment, "ANTHROPIC_MODEL") != "signoff-model" {
		t.Fatalf("resumed process attempts = %#v, want the stored signoff only", starts)
	}
}

// A worker writes its own commit messages, so it can name a task that waits for final review. The
// completion check rejects that commit, because the task was archived before the worker started,
// and the next loop counts two commits for the task in its review range and starts no reviewer.
func TestProviderScriptedLoopPendingReviewRejectsAForgedSubjectCommit(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-review-forger"
	subjectID := taskID + "-archive" // the fixture's forged trailer names this task
	// The loop works in-progress tasks before todo ones, so the subject completes first.
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateInProgress, subjectID)
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	// Both attempts use one provider; the subject's empty decision commit leaves the fixture's change
	// file to the forger.
	attempts := []loopProcessAttempt{
		{TaskID: subjectID, Target: work, Stage: "work", Result: "decision-complete"},
		{TaskID: taskID, Target: work, Stage: "work", Result: "complete-forged-archive-binding"},
	}
	suite.reset(t, loopRecoveryScenario(taskID, attempts))
	first := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	if first.Err != nil || first.ExitCode != 1 || !strings.Contains(first.Stderr, "Task completion rejected") {
		t.Fatalf("forged subject commit = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	if starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(starts) != len(attempts) {
		t.Fatalf("worker attempts = %#v, want the subject's and the forger's", starts)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, subjectID)) ||
		!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
		t.Fatal("the rejection did not keep the subject archived and the forger in progress")
	}
	if commits := taskpkg.CommitsForTask(suite.layout.Repo, "", subjectID); len(commits) != 1 {
		t.Fatalf("rejected binding reached the project: %v", commits)
	}
	if commits := taskpkg.CommitsForTask(lastLoopWorker(t, suite), "", subjectID); len(commits) != 2 {
		t.Fatalf("subject commits = %v, want its own and the forged one", commits)
	}
	// Independently exercise the review guard if another host writer
	// creates a duplicate binding while the worker is parked.
	loopProcessGit(t, suite, "commit", "--allow-empty", "-qm", "duplicate binding", "-m", "Coop-Task: "+subjectID)

	suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: taskID}})
	retry := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
	if retry.Err != nil || retry.ExitCode != 1 ||
		!strings.Contains(retry.Stderr, "needs exactly one commit with \"Coop-Task: "+subjectID+"\"") ||
		!strings.Contains(retry.Stderr, "found 2") {
		t.Fatalf("review after the forged commit = exit %d err %v\nstdout:\n%s\nstderr:\n%s", retry.ExitCode, retry.Err, retry.Stdout, retry.Stderr)
	}
	if trace := readProcessTrace(t, suite.layout.Trace); len(trace) != 0 {
		t.Fatalf("the refused review launched a provider: %#v", trace)
	}
}

// The same forger fails the attempt that forges, and its retry would complete cleanly above the
// forged commit. The failed attempt's own commits are checked, so the loop stops before a retry.
func TestProviderScriptedLoopPendingReviewRejectsAForgerThatFailsFirst(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-review-failing-forger"
	subjectID := taskID + "-archive" // the fixture's forged trailer names this task
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateInProgress, subjectID)
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	attempts := []loopProcessAttempt{
		{TaskID: subjectID, Target: work, Stage: "work", Result: "decision-complete"},
		{TaskID: taskID, Target: work, Stage: "work", Result: "forged-archive-binding-ordinary"},
		{TaskID: taskID, Target: work, Stage: "work", Result: "complete"},
	}
	suite.reset(t, loopRecoveryScenario(taskID, attempts))
	result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "Task completion rejected") {
		t.Fatalf("failed forger = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	if starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(starts) != 2 {
		t.Fatalf("worker attempts = %#v, want the subject's and the failed forger's only", starts)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, subjectID)) ||
		!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
		t.Fatal("the rejection did not keep the subject archived and the forger in progress")
	}
	log, err := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID, "log.md"))
	if err != nil || !strings.Contains(string(log), "implementation completion rejected") {
		t.Fatalf("forger log = %q (%v), want the rejection note", log, err)
	}
}

// Another session committed its task before this loop started and runs `coop tasks done` while a
// review box runs. The completion is host-receipted, so it succeeds and joins the final review at
// the task's one commit in the branch. A controller that dies during that review leaves a review
// window the next start replays; that start resumes the review instead of failing every time.
func TestProviderScriptedLoopPendingReviewTakesAHostCompletionFromBeforeTheRun(t *testing.T) {
	suite := newLoopProcessSuite(t)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })
	work := loopRecoveryTarget("claude", "work-model", "work")
	between := loopRecoveryTarget("codex", "between-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	setup := func(t *testing.T, taskID string) (hostID string) {
		t.Helper()
		resetLoopProcessRepo(t, suite)
		hostID = taskID + "-host" // the fixture's signoff checks that the prompt names this task
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
		if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte("committed before the loop\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "host.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "outside agent work", "-m", "Coop-Task: "+hostID)
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		return hostID
	}
	hostDone := func(t *testing.T, hostID string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		done := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "done", hostID},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if done.Err != nil || done.ExitCode != 0 {
			t.Fatalf("host completion during the review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", done.ExitCode, done.Err, done.Stdout, done.Stderr)
		}
	}

	t.Run("the run reviews it", func(t *testing.T) {
		taskID := "early-host-review"
		hostID := setup(t, taskID)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "pass-gated"},
			{Target: signoff, Stage: "signoff", Result: "pass-with-subject-and-host"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process, err := procharness.Start(loopReviewCommand(suite, work))
		if err != nil {
			t.Fatal(err)
		}
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready") // the between review waits
		hostDone(t, hostID)
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
		result := process.Wait(ctx)
		cancel()
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "All tasks passed final review · 2/2 done") {
			t.Fatalf("review with the early host completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("a restart after the controller died replays its review", func(t *testing.T) {
		taskID := "early-host-restart"
		hostID := setup(t, taskID)
		suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "wait"},
		}))
		process, err := procharness.Start(terminalLoopCommand(t, loopReviewCommand(suite, work)))
		if err != nil {
			t.Fatal(err)
		}
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		hostDone(t, hostID)
		coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
		if err := syscall.Kill(coopPID, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		first := process.Wait(ctx)
		cancel()
		terminateOrphanedProviders(t, readProcessTrace(t, suite.layout.Trace))
		if first.ExitCode == 0 {
			t.Fatalf("killed review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
		}

		suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{{Target: signoff, Stage: "signoff", Result: "pass-with-subject-and-host"}}))
		second := runLoopReview(t, suite, work, loopReviewBudget(1))
		if second.Err != nil || second.ExitCode != 0 ||
			!strings.Contains(second.Stderr, "Resuming final review for 2 tasks completed in an earlier loop") ||
			!strings.Contains(second.Stderr, "All tasks passed final review · 2/2 done") {
			t.Fatalf("restart after the killed review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
		}

		suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: taskID}})
		third := runLoopReview(t, suite, work, loopReviewBudget(1))
		if third.Err != nil || third.ExitCode != 0 || strings.Contains(third.Stderr, "Resuming final review") {
			t.Fatalf("run after the settled review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
		}
		if starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(starts) != 0 {
			t.Fatalf("the settled review launched a provider: %#v", starts)
		}
	})
}

// A signoff verdict covers the content it reviewed. Here the accepted task's commit is amended while
// the final check runs, keeping its message and trailer, and another session completes a task in the
// same window, which lets that check accept the moved HEAD. The check must not clear content no
// reviewer saw: the task goes back to signoff, is reviewed again beside the host completion, and only
// then is verified.
func TestProviderScriptedLoopPendingReviewReviewsAChangedAcceptedCommitAgain(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-review-changed"
	hostID := taskID + "-host"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
	attempts := []loopProcessAttempt{
		{Target: work, Stage: "work", Result: "complete"},
		{Target: signoff, Stage: "signoff", Result: "pass"},
		{Target: verify, Stage: "verify", Result: "pass-gated"},
		{Target: signoff, Stage: "signoff", Result: "pass-with-subject-and-host"},
		{Target: verify, Stage: "verify", Result: "pass-with-subject-and-host"},
	}
	suite.reset(t, loopRecoveryScenario(taskID, attempts))
	process, err := procharness.Start(loopReviewCommand(suite, work))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready") // the final check waits
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, "loop-claude.txt"), []byte("changed after signoff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", "loop-claude.txt")
	loopProcessGit(t, suite, "commit", "-q", "--amend", "--no-edit")
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte("another session's work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", "host.txt")
	loopProcessGit(t, suite, "commit", "-q", "-m", "host work", "-m", "Coop-Task: "+hostID)
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	done := procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: []string{"tasks", "done", hostID},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
	})
	cancel()
	if done.Err != nil || done.ExitCode != 0 {
		t.Fatalf("host completion during the final check = exit %d err %v\nstderr:\n%s", done.ExitCode, done.Err, done.Stderr)
	}
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
	result := process.Wait(ctx)
	cancel()
	if result.Err != nil || result.ExitCode != 0 ||
		!strings.Contains(result.Stderr, "1 accepted task changed after review. Reviewing again before finishing.") ||
		!strings.Contains(result.Stderr, "Another session completed 1 task during this review.") ||
		!strings.Contains(result.Stderr, "All tasks passed final review · 2/2 done") {
		t.Fatalf("changed accepted commit = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
}

func TestProviderScriptedLoopPendingVerificationSurvivesProcessDeath(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-verification-restart"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "wait"},
		}},
	})
	process, err := procharness.Start(terminalLoopCommand(t, loopReviewCommand(suite, work)))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
	coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
	if err := syscall.Kill(coopPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := process.Wait(ctx)
	cancel()
	trace := readProcessTrace(t, suite.layout.Trace)
	terminateOrphanedProviders(t, trace)
	if first.ExitCode == 0 || !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatalf("killed verification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: verify, Stage: "verify", Result: "pass"}}},
	})
	second := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(second.Stderr, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(second.Stdout+second.Stderr, "All tasks passed final review") {
		t.Fatalf("verification resume = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	secondTrace := readProcessTrace(t, suite.layout.Trace)
	starts := processEvents(secondTrace, "provider", "start")
	if len(starts) != 1 || processEnvironmentValue(starts[0].Environment, "ANTHROPIC_MODEL") != "verify-model" {
		t.Fatalf("resumed process attempts = %#v, want verify only", starts)
	}
}

func TestProviderScriptedLoopPendingSignoffResumesTheStartedRound(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "pending-signoff-restart"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "wait"},
		}},
	})
	process, err := procharness.Start(terminalLoopCommand(t, loopReviewCommand(suite, work)))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
	coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
	if err := syscall.Kill(coopPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := process.Wait(ctx)
	cancel()
	terminateOrphanedProviders(t, readProcessTrace(t, suite.layout.Trace))
	if first.ExitCode == 0 || !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatalf("killed signoff = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: signoff, Stage: "signoff", Result: "pass"}}},
	})
	second := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
	output := second.Stdout + second.Stderr
	if second.Err != nil || second.ExitCode != 0 || !strings.Contains(output, "Final review · Round 1 of 3") ||
		!strings.Contains(output, "All tasks passed final review") {
		t.Fatalf("signoff resume = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start")
	if len(starts) != 1 || processEnvironmentValue(starts[0].Environment, "ANTHROPIC_MODEL") != "signoff-model" {
		t.Fatalf("resumed process attempts = %#v, want signoff only", starts)
	}
}

func TestProviderScriptedLoopExplicitPendingReviewImport(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID := "explicit-review-import"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, "imported.txt"), []byte("legacy accepted work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", "imported.txt")
	loopProcessGit(t, suite, "commit", "-qm", "legacy accepted work\n\nCoop-Task: "+taskID)
	t.Setenv(taskpkg.TestLeaseAuthorityRootEnv,
		filepath.Join(suite.layout.Home, ".local", "state", "coop", "task-leases", taskpkg.LeaseAuthorityVersion))
	root := filepath.Join(suite.layout.Repo, tasksRoot)
	item, ok, err := taskpkg.CurrentTask(root, taskID)
	if err != nil || !ok {
		t.Fatalf("current import task = %+v, %v, %v", item, ok, err)
	}
	if err := taskpkg.CompleteTrustedTask(suite.layout.Repo, root, item); err != nil {
		t.Fatal(err)
	}

	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass"},
		}},
	})
	command := loopReviewCommand(suite, work)
	command.Args = append(command.Args, "--review-task", taskID)
	ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(2))
	first := procharness.Run(ctx, command)
	cancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Imported 1 archived task into pending final review") {
		t.Fatalf("explicit import = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start")
	if len(starts) != 2 || processEnvironmentValue(starts[0].Environment, "ANTHROPIC_MODEL") != "signoff-model" ||
		processEnvironmentValue(starts[1].Environment, "ANTHROPIC_MODEL") != "verify-model" {
		t.Fatalf("explicit import attempts = %#v, want signoff then verification", starts)
	}

	// Importing the reviewed task again is an explicit request for another review.
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass"},
		}},
	})
	ctx, cancel = context.WithTimeout(context.Background(), loopReviewBudget(2))
	second := procharness.Run(ctx, command)
	cancel()
	if second.Err != nil || second.ExitCode != 0 || !strings.Contains(second.Stderr, "Imported 1 archived task into pending final review") {
		t.Fatalf("reviewed re-import = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	if starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(starts) != 2 {
		t.Fatalf("reviewed re-import attempts = %#v, want signoff then verification again", starts)
	}
}

// The 2026-11-05 wedge: a resumed final review parked its subject at the round cap, and that run and
// every later `coop loop` ended with "Final review left N tasks to finish" without working any of the
// unrelated todo tasks, until a human answered the decision. The parked task keeps its debt and
// decision; the queue goes on, in the capping run and in every later one.
func TestProviderScriptedLoopPendingReviewParkedAtTheCapLeavesTheQueueRunning(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	parkedID, queuedID, laterID := "a-parked-at-the-cap", "b-queued-after-the-cap", "c-queued-after-a-restart"
	seedLoopProcessTask(t, suite.layout.Repo, parkedID)
	seedLoopProcessTask(t, suite.layout.Repo, queuedID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 1)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: parkedID, Attempts: []loopProcessAttempt{{TaskID: parkedID, Target: work, Stage: "work", Result: "complete"}}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	resetFixtureWorkFile := func() {
		if err := os.Remove(filepath.Join(suite.layout.Repo, "loop-claude.txt")); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "-u")
		loopProcessGit(t, suite, "commit", "-qm", "reset fixture work file between runs")
	}
	resetFixtureWorkFile()

	// The resumed review reopens its only subject in its last allowed round, which parks it.
	attempts := []loopProcessAttempt{
		{TaskID: parkedID, Target: signoff, Stage: "signoff", Result: "reopen"},
		{TaskID: queuedID, Target: work, Stage: "work", Result: "complete"},
		{TaskID: queuedID, Target: signoff, Stage: "signoff", Result: "pass"},
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: parkedID, Attempts: attempts},
	})
	second := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	if second.Err != nil || second.ExitCode != 3 ||
		!strings.Contains(second.Stderr, "Review limit reached") ||
		!strings.Contains(second.Stderr, "blocked for your decision: 1 task. Continuing with the current queue.") ||
		!strings.Contains(second.Stdout+second.Stderr, "Stopped for your decision") ||
		strings.Contains(second.Stderr, "Final review left") {
		t.Fatalf("capped resumed review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	blocked := filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, parkedID)
	decision, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
	if err != nil || !strings.Contains(string(decision), "with 1 other task still in the queue") || strings.Contains(string(decision), "drained") {
		t.Fatalf("parked decision = %q, %v", decision, err)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, queuedID)) {
		t.Fatal("the capping run did not go on to the queued task")
	}
	parkedRecord := func() bool {
		registry := processLeaseAuthorityRoot(suite.layout)
		entries, err := os.ReadDir(registry)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".pending-review.json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(registry, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), `"id":"`+parkedID+`"`) && strings.Contains(string(data), `"phase":"reopened"`) {
				return true
			}
		}
		return false
	}
	if !parkedRecord() {
		t.Fatal("the parked task lost its pending review debt")
	}

	// Every later start with that record and new todo work, the live repro, works the queue too.
	resetFixtureWorkFile()
	seedLoopProcessTask(t, suite.layout.Repo, laterID)
	attempts = []loopProcessAttempt{
		{TaskID: laterID, Target: work, Stage: "work", Result: "complete"},
		{TaskID: laterID, Target: signoff, Stage: "signoff", Result: "pass"},
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: laterID, Attempts: attempts},
	})
	third := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	if third.Err != nil || third.ExitCode != 3 || strings.Contains(third.Stderr, "Resuming final review") ||
		!strings.Contains(third.Stdout+third.Stderr, "Stopped for your decision") {
		t.Fatalf("restart beside parked debt = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, laterID)) || !pathExists(blocked) || !parkedRecord() {
		t.Fatal("the restart did not work the queue beside the parked task and its debt")
	}
}

// The 2026-11-28 emisar report: a finished task that two commits named could not be closed for 18
// days, because a loop's final review still waited on an earlier task, and nothing was at risk. The
// close now goes through and says what still waits. The earlier task's review is untouched: the next
// loop reopens that task, the worker re-closes it without a commit, the review passes, and the later
// task's two commits are still the same commits.
func TestProviderScriptedLoopPendingReviewSettlesAfterALaterTaskClosedWithSeveralCommits(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	earlierID, laterID := "a-waits-for-its-review", "b-closed-with-two-commits"
	seedLoopProcessTask(t, suite.layout.Repo, earlierID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: earlierID, Attempts: []loopProcessAttempt{{TaskID: earlierID, Target: work, Stage: "work", Result: "complete"}}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	// Another agent on the host finishes its own task in two commits, both naming it.
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateInProgress, laterID)
	var laterCommits []string
	for _, step := range []string{"host work", "host follow-up"} {
		if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte(step+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "host.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", step, "-m", "Coop-Task: "+laterID)
		laterCommits = append(laterCommits, loopProcessGit(t, suite, "rev-parse", "HEAD"))
	}
	doneCtx, doneCancel := context.WithTimeout(context.Background(), loopReviewBudget(1))
	done := procharness.Run(doneCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"tasks", "done", laterID},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
	})
	doneCancel()
	waiting := "A final review is still waiting on task " + earlierID + ", which was committed earlier. " +
		"If that review reopens " + earlierID + ", the fix is a new commit on top or closing it again without a new commit, never a rewrite of history."
	said := strings.Join(strings.Fields(visibleProcessText(done.Stdout+done.Stderr)), " ")
	if done.Err != nil || done.ExitCode != 0 || !strings.Contains(said, "Completed task:") || !strings.Contains(said, waiting) {
		t.Fatalf("close while a review waits on an earlier task = exit %d err %v\nstdout:\n%s\nstderr:\n%s", done.ExitCode, done.Err, done.Stdout, done.Stderr)
	}
	log, err := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, laterID, "log.md"))
	if err != nil || !strings.Contains(string(log), "Closed with 2 commits carrying its Coop-Task trailer (") ||
		!strings.Contains(string(log), waiting+" A later review cannot reopen this task.") {
		t.Fatalf("closed task log = %q, %v", log, err)
	}

	attempts := []loopProcessAttempt{
		{TaskID: earlierID, Target: signoff, Stage: "signoff", Result: "reopen"},
		{TaskID: earlierID, Target: work, Stage: "work", Result: "verify-only"},
		{TaskID: earlierID, Target: signoff, Stage: "signoff", Result: "pass"},
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: earlierID, Attempts: attempts},
	})
	second := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	output := visibleProcessText(second.Stdout + second.Stderr)
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(output, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(output, "All tasks passed final review") {
		t.Fatalf("review after the later close = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	// The closed task is fine as it is, so the loop's start does not name it.
	if strings.Contains(output, "more than one commit") || strings.Contains(output, laterID) {
		t.Fatalf("the loop named the closed task:\n%s", output)
	}
	if starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(starts) != len(attempts) {
		t.Fatalf("the settling run started %d agents, want the review, the rework and the review again", len(starts))
	}
	for _, id := range []string{earlierID, laterID} {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
			t.Fatalf("task %s did not finish done", id)
		}
	}
	entries, err := os.ReadDir(processLeaseAuthorityRoot(suite.layout))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pending-review.json") {
			t.Fatalf("pending review record %s survived the reviewed run", entry.Name())
		}
	}
	// The rework rewrote nothing: both of the later task's commits are still in the branch.
	if got := taskpkg.CommitsForTask(suite.layout.Repo, "HEAD", laterID); len(got) != 2 {
		t.Fatalf("the later task's commits = %v, want its two", got)
	}
	if got := taskpkg.CommitsForTask(suite.layout.Repo, "HEAD", earlierID); len(got) != 1 {
		t.Fatalf("the reviewed task's commits = %v, want one", got)
	}
	for _, commit := range laterCommits {
		loopProcessGit(t, suite, "merge-base", "--is-ancestor", commit, "HEAD")
	}
}

// The 2026-11-05 emisar incident: a review subject left 99_done/ without host review authority,
// and every later `coop loop` stopped on "left the archive without host review authority" until
// its record was deleted by hand. The next loop now names the task, returns it to the queue, works
// and reviews it again, and still resumes the review of the subject that stayed archived.
func TestProviderScriptedLoopPendingReviewDropsASubjectThatLeftTheArchive(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	keptID, leftID := "a-stays-archived", "b-leaves-the-archive"
	seedLoopProcessTask(t, suite.layout.Repo, keptID)
	seedLoopProcessTask(t, suite.layout.Repo, leftID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	// The kept task needs no source change, so only the leaving task writes the fixture's file, and
	// its bound commit stays HEAD for the informed resume below.
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: keptID, Attempts: []loopProcessAttempt{
			{TaskID: keptID, Target: work, Stage: "work", Result: "decision-complete"},
			{TaskID: leftID, Target: work, Stage: "work", Result: "complete"},
		}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "2", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending for 2 accepted tasks") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	// Leave the archive as a review's restore leaves it: in progress, with no review authority.
	if err := os.Rename(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, leftID),
		filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, leftID)); err != nil {
		t.Fatal(err)
	}

	attempts := []loopProcessAttempt{
		{TaskID: keptID, Target: signoff, Stage: "signoff", Result: "pass"},
		{TaskID: leftID, Target: work, Stage: "work", Result: "repair-binding"},
		{TaskID: leftID, Target: signoff, Stage: "signoff", Result: "pass"},
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: keptID, Attempts: attempts},
	})
	second := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
	output := visibleProcessText(second.Stdout + second.Stderr)
	if second.Err != nil || second.ExitCode != 0 ||
		!strings.Contains(output, "Final review could not resume for 1 task") || !strings.Contains(output, "Task: "+leftID) ||
		!strings.Contains(output, "Resuming final review for 1 task completed in an earlier loop") ||
		!strings.Contains(output, "All tasks passed final review") {
		t.Fatalf("restart after a subject left the archive = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	for _, id := range []string{keptID, leftID} {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
			t.Fatalf("task %s did not finish reviewed", id)
		}
	}
	log, err := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, leftID, "log.md"))
	if err != nil || !strings.Contains(string(log), "final review could not resume") {
		t.Fatalf("returned task log = %q, %v", log, err)
	}
	entries, err := os.ReadDir(processLeaseAuthorityRoot(suite.layout))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pending-review.json") {
			t.Fatalf("pending review record %s survived the reviewed run", entry.Name())
		}
	}
}

// Someone moved a todo task to done by hand while a --review-only pass's final review ran. A review
// box mounts the queue read-only, so the move came from outside the loop. The review keeps its passed
// result for the task it covered, the moved task goes back to in progress with its notes kept and a
// log note that says what happened, and `coop tasks done` closes it after that. Before 2026-11-28 the
// run failed (exit 1), the review stayed pending, and the note blamed "this provider iteration".
func TestProviderScriptedLoopPendingReviewKeepsItsResultWhenATaskIsMovedOutside(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	taskID, movedID := "a-reviewed", "b-moved-by-hand"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	seedLoopProcessTask(t, suite.layout.Repo, movedID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{TaskID: taskID, Target: work, Stage: "work", Result: "complete"}}},
	})
	firstCtx, firstCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	first := procharness.Run(firstCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	firstCancel()
	if first.Err != nil || first.ExitCode != 0 || !strings.Contains(first.Stderr, "Final review remains pending") {
		t.Fatalf("bounded first process = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}

	root := filepath.Join(suite.layout.Repo, tasksRoot)
	const notes = "drafted the outline by hand"
	state := "# State\n\n**Status:** in progress\n**Done so far:** " + notes + "\n**Next action:** finish section two\n**Traps:** none\n"
	if err := os.WriteFile(filepath.Join(root, stateTodo, movedID, "state.md"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass-gated"}}},
	})
	process, err := procharness.Start(procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--review-only", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
	if err := os.Rename(filepath.Join(root, stateTodo, movedID), filepath.Join(root, stateDone, movedID)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(1))
	second := process.Wait(ctx)
	cancel()
	output := visibleProcessText(second.Stdout + second.Stderr)
	if second.Err != nil || second.ExitCode != 0 || !strings.Contains(output, "✓ Final review passed") ||
		!strings.Contains(output, movedID+" was moved to done by a process outside this loop while the review ran") {
		t.Fatalf("review-only with a task moved by hand = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	for _, never := range []string{"Could not complete the final review", "unleased", "this iteration"} {
		if strings.Contains(output, never) {
			t.Fatalf("review-only with a task moved by hand says %q:\n%s", never, output)
		}
	}
	if !pathExists(filepath.Join(root, stateDone, taskID)) {
		t.Fatal("the reviewed task did not stay archived")
	}
	if !pathExists(filepath.Join(root, stateInProgress, movedID)) || pathExists(filepath.Join(root, stateDone, movedID)) {
		t.Fatal("the task moved by hand was not returned to in progress")
	}
	if kept, err := os.ReadFile(filepath.Join(root, stateInProgress, movedID, "state.md")); err != nil || !strings.Contains(string(kept), "**Done so far:** "+notes) {
		t.Fatalf("the moved task's state.md lost its notes: %q, %v", kept, err)
	}
	log, err := os.ReadFile(filepath.Join(root, stateInProgress, movedID, "log.md"))
	if err != nil || !strings.Contains(string(log), "a process outside this loop moved this task to done") || strings.Contains(string(log), "provider iteration") {
		t.Fatalf("the moved task's log.md = %q, %v; want a note naming a process outside the loop", log, err)
	}

	suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: taskID}})
	thirdCtx, thirdCancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	third := procharness.Run(thirdCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", work, "--review-only", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	thirdCancel()
	if third.Err != nil || third.ExitCode != 0 || third.Stderr != "No final review is pending.\n" {
		t.Fatalf("review-only after the kept review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
	}

	doneCtx, doneCancel := context.WithTimeout(context.Background(), loopReviewBudget(1))
	closed := procharness.Run(doneCtx, procharness.Command{
		Path: suite.coopBin, Args: []string{"tasks", "done", movedID},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	doneCancel()
	if closed.Err != nil || closed.ExitCode != 0 || !pathExists(filepath.Join(root, stateDone, movedID)) {
		t.Fatalf("coop tasks done for the moved task = exit %d err %v\nstdout:\n%s\nstderr:\n%s", closed.ExitCode, closed.Err, closed.Stdout, closed.Stderr)
	}
}
