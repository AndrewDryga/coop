//go:build providere2e

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/loop"
	taskpkg "github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

// These scenarios import a cohort of completed tasks whose final review does not fit one prompt
// beside a long project prompt, so a review stage runs in parts. The fixture answers each part, logs
// how the stage was split, and refuses a prompt a Linux box would refuse.

const (
	reviewPartsCohortSize = 24
	// Project prompt sizes that put the cohort's one prompt more than 10 KB over the bound, so the
	// stage takes two or three parts, while a prompt for one task stays under it.
	reviewPartsSignoffPad = 74 << 10
	reviewPartsVerifyPad  = 80 << 10
	// A box refuses a program argument of this many bytes or more.
	reviewPartsArgumentLimit = 131072
)

// A round whose prompt does not fit runs in parts. The first part's reviewer reopens a task of a
// later part, and Coop refuses that receipt; the correction reopens the part's own task. The other
// parts accept theirs, the reopened task is worked after the last part, and round 2 reviews it alone.
func TestProviderScriptedLoopFinalReviewRunsInParts(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, reviewPartsSignoffPad, "", 0, 3)
	attempts := []loopProcessAttempt{
		{TaskID: last, Target: signoff, Stage: "signoff", Result: "reopen-outside-part"},
		{TaskID: first, Target: signoff, Stage: "signoff", Result: "reopen-parts"},
		{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
		{TaskID: first, Target: work, Stage: "work", Result: "verify-only"},
		{TaskID: first, Target: signoff, Stage: "signoff", Result: "pass-parts"},
	}
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: first, Attempts: attempts},
	})
	result := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "All tasks passed final review") {
		t.Fatalf("review in parts = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	logs := takeReviewPartLogs(t, suite)
	if len(logs) < 4 || logs[1].kind != "correction" || !slices.Equal(logs[1].ids, logs[0].ids) ||
		!slices.Equal(logs[len(logs)-1].ids, []string{first}) {
		t.Fatalf("review parts = %+v, want part 1, its correction, the later parts, then round 2 for %s", logs, first)
	}
	parts := reviewStageParts(t, logs[:len(logs)-1], "signoff", ids, 2)
	assertReviewPartBanners(t, output, "Final review · Round 1 of 3 · Part", len(parts))
	if !strings.Contains(output, "Final review · Round 2 of 3") || strings.Contains(output, "Round 2 of 3 · Part") {
		t.Fatalf("round 2 banner is missing or names parts:\n%s", output)
	}
	// Every part of round 1 ran before the reopened task was worked.
	want := append(slices.Repeat([]string{"signoff-model"}, len(parts)+1), "work-model", "signoff-model")
	if models := reviewPartsModels(t, suite); !slices.Equal(models, want) {
		t.Fatalf("provider order = %v, want %v", models, want)
	}
	for _, id := range ids {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
			t.Fatalf("task %s is not archived after the accepted review", id)
		}
	}
	if reopenedByReview(t, suite, last) {
		t.Fatalf("task %s was reopened by the reviewer of another part", last)
	}
	if !reopenedByReview(t, suite, first) {
		t.Fatalf("task %s has no reopen record from its own part", first)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the accepted review: %v", records)
	}
}

