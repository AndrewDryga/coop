//go:build providere2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestProviderScriptedLoopReservedReviewProcess(t *testing.T) {
	suite := newDirectProcessSuite(t)

	for _, tc := range []struct {
		name          string
		args          []string
		verifyReopen  bool
		betweenReopen bool
	}{
		{name: "signoff rework"},
		{name: "unreached task limit", args: []string{"--max-tasks", "2"}},
		{name: "verification rework", verifyReopen: true},
		{name: "between audit reopens repair", betweenReopen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetLoopProcessRepo(t, suite)
			t.Cleanup(func() { logLoopProcessFailure(t, suite) })

			taskID := "reserved-review-completed"
			reservedID := "reserved-review-owned"
			seedLoopProcessTask(t, suite.layout.Repo, taskID)
			seedLoopProcessTask(t, suite.layout.Repo, reservedID)
			filesBefore := leaseScriptedReservedTask(t, suite, reservedID)

			work := loopRecoveryTarget("claude", "work-model", "personal")
			signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
			verify := loopRecoveryTarget("grok", "verify-model", "work")
			between := loopRecoveryTarget("codex", "between-model", "work")
			var betweenTargets []string
			if tc.betweenReopen {
				betweenTargets = []string{between}
			}
			writeLoopReviewConfig(t, suite.layout.Repo, betweenTargets, []string{signoff}, []string{verify}, 3)
			attempts := []loopProcessAttempt{
				{TaskID: taskID, Target: work, Stage: "work", Result: "complete"},
				{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "reopen"},
				{TaskID: taskID, Target: work, Stage: "work", Result: "repair-review-binding"},
				{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
				{TaskID: taskID, Target: verify, Stage: "verify", Result: "pass"},
			}
			if tc.verifyReopen {
				attempts = append(attempts[:1],
					loopProcessAttempt{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
					loopProcessAttempt{TaskID: taskID, Target: verify, Stage: "verify", Result: "reopen"},
					loopProcessAttempt{TaskID: taskID, Target: work, Stage: "work", Result: "repair-review-binding"},
					loopProcessAttempt{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
					loopProcessAttempt{TaskID: taskID, Target: verify, Stage: "verify", Result: "pass"})
			}
			if tc.betweenReopen {
				attempts = []loopProcessAttempt{
					{TaskID: taskID, Target: work, Stage: "work", Result: "complete"},
					{TaskID: taskID, Target: between, Stage: "between", Result: "pass"},
					{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "reopen"},
					{TaskID: taskID, Target: work, Stage: "work", Result: "repair-review-binding"},
					{TaskID: taskID, Target: between, Stage: "between", Result: "reopen"},
					{TaskID: taskID, Target: work, Stage: "work", Result: "repair-review-binding"},
					{TaskID: taskID, Target: between, Stage: "between", Result: "pass"},
					{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
					{TaskID: taskID, Target: verify, Stage: "verify", Result: "pass"},
				}
			}
			suite.reset(t, loopRecoveryScenario(taskID, attempts))
			command := loopReviewCommand(suite, work)
			command.Args = append(command.Args, tc.args...)
			ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
			defer cancel()
			result := procharness.Run(ctx, command)
			output := result.Stdout + result.Stderr
			if result.Err != nil || result.ExitCode != 0 || !strings.Contains(output, "Final review passed") || strings.Contains(output, "All tasks passed") {
				t.Fatalf("reserved-task final review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
			}
			if !strings.Contains(output, reservedID) {
				t.Fatalf("final review did not name the reserved task %q:\n%s", reservedID, output)
			}
			if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
				pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
				t.Fatal("the repaired task did not remain done after final review")
			}
			records := readLoopStageRecords(t, suite)
			if len(records) != len(attempts) {
				t.Fatalf("reserved-task final review telemetry = %#v", records)
			}
			for i, attempt := range attempts {
				if records[i].Stage != attempt.Stage || (attempt.Result == "reopen" && records[i].Reopened != 1) {
					t.Fatalf("attempt %d did not follow the scripted review/rework: %#v", i, records[i])
				}
			}
			trace := readProcessTrace(t, suite.layout.Trace)
			assertLoopReviewContracts(t, suite, trace, taskID, attempts)
			assertScriptedReservedTaskUnchanged(t, suite, reservedID, filesBefore)
			assertProcessTraceGone(t, trace)
		})
	}

	t.Run("no completed work still exits without launching a reviewer", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })

		reservedID := "reserved-review-only-task"
		seedLoopProcessTask(t, suite.layout.Repo, reservedID)
		filesBefore := leaseScriptedReservedTask(t, suite, reservedID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{signoff}, nil, 3)
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "claude", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: reservedID},
		})
		result := runLoopReview(t, suite, work, loopReviewBudget(1))
		if result.Err != nil || result.ExitCode != 1 {
			t.Fatalf("reserved-only loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !strings.Contains(result.Stdout+result.Stderr, "remaining work is reserved by another agent") {
			t.Fatalf("reserved-only loop did not explain the reservation: %s", result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		if len(processEvents(trace, "provider", "start")) != 0 || len(processEvents(trace, "runtime", "run")) != 0 {
			t.Fatalf("reserved-only loop launched a worker or reviewer: %#v", trace)
		}
		assertScriptedReservedTaskUnchanged(t, suite, reservedID, filesBefore)
	})

	t.Run("failed signoff status is retained when work is complete", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })

		taskID := "reserved-review-signoff-failure"
		reservedID := "reserved-review-signoff-owned"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, reservedID)
		filesBefore := leaseScriptedReservedTask(t, suite, reservedID)

		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{TaskID: taskID, Target: work, Stage: "work", Result: "complete"},
			{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "authentication"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 1 || !strings.Contains(output, "authentication failed") ||
			strings.Contains(output, "All tasks passed final review") {
			t.Fatalf("failed reserved-task signoff = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !strings.Contains(output, reservedID) {
			t.Fatalf("failed signoff did not name the reserved task %q:\n%s", reservedID, output)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		assertScriptedReservedTaskUnchanged(t, suite, reservedID, filesBefore)
		assertProcessTraceGone(t, trace)
	})
}

