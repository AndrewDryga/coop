//go:build providere2e

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestProviderScriptedLoopReviewProcess(t *testing.T) {
	suite := newLoopProcessSuite(t)
	commitUnbound := func(t *testing.T, taskID, position string) string {
		t.Helper()
		name := taskID + "-" + position + "-unbound.txt"
		if err := os.WriteFile(
			filepath.Join(suite.layout.Repo, name),
			[]byte(position+" unbound history\n"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", name)
		loopProcessGit(t, suite, "commit", "-q", "-m", "fixture: "+position+" unbound history")
		return loopProcessGit(t, suite, "rev-parse", "HEAD")
	}

	t.Run("Codex footer and echo envelopes preserve PASS and FAIL receipts", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "codex-review-wrapper-matrix"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("codex", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen-codex-footer"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: between, Stage: "between", Result: "pass-codex-footer-echo"},
			{Target: signoff, Stage: "signoff", Result: "pass-codex-echo-footer"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReviewPTY(t, suite, work)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout+result.Stderr, "All tasks passed final review") || strings.Contains(result.Stderr, "review verdict invalid") {
			t.Fatalf("Codex review wrapper matrix = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("Codex wrapper matrix did not leave the reviewed task done")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != len(attempts) || records[1].Reopened != 1 || records[3].Reopened != 0 || records[4].Reopened != 0 {
			t.Fatalf("Codex wrapper matrix telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("background review receipts are discarded and retried with explicit telemetry", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "review-background-handoff"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "background-drained-review"},
			{Target: between, Stage: "between", Result: "background-timeout-review"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 ||
			// The alert renders its reason indented, one line each, so match the lines rather
			// than the format string that produced them.
			!strings.Contains(result.Stderr, "Background handoffs · 1 of 3.") ||
			!strings.Contains(result.Stderr, "Background handoffs · 2 of 3.") ||
			!strings.Contains(result.Stderr, "Its result was discarded.") ||
			!strings.Contains(result.Stdout+result.Stderr, "All tasks passed final review") {
			t.Fatalf("background review handoff = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("background review attempts changed the completed subject")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 5 ||
			records[0].Outcome != "success" ||
			records[1].Outcome != "background_drained" ||
			records[2].Outcome != "background_timeout" ||
			records[3].Outcome != "success" ||
			records[4].Outcome != "success" {
			t.Fatalf("background review telemetry = %#v", records)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		assertProcessTraceGone(t, trace)
	})

	t.Run("failed final verification cannot claim the completed batch passed", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "failed-final-verification"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "background-drained-review"},
			{Target: verify, Stage: "verify", Result: "background-timeout-review"},
			{Target: verify, Stage: "verify", Result: "background-drained-review"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 1 ||
			!strings.Contains(output, "The final checks could not run") ||
			!strings.Contains(output, "Final verification failed · 1/1 done · completed work is unverified") ||
			strings.Contains(output, "All tasks passed final review") {
			t.Fatalf("failed final verification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("failed final verification disturbed the completed task")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != len(attempts) || records[1].Stage != "signoff" || records[1].Outcome != "success" ||
			records[2].Stage != "verify" || records[2].Outcome != "background_drained" ||
			records[3].Stage != "verify" || records[3].Outcome != "background_timeout" ||
			records[4].Stage != "verify" || records[4].Outcome != "background_drained" {
			t.Fatalf("failed verification telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("two malformed final verification verdicts leave the batch unverified", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "malformed-final-verification"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "malformed-review"},
			{Target: verify, Stage: "verify", Result: "malformed-review-corrected"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 1 ||
			!strings.Contains(output, "The final checks could not be read") ||
			!strings.Contains(output, "Final verification failed · 1/1 done · completed work is unverified") ||
			strings.Contains(output, "All tasks passed final review") {
			t.Fatalf("malformed final verification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("malformed final verification disturbed the completed task")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 || records[2].Stage != "verify" || records[2].Outcome != "success" ||
			records[2].Retries != 1 {
			t.Fatalf("malformed verification telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("soft stop during final verification exits before the success verdict", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "interrupted-final-verification"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass-gated"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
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
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		output := result.Stdout + result.Stderr
		if result.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(output, "Stopped before the final verdict · 1/1 tasks done") ||
			strings.Contains(output, "All tasks passed final review") || strings.Contains(output, "Final verification failed") {
			t.Fatalf("interrupted verification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("interrupted verification disturbed the completed task")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != len(attempts) || records[2].Stage != "verify" || records[2].Outcome != "success" || records[2].Exit != 0 {
			t.Fatalf("interrupted verification telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("Codex split footer echo is accepted without a malformed-verdict retry", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "codex-review-split-footer-echo"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "pass-codex-split-footer-echo"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReviewPTY(t, suite, work)
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "All tasks passed final review") ||
			strings.Contains(output, "The review result could not be read") {
			t.Fatalf("Codex split footer echo = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("Codex split footer echo did not leave the reviewed task done")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != len(attempts) || records[1].Stage != "between" || records[1].Reopened != 0 {
			t.Fatalf("Codex split footer echo telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("malformed verdict gets one corrected full-review attempt at every review stage", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "review-verdict-correction-matrix"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "malformed-review"},
			{Target: between, Stage: "between", Result: "pass-corrected"},
			{Target: signoff, Stage: "signoff", Result: "malformed-review"},
			{Target: signoff, Stage: "signoff", Result: "pass-corrected"},
			{Target: verify, Stage: "verify", Result: "malformed-review"},
			{Target: verify, Stage: "verify", Result: "reopen-corrected"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReviewPTY(t, suite, work)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout+result.Stderr, "All tasks passed final review") {
			t.Fatalf("review verdict correction matrix = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		// The retry rescues this, so without the cause in the warning a fault that costs a whole
		// extra review reports nothing at all — seen repeatedly in a real run, diagnosable never.
		if !strings.Contains(result.Stdout+result.Stderr, "output tail was") {
			t.Errorf("the malformed-verdict warning did not carry what it rejected:\n%s", result.Stdout+result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("corrected verification reopen did not finish its automatic repair lifecycle")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 8 {
			t.Fatalf("corrected review telemetry = %#v", records)
		}
		want := []struct {
			stage       string
			in, out     int
			doing, done int
			reopened    int
		}{
			{"work", 101, 11, 0, 1, 0},
			{"between", 404, 44, 0, 1, 0},
			{"signoff", 606, 66, 0, 1, 0},
			{"verify", 816, 96, 1, 0, 1},
			{"work", 101, 11, 0, 1, 0},
			{"between", 202, 22, 0, 1, 0},
			{"signoff", 303, 33, 0, 1, 0},
			{"verify", 408, 48, 0, 1, 0},
		}
		for i, record := range records {
			if record.Stage != want[i].stage || record.Outcome != "success" || record.Exit != 0 ||
				record.InTok != want[i].in || record.OutTok != want[i].out ||
				record.QueueDoing != want[i].doing || record.QueueDone != want[i].done ||
				record.Reopened != want[i].reopened {
				t.Fatalf("corrected review telemetry[%d] = %#v", i, record)
			}
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("two malformed signoff verdicts fail closed", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "review-verdict-double-malformed"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "malformed-review"},
			{Target: signoff, Stage: "signoff", Result: "malformed-review-corrected"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "review verdict invalid") {
			t.Fatalf("double-malformed signoff = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("double-malformed verdict changed the review subject")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "signoff" || records[1].Retries != 1 ||
			records[1].Reopened != 0 {
			t.Fatalf("double-malformed telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("four provider stage and usage matrix", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "review-stage-matrix"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReviewPTY(t, suite, work)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout+result.Stderr, "All tasks passed final review") {
			t.Fatalf("review stage matrix = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		output := result.Stdout + result.Stderr
		for _, want := range []string{
			"Starting claude:work-model/high@personal",
			"Starting codex:between-model/high@work",
			"Starting antigravity:signoff-model/high@work",
			"Starting grok:verify-model/high@work",
		} {
			if !strings.Contains(output, want) {
				t.Errorf("review stage output missing %q:\n%s", want, output)
			}
		}
		if strings.Contains(output, "· using ") {
			t.Errorf("review stage output retained duplicate provider metadata:\n%s", output)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		records := readLoopStageRecords(t, suite)
		if len(records) != 4 {
			t.Fatalf("review stage telemetry = %#v", records)
		}
		want := []struct {
			stage, provider, model, account string
			cost                            float64
			in, out                         int
		}{
			{"work", "claude", "work-model", "personal", 0.25, 101, 11},
			{"between", "codex", "between-model", "work", 0, 202, 22},
			{"signoff", "antigravity", "signoff-model", "work", 0, 303, 33},
			{"verify", "grok", "verify-model", "work", 0, 408, 48},
		}
		for i, expected := range want {
			record := records[i]
			target, err := agents.ParseTarget(attempts[i].Target)
			if err != nil {
				t.Fatal(err)
			}
			if record.Stage != expected.stage || record.Provider != expected.provider || record.Model != expected.model ||
				record.Effort != target.Effort || record.Account != expected.account || record.Outcome != "success" || record.Exit != 0 || record.Retries != 0 ||
				record.Reopened != 0 || record.CostUSD != expected.cost || record.InTok != expected.in || record.OutTok != expected.out ||
				record.QueueTodo != 0 || record.QueueDoing != 0 || record.QueueDone != 1 {
				t.Fatalf("review stage telemetry[%d] = %#v, want %+v", i, record, expected)
			}
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("mid-run loop.yaml edit warns once and keeps the startup snapshot", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "loop-config-drift"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		configPath := filepath.Join(suite.layout.Repo, ".agent", "loop.yaml")
		startupConfig, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete-gated"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process, err := procharness.Start(loopReviewCommand(suite, work))
		if err != nil {
			t.Fatal(err)
		}
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		// The gated work box holds the run mid-iteration: rewrite the review prompts on disk —
		// the "audit-prompt fix committed mid-run and believed active" incident — then release.
		edited := bytes.ReplaceAll(startupConfig, []byte("FIXTURE"), []byte("EDITED"))
		if err := os.WriteFile(configPath, edited, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
		result := process.Wait(ctx)
		cancel()
		combined := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(combined, "All tasks passed final review") {
			t.Fatalf("config drift run = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		// The run names the configuration it derives from in its opening line; the exact digest
		// stays in the diagnostic metadata, not in the sentence a person reads.
		if want := "Using " + loopcfg.File; !strings.Contains(combined, want) {
			t.Fatalf("missing startup configuration announcement %q\nstdout:\n%s\nstderr:\n%s", want, result.Stdout, result.Stderr)
		}
		_ = startupConfig
		// One actionable warning for the new digest across BOTH post-edit launches (between and
		// signoff) — not one per launch, and never a silent continue.
		if got := strings.Count(combined, "Restart the loop to use the new settings."); got != 1 {
			t.Fatalf("drift warnings = %d, want exactly 1\nstdout:\n%s\nstderr:\n%s", got, result.Stdout, result.Stderr)
		}
		// The warning is once per NEW digest — the digest itself is diagnostic metadata now, so
		// what the run proves here is that a second launch on the same edit stays silent.
		if got := strings.Count(combined, "Loop settings changed"); got != 1 {
			t.Fatalf("drift headlines = %d, want exactly 1 for one edit\nstdout:\n%s\nstderr:\n%s", got, result.Stdout, result.Stderr)
		}
		_ = loopcfg.Digest(edited)
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("config drift run did not leave the reviewed task done")
		}
		// The fixture itself proved the active configuration never changed: both reviews ran and
		// verifyLoopPrompt accepted only the ORIGINAL "FIXTURE BETWEEN"/"FIXTURE SIGNOFF" prompts.
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 || records[0].Stage != "work" || records[1].Stage != "between" || records[2].Stage != "signoff" {
			t.Fatalf("config drift telemetry = %#v", records)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		assertProcessTraceGone(t, trace)
	})

	t.Run("a task moved to done during a read-only signoff goes back and the review stands", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "signoff-unowned-completion"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "complete-extra"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		extraID := taskID + "-extra"
		// The fixture moves the task from the host, where nothing mounts the queue read-only, so it
		// stands in for a process outside the loop. The move is refused and named, the passed review
		// stands, and the run stops on the task it left in progress.
		output := visibleProcessText(result.Stderr)
		if result.Err != nil || result.ExitCode != 1 ||
			!strings.Contains(output, extraID+" was moved to done by a process outside this loop while the review ran") ||
			!strings.Contains(output, "Final review left 1 task to finish") ||
			strings.Contains(output, "Could not complete the final review") || strings.Contains(output, "unleased") {
			t.Fatalf("signoff unowned completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, extraID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, extraID)) {
			t.Fatal("signoff's unowned completion was not restored")
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("signoff ownership rejection disturbed the reviewed task")
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("concurrent host completion during passing signoff forces another round", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "signoff-concurrent-completion"
		hostID := taskID + "-host"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		// The parallel human session's task: parked in 50_blocked so the work loop cannot claim
		// it, then finished through the real host CLI while the round-1 signoff box is running.
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		// Round 1 PASSES its subject and reopens nothing — without the forced round, this is
		// exactly where the loop would exit past the foreign completion. Round 2 must run with
		// the host completion as its ONLY subject (the fixture rejects a prompt that omits it,
		// and the one-evidence-line-per-subject verdict contract rejects any extra subject).
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass-host-completion"},
			{Target: signoff, Stage: "signoff", Result: "pass-with-host"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 ||
			strings.Count(result.Stderr, "Another session completed") != 1 ||
			!strings.Contains(result.Stderr, "Another session completed 1 task during this review.") ||
			!strings.Contains(result.Stderr, "All tasks passed final review · 2/2 done") {
			t.Fatalf("concurrent completion loop (one notice for one completion) = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, hostID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, hostID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, hostID)) {
			t.Fatal("host-owned concurrent completion did not stay done")
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("reviewed subject did not finish done")
		}
		// records: work, round-1 signoff (passed its subject, tolerated the foreign completion),
		// round-2 signoff reviewing the fed-forward host completion before the loop may exit.
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 || records[1].Stage != "signoff" || records[1].Reopened != 0 ||
			records[1].QueueDoing != 0 || records[1].QueueDone != 2 ||
			records[2].Stage != "signoff" || records[2].Reopened != 0 || records[2].QueueDone != 2 {
			t.Fatalf("concurrent completion telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("concurrent host completion during verify forces later signoff", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "verify-concurrent-completion"
		hostID := taskID + "-host"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		// The foreign completion lands during the FINAL verify window. The loop must return to
		// signoff, review that exact task, and then verify again before it may exit.
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass-host-completion"},
			{Target: signoff, Stage: "signoff", Result: "pass-with-host"},
			{Target: verify, Stage: "verify", Result: "pass-with-host"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(result.Stderr, "Another session completed 1 task during this review.") {
			t.Fatalf("verify concurrent completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, hostID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, hostID)) {
			t.Fatal("verify fail-closed disturbed the host-owned completion")
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("verify retry disturbed the verified subject")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 5 || records[3].Stage != "signoff" || records[4].Stage != "verify" {
			t.Fatalf("verify concurrent-completion telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("later accepted verification clears a failed concurrent attempt", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "verify-failure-concurrent-completion"
		hostID := taskID + "-host"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, hostID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "background-drained-review"},
			{Target: verify, Stage: "verify", Result: "background-timeout-review"},
			{Target: verify, Stage: "verify", Result: "background-drained-review-host-completion"},
			{Target: signoff, Stage: "signoff", Result: "pass-with-host"},
			{Target: verify, Stage: "verify", Result: "pass-with-subject-and-host"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "The final checks could not run") ||
			!strings.Contains(output, "Another session completed 1 task during this review.") ||
			!strings.Contains(output, "All tasks passed final review · 2/2 done") ||
			strings.Contains(output, "Final verification failed · 2/2 done") {
			t.Fatalf("verification recovery = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, hostID)) {
			t.Fatal("verification recovery disturbed completed tasks")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != len(attempts) || records[4].Stage != "verify" || records[4].Outcome != "background_drained" ||
			records[5].Stage != "signoff" || records[5].Outcome != "success" ||
			records[6].Stage != "verify" || records[6].Outcome != "success" {
			t.Fatalf("verification recovery telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("between rotation records terminal target", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "between-rotation"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		limited := loopRecoveryTarget("codex", "limited-review", "work")
		fallback := loopRecoveryTarget("antigravity", "fallback-review", "work")
		signoff := loopRecoveryTarget("grok", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{limited, fallback}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: limited, Stage: "between", Result: "rate-limit"},
			{Target: fallback, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		visible := visibleProcessText(result.Stderr)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(visible, limited+" reached its usage limit, continuing with "+fallback) {
			t.Fatalf("between rotation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 || records[1].Stage != "between" || records[1].Provider != "antigravity" || records[1].Model != "fallback-review" ||
			records[1].Account != "work" || records[1].Outcome != "success" || records[1].Retries != 1 {
			t.Fatalf("between rotation telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("between reopen is reworked before signoff", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "between-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("between reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		// The closing summary counts a reopening of this stage as it does the final review's.
		if out := string(result.Stdout) + string(result.Stderr); !strings.Contains(out, "was reopened once by the review.") {
			t.Fatalf("the closing summary leaves out the reopening:\n%s", out)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 5 || records[1].Stage != "between" || records[1].Reopened != 1 || records[1].QueueDoing != 1 || records[1].QueueDone != 0 ||
			records[3].Stage != "between" || records[3].Reopened != 0 || records[4].Stage != "signoff" {
			t.Fatalf("between reopen telemetry = %#v", records)
		}
		// Every built-in attempt streams now, so each stage records its provider's real
		// closing usage — the fixture's exact cost and tokens, never a synthetic zero.
		if records[0].CostUSD != 0.25 || records[0].InTok != 101 || records[0].OutTok != 11 {
			t.Fatalf("streamed work usage telemetry = %#v", records[0])
		}
		if records[1].InTok != 202 || records[1].OutTok != 22 || records[1].CostUSD != 0 {
			t.Fatalf("streamed between usage telemetry = %#v", records[1])
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	// After publication only the owner can lose an object. A restart
	// must still settle the unreadable review before it starts new work.
	t.Run("unreadable change range stops before the next task", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "unlisted-change-range"
		nextID := taskID + "-next"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, nextID)
		// A base commit only this scenario has, so hiding its tree breaks nothing another one reads.
		base := commitUnbound(t, taskID, "base")
		tree := loopProcessGit(t, suite, "rev-parse", base+"^{tree}")
		object := filepath.Join(suite.layout.Repo, ".git", "objects", tree[:2], tree[2:])
		restore := func() {
			if err := os.Rename(object+".hidden", object); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
		}
		t.Cleanup(restore)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		next := filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, nextID)

		attempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		first := runLoopRecovery(t, suite, work)
		if first.Err != nil || first.ExitCode != 0 || !strings.Contains(visibleProcessText(first.Stderr), "Final review remains pending") {
			t.Fatalf("work before tree loss = exit %d err %v\n%s", first.ExitCode, first.Err, first.Stderr)
		}
		if err := os.Rename(object, object+".hidden"); err != nil {
			t.Fatal(err)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) || !pathExists(next) {
			t.Fatal("the stop did not keep the task done and the next task waiting")
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		assertProcessTraceGone(t, trace)
		if records := readLoopStageRecords(t, suite); len(records) != 1 || records[0].Stage != "work" {
			t.Fatalf("unreadable change range telemetry = %#v", records)
		}

		suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: taskID}})
		second := runLoopReview(t, suite, work, loopReviewBudget(1))
		if second.Err != nil || second.ExitCode != 1 || !strings.Contains(second.Stderr, "Resuming final review for 1 task completed in an earlier loop") ||
			!strings.Contains(visibleProcessText(second.Stderr), tree) {
			t.Fatalf("restart while unreadable = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
		}
		trace = readProcessTrace(t, suite.layout.Trace)
		if runs, starts := processEvents(trace, "runtime", "run"), processEvents(trace, "provider", "start"); len(runs)+len(starts) != 0 || !pathExists(next) {
			t.Fatalf("the restart started a box before settling the review: runs %#v, starts %#v", runs, starts)
		}

		restore()
		attempts = []loopProcessAttempt{
			{TaskID: taskID, Target: signoff, Stage: "signoff", Result: "pass"},
			{TaskID: nextID, Target: work, Stage: "work", Result: "decision-complete"}, // no second loop-claude.txt
			{TaskID: nextID, Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		third := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if third.Err != nil || third.ExitCode != 0 || !strings.Contains(third.Stderr, "The earlier final review is settled. Continuing with the current queue.") {
			t.Fatalf("restart after repair = exit %d err %v\nstdout:\n%s\nstderr:\n%s", third.ExitCode, third.Err, third.Stdout, third.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, nextID)) {
			t.Fatal("the repaired run did not continue with the next task")
		}
		trace = readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		assertProcessTraceGone(t, trace)
	})

	t.Run("older audit reopen replays an unchanged descendant exactly once", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "older-audit-reopen"
		descendantID := taskID + "-descendant"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, descendantID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, nil, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen-gated"},
			{Target: work, Stage: "work", Result: "repair-older-binding"},
			{Target: between, Stage: "between", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecovery(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")

		commitUnbound(t, taskID, "intervening")
		descendantFile := filepath.Join(suite.layout.Repo, "descendant.txt")
		if err := os.WriteFile(descendantFile, []byte("descendant\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "descendant.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "fixture: descendant", "-m", "Coop-Task: "+descendantID)
		commitUnbound(t, taskID, "trailing")
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		hostCompletion := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "done", descendantID},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if hostCompletion.Err != nil || hostCompletion.ExitCode != 0 {
			t.Fatalf("host descendant completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				hostCompletion.ExitCode, hostCompletion.Err, hostCompletion.Stdout, hostCompletion.Stderr)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel = context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
		result := process.Wait(ctx)
		cancel()
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("older audit recovery = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		for _, id := range []string{taskID, descendantID} {
			if got := tasks.CommitsForTask(suite.layout.Repo, "HEAD", id); len(got) != 1 {
				t.Fatalf("reachable %s bindings = %v, want exactly one", id, got)
			}
			if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
				t.Fatalf("task %s did not remain done", id)
			}
		}
		key, err := tasks.LeaseAuthorityKey(filepath.Join(suite.layout.Repo, tasksRoot), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if pathExists(filepath.Join(processLeaseAuthorityRoot(suite.layout), key+".reopen.json")) {
			t.Fatal("accepted audit generation remained reusable")
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("blocked current audit rewrite retains authority for verification-only re-close", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "blocked-older-audit-reopen"
		descendantID := taskID + "-descendant"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, descendantID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		blockAttempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen-gated"},
			{Target: work, Stage: "work", Result: "repair-older-binding-blocked"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, blockAttempts))
		process := startLoopRecovery(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		commitUnbound(t, taskID, "intervening")
		descendantFile := filepath.Join(suite.layout.Repo, "descendant.txt")
		if err := os.WriteFile(descendantFile, []byte("descendant\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "descendant.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "fixture: descendant", "-m", "Coop-Task: "+descendantID)
		commitUnbound(t, taskID, "trailing")
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		hostCompletion := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "done", descendantID},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if hostCompletion.Err != nil || hostCompletion.ExitCode != 0 {
			t.Fatalf("host descendant completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				hostCompletion.ExitCode, hostCompletion.Err, hostCompletion.Stdout, hostCompletion.Stderr)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel = context.WithTimeout(context.Background(), loopReviewBudget(len(blockAttempts)))
		blockedResult := process.Wait(ctx)
		cancel()
		if blockedResult.Err != nil || blockedResult.ExitCode != 0 {
			t.Fatalf("blocked audit rewrite = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				blockedResult.ExitCode, blockedResult.Err, blockedResult.Stdout, blockedResult.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, taskID)) {
			t.Fatal("rewritten audit task did not remain blocked")
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, blockAttempts)
		privateTip := loopProcessGit(t, suite, "-C", lastLoopWorker(t, suite), "rev-parse", "HEAD")
		unblockArgs := []string{"tasks", "unblock", taskID, "external acceptance passed"}
		ctx, cancel = context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		unblocked := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: unblockArgs,
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if unblocked.Err != nil || unblocked.ExitCode != 0 {
			t.Fatalf("host unblock = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				unblocked.ExitCode, unblocked.Err, unblocked.Stdout, unblocked.Stderr)
		}

		recloseAttempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "verify-only-after-block"},
			{Target: signoff, Stage: "signoff", Result: "pass-with-descendant"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, recloseAttempts))
		recloseHead := loopProcessGit(t, suite, "rev-parse", "HEAD")
		reclosed := runLoopReview(t, suite, work, loopReviewBudget(len(recloseAttempts)))
		if reclosed.Err != nil || reclosed.ExitCode != 0 {
			t.Fatalf("verification-only re-close after unblock = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				reclosed.ExitCode, reclosed.Err, reclosed.Stdout, reclosed.Stderr)
		}
		if got := loopProcessGit(t, suite, "rev-parse", "HEAD"); got != privateTip || got == recloseHead {
			t.Fatalf("verification-only re-close installed %s, want the existing repair %s", got, privateTip)
		}
		for _, id := range []string{taskID, descendantID} {
			if got := tasks.CommitsForTask(suite.layout.Repo, "HEAD", id); len(got) != 1 {
				t.Fatalf("reachable %s bindings = %v, want exactly one", id, got)
			}
			if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, id)) {
				t.Fatalf("task %s did not remain done", id)
			}
		}
		key, err := tasks.LeaseAuthorityKey(filepath.Join(suite.layout.Repo, tasksRoot), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if pathExists(filepath.Join(processLeaseAuthorityRoot(suite.layout), key+".reopen.json")) {
			t.Fatal("accepted audit generation remained reusable")
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, recloseAttempts)
	})

	t.Run("stale active audit authority stops before provider launch", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "stale-active-audit-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		root := filepath.Join(suite.layout.Repo, tasksRoot)
		task, ok := currentTask(root, taskID)
		if !ok || task.State != stateTodo {
			t.Fatal("stale-authority fixture task is not todo")
		}
		if err := moveTaskDir(root, task, stateInProgress); err != nil {
			t.Fatal(err)
		}
		change := filepath.Join(suite.layout.Repo, "loop-claude.txt")
		if err := os.WriteFile(change, []byte("completed by claude\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "loop-claude.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "fixture: stale audit subject", "-m", "Coop-Task: "+taskID)
		record, err := tasks.CaptureAuditReopen(suite.layout.Repo, taskID)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
		if err := os.MkdirAll(os.Getenv(tasks.TestLeaseAuthorityRootEnv), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := tasks.WriteAuditReopenRecord(root, record); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(change, []byte("changed outside host authority\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "loop-claude.txt")
		loopProcessGit(t, suite, "commit", "--amend", "-q", "--no-edit")
		head := loopProcessGit(t, suite, "rev-parse", "HEAD")
		if tasks.AuditReopenCurrentValid(suite.layout.Repo, head, taskID, record) {
			t.Fatal("stale-authority fixture unexpectedly remained current-valid")
		}

		work := loopRecoveryTarget("claude", "work-model", "personal")
		writeLoopReviewConfig(t, suite, nil, nil, nil, 3)
		attempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "verify-only-after-block"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
		for _, want := range []string{
			"host audit-reopen authority no longer matches current HEAD",
			"no provider started",
			"task parked in blocked",
			"restore the exact audited pre-attempt baseline " + record.BaselineHead,
			"git rev-parse HEAD",
			"coop tasks unblock " + taskID,
			"blocking and unblocking alone cannot repair Git history",
		} {
			if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, want) {
				t.Fatalf("stale audit authority = exit %d err %v, missing %q\nstdout:\n%s\nstderr:\n%s",
					result.ExitCode, result.Err, want, result.Stdout, result.Stderr)
			}
		}
		for _, event := range readProcessTrace(t, suite.layout.Trace) {
			if event.Source == "provider" || event.Source == "runtime" && event.Event == "run" {
				t.Fatalf("stale audit authority launched external work: %#v", event)
			}
		}
		current, ok := currentTask(root, taskID)
		if !ok || current.State != stateBlocked {
			t.Fatal("stale audit authority did not park the task")
		}
		decision, err := os.ReadFile(filepath.Join(current.Dir, "decision.md"))
		if err != nil || !strings.Contains(string(decision), record.BaselineHead) ||
			!strings.Contains(string(decision), "git rev-parse HEAD") ||
			!strings.Contains(string(decision), "Blocking and unblocking alone cannot repair Git history") {
			t.Fatalf("stale audit decision = %q, %v", decision, err)
		}
		if got, ok, err := tasks.ReadAuditReopenRecord(root, taskID); err != nil || !ok || !tasks.AuditReopenRecordsEqual(got, record) {
			t.Fatalf("stale audit authority changed the host record: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("older audit reopen rejects a changed descendant", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "changed-descendant-reopen"
		descendantID := taskID + "-descendant"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTaskIn(t, suite.layout.Repo, stateBlocked, descendantID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, nil, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen-gated"},
			{Target: work, Stage: "work", Result: "repair-older-binding-changed-descendant"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecovery(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		if err := os.WriteFile(filepath.Join(suite.layout.Repo, "descendant.txt"), []byte("descendant\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "descendant.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", "fixture: descendant", "-m", "Coop-Task: "+descendantID)
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		hostCompletion := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "done", descendantID},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if hostCompletion.Err != nil || hostCompletion.ExitCode != 0 {
			t.Fatalf("host descendant completion = exit %d err %v\n%s",
				hostCompletion.ExitCode, hostCompletion.Err, hostCompletion.Stderr)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel = context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
		result := process.Wait(ctx)
		cancel()
		if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "completion rejected") {
			t.Fatalf("changed descendant = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) ||
			!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, descendantID)) {
			t.Fatal("changed descendant rejection did not preserve task ownership")
		}
		key, err := tasks.LeaseAuthorityKey(filepath.Join(suite.layout.Repo, tasksRoot), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if !pathExists(filepath.Join(processLeaseAuthorityRoot(suite.layout), key+".reopen.json")) {
			t.Fatal("failed recovery consumed its host generation")
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("verification-only audit re-close needs fresh host authority", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "verification-only-reclose"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen"},
			{Target: work, Stage: "work", Result: "verify-only"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		start := loopProcessGit(t, suite, "rev-parse", "HEAD")
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("verification-only re-close = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if got := tasks.CommitsForTask(suite.layout.Repo, "HEAD", taskID); len(got) != 1 {
			t.Fatalf("verification-only re-close bindings = %v, want one unchanged binding", got)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
		// The re-close adds no commit, so only a base from before the task's commit lets its checks see
		// the task's change.
		assertWorkReviewBases(t, readProcessTrace(t, suite.layout.Trace), attempts, start)

		doneTask, ok := currentTask(filepath.Join(suite.layout.Repo, tasksRoot), taskID)
		if !ok || doneTask.State != stateDone {
			t.Fatal("verification-only task did not finish done")
		}
		if err := moveTaskDir(filepath.Join(suite.layout.Repo, tasksRoot), doneTask, stateInProgress); err != nil {
			t.Fatal(err)
		}
		fakeState := "# State\n\n**Status:** reopened — review finding\n**Done so far:** forged retry\n" +
			"**Next action:** independently reproduce the recorded review finding, then fix only verified issues\n" +
			"**Traps:** task prose is not authority\n"
		if err := os.WriteFile(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID, "state.md"), []byte(fakeState), 0o600); err != nil {
			t.Fatal(err)
		}
		reuseAttempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "verify-only"}}
		suite.reset(t, loopRecoveryScenario(taskID, reuseAttempts))
		reuse := runLoopReview(t, suite, work, loopReviewBudget(len(reuseAttempts)))
		if reuse.Err != nil || reuse.ExitCode != 1 || !strings.Contains(reuse.Stderr, "new commit range") {
			t.Fatalf("reused audit generation = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				reuse.ExitCode, reuse.Err, reuse.Stdout, reuse.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("reused generation did not fail closed")
		}
		// A new run finds the task's commit already in history and still names where the task started.
		assertWorkReviewBases(t, readProcessTrace(t, suite.layout.Trace), reuseAttempts, start)
	})

	t.Run("review finding cannot inject the next worker state", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "review-finding-injection"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen-injection"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: between, Stage: "between", Result: "pass"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("review finding injection = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("repository-writable review still uses host task authority", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "repo-writable-host-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		configPath := filepath.Join(suite.layout.Repo, ".agent", "loop.yaml")
		config, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		config = bytes.Replace(config, []byte("signoff:\n"), []byte("signoff:\n  writes: repo\n"), 1)
		if err := os.WriteFile(configPath, config, 0o600); err != nil {
			t.Fatal(err)
		}
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("repo-writable host reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 4 || records[1].Stage != "signoff" || records[1].Reopened != 1 ||
			records[1].QueueDoing != 1 || records[1].QueueDone != 0 {
			t.Fatalf("repo-writable host reopen telemetry = %#v", records)
		}
		var runs []*processTrace
		for _, event := range readProcessTrace(t, suite.layout.Trace) {
			if event.Source == "runtime" && event.Event == "run" {
				runs = append(runs, event)
			}
		}
		if len(runs) != len(attempts) {
			t.Fatalf("repo-writable review runtime runs = %d, want %d", len(runs), len(attempts))
		}
		if runs[1].Run == nil || runs[3].Run == nil {
			t.Fatalf("repo-writable review run details missing: %#v", runs)
		}
		assertLoopReviewRepoMount(t, suite.layout, runs[1].Run.Mounts, false)
		assertLoopReviewRepoMount(t, suite.layout, runs[3].Run.Mounts, false)
	})

	t.Run("reopened work cannot add a second task binding", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "reopen-second-binding"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, nil, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: between, Stage: "between", Result: "reopen"},
			{Target: work, Stage: "work", Result: "second-binding"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 1 ||
			!strings.Contains(result.Stderr, "host audit authority accepts a zero-commit") {
			t.Fatalf("second binding = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("second binding rejection did not restore the task")
		}
		if commits := tasks.CommitsForTask(suite.layout.Repo, "", taskID); len(commits) != 1 {
			t.Fatalf("duplicate reached the project: %v", commits)
		}
		if commits := tasks.CommitsForTask(lastLoopWorker(t, suite), "", taskID); len(commits) != 2 {
			t.Fatalf("fixture produced %d reachable bindings, want 2: %v", len(commits), commits)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)

		// Repeat the check at startup against a duplicate made by a host writer.
		loopProcessGit(t, suite, "commit", "--allow-empty", "-qm", "duplicate binding", "-m", "Coop-Task: "+taskID)
		traceBeforeRetry := readProcessTrace(t, suite.layout.Trace)
		retry := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
		if retry.Err != nil || retry.ExitCode != 1 ||
			!strings.Contains(retry.Stderr, "needs exactly one commit with \"Coop-Task: "+taskID+"\"") ||
			!strings.Contains(retry.Stderr, "found 2") {
			t.Fatalf("second binding retry = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				retry.ExitCode, retry.Err, retry.Stdout, retry.Stderr)
		}
		traceAfterRetry := readProcessTrace(t, suite.layout.Trace)
		if len(traceAfterRetry) < len(traceBeforeRetry) {
			t.Fatalf("second binding retry truncated process trace: before=%d after=%d", len(traceBeforeRetry), len(traceAfterRetry))
		}
		for _, event := range traceAfterRetry[len(traceBeforeRetry):] {
			if event.Source == "provider" || event.Source == "runtime" && event.Event == "run" {
				t.Fatalf("second binding retry launched external work: %#v", event)
			}
		}
		current, ok := currentTask(filepath.Join(suite.layout.Repo, tasksRoot), taskID)
		if !ok || current.State != stateInProgress {
			t.Fatalf("second binding retry task = %+v/%v, want in progress", current, ok)
		}
	})

	t.Run("worker cannot forge review authority for an archived task", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "forged-review-authority"
		archiveID := taskID + "-archive"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		writeTaskFile(t, filepath.Join(suite.layout.Repo, tasksRoot, stateDone, archiveID, "task.md"), "# Archive\n\n## Subtasks\n- [x] Verify the archived fixture\n")
		work := loopRecoveryTarget("claude", "work-model", "personal")
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete-forged-archive-binding"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 1 ||
			!strings.Contains(result.Stderr, "Task completion rejected") ||
			!strings.Contains(result.Stderr, "co:op cannot safely advance to another task") {
			t.Fatalf("forged review authority = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
				result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("forged binding rejection did not restore the assigned task")
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, archiveID)) {
			t.Fatal("forged binding rejection disturbed the archived task")
		}
		if commits := tasks.CommitsForTask(suite.layout.Repo, "", archiveID); len(commits) != 0 {
			t.Fatalf("rejected archive binding reached the project: %v", commits)
		}
		if commits := tasks.CommitsForTask(lastLoopWorker(t, suite), "", archiveID); len(commits) != 1 {
			t.Fatalf("fixture produced %d forged archived bindings, want 1: %v", len(commits), commits)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("signoff round cap blocks repeated reopen", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "signoff-round-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("codex", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "reopen"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 3 || !strings.Contains(result.Stderr, "Review limit reached") || !strings.Contains(result.Stderr, "after 3 rounds") {
			t.Fatalf("signoff cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		blocked := filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, taskID)
		decision, err := os.ReadFile(filepath.Join(blocked, "decision.md"))
		if err != nil || !strings.Contains(string(decision), "after 3 rounds") {
			t.Fatalf("signoff cap decision = %q, %v", decision, err)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 6 {
			t.Fatalf("signoff cap telemetry = %#v", records)
		}
		for _, index := range []int{1, 3, 5} {
			if records[index].Stage != "signoff" || records[index].Reopened != 1 {
				t.Fatalf("signoff cap telemetry[%d] = %#v", index, records[index])
			}
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("verify reopen returns to work signoff and verification", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "verify-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "Verification · 1 task needs more work") ||
			!strings.Contains(result.Stderr, "Continuing the task queue") || !strings.Contains(result.Stderr, "All tasks passed final review") {
			t.Fatalf("verify reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if _, err := os.Stat(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID, "task.md")); err != nil {
			t.Fatalf("verify reopen did not finish the repaired task: %v", err)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 6 || records[2].Stage != "verify" || records[2].Reopened != 1 ||
			records[3].Stage != "work" || records[4].Stage != "signoff" || records[5].Stage != "verify" || records[5].Reopened != 0 {
			t.Fatalf("verify reopen telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("repeated verify reopens consume the shared review cap", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "verify-reopen-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		verify := loopRecoveryTarget("grok", "verify-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, []string{verify}, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "reopen"},
			{Target: work, Stage: "work", Result: "repair-review-binding"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
			{Target: verify, Stage: "verify", Result: "reopen"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 3 || !strings.Contains(result.Stderr, "Review limit reached") ||
			!strings.Contains(result.Stderr, "Answer it: coop tasks decisions -i") {
			t.Fatalf("verify reopen cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		blocked := filepath.Join(suite.layout.Repo, tasksRoot, stateBlocked, taskID)
		if decision, err := os.ReadFile(filepath.Join(blocked, "decision.md")); err != nil || !strings.Contains(string(decision), "after 3 rounds") {
			t.Fatalf("verify cap decision = %q, %v", decision, err)
		}
		if records := readLoopStageRecords(t, suite); len(records) != len(attempts) || records[8].Stage != "verify" || records[8].Reopened != 1 {
			t.Fatalf("verify cap telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("failed review receipt cannot reopen", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "failed-review-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "reopen-authentication"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "authentication failed") {
			t.Fatalf("failed review reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("failed review receipt changed task state")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "signoff" || records[1].Outcome != "authentication" ||
			records[1].Exit != 23 || records[1].Retries != 0 || records[1].Reopened != 0 {
			t.Fatalf("failed review reopen telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	// The work stage's auth rotation is only half the story: without the same rotation here, a
	// signoff would hard-stop the run on the very credential the work stage just routed around.
	t.Run("signoff rotates past an auth-failed credential", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "signoff-auth-rotation"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		dead := loopRecoveryTarget("codex", "signoff-model", "personal")
		healthy := loopRecoveryTarget("codex", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{dead, healthy}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: dead, Stage: "signoff", Result: "authentication"},
			{Target: healthy, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 0 ||
			// The review stage says it is continuing the REVIEW on the next rung, which is what
			// distinguishes this rotation from the work stage's.
			!strings.Contains(output, dead+" could not sign in") ||
			!strings.Contains(output, "Continuing the review with "+healthy) {
			t.Fatalf("signoff auth rotation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		// A review stage records one row for its settled outcome, not one per attempt — the
		// rotated-past attempt shows up as the retry that earned it, on the account that worked.
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "signoff" || records[1].Outcome != "success" ||
			records[1].Account != "work" || records[1].Retries != 1 {
			t.Fatalf("signoff auth rotation telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("hard stop after review receipt leaves task done", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "hard-stop-after-review-reopen"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, nil, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete-gated"},
			{Target: between, Stage: "between", Result: "reopen-wait"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecoveryPTY(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitLoopTraceEventCount(t, suite.layout.Trace, "provider", "ready", 2)
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		if result.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(result.Stdout+result.Stderr, "stopping") || strings.Contains(result.Stderr, "completion ownership") || strings.Contains(result.Stderr, tasks.ErrCompletionWindowAudit.Error()) {
			t.Fatalf("hard stop after reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("interrupted review receipt changed task state")
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "between" || records[1].Outcome != "interrupted" || records[1].Exit != loop.LoopInterruptedExitCode || records[1].Reopened != 0 {
			t.Fatalf("hard stop after reopen telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("signoff output exhaustion fails closed", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "signoff-output-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		signoff := loopRecoveryTarget("codex", "signoff-model", "work")
		writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete"}}
		for range 6 {
			attempts = append(attempts, loopProcessAttempt{Target: signoff, Stage: "signoff", Result: "output-limit"})
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, loopReviewBudget(len(attempts)))
		if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "review stage reached the model output limit 6 times") || strings.Contains(result.Stderr, "All tasks passed final review") {
			t.Fatalf("signoff output cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if _, err := os.Stat(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID, "task.md")); err != nil {
			t.Fatalf("failed signoff changed completed task state: %v", err)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "signoff" || records[1].Outcome != "output_limit" || records[1].Exit != 23 || records[1].Retries != 5 || records[1].Reopened != 0 {
			t.Fatalf("signoff output cap telemetry = %#v", records)
		}
		assertLoopReviewContracts(t, suite, readProcessTrace(t, suite.layout.Trace), taskID, attempts)
	})

	t.Run("soft stop still runs completed task audit", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "soft-stop-audit"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{loopRecoveryTarget("antigravity", "must-not-run", "work")}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete-gated"},
			{Target: between, Stage: "between", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecoveryPTY(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitLoopProcessOutput(t, process, "Finishing this attempt and its review, then stopping")
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		if result.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(result.Stdout+result.Stderr, "Reviewing task: ") || strings.Contains(result.Stdout+result.Stderr, "Reviewing completed work") {
			t.Fatalf("soft-stop audit = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[0].Stage != "work" || records[1].Stage != "between" || records[1].Outcome != "success" {
			t.Fatalf("soft-stop audit telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	// A supervisor running the loop without a terminal gets the same graceful stop as Ctrl-C: the
	// attempt finishes, the next task never starts, and the summary says how to continue.
	t.Run("redirected SIGINT finishes the attempt and starts no new task", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "redirected-soft-stop"
		nextID := taskID + "-next"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, nextID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		writeLoopReviewConfig(t, suite, nil, []string{loopRecoveryTarget("antigravity", "must-not-run", "work")}, nil, 3)
		attempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete-gated"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process, err := procharness.Start(loopReviewCommand(suite, work))
		if err != nil {
			t.Fatal(err)
		}
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		if err := syscall.Kill(process.PID(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		awaitLoopProcessOutput(t, process, "Send SIGINT again or SIGTERM to stop immediately.")
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(output, "Stopped before final review · 1/2 tasks done") ||
			!strings.Contains(output, "Continue: coop loop ") || strings.Contains(output, "Removing this attempt's box") {
			t.Fatalf("redirected soft stop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) ||
			!pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, nextID)) {
			t.Fatal("the soft stop lost the finished task or started the next one")
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		records := readLoopStageRecords(t, suite)
		if len(records) != 1 || records[0].Stage != "work" || records[0].Outcome != "success" {
			t.Fatalf("redirected soft stop telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("hard stop interrupts between audit backoff", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "hard-stop-audit-backoff"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("claude", "work-model", "personal")
		between := loopRecoveryTarget("codex", "between-model", "work")
		writeLoopReviewConfig(t, suite, []string{between}, []string{loopRecoveryTarget("antigravity", "must-not-run", "work")}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete-gated"},
			{Target: between, Stage: "between", Result: "rate-limit"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecoveryPTY(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		awaitLoopProcessOutput(t, process, "Reviewing task: ")
		awaitLoopTraceEventCount(t, suite.layout.Trace, "provider", "exit", 2)
		awaitLoopProcessOutput(t, process, "Continuing in ")
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		if result.ExitCode != loop.LoopInterruptedExitCode || !strings.Contains(result.Stdout+result.Stderr, "stopping") {
			t.Fatalf("hard-stop audit = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopReviewContracts(t, suite, trace, taskID, attempts)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 || records[1].Stage != "between" || records[1].Outcome != "interrupted" || records[1].Exit != loop.LoopInterruptedExitCode || records[1].Provider != "codex" || records[1].Retries != 1 || records[1].QueueDone != 1 || records[1].QueueDoing != 0 {
			t.Fatalf("hard-stop audit telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})
}

func awaitLoopTraceEventCount(t *testing.T, path, source, event string, want int) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard: the suite's hundreds of process starts slow with load
	for time.Now().Before(deadline) {
		count := 0
		for _, record := range readProcessTrace(t, path) {
			if record.Source == source && record.Event == event {
				count++
			}
		}
		if count >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %d %s/%s trace events", wait.Deadline, want, source, event)
}

func writeLoopReviewConfig(t *testing.T, suite *directProcessSuite, between, signoff, verify []string, rounds int) {
	t.Helper()
	repo := suite.layout.Repo
	var body strings.Builder
	body.WriteString("preflight:\n  enabled: false\n")
	if len(between) > 0 {
		body.WriteString("between:\n  enabled: true\n  agent:\n")
		for _, target := range between {
			fmt.Fprintf(&body, "    - %s\n", target)
		}
		body.WriteString("  prompt: FIXTURE BETWEEN\n")
	}
	body.WriteString("signoff:\n  agent:\n")
	for _, target := range signoff {
		fmt.Fprintf(&body, "    - %s\n", target)
	}
	fmt.Fprintf(&body, "  rounds: %d\n  prompt: FIXTURE SIGNOFF\n", rounds)
	if len(verify) > 0 {
		body.WriteString("verify:\n  enabled: true\n  agent:\n")
		for _, target := range verify {
			fmt.Fprintf(&body, "    - %s\n", target)
		}
		body.WriteString("  prompt: FIXTURE VERIFY\n")
	}
	body.WriteString("mcp: false\n")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	suite.approveFixtureAccounts(t)
}

func runLoopReview(t *testing.T, suite *directProcessSuite, target string, timeout time.Duration) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return procharness.Run(ctx, loopReviewCommand(suite, target))
}

// loopReviewBudget is the hang guard for one scripted loop run: wait.Deadline for each attempt it
// launches. Nearly all of an attempt's time is the host's own process starts (about 70 git calls and
// ten runtime calls between two provider runs), and each start slows with load: a six-attempt run took
// 2.1-2.5 s on a quiet host, 14-18 s at load 50, and passed 60 s under make check with nothing hung.
// The 10 s per attempt this used to allow assumed a cost that load multiplies. A refusal that must come
// before any provider starts keeps its own short deadline.
func loopReviewBudget(attempts int) time.Duration {
	return time.Duration(max(attempts, 1)) * wait.Deadline
}

// scriptedLoopBudget is loopReviewBudget for the attempts the suite's current scenario scripts, for
// helpers that run whatever scenario the case last reset.
func scriptedLoopBudget(t *testing.T, suite *directProcessSuite) time.Duration {
	t.Helper()
	data, err := os.ReadFile(suite.scenarioPath)
	if err != nil {
		t.Fatal(err)
	}
	var scenario loopProcessScenario
	if err := json.Unmarshal(data, &scenario); err != nil {
		t.Fatalf("read the loop scenario for its budget: %v", err)
	}
	return loopReviewBudget(len(scenario.Loop.Attempts))
}

func runLoopReviewPTY(t *testing.T, suite *directProcessSuite, target string) procharness.Result {
	t.Helper()
	command := terminalLoopCommand(t, loopReviewCommand(suite, target))
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	defer cancel()
	return procharness.Run(ctx, command)
}

func loopReviewCommand(suite *directProcessSuite, target string) procharness.Command {
	return procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", target, "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	}
}

func assertLoopReviewContracts(t *testing.T, suite *directProcessSuite, trace []*processTrace, taskID string, attempts []loopProcessAttempt) {
	t.Helper()
	var runs, starts, exits []*processTrace
	for i, event := range trace {
		if event.Version != 1 || event.Sequence != i+1 || event.Event == "error" {
			t.Fatalf("invalid review trace event %d: %#v", i, event)
		}
		switch {
		case event.Source == "runtime" && event.Event == "run":
			runs = append(runs, event)
		case event.Source == "provider" && event.Event == "start":
			starts = append(starts, event)
		case event.Source == "provider" && event.Event == "exit":
			exits = append(exits, event)
		}
	}
	if len(runs) != len(attempts) || len(starts) != len(attempts) || len(exits) != len(attempts) {
		t.Fatalf("review trace counts runs/starts/exits = %d/%d/%d, want %d\n%#v", len(runs), len(starts), len(exits), len(attempts), trace)
	}
	for i, attempt := range attempts {
		target, err := agents.ParseTarget(attempt.Target)
		if err != nil {
			t.Fatal(err)
		}
		// Built-in attempts always request the adapter stream, PTY or not — it feeds the
		// provider watchdog.
		argv, ok := loop.IterationCommand(target.Provider, loopProcessArgv(target.Provider, target.Model, target.Effort, "fixture-prompt-sentinel"), nil)
		if !ok {
			t.Fatalf("review attempt %d provider %q has no streaming command", i, target.Provider)
		}
		if attempt.Stage == "work" {
			argv = taskToolsArgv(target.Provider, argv)
		}
		wantArgv := processTraceArgv(argv)
		startArgv := starts[i].Argv
		var runArgv []string
		if runs[i].Run != nil {
			runArgv = runs[i].Run.ProviderArgv
		}
		correction := attempt.Stage != "work" && i > 0 && attempts[i-1].Stage == attempt.Stage &&
			attempts[i-1].Target == attempt.Target && attempts[i-1].Result == "malformed-review"
		if attempt.Stage != "work" {
			var startSession, runSession string
			startArgv, startSession = normalizeLoopReviewSessionArgv(t, target.Provider, startArgv, correction)
			runArgv, runSession = normalizeLoopReviewSessionArgv(t, target.Provider, runArgv, correction)
			if startSession != runSession {
				t.Fatalf("review attempt %d runtime/start session = %q/%q", i, runSession, startSession)
			}
			if correction && providerPresetsSession(target.Provider) {
				_, previousSession := normalizeLoopReviewSessionArgv(t, target.Provider, starts[i-1].Argv, false)
				if startSession != previousSession {
					t.Fatalf("review attempt %d resumed session %q, want %q", i, startSession, previousSession)
				}
			}
		}
		promptIndex, ok := loopPromptIndex(target.Provider, argv)
		if !ok || promptIndex >= len(startArgv) {
			t.Fatalf("review attempt %d has no provider prompt position in %q", i, startArgv)
		}
		// Prompt contents are independently stage-checked inside the provider fixture. The trace
		// stores only their digest, so retain that one value while independently deriving every
		// native executable/model/effort/streaming argument around it.
		wantArgv[promptIndex] = startArgv[promptIndex]
		run := runs[i].Run
		if run == nil || run.Provider != target.Provider || !reflect.DeepEqual(runArgv, wantArgv) || !reflect.DeepEqual(startArgv, wantArgv) {
			t.Fatalf("review attempt %d runtime/start argv = %#v / %q, want %q", i, run, starts[i].Argv, wantArgv)
		}
		if attempt.Stage == "work" {
			assertWorkerProcessMounts(t, suite.layout, target.Provider, target.Account(), run)
		} else if correction {
			assertLoopCorrectionMounts(t, suite.layout, target.Provider, target.Account(), run.Mounts)
		} else {
			assertLoopReviewMounts(t, suite.layout, target.Provider, target.Account(), run.Mounts)
		}
		assertDirectEnvironment(t, run.Environment, suite.allCredKeys, target.Provider, directProviderContracts[target.Provider], target.Model, target.Effort)
		assertDirectEnvironment(t, starts[i].Environment, suite.allCredKeys, target.Provider, directProviderContracts[target.Provider], target.Model, target.Effort)
		agent, ok := agents.Get(target.Provider)
		if !ok {
			t.Fatalf("review attempt %d provider %q is unregistered", i, target.Provider)
		}
		for _, flag := range agent.Stream().Flags {
			if processSafeFlag(flag) && !slices.Contains(run.ProviderArgv, flag) {
				t.Fatalf("review attempt %d %s missing streaming flag %q in %q", i, attempt.Stage, flag, run.ProviderArgv)
			}
		}
		wantExit := 0
		if attempt.Result != "complete" && attempt.Result != "complete-gated" &&
			attempt.Result != "decision-complete" &&
			attempt.Result != "complete-forged-archive-binding" && attempt.Result != "repair-binding" &&
			attempt.Result != "repair-review-binding" && attempt.Result != "repair-older-binding" &&
			attempt.Result != "repair-older-binding-blocked" &&
			attempt.Result != "repair-older-binding-changed-descendant" && attempt.Result != "verify-only" &&
			attempt.Result != "verify-only-after-block" &&
			attempt.Result != "second-binding" && attempt.Result != "pass" && attempt.Result != "pass-gated" && attempt.Result != "pass-host-completion" &&
			attempt.Result != "pass-with-host" && attempt.Result != "pass-with-subject-and-host" && attempt.Result != "pass-with-descendant" &&
			attempt.Result != "pass-corrected" && attempt.Result != "reopen" && attempt.Result != "reopen-gated" &&
			attempt.Result != "reopen-injection" && attempt.Result != "reopen-corrected" &&
			attempt.Result != "malformed-review" && attempt.Result != "malformed-review-corrected" &&
			!slices.Contains([]string{"pass-codex-footer", "reopen-codex-footer", "pass-codex-footer-echo", "reopen-codex-footer-echo", "pass-codex-echo-footer", "reopen-codex-echo-footer", "pass-codex-split-footer-echo"}, attempt.Result) {
			wantExit = 23
		}
		if attempt.Result == "wait" {
			wantExit = 130
		} else if attempt.Result == "background-drained-review" || attempt.Result == "background-drained-review-host-completion" {
			wantExit = 190
		} else if attempt.Result == "background-timeout-review" {
			wantExit = 191
		}
		if exits[i].ExitCode == nil || *exits[i].ExitCode != wantExit {
			t.Fatalf("review attempt %d provider exit = %#v, want %d", i, exits[i], wantExit)
		}
	}
}

func assertLoopCorrectionMounts(t *testing.T, layout procharness.Layout, provider, account string, mounts []processMount) {
	t.Helper()
	repo := processTracePath(layout.Root, layout.Repo)
	profile := processNativeHome(t, layout, provider, account, layout.Repo)
	profileTarget := processProfileTarget(provider)
	foundProfile := false
	for _, mount := range mounts {
		if mount.Source == repo {
			t.Fatalf("format correction retained repository mount %#v", mount)
		}
		if mount.Source == profile && mount.Target == profileTarget && !mount.ReadOnly {
			foundProfile = true
		}
	}
	if !foundProfile {
		t.Fatalf("format correction missing writable %s profile mount in %#v", provider, mounts)
	}
}

// Review commands carry an exact native session in addition to the ordinary headless argv.
// Strip only that dynamic pair so the contract assertion can keep comparing every stable arg.
func normalizeLoopReviewSessionArgv(t *testing.T, provider string, argv []string, resume bool) ([]string, string) {
	t.Helper()
	out := slices.Clone(argv)
	if provider == "codex" {
		if !resume {
			return out, ""
		}
		execHash := processTraceArgv([]string{"codex", "exec"})[1]
		resumeHash := processTraceArgv([]string{"codex", "resume"})[1]
		if len(out) < 4 || out[1] != execHash || out[2] != resumeHash {
			t.Fatalf("codex review correction has no exact resume argv: %q", argv)
		}
		session := out[3]
		return append(out[:2], out[4:]...), session
	}

	flag := "--session-id"
	if resume {
		flag = "--resume"
	}
	if provider == "antigravity" {
		// agy names its own conversation: a fresh review carries none, a correction continues it.
		if !resume {
			return out, ""
		}
		flag = "--conversation"
	}
	i := slices.Index(out, flag)
	if i < 0 || i+1 >= len(out) {
		t.Fatalf("%s review argv is missing %s and its session: %q", provider, flag, argv)
	}
	session := out[i+1]
	return append(out[:i], out[i+2:]...), session
}

func loopPromptIndex(provider string, argv []string) (int, bool) {
	if provider == "codex" && len(argv) > 0 {
		return len(argv) - 1, true
	}
	for i := len(argv) - 2; i >= 0; i-- {
		if argv[i] == "-p" {
			return i + 1, true
		}
	}
	return 0, false
}

func assertLoopReviewMounts(t *testing.T, layout procharness.Layout, provider, account string, mounts []processMount) {
	t.Helper()
	repo := processTracePath(layout.Root, layout.Repo)
	profile := processNativeHome(t, layout, provider, account, layout.Repo)
	profileTarget := processProfileTarget(provider)
	foundRepo, foundProfile := false, false
	for _, mount := range mounts {
		switch {
		case mount.Source == repo && mount.Target == repo && mount.ReadOnly:
			foundRepo = true
		case mount.Source == profile && mount.Target == profileTarget && !mount.ReadOnly:
			foundProfile = true
		case mount.Named:
			if mount.ReadOnly || (mount.Source != processCacheVolume("coop-cache-<project>")) {
				t.Errorf("invalid review named mount %#v", mount)
			}
		case recordedHistorySidecar(mount, provider, profile, profileTarget), recordedClientInputs(mount, provider):
			continue
		case !mount.ReadOnly:
			t.Errorf("unexpected writable review mount %#v", mount)
		case !recordedGeneratedMountPath(mount.Source):
			t.Errorf("review read-only mount did not come from generated fixture state: %#v", mount)
		}
	}
	if !foundRepo || !foundProfile {
		t.Fatalf("review mounts repo/profile = %v/%v in %#v", foundRepo, foundProfile, mounts)
	}
}

func assertLoopReviewRepoMount(t *testing.T, layout procharness.Layout, mounts []processMount, readOnly bool) {
	t.Helper()
	repo := processTracePath(layout.Root, layout.Repo)
	queue := processTracePath(layout.Root, filepath.Join(layout.Repo, tasksRoot))
	var matches, protected []processMount
	for _, mount := range mounts {
		if !readOnly && mount.Source == repo {
			t.Fatalf("live review mount %#v", mount)
		}
		if mount.Target == repo {
			if readOnly && mount.Source != repo {
				t.Fatalf("unexpected read-only source %#v", mount)
			}
			if !readOnly {
				prefix := fmt.Sprintf("<root>/home/.local/state/coop/forks/%x/local-reviews/", sha256.Sum256([]byte(layout.Repo)))
				rel, ok := strings.CutPrefix(mount.Source, prefix)
				key, suffix, cut := strings.Cut(rel, "/checkout-")
				if !ok || !cut || len(key) != 64 || len(suffix) != 8 || strings.Trim(key+suffix, "0123456789abcdef") != "" {
					t.Fatalf("invalid reviewer checkout %#v", mount)
				}
			}
			matches = append(matches, mount)
		}
		// Writable review gets a read-only snapshot of the host queue, not a live bind.
		if mount.Target == queue {
			protected = append(protected, mount)
		}
	}
	if len(matches) != 1 || matches[0].ReadOnly != readOnly {
		t.Fatalf("review repo mount = %#v, want exactly one read-only=%v mount", matches, readOnly)
	}
	if !readOnly && (len(protected) != 1 || !protected[0].ReadOnly ||
		!strings.HasPrefix(protected[0].Source, "<root>/xdg/state/coop/runfiles/coop-run-") ||
		!strings.Contains(protected[0].Source, "/coop-readonly-") || !strings.HasSuffix(protected[0].Source, "/tree")) {
		t.Fatalf("repository-writable review task mounts = %#v, want one read-only queue snapshot", protected)
	}
}