// A run stopped between the parts of a round, by Ctrl-C or by a kill, leaves the round started. The
// next run finishes its remaining parts first, then works what the earlier part reopened, and reviews
// that in round 2. Worked first, the task would be reviewed again within round 1, a round the cap
// never counts.
func TestProviderScriptedLoopFinalReviewStoppedBetweenPartsFinishesTheRound(t *testing.T) {
	for _, stop := range []string{"ctrl-c", "kill"} {
		t.Run(stop, func(t *testing.T) {
			suite := newDirectProcessSuite(t)
			resetLoopProcessRepo(t, suite)
			t.Cleanup(func() { logLoopProcessFailure(t, suite) })

			ids := seedReviewPartsCohort(t, suite)
			first, last := ids[0], ids[len(ids)-1]
			work := loopRecoveryTarget("claude", "work-model", "work")
			signoff := loopRecoveryTarget("claude", "signoff-model", "work")
			writeReviewPartsConfig(t, suite.layout.Repo, signoff, reviewPartsSignoffPad, "", 0, 3)
			attempts := []loopProcessAttempt{{TaskID: first, Target: signoff, Stage: "signoff", Result: "reopen-parts-gated"}}
			if stop == "kill" {
				attempts = []loopProcessAttempt{
					{TaskID: first, Target: signoff, Stage: "signoff", Result: "reopen-parts"},
					{TaskID: last, Target: signoff, Stage: "signoff", Result: "wait"},
				}
			}
			suite.reset(t, loopProcessScenario{
				Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
				Loop: loopProcessPlan{TaskID: first, Attempts: attempts},
			})
			process, err := procharness.Start(terminalLoopCommand(t, reviewPartsCommand(suite, work, ids)))
			if err != nil {
				t.Fatal(err)
			}
			defer process.Cleanup()
			awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
			coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
			if stop == "ctrl-c" {
				// The stop lands while part 1 runs: its verdict is applied, and no later part starts.
				if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+first), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := syscall.Kill(coopPID, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), reviewPartsBudget)
			stopped := process.Wait(ctx)
			cancel()
			terminateOrphanedProviders(t, readProcessTrace(t, suite.layout.Trace))
			if stop == "ctrl-c" && (stopped.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(stopped.Stdout+stopped.Stderr, "Final review remains pending")) ||
				stop == "kill" && stopped.ExitCode == 0 {
				t.Fatalf("stopped review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", stopped.ExitCode, stopped.Err, stopped.Stdout, stopped.Stderr)
			}
			logs := takeReviewPartLogs(t, suite)
			if len(logs) == 0 || !slices.Contains(logs[0].ids, first) || slices.Contains(logs[0].ids, last) {
				t.Fatalf("stopped review parts = %+v, want part 1 with %s and without %s", logs, first, last)
			}
			reviewed := logs[0].ids
			if pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, first)) {
				t.Fatalf("part 1 did not reopen %s before the stop", first)
			}

			suite.reset(t, loopProcessScenario{
				Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
				Loop: loopProcessPlan{TaskID: first, Attempts: []loopProcessAttempt{
					{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
					{TaskID: first, Target: work, Stage: "work", Result: "verify-only"},
					{TaskID: first, Target: signoff, Stage: "signoff", Result: "pass-parts"},
				}},
			})
			result := runReviewParts(t, suite, loopReviewCommand(suite, work))
			output := result.Stdout + result.Stderr
			if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "All tasks passed final review") {
				t.Fatalf("resumed review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
			}
			logs = takeReviewPartLogs(t, suite)
			if len(logs) < 2 || !slices.Equal(logs[len(logs)-1].ids, []string{first}) {
				t.Fatalf("resumed review parts = %+v, want the rest of round 1, then round 2 for %s", logs, first)
			}
			parts := reviewStageParts(t, logs[:len(logs)-1], "signoff", withoutIDs(ids, reviewed), 1)
			assertReviewPartBanners(t, output, "Final review · Round 1 of 3 · Remaining part", len(parts))
			want := append(slices.Repeat([]string{"signoff-model"}, len(parts)), "work-model", "signoff-model")
			if models := reviewPartsModels(t, suite); !slices.Equal(models, want) {
				t.Fatalf("resumed provider order = %v, want the rest of round 1, the rework, then round 2: %v", models, want)
			}
			round1, round2 := strings.Index(output, "Final review · Round 1 of 3"), strings.Index(output, "Final review · Round 2 of 3")
			if round1 < 0 || round2 < round1 || strings.Contains(output, "Round 3 of 3") {
				t.Fatalf("resumed review did not finish round 1 before round 2:\n%s", output)
			}
			if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
				t.Fatalf("pending review records left after the resumed review: %v", records)
			}
		})
	}
}

// The round cap counts a round once, after its last part, and parks what every part reopened.
func TestProviderScriptedLoopFinalReviewInPartsCountsOneRound(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, reviewPartsSignoffPad, "", 0, 1)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: first, Attempts: []loopProcessAttempt{
			{TaskID: first, Target: signoff, Stage: "signoff", Result: "reopen-parts"},
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "reopen-parts"},
		}},
	})
	result := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 3 || !strings.Contains(output, "Review limit reached") {
		t.Fatalf("capped review in parts = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	parts := reviewStageParts(t, takeReviewPartLogs(t, suite), "signoff", ids, 2)
	assertReviewPartBanners(t, output, "Final review · Round 1 of 1 · Part", len(parts))
	if models := reviewPartsModels(t, suite); !slices.Equal(models, slices.Repeat([]string{"signoff-model"}, len(parts))) {
		t.Fatalf("provider order = %v, want the %d parts of round 1 only", models, len(parts))
	}
	for _, id := range []string{first, last} {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, id, "decision.md")) {
			t.Fatalf("task %s reopened in round 1 is not parked for a decision", id)
		}
	}
	for _, id := range ids[1 : len(ids)-1] {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
			t.Fatalf("accepted task %s left the archive", id)
		}
	}
}