func leaseScriptedReservedTask(t *testing.T, suite *directProcessSuite, taskID string) map[string][]byte {
	t.Helper()
	root := filepath.Join(suite.layout.Repo, tasksRoot)
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
	item, ok, err := tasks.CurrentTask(root, taskID)
	if err != nil || !ok {
		t.Fatalf("reserved task lookup = %+v, %t, %v", item, ok, err)
	}
	lease, _, err := tasks.TryTaskLease(root, item, tasks.TaskLeaseOwner{
		RunID: "external-session", PID: os.Getpid(), Provider: "codex", Target: "codex:reserved-model@work",
	})
	if err != nil || lease == nil {
		t.Fatalf("reserve task for another live controller: %v", err)
	}
	t.Cleanup(func() {
		if err := lease.Release(); err != nil {
			t.Errorf("release fixture reservation: %v", err)
		}
	})
	return snapshotScriptedTaskFiles(t, item.Dir)
}

func assertScriptedReservedTaskUnchanged(t *testing.T, suite *directProcessSuite, taskID string, filesBefore map[string][]byte) {
	t.Helper()
	root := filepath.Join(suite.layout.Repo, tasksRoot)
	item, ok, err := tasks.CurrentTask(root, taskID)
	if err != nil || !ok || item.State != tasks.StateTodo {
		t.Fatalf("reserved task after loop = %+v, found %t, err %v; want it still todo", item, ok, err)
	}
	lease, observed, err := tasks.TryTaskLease(root, item, tasks.TaskLeaseOwner{RunID: "probe", PID: os.Getpid()})
	if lease != nil {
		if err := lease.Release(); err != nil {
			t.Errorf("release unexpected probe lease: %v", err)
		}
		t.Fatal("reserved task lost its live lease")
	}
	if err != nil || observed.Target != "codex:reserved-model@work" {
		t.Fatalf("reserved task holder = %+v, err %v", observed, err)
	}
	filesAfter := snapshotScriptedTaskFiles(t, item.Dir)
	if !reflect.DeepEqual(filesBefore, filesAfter) {
		t.Fatalf("reserved task files changed: before %#v, after %#v", filesBefore, filesAfter)
	}
}

func snapshotScriptedTaskFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read reserved task directory %s: %v", dir, err)
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			t.Fatalf("reserved task contains unexpected non-file %s", filepath.Join(dir, entry.Name()))
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read reserved task file %s: %v", entry.Name(), err)
		}
		files[entry.Name()] = data
	}
	return files
}
