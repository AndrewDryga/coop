//go:build providere2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestProviderScriptedLoopRecoveryProcess(t *testing.T) {
	suite := newLoopProcessSuite(t)

	t.Run("all directed provider rotations", func(t *testing.T) {
		pairs := 0
		for _, source := range suite.providers {
			for _, destination := range suite.providers {
				if source == destination {
					continue
				}
				pairs++
				t.Run(source+"-to-"+destination, func(t *testing.T) {
					resetLoopProcessRepo(t, suite)
					t.Cleanup(func() { logLoopProcessFailure(t, suite) })
					taskID := "rotation-" + source + "-to-" + destination
					seedLoopProcessTask(t, suite.layout.Repo, taskID)
					sourceTarget := loopRecoveryTarget(source, "rotation-"+source, "work")
					destinationTarget := loopRecoveryTarget(destination, "rotation-"+destination, "work")
					writeLoopRecoveryPreset(t, suite, "rotation", []string{sourceTarget, destinationTarget})
					attempts := []loopProcessAttempt{
						{Target: sourceTarget, Stage: "work", Result: "rate-limit"},
						{Target: destinationTarget, Stage: "work", Result: "complete"},
					}
					suite.reset(t, loopRecoveryScenario(taskID, attempts))
					result := runLoopRecovery(t, suite, "rotation")
					visible := visibleProcessText(result.Stderr)
					if result.Err != nil || result.ExitCode != 0 ||
						!strings.Contains(visible, sourceTarget+" reached its usage limit, continuing with "+destinationTarget) {
						t.Fatalf("directed rotation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
					}
					trace := readProcessTrace(t, suite.layout.Trace)
					assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
					destinationParsed, _ := agents.ParseTarget(destinationTarget)
					assertLoopProcessResult(t, suite, destination, taskID, destinationParsed.Model, destinationParsed.Effort, destinationParsed.Account(), suite.repoHead, 2, false)
					records := readLoopStageRecords(t, suite)
					if records[0].Provider != source || records[0].Outcome != "rate_limit" || records[0].Exit != 23 || len(records[0].Finished) != 0 || records[1].Provider != destination || records[1].Outcome != "success" || records[1].Exit != 0 {
						t.Fatalf("directed rotation telemetry = %#v", records)
					}
					assertProcessTraceGone(t, trace)
				})
			}
		}
		if pairs != len(suite.providers)*(len(suite.providers)-1) || pairs != 12 {
			t.Fatalf("directed provider pairs = %d, want registry-derived 12", pairs)
		}
	})

	t.Run("Claude terminal credit limit rotates account then provider", func(t *testing.T) {
		// Built-in attempts always stream now, so the terminal credit-limit signal has exactly
		// one shape: the structured assistant notice. (The plain-stdout probe remains only for
		// custom work commands, which never reach this rotation.)
		resetLoopProcessRepo(t, suite)
		taskID := "claude-credit-limit-structured-stream"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		targets := []string{
			loopRecoveryTarget("claude", "claude-fable-5", "personal"),
			loopRecoveryTarget("claude", "claude-fable-5", "work"),
			loopRecoveryTarget("codex", "gpt-5.6-sol", "personal"),
		}
		writeLoopRecoveryPreset(t, suite, "claude-credit-limit", targets)
		attempts := []loopProcessAttempt{
			{Target: targets[0], Stage: "work", Result: "claude-credit-limit"},
			{Target: targets[1], Stage: "work", Result: "claude-credit-limit"},
			{Target: targets[2], Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecoveryPTY(t, suite, "claude-credit-limit")
		output := result.Stdout + result.Stderr
		visible := visibleProcessText(output)
		notice := "You have reached your Fable 5 limit. Run /usage-credits to continue or switch models with /model."
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(visible, targets[0]+" reached its usage limit, continuing with "+targets[1]) ||
			!strings.Contains(visible, targets[1]+" reached its usage limit, continuing with "+targets[2]) ||
			strings.Contains(visible, "Stopped after") || !strings.Contains(visible, notice) {
			t.Fatalf("Claude credit-limit rotation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		parsed, _ := agents.ParseTarget(targets[2])
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 3, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 ||
			records[0].Outcome != "rate_limit" || records[0].Provider != "claude" || records[0].Account != "personal" ||
			records[1].Outcome != "rate_limit" || records[1].Provider != "claude" || records[1].Account != "work" ||
			records[2].Outcome != "success" || records[2].Provider != "codex" {
			t.Fatalf("Claude credit-limit rotation telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("authentication fails fast for every provider", func(t *testing.T) {
		for _, provider := range suite.providers {
			t.Run(provider, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				taskID := "authentication-" + provider
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget(provider, "auth-model", "work")
				attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: "authentication"}}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				result := runLoopRecovery(t, suite, target)
				if result.ExitCode == 0 || !strings.Contains(result.Stderr, "coop login "+provider+"@work") || strings.Contains(result.Stderr, "Continuing with") || strings.Contains(result.Stderr, "Retrying in") {
					t.Fatalf("authentication failure = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				trace := readProcessTrace(t, suite.layout.Trace)
				assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
				records := readLoopStageRecords(t, suite)
				if len(records) != 1 || records[0].Outcome != "authentication" {
					t.Fatalf("authentication telemetry = %#v", records)
				}
				assertLoopTaskRecoverable(t, suite, taskID)
				assertProcessTraceGone(t, trace)
			})
		}
	})

	// The complement of the fast-fail case above: one dead credential must not abandon a queue that
	// a second signed-in account can still drain. This is the failure that motivated the rotation —
	// an expired refresh token on rung 1 burned a 133-task overnight run while rung 2 sat idle.
	t.Run("authentication rotates past a dead credential", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "authentication-rotation"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		dead := loopRecoveryTarget("claude", "auth-model", "personal")
		healthy := loopRecoveryTarget("claude", "auth-model", "work")
		writeLoopRecoveryPreset(t, suite, "auth-rotation", []string{dead, healthy})
		attempts := []loopProcessAttempt{
			{Target: dead, Stage: "work", Result: "authentication"},
			{Target: healthy, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, "auth-rotation")
		if result.Err != nil || result.ExitCode != 0 ||
			// The rung carries a model and an effort, so the headline names the whole target.
			!strings.Contains(result.Stderr, dead+" could not sign in") ||
			!strings.Contains(result.Stderr, "coop login claude@personal") ||
			strings.Contains(result.Stderr, "Retrying in") {
			t.Fatalf("authentication rotation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		parsed, _ := agents.ParseTarget(healthy)
		assertLoopProcessResult(t, suite, "claude", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "authentication" || records[0].Account != "personal" ||
			records[1].Outcome != "success" || records[1].Account != "work" {
			t.Fatalf("authentication rotation telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("output exhaustion resumes the same target", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "output-resume-codex"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "output-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "output-limit"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "The model reached its response limit.") || strings.Contains(result.Stderr, "Continuing with") {
			t.Fatalf("output resume = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if records[0].Outcome != "output_limit" || records[0].Exit != 23 || records[0].Retries != 1 || records[1].Outcome != "success" || records[1].Exit != 0 {
			t.Fatalf("output resume telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("ordinary failures and diagnostic prose do not rotate", func(t *testing.T) {
		for _, resultKind := range []string{"ordinary", "ambiguous-limit-prose", "ambiguous-auth-prose"} {
			t.Run(resultKind, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				taskID := "ordinary-" + resultKind
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget("codex", "ordinary-model", "work")
				writeLoopRecoveryPreset(t, suite, "ordinary", []string{target, loopRecoveryTarget("claude", "must-not-run", "work")})
				attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: resultKind}}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				process := startLoopRecovery(t, suite, "ordinary")
				defer process.Cleanup()
				awaitLoopProcessOutput(t, process, "Retrying in 10 seconds · attempt 2 of 5.")
				if err := process.SignalGroup(syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				got := process.Wait(ctx)
				cancel()
				if got.ExitCode == 0 || strings.Contains(got.Stderr, "switching to") {
					t.Fatalf("ordinary classification = exit %d err %v\nstdout:\n%s\nstderr:\n%s", got.ExitCode, got.Err, got.Stdout, got.Stderr)
				}
				trace := readProcessTrace(t, suite.layout.Trace)
				assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
				records := readLoopStageRecords(t, suite)
				if len(records) != 1 || records[0].Outcome != "process_failure" {
					t.Fatalf("ordinary telemetry = %#v, want process_failure", records)
				}
				assertLoopTaskRecoverable(t, suite, taskID)
				assertProcessTraceGone(t, trace)
			})
		}
	})

	t.Run("streamed malformed and truncated events fail closed", func(t *testing.T) {
		for _, resultKind := range []string{"malformed", "truncated"} {
			t.Run(resultKind, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				taskID := "stream-" + resultKind
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget("codex", "stream-model", "work")
				attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: resultKind}}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				process := startLoopRecoveryPTY(t, suite, target)
				defer process.Cleanup()
				awaitLoopProcessOutput(t, process, "Retrying in 10 seconds · attempt 2 of 5.")
				// Signal coop directly, not the group: under the script(1) PTY a group signal makes
				// util-linux script own the exit code (it exits 0, "Session terminated, killing
				// shell"), but signaling the child lets script report coop's real code via -e — the
				// same reason the hard-interrupt case below targets coop's PID.
				coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
				if err := syscall.Kill(coopPID, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				result := process.Wait(ctx)
				cancel()
				if result.ExitCode == 0 || strings.Contains(result.Stderr, "Continuing with") {
					t.Fatalf("stream failure = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				trace := readProcessTrace(t, suite.layout.Trace)
				assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
				records := readLoopStageRecords(t, suite)
				if len(records) != 1 || records[0].Outcome != "malformed_stream" {
					t.Fatalf("stream failure telemetry = %#v, want malformed_stream", records)
				}
				assertLoopTaskRecoverable(t, suite, taskID)
				assertProcessTraceGone(t, trace)
			})
		}
	})

	t.Run("cooling is scoped by account and model", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "target-scoped-cooling"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		targets := []string{
			loopRecoveryTarget("claude", "same-model", "personal"),
			loopRecoveryTarget("claude", "same-model", "work"),
			loopRecoveryTarget("claude", "other-model", "personal"),
		}
		writeLoopRecoveryPreset(t, suite, "cooling", targets)
		attempts := []loopProcessAttempt{
			{Target: targets[0], Stage: "work", Result: "rate-limit"},
			{Target: targets[1], Stage: "work", Result: "rate-limit"},
			{Target: targets[2], Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, "cooling")
		if result.Err != nil || result.ExitCode != 0 {
			t.Fatalf("target cooling = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		parsed, _ := agents.ParseTarget(targets[2])
		assertLoopProcessResult(t, suite, "claude", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 3, false)
		assertProcessTraceGone(t, trace)
	})

	t.Run("all targets limited wait is cancelable", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "all-targets-limited"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		var targets []string
		var attempts []loopProcessAttempt
		for _, provider := range suite.providers {
			target := loopRecoveryTarget(provider, "limited-"+provider, "work")
			targets = append(targets, target)
			attempts = append(attempts, loopProcessAttempt{Target: target, Stage: "work", Result: "rate-limit"})
		}
		writeLoopRecoveryPreset(t, suite, "all-limited", targets)
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecovery(t, suite, "all-limited")
		defer process.Cleanup()
		awaitLoopProcessOutput(t, process, "All configured agents have reached their usage limits.")
		if err := process.SignalGroup(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		if result.ExitCode == 0 {
			t.Fatalf("all-limited cancellation = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		for _, record := range readLoopStageRecords(t, suite) {
			if record.Outcome != "rate_limit" {
				t.Fatalf("all-limited telemetry = %#v", readLoopStageRecords(t, suite))
			}
		}
		assertLoopTaskRecoverable(t, suite, taskID)
		assertProcessTraceGone(t, trace)
	})

	t.Run("all targets limited wait resumes work", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "all-targets-limited-resume"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		targets := []string{
			loopRecoveryTarget("claude", "limited-fable", "personal"),
			loopRecoveryTarget("claude", "limited-fable", "work"),
			loopRecoveryTarget("codex", "limited-sol", "personal"),
		}
		writeLoopRecoveryPreset(t, suite, "all-limited-resume", targets)
		// Only the last target gets the short reset. Had the first one been short, a slow host
		// could let it expire before the third limit, and the loop would rightly rotate back to it
		// without waiting. Hour-long earlier cooldowns cannot expire, so the third limit always
		// leaves every target cooling, and the loop parks on the soonest reset and resumes there.
		attempts := []loopProcessAttempt{
			{Target: targets[0], Stage: "work", Result: "rate-limit"},
			{Target: targets[1], Stage: "work", Result: "rate-limit"},
			{Target: targets[2], Stage: "work", Result: "rate-limit-short"},
			{Target: targets[2], Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		// The all-limited wait never sleeps less than ladder's 10s floor; the per-attempt budget
		// covers it.
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		defer cancel()
		result := procharness.Run(ctx, loopRecoveryCommand(suite, "all-limited-resume"))
		output := result.Stdout + result.Stderr
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "All configured agents have reached their usage limits.") ||
			!strings.Contains(output, "fixture-loop-complete-codex") ||
			strings.Contains(output, "Stopped after") {
			t.Fatalf("all-limited wait/resume = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		parsed, _ := agents.ParseTarget(targets[2])
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 4, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 4 {
			t.Fatalf("all-limited wait/resume telemetry = %#v", records)
		}
		for i := range 3 {
			if records[i].Outcome != "rate_limit" || records[i].Exit != 23 {
				t.Fatalf("all-limited wait/resume telemetry = %#v", records)
			}
		}
		if records[3].Outcome != "success" || records[3].Exit != 0 {
			t.Fatalf("all-limited wait/resume telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("interrupted provider resumes the same task", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "interrupted-resume"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "resume-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		scenario := loopRecoveryScenario(taskID, attempts)
		suite.reset(t, scenario)
		process := startLoopRecovery(t, suite, target)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		assertProcessLeaseHeld(t, suite.layout, taskID, "codex", target)
		// SIGTERM is the hard stop; a first SIGINT would let this waiting attempt finish.
		if err := process.SignalGroup(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		first := process.Wait(ctx)
		cancel()
		if first.ExitCode == 0 {
			t.Fatalf("interrupted loop unexpectedly succeeded: %#v", first)
		}
		firstTrace := readProcessTrace(t, suite.layout.Trace)
		assertLoopTaskRecoverable(t, suite, taskID)
		assertProcessTraceGone(t, firstTrace)
		// The redirected loop handles the stop signal itself now — the box is torn down and
		// the attempt is recorded as interrupted before exit. Clear that run's telemetry so
		// the resumed run's records stand alone below.
		interruptedRecords := readLoopStageRecords(t, suite)
		if len(interruptedRecords) != 1 || interruptedRecords[0].Outcome != "interrupted" {
			t.Fatalf("interrupted attempt telemetry = %#v", interruptedRecords)
		}
		interruptedPaths, err := loopStageTelemetryPaths(suite.layout.Repo)
		if err != nil || len(interruptedPaths) != 1 {
			t.Fatalf("interrupted telemetry files = %v, %v", interruptedPaths, err)
		}
		if err := os.Remove(interruptedPaths[0]); err != nil {
			t.Fatal(err)
		}

		suite.reset(t, scenario)
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-cursor.json"), []byte("{\"index\":1}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runLoopRecovery(t, suite, target)
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "fixture-loop-complete-codex") {
			t.Fatalf("resumed loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts[1:])
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 1, false)
		assertProcessTraceGone(t, trace)
	})

	// 2026-11-05: script(1) runs coop as the leader of its own session on the pty, so stopping a
	// terminal-bound loop at its deadline kills only script. coop learns of it from the hangup and
	// removes its box while it still holds the checkout. A loop started at once waits for that
	// teardown instead of being turned away as "already working".
	t.Run("a loop started while a terminal loop stops waits for it", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "terminal-deadline"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "deadline-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		terminal := startLoopRecoveryPTY(t, suite, target)
		defer terminal.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		stopping := awaitDescendantPID(t, terminal.PID(), filepath.Base(suite.coopBin))
		release := holdLoopRuntime(t, suite, "runtime-teardown-hold")
		deadline, cancel := context.WithCancel(context.Background())
		cancel()
		if first := terminal.Wait(deadline); first.ExitCode == 0 {
			t.Fatalf("the terminal loop outlived its deadline: %#v", first)
		}
		// The orphaned loop is now removing its box, held there, with the checkout still locked.
		awaitProcessEvent(t, suite.layout.Trace, "runtime", "teardown-hold")
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-cursor.json"), []byte("{\"index\":1}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		next := startLoopRecovery(t, suite, target)
		defer next.Cleanup()
		awaitLoopProcessOutput(t, next, fmt.Sprintf("Waiting for the loop that is stopping in this checkout (pid %d", stopping))
		release()
		ctx, cancelNext := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := next.Wait(ctx)
		cancelNext()
		if result.Err != nil || result.ExitCode != 0 || strings.Contains(result.Stderr, "already working") ||
			!strings.Contains(result.Stdout, "fixture-loop-complete-codex") {
			t.Fatalf("loop started beside a stopping one = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("the waiting loop did not finish the task")
		}
		awaitProcessGone(t, stopping)
	})

	t.Run("removed interrupted completion stays removed on restart", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "removed-interrupted-completion"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("codex", "removed-work-model", "work")
		review := loopRecoveryTarget("antigravity", "removed-review-model", "work")
		writeLoopReviewConfig(t, suite, []string{review}, nil, nil, 3)
		scenario := loopRecoveryScenario(taskID, []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: review, Stage: "between", Result: "reopen-wait"},
		})
		suite.reset(t, scenario)
		process := startLoopRecovery(t, suite, work)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		// Crash the CONTROLLER only — the box runs in its own process group (the provider
		// watchdog's cancel seam) and survives its killed client, exactly like a real
		// container — then reap the orphan as the container runtime would.
		if err := syscall.Kill(process.PID(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		killed := process.Wait(ctx)
		cancel()
		if killed.ExitCode == 0 {
			t.Fatalf("killed loop unexpectedly succeeded: %#v", killed)
		}
		killedTrace := readProcessTrace(t, suite.layout.Trace)
		terminateOrphanedProviders(t, killedTrace)
		assertProcessTraceGone(t, killedTrace)
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("fixture did not leave a completed task under the killed controller")
		}

		ctx, cancel = context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		removed := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "rm", taskID, "--yes"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20,
		})
		cancel()
		if removed.Err != nil || removed.ExitCode != 0 {
			t.Fatalf("tasks rm after killed loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", removed.ExitCode, removed.Err, removed.Stdout, removed.Stderr)
		}
		for _, state := range taskStates {
			if pathExists(filepath.Join(suite.layout.Repo, tasksRoot, state, taskID)) {
				t.Fatalf("tasks rm left %s in %s", taskID, state)
			}
		}

		suite.reset(t, scenario)
		restart := runLoopRecovery(t, suite, work)
		if restart.Err != nil || restart.ExitCode != 0 {
			t.Fatalf("restart after tasks rm = exit %d err %v\nstdout:\n%s\nstderr:\n%s", restart.ExitCode, restart.Err, restart.Stdout, restart.Stderr)
		}
		if trace := readProcessTrace(t, suite.layout.Trace); loopTraceHasAttempt(trace) {
			t.Fatalf("restart resurrected removed task in a provider attempt:\n%#v", trace)
		}
		for _, state := range taskStates {
			if pathExists(filepath.Join(suite.layout.Repo, tasksRoot, state, taskID)) {
				t.Fatalf("restart resurrected %s in %s", taskID, state)
			}
		}
	})

	t.Run("interrupted completion is reconciled before cleanup", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result string
		}{
			{name: "bound", result: "complete-wait"},
			{name: "unbound", result: "unbound-wait"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				taskID := "interrupted-completion-" + tc.name
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget("codex", "completion-model", "work")
				attempt := loopProcessAttempt{Target: target, Stage: "work", Result: tc.result}
				suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{attempt}))
				process := startLoopRecovery(t, suite, target)
				defer process.Cleanup()
				awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
				if len(taskExecutionIDs(t, suite, taskID)) != 1 {
					t.Fatalf("the running box of %s has no execution record to follow", taskID)
				}
				// Crash the CONTROLLER between the provider's completion and host
				// finalization — kill only coop (a graceful stop signal would now finalize
				// cleanly), then reap the surviving box as the container runtime would.
				if err := syscall.Kill(process.PID(), syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				first := process.Wait(ctx)
				cancel()
				if first.ExitCode == 0 {
					t.Fatalf("interrupted completion unexpectedly succeeded: %#v", first)
				}
				firstTrace := readProcessTrace(t, suite.layout.Trace)
				terminateOrphanedProviders(t, firstTrace)
				assertProcessTraceGone(t, firstTrace)
				done := filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)
				_, metadataPath := processLeaseRecordPaths(t, suite.layout, taskID)
				if !fileExists(metadataPath) {
					t.Fatal("interrupted done task did not retain host lease metadata")
				}
				// The killed controller's lifeline removes its box, and with it the box's record.
				suite.awaitOrphanedLifelines(t)
				if ids := taskExecutionIDs(t, suite, taskID); len(ids) != 0 {
					t.Fatalf("the killed controller's execution record %v outlived its box", ids)
				}
				// The folder sits in done, but Coop has not accepted it: the listing says so on its row.
				row := unacceptedCompletionMarker + "\n    " + taskID + "\n"
				if listing := runQueueCommand(t, suite, "tasks"); listing.ExitCode != 0 || !strings.Contains(listing.Stdout, row) {
					t.Fatalf("coop tasks after the kill = exit %d, want the row to end with %q:\n%s", listing.ExitCode, row, listing.Stdout)
				}
				draft := lastLoopWorker(t, suite)
				crashParent := loopProcessGit(t, suite, "rev-parse", "HEAD")
				if loopProcessGit(t, suite, "-C", draft, "rev-parse", "HEAD^") != crashParent {
					t.Fatal("crashed worker changed the project branch")
				}

				suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{{Target: target, Stage: "work", Result: "repair-binding"}}))
				restart := runLoopRecovery(t, suite, target)
				trace := readProcessTrace(t, suite.layout.Trace)
				if restart.Err != nil || restart.ExitCode != 0 || !loopTraceHasAttempt(trace) {
					t.Fatalf("completion restart = exit %d err %v trace=%#v\nstdout:\n%s\nstderr:\n%s", restart.ExitCode, restart.Err, trace, restart.Stdout, restart.Stderr)
				}
				if pathExists(filepath.Join(done, "tmp")) {
					t.Fatal("resumed interrupted completion retained tmp")
				}
				if pathExists(metadataPath) {
					t.Fatal("resumed interrupted completion retained host lease metadata")
				}
				if listing := runQueueCommand(t, suite, "tasks"); listing.ExitCode != 0 || strings.Contains(listing.Stdout, unacceptedCompletionMarker) {
					t.Fatalf("coop tasks after the restart = exit %d, still marks the accepted task:\n%s", listing.ExitCode, listing.Stdout)
				}
				if ids := taskExecutionIDs(t, suite, taskID); len(ids) != 0 {
					t.Fatalf("execution records %v remain after the restart", ids)
				}
				parsed, _ := agents.ParseTarget(target)
				assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), crashParent, 1, tc.name == "bound")
				assertProcessTraceGone(t, trace)
			})
		}
	})
}

// unacceptedCompletionMarker is how coop tasks marks a done task a killed loop moved before Coop
// accepted it.
const unacceptedCompletionMarker = "Its loop stopped before co:op accepted it · finish it: coop loop"

// taskExecutionIDs lists the execution records coop tasks watch --json binds to taskID.
func taskExecutionIDs(t *testing.T, suite *directProcessSuite, taskID string) []string {
	t.Helper()
	watch := runQueueCommand(t, suite, "tasks", "watch", "--json")
	var board struct {
		Executions []struct {
			Record struct {
				ID   string `json:"id"`
				Task *struct {
					ID string `json:"id"`
				} `json:"task"`
			}
		} `json:"executions"`
	}
	if err := json.Unmarshal([]byte(watch.Stdout), &board); watch.ExitCode != 0 || err != nil {
		t.Fatalf("coop tasks watch --json = exit %d, %v\n%s", watch.ExitCode, err, watch.Stdout)
	}
	var ids []string
	for _, execution := range board.Executions {
		if execution.Record.Task != nil && execution.Record.Task.ID == taskID {
			ids = append(ids, execution.Record.ID)
		}
	}
	return ids
}

var processANSI = regexp.MustCompile(`\x1b\[[0-9;]*[[:alpha:]]`)

func visibleProcessText(output string) string {
	return strings.Join(strings.Fields(processANSI.ReplaceAllString(output, "")), " ")
}

func loopRecoveryScenario(taskID string, attempts []loopProcessAttempt) loopProcessScenario {
	target, err := agents.ParseTarget(attempts[0].Target)
	if err != nil {
		panic(err)
	}
	return loopProcessScenario{Version: 6, Provider: target.Provider, ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts}}
}

func loopRecoveryTarget(provider, model, account string) string {
	target := provider + ":" + model
	if effort := directLabelEffort(provider); effort != "" {
		target += "/" + effort
	}
	return target + "@" + account
}

func writeLoopRecoveryPreset(t *testing.T, suite *directProcessSuite, name string, targets []string) {
	t.Helper()
	repo := suite.layout.Repo
	dir := filepath.Join(repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "lead: {agent: [" + strings.Join(targets, ", ") + "]}\n"
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	suite.approveFixtureAccounts(t)
}

func runLoopRecovery(t *testing.T, suite *directProcessSuite, target string) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	defer cancel()
	return procharness.Run(ctx, loopRecoveryCommand(suite, target))
}

func runLoopRecoveryPTY(t *testing.T, suite *directProcessSuite, target string) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	defer cancel()
	return procharness.Run(ctx, terminalLoopCommand(t, loopRecoveryCommand(suite, target)))
}

func startLoopRecovery(t *testing.T, suite *directProcessSuite, target string) *procharness.Process {
	t.Helper()
	process, err := procharness.Start(loopRecoveryCommand(suite, target))
	if err != nil {
		t.Fatal(err)
	}
	return process
}

func startLoopRecoveryPTY(t *testing.T, suite *directProcessSuite, target string) *procharness.Process {
	t.Helper()
	command := terminalLoopCommand(t, loopRecoveryCommand(suite, target))
	process, err := procharness.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	return process
}

func terminalLoopCommand(t *testing.T, base procharness.Command) procharness.Command {
	t.Helper()
	path, err := exec.LookPath("script")
	if err != nil {
		t.Fatal("script(1) is required for terminal-bound loop coverage")
	}
	command := procharness.Command{
		Path: path, Dir: base.Dir, Env: base.Env, MaxOutput: base.MaxOutput,
		KillGrace: base.KillGrace,
	}
	switch runtime.GOOS {
	case "darwin", "freebsd":
		command.Args = append([]string{"-q", "/dev/null", base.Path}, base.Args...)
	case "linux":
		parts := append([]string{base.Path}, base.Args...)
		for i := range parts {
			parts[i] = shellQuote(parts[i])
		}
		command.Args = []string{"-qefc", strings.Join(parts, " "), "/dev/null"}
	default:
		t.Skipf("terminal-bound loop coverage is unsupported on %s", runtime.GOOS)
	}
	return command
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func awaitDescendantPID(t *testing.T, root int, executable string) int {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard: the suite's hundreds of process starts slow with load
	for time.Now().Before(deadline) {
		out, err := exec.Command("ps", "-axo", "pid=,ppid=,comm=").Output()
		if err == nil {
			type process struct {
				pid, parent int
				command     string
			}
			var processes []process
			for _, line := range strings.Split(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 3 {
					continue
				}
				pid, pidErr := strconv.Atoi(fields[0])
				parent, parentErr := strconv.Atoi(fields[1])
				if pidErr == nil && parentErr == nil {
					processes = append(processes, process{pid: pid, parent: parent, command: filepath.Base(fields[2])})
				}
			}
			descendants := map[int]bool{root: true}
			for range len(processes) {
				for _, process := range processes {
					if descendants[process.parent] {
						descendants[process.pid] = true
					}
				}
			}
			for _, process := range processes {
				if descendants[process.pid] && process.command == executable && !isBoxLifeline(process.pid) {
					return process.pid
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s descendant of pid %d appeared within %s", executable, root, wait.Deadline)
	return 0
}

// isBoxLifeline reports whether pid is a launch's box lifeline: the same executable as coop, and never
// the coop a test signals. (macOS ps cuts a column that is not the last, so this asks on its own.)
func isBoxLifeline(pid int) bool {
	out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), box.LifelineCommand)
}

func loopRecoveryCommand(suite *directProcessSuite, target string) procharness.Command {
	return procharness.Command{
		Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
		Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	}
}

func assertLoopAttemptContracts(t *testing.T, suite *directProcessSuite, trace []*processTrace, taskID string, attempts []loopProcessAttempt) {
	t.Helper()
	var runs, starts, exits []*processTrace
	for i, event := range trace {
		if event.Version != 1 || event.Sequence != i+1 || event.Event == "error" {
			t.Fatalf("invalid recovery trace event %d: %#v", i, event)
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
		t.Fatalf("attempt trace counts runs/starts/exits = %d/%d/%d, want %d\n%#v", len(runs), len(starts), len(exits), len(attempts), trace)
	}
	for i, attempt := range attempts {
		target, err := agents.ParseTarget(attempt.Target)
		if err != nil {
			t.Fatal(err)
		}
		provider := target.Provider
		prompt := loop.LoopWorkPrompt(suite.layout.Repo, tasksRoot, taskID, provider, nil, nil, false)
		// Built-in loop attempts always request the adapter stream — redirected runs
		// included — because it feeds the provider watchdog.
		argv, ok := loop.IterationCommand(provider, loopProcessArgv(provider, target.Model, target.Effort, prompt), nil)
		if !ok {
			t.Fatalf("provider %s has no streaming loop command", provider)
		}
		if attempt.Stage == "work" {
			argv = taskToolsArgv(provider, argv)
		}
		wantArgv := processTraceArgv(argv)
		run := runs[i].Run
		if run == nil || run.Provider != provider || !reflect.DeepEqual(run.ProviderArgv, wantArgv) {
			t.Fatalf("attempt %d runtime = %#v, want %s %q", i, run, provider, wantArgv)
		}
		assertWorkerProcessMounts(t, suite.layout, provider, target.Account(), run)
		assertDirectEnvironment(t, run.Environment, suite.allCredKeys, provider, directProviderContracts[provider], target.Model, target.Effort)
		if !reflect.DeepEqual(starts[i].Argv, wantArgv) {
			t.Fatalf("attempt %d provider argv = %q, want %q", i, starts[i].Argv, wantArgv)
		}
		assertDirectEnvironment(t, starts[i].Environment, suite.allCredKeys, provider, directProviderContracts[provider], target.Model, target.Effort)
		wantExit := 23
		if (strings.HasPrefix(attempt.Result, "complete") && attempt.Result != "complete-wait") ||
			(strings.HasPrefix(attempt.Result, "unbound") && attempt.Result != "unbound-wait") || attempt.Result == "repair-binding" {
			wantExit = 0
		} else if attempt.Result == "wait" {
			wantExit = 130
		} else if attempt.Result == "background-drained" || attempt.Result == "background-drained-complete" ||
			attempt.Result == "background-drained-review" {
			wantExit = 190
		} else if attempt.Result == "background-timeout" || attempt.Result == "background-timeout-after-restored-completion" ||
			attempt.Result == "background-timeout-review" {
			wantExit = 191
		}
		if exits[i].ExitCode == nil || *exits[i].ExitCode != wantExit {
			t.Fatalf("attempt %d provider exit = %#v, want %d", i, exits[i], wantExit)
		}
	}
}

func readLoopStageRecords(t *testing.T, suite *directProcessSuite) []loop.StageRecord {
	t.Helper()
	paths, err := loopStageTelemetryPaths(suite.layout.Repo)
	if err != nil || len(paths) != 1 {
		t.Fatalf("loop telemetry files = %v, %v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var records []loop.StageRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record loop.StageRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

func awaitLoopProcessOutput(t *testing.T, process *procharness.Process, needle string) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard: the suite's hundreds of process starts slow with load
	for time.Now().Before(deadline) {
		stdout, stderr := process.Output()
		if strings.Contains(stdout, needle) || strings.Contains(stderr, needle) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	stdout, stderr := process.Output()
	t.Fatalf("timed out after %s waiting for process output %q\nstdout:\n%s\nstderr:\n%s", wait.Deadline, needle, stdout, stderr)
}

func assertLoopTaskRecoverable(t *testing.T, suite *directProcessSuite, taskID string, expectedHead ...string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID, "task.md")); err != nil {
		t.Fatalf("recoverable task missing from in_progress: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(suite.layout.Repo, tasksRoot, stateDone))
	if err != nil || len(entries) != 0 {
		t.Fatalf("recoverable task appeared done: %v, %v", entries, err)
	}
	wantHead := suite.repoHead
	if len(expectedHead) > 0 {
		wantHead = expectedHead[0]
	}
	if head := loopProcessGit(t, suite, "rev-parse", "HEAD"); head != wantHead {
		t.Fatalf("recoverable task changed HEAD to %s, want %s", head, wantHead)
	}
}

// terminateOrphanedProviders reaps provider fixtures that survive a killed controller. The box
// runs in its own process group (the provider watchdog's cancel seam), so kill -9 of coop no
// longer takes the box down with it — matching a real container runtime, where the container
// outlives its client. The test stands in for that runtime's cleanup before asserting recovery.
func terminateOrphanedProviders(t *testing.T, trace []*processTrace) {
	t.Helper()
	for _, event := range trace {
		if event.Source == "provider" && event.Event == "ready" {
			_ = syscall.Kill(event.PID, syscall.SIGTERM)
		}
	}
}

func loopTraceHasAttempt(trace []*processTrace) bool {
	for _, event := range trace {
		if event.Event == "run" || event.Source == "provider" {
			return true
		}
	}
	return false
}

// Account rotation on the loop path, for EVERY provider.
//
// A limit is usually an account's, not a provider's: the same client on a second signed-in account
// is the cheapest way to keep draining, and only when those run out is switching provider the right
// move. That order was proven at process level for claude alone — through its structured
// credit-limit stream — which left the ordering itself untested for the other three.
//
// The limit here is the ordinary prose one every provider produces, which is also what
// ladder.DetectIterationLimit actually reads: there is no per-provider branch in it, so this is the
// real mechanism rather than a claude-shaped stand-in.
func TestProviderScriptedLoopRotatesAccountsBeforeProviders(t *testing.T) {
	suite := newLoopProcessSuite(t)

	for _, provider := range suite.providers {
		rescue := ""
		for _, other := range suite.providers {
			if other != provider {
				rescue = other
				break
			}
		}
		t.Run(provider, func(t *testing.T) {
			resetLoopProcessRepo(t, suite)
			t.Cleanup(func() { logLoopProcessFailure(t, suite) })
			taskID := "accounts-" + provider
			seedLoopProcessTask(t, suite.layout.Repo, taskID)
			targets := []string{
				loopRecoveryTarget(provider, "accounts-"+provider, "personal"),
				loopRecoveryTarget(provider, "accounts-"+provider, "work"),
				loopRecoveryTarget(rescue, "accounts-"+rescue, "work"),
			}
			writeLoopRecoveryPreset(t, suite, "accounts-"+provider, targets)
			attempts := []loopProcessAttempt{
				{Target: targets[0], Stage: "work", Result: "rate-limit"},
				{Target: targets[1], Stage: "work", Result: "rate-limit"},
				{Target: targets[2], Stage: "work", Result: "complete"},
			}
			suite.reset(t, loopRecoveryScenario(taskID, attempts))
			result := runLoopRecovery(t, suite, "accounts-"+provider)
			if result.Err != nil || result.ExitCode != 0 {
				t.Fatalf("%s account rotation = exit %d err %v\nstderr:\n%s", provider, result.ExitCode, result.Err, result.Stderr)
			}
			trace := readProcessTrace(t, suite.layout.Trace)
			assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
			// The order is the claim: the SECOND account of the same provider is tried before any
			// other provider, and each hop is recorded against the account that actually hit the limit.
			records := readLoopStageRecords(t, suite)
			if len(records) != 3 ||
				records[0].Provider != provider || records[0].Account != "personal" || records[0].Outcome != "rate_limit" ||
				records[1].Provider != provider || records[1].Account != "work" || records[1].Outcome != "rate_limit" ||
				records[2].Provider != rescue || records[2].Outcome != "success" {
				t.Fatalf("%s rotation telemetry = %#v", provider, records)
			}
			assertProcessTraceGone(t, trace)
		})
	}
}