// A part that fails stops the round. What the earlier parts accepted stays accepted; the next run
// reviews only the rest, in the same round.
func TestProviderScriptedLoopFinalReviewPartFailureKeepsEarlierParts(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, reviewPartsSignoffPad, "", 0, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: first, Attempts: []loopProcessAttempt{
			{TaskID: first, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "authentication"},
		}},
	})
	failed := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	if failed.Err != nil || failed.ExitCode != 1 || !strings.Contains(failed.Stdout+failed.Stderr, "Could not complete the final review") {
		t.Fatalf("failed part = exit %d err %v\nstdout:\n%s\nstderr:\n%s", failed.ExitCode, failed.Err, failed.Stdout, failed.Stderr)
	}
	logs := takeReviewPartLogs(t, suite)
	if len(logs) != 1 || !slices.Contains(logs[0].ids, first) || slices.Contains(logs[0].ids, last) {
		t.Fatalf("parts before the failure = %+v, want part 1 only", logs)
	}
	accepted := logs[0].ids
	if records := pendingReviewRecordFiles(t, suite); len(records) != len(ids)-len(accepted) {
		t.Fatalf("pending review records after the failed part = %d, want %d: the accepted part 1 is settled", len(records), len(ids)-len(accepted))
	}

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
		}},
	})
	result := runReviewParts(t, suite, loopReviewCommand(suite, work))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "Final review · Round 1 of 3") ||
		!strings.Contains(output, "All tasks passed final review") {
		t.Fatalf("review after the failed part = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	reviewStageParts(t, takeReviewPartLogs(t, suite), "signoff", withoutIDs(ids, accepted), 1)
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the review: %v", records)
	}
}

// Final verification splits the same way: each part checks its own tasks. The task the first part
// reopens is worked only after the later parts ran, and reviewed again in one more round.
func TestProviderScriptedLoopFinalVerificationRunsInParts(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, reviewPartsVerifyPad, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "reopen-parts"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "pass-parts"},
			{TaskID: first, Target: work, Stage: "work", Result: "verify-only"},
			{TaskID: first, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "pass-parts"},
		}},
	})
	result := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "Final review · Round 2 of 3") || strings.Contains(output, "Round 3 of 3") {
		t.Fatalf("verification in parts = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	logs := takeReviewPartLogs(t, suite)
	var verifyLogs []reviewPartLog
	for _, entry := range logs {
		if entry.stage == "verify" {
			verifyLogs = append(verifyLogs, entry)
		}
	}
	if len(verifyLogs) < 3 || !slices.Equal(verifyLogs[len(verifyLogs)-1].ids, []string{first}) {
		t.Fatalf("verification parts = %+v, want the parts of the first verification, then one for %s", logs, first)
	}
	parts := reviewStageParts(t, verifyLogs[:len(verifyLogs)-1], "verify", ids, 2)
	assertReviewPartBanners(t, output, "Verification · Part", len(parts))
	// Every part of the first verification ran before the reopened task was worked.
	want := append([]string{"signoff-model"}, slices.Repeat([]string{"verify-model"}, len(parts))...)
	want = append(want, "work-model", "signoff-model", "verify-model")
	if models := reviewPartsModels(t, suite); !slices.Equal(models, want) {
		t.Fatalf("provider order = %v, want %v", models, want)
	}
	if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, first)) || !reopenedByReview(t, suite, first) || reopenedByReview(t, suite, last) {
		t.Fatalf("task %s was not reopened by its verification part and closed again, or %s was reopened", first, last)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the verification: %v", records)
	}
}

// A verification part that fails after an earlier part reopened a task still counts that round: the
// task is worked in round 2. A completion another session landed during the verification joins
// round 2 instead of starting the count again at round 1. The failed part's tasks stay pending and
// are verified with the rest, so the run ends verified.
func TestProviderScriptedLoopFinalVerificationPartFailureKeepsTheRoundCount(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	hostID := "host-completion-during-verification"
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, reviewPartsVerifyPad, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "reopen-parts-gated"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "authentication"},
			{TaskID: first, Target: work, Stage: "work", Result: "verify-only"},
			{TaskID: first, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "pass-parts"},
		}},
	})
	process, err := procharness.Start(reviewPartsCommand(suite, work, ids))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready") // verification part 1 waits
	completeHostTask(t, suite, hostID)
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+first), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewPartsBudget)
	result := process.Wait(ctx)
	cancel()
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "The final checks could not run") {
		t.Fatalf("failed verification part = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	if strings.Count(output, "Final review · Round 1 of 3") != 1 || !strings.Contains(output, "Final review · Round 2 of 3") || strings.Contains(output, "Round 3 of 3") {
		t.Fatalf("the task the verification reopened was not reviewed in round 2, once:\n%s", output)
	}
	for _, id := range append(slices.Clone(ids), hostID) {
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
			t.Fatalf("task %s is not archived after the verification", id)
		}
	}
	if !reopenedByReview(t, suite, first) {
		t.Fatalf("task %s has no reopen record from its verification part", first)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the verification: %v", records)
	}
}

// A verification part that fails after an earlier part accepted its tasks leaves the work
// unverified: only a stage whose every part was accepted clears a failure. The accepted part's tasks
// are settled, and the failed part's tasks still wait for their verification.
func TestProviderScriptedLoopFinalVerificationPartFailureLeavesTheWorkUnverified(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, reviewPartsVerifyPad, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "pass-parts"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "authentication"},
		}},
	})
	result := runReviewParts(t, suite, reviewPartsCommand(suite, work, ids))
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 1 || !strings.Contains(output, "The final checks could not run") ||
		!strings.Contains(output, "Final verification failed") || !strings.Contains(output, "completed work is unverified") {
		t.Fatalf("verification failed after an accepted part = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	var accepted []string
	for _, entry := range takeReviewPartLogs(t, suite) {
		if entry.stage == "verify" {
			accepted = entry.ids
			break
		}
	}
	if len(accepted) == 0 || slices.Contains(accepted, last) {
		t.Fatalf("first verification part = %v, want a part without %s", accepted, last)
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != len(ids)-len(accepted) {
		t.Fatalf("pending review records after the failed part = %d, want %d: the accepted part is settled", len(records), len(ids)-len(accepted))
	}
}

// Tasks whose accepted commits changed while a verification part ran go back to their signoff
// before the later parts run: a signoff reviews them again, then the verification checks them. Here
// the last task's commit, HEAD, is amended, which ends every task's review window, so every task
// goes back, part 1's too. The change lands with another session's completion, as a read-only
// review accepts no other change.
func TestProviderScriptedLoopFinalVerificationReturnsAChangedTaskBeforeLaterParts(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	ids := seedReviewPartsCohort(t, suite)
	first, last := ids[0], ids[len(ids)-1]
	hostID := "host-completion-during-verification"
	seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	verify := loopRecoveryTarget("claude", "verify-model", "work")
	writeReviewPartsConfig(t, suite.layout.Repo, signoff, 0, verify, reviewPartsVerifyPad, 3)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: last, Attempts: []loopProcessAttempt{
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: first, Target: verify, Stage: "verify", Result: "pass-parts-gated"},
			{TaskID: last, Target: signoff, Stage: "signoff", Result: "pass-parts"},
			{TaskID: last, Target: verify, Stage: "verify", Result: "pass-parts"},
		}},
	})
	process, err := procharness.Start(reviewPartsCommand(suite, work, ids))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready") // verification part 1 waits
	// The last task's commit is HEAD: change one of its files in it.
	changed := filepath.Join("cohort", fmt.Sprintf("task-%02d", len(ids)), strings.Repeat("a-deep-directory/", 8), "changed-file-1.txt")
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, changed), []byte("changed after signoff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", changed)
	loopProcessGit(t, suite, "commit", "-q", "--amend", "--no-edit")
	completeHostTask(t, suite, hostID)
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+first), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewPartsBudget)
	result := process.Wait(ctx)
	cancel()
	output := result.Stdout + result.Stderr
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, fmt.Sprintf("%d accepted tasks changed after review. Reviewing again before finishing.", len(ids))) ||
		strings.Contains(output, "The final checks could not run") {
		t.Fatalf("changed task during verification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	// No verifier started between verification part 1 and the second signoff.
	if models := reviewPartsModels(t, suite); len(models) < 3 || !slices.Equal(models[:3], []string{"signoff-model", "verify-model", "signoff-model"}) {
		t.Fatalf("provider order = %v, want the signoff, verification part 1, then the signoff again", models)
	}
	logs := takeReviewPartLogs(t, suite)
	every := append([]string{hostID}, ids...)
	if len(logs) < 4 || logs[0].stage != "signoff" || logs[1].stage != "verify" || slices.Contains(logs[1].ids, last) ||
		logs[2].stage != "signoff" || !slices.Equal(logs[2].ids, every) {
		t.Fatalf("review parts = %+v, want the signoff, verification part 1, then a signoff of every task", logs)
	}
	reviewStageParts(t, logs[3:], "verify", every, 2)
	for _, entry := range logs[3:] {
		if entry.stage != "verify" {
			t.Fatalf("review parts after the second signoff = %+v, want only the verification", logs[3:])
		}
	}
	if records := pendingReviewRecordFiles(t, suite); len(records) != 0 {
		t.Fatalf("pending review records left after the verification: %v", records)
	}
}

// completeHostTask lands a commit for the blocked task id and closes it from the host, as another
// session would while the loop reviews.
func completeHostTask(t *testing.T, suite *directProcessSuite, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, id+".txt"), []byte("another session's work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", id+".txt")
	loopProcessGit(t, suite, "commit", "-q", "-m", "Host work", "-m", "Coop-Task: "+id)
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	defer cancel()
	done := procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: []string{"tasks", "done", id},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
	})
	if done.Err != nil || done.ExitCode != 0 {
		t.Fatalf("host completion of %s = exit %d err %v\nstderr:\n%s", id, done.ExitCode, done.Err, done.Stderr)
	}
}

// reviewPartsBudget is the hang guard for one run of a parts scenario: a stage of up to three
// parts, a format correction, a rework and a second round.
var reviewPartsBudget = loopReviewBudget(12)

func runReviewParts(t *testing.T, suite *directProcessSuite, command procharness.Command) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), reviewPartsBudget)
	defer cancel()
	return procharness.Run(ctx, command)
}

func reviewPartsCommand(suite *directProcessSuite, work string, ids []string) procharness.Command {
	command := loopReviewCommand(suite, work)
	for _, id := range ids {
		command.Args = append(command.Args, "--review-task", id)
	}
	return command
}

// seedReviewPartsCohort archives reviewPartsCohortSize completed tasks, each bound to one commit
// whose subject and six file paths fill their review entry, and returns their IDs in order. The
// fixture's work file is committed first: a verify-only rework checks it.
func seedReviewPartsCohort(t *testing.T, suite *directProcessSuite) []string {
	t.Helper()
	repo := suite.layout.Repo
	if err := os.WriteFile(filepath.Join(repo, "loop-claude.txt"), []byte("completed by claude\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "add", "loop-claude.txt")
	loopProcessGit(t, suite, "commit", "-qm", "Add the fixture work file")
	t.Setenv(taskpkg.TestLeaseAuthorityRootEnv,
		filepath.Join(suite.layout.Home, ".local", "state", "coop", "task-leases", taskpkg.LeaseAuthorityVersion))
	root := filepath.Join(repo, tasksRoot)
	ids := make([]string, reviewPartsCohortSize)
	for i := range ids {
		id := fmt.Sprintf("review-part-%02d-%send", i+1, strings.Repeat("long-task-name-", 7))
		seedLoopProcessTask(t, repo, id)
		files := []string{"add", "--"}
		for j := 1; j <= 6; j++ {
			file := filepath.Join("cohort", fmt.Sprintf("task-%02d", i+1), strings.Repeat("a-deep-directory/", 8), fmt.Sprintf("changed-file-%d.txt", j))
			if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(file)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, file), []byte(id+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
		loopProcessGit(t, suite, files...)
		loopProcessGit(t, suite, "commit", "-qm", fmt.Sprintf("Change task %02d %s\n\nCoop-Task: %s", i+1, strings.Repeat("with a long commit subject ", 8), id))
		item, ok, err := taskpkg.CurrentTask(root, id)
		if err != nil || !ok {
			t.Fatalf("current cohort task = %+v, %v, %v", item, ok, err)
		}
		if err := taskpkg.CompleteTrustedTask(repo, root, item); err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	return ids
}

// writeReviewPartsConfig writes loop.yaml with project prompts of about pad bytes. Each names every
// task of the range through {loop.tasks}, so each part's prompt names the fixture's task.
func writeReviewPartsConfig(t *testing.T, repo, signoff string, signoffPad int, verify string, verifyPad, rounds int) {
	t.Helper()
	prompt := func(marker string, pad int) string {
		var b strings.Builder
		b.WriteString("    " + marker + " {loop.tasks}\n")
		for i := 1; b.Len() < pad; i++ {
			fmt.Fprintf(&b, "    Project check %04d: confirm the change keeps its documented behavior in every supported configuration.\n", i)
		}
		return b.String()
	}
	var body strings.Builder
	body.WriteString("preflight:\n  enabled: false\n")
	fmt.Fprintf(&body, "signoff:\n  agent:\n    - %s\n  rounds: %d\n  prompt: |\n%s", signoff, rounds, prompt("FIXTURE SIGNOFF", signoffPad))
	if verify != "" {
		fmt.Fprintf(&body, "verify:\n  enabled: true\n  agent:\n    - %s\n  prompt: |\n%s", verify, prompt("FIXTURE VERIFY", verifyPad))
	}
	body.WriteString("mcp: false\n")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// reviewPartLog is one review prompt the fixture answered: its stage, whether it was a review or a
// format correction, its size, and the subjects its response format names.
type reviewPartLog struct {
	stage, kind string
	size        int
	ids         []string
}

// takeReviewPartLogs reads the prompts the fixture answered since the last call, and empties the log.
func takeReviewPartLogs(t *testing.T, suite *directProcessSuite) []reviewPartLog {
	t.Helper()
	path := filepath.Join(suite.layout.State, "loop-review-parts")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var logs []reviewPartLog
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("review parts log line %q", line)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, reviewPartLog{stage: fields[0], kind: fields[1], size: size, ids: strings.Split(fields[3], ",")})
	}
	t.Logf("review parts: %+v", logs)
	return logs
}

// reviewStageParts is the subjects of each part of one review stage, from its review prompts (not
// its format corrections). Together, in order, they must be want: every subject in exactly one part,
// parts of consecutive subjects. Each prompt must fit a box, and there must be atLeast parts: a
// review that resumes after a stop may fit what is left in one.
func reviewStageParts(t *testing.T, logs []reviewPartLog, stage string, want []string, atLeast int) [][]string {
	t.Helper()
	var parts [][]string
	var got []string
	for _, entry := range logs {
		if entry.stage != stage || entry.kind != "review" {
			continue
		}
		if entry.size >= reviewPartsArgumentLimit {
			t.Fatalf("%s part prompt is %d bytes, which a box refuses", stage, entry.size)
		}
		parts = append(parts, entry.ids)
		got = append(got, entry.ids...)
	}
	if len(parts) < atLeast || !slices.Equal(got, want) {
		t.Fatalf("%s parts = %v, want %d or more parts that cover %v in order, once each", stage, parts, atLeast, want)
	}
	return parts
}

// assertReviewPartBanners checks that each of count parts has its banner: the stage's title and its
// part label, then the part's number.
func assertReviewPartBanners(t *testing.T, output, label string, count int) {
	t.Helper()
	if count < 2 {
		return // a lone part's banner has no part label
	}
	for part := 1; part <= count; part++ {
		if banner := fmt.Sprintf("%s %d of %d", label, part, count); !strings.Contains(output, banner) {
			t.Fatalf("output is missing %q:\n%s", banner, output)
		}
	}
}

func reviewPartsModels(t *testing.T, suite *directProcessSuite) []string {
	t.Helper()
	var models []string
	for _, start := range processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start") {
		models = append(models, processEnvironmentValue(start.Environment, "ANTHROPIC_MODEL"))
	}
	return models
}

// reopenedByReview reports whether a review reopened the task: the host records the finding in its log.
func reopenedByReview(t *testing.T, suite *directProcessSuite, id string) bool {
	t.Helper()
	for _, state := range []string{stateTodo, stateInProgress, stateBlocked, stateDone} {
		data, err := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, state, id, "log.md"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(data), "BEGIN UNTRUSTED REVIEW EVIDENCE")
	}
	t.Fatalf("task %s is in no queue state", id)
	return false
}

func pendingReviewRecordFiles(t *testing.T, suite *directProcessSuite) []string {
	t.Helper()
	entries, err := os.ReadDir(processLeaseAuthorityRoot(suite.layout))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var records []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pending-review.json") {
			records = append(records, entry.Name())
		}
	}
	return records
}

func withoutIDs(ids, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(drop, id) })
}
