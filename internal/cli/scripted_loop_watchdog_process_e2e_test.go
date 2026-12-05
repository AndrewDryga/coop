//go:build providere2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// setLoopWatchdogDeadlines appends the internal COOP_PROVIDER_TIMEOUTS override to the suite's
// conf file so ONE subtest runs the real binary under short watchdog deadlines, restoring the
// original conf afterwards — the process-harness environment is allowlist-only, so the conf
// file is the deadline's channel into the host process.
func setLoopWatchdogDeadlines(t *testing.T, suite *directProcessSuite, value string) {
	t.Helper()
	conf := suite.layout.Conf
	original, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(conf, original, 0o600); err != nil {
			t.Errorf("restore suite conf: %v", err)
		}
	})
	updated := string(original) + "COOP_PROVIDER_TIMEOUTS=" + value + "\n"
	if err := os.WriteFile(conf, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
}

// holdLoopHostSetup blocks the host-side setup of every box run until the returned release is
// called — the fixture runtime holds its daemon probe while the file exists.
func holdLoopHostSetup(t *testing.T, suite *directProcessSuite) func() {
	t.Helper()
	return holdLoopRuntime(t, suite, "runtime-setup-hold")
}

// holdLoopRuntime creates one of the fixture runtime's hold files ("runtime-setup-hold" holds a box
// run's daemon probe, "runtime-teardown-hold" the removal of its task-channel volume) and returns
// its release. Idempotent, and released on cleanup so a failed assertion cannot leave the next
// subtest wedged.
func holdLoopRuntime(t *testing.T, suite *directProcessSuite, name string) func() {
	t.Helper()
	path := filepath.Join(suite.layout.State, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		if err := os.Remove(path); err != nil {
			t.Errorf("release %s: %v", name, err)
		}
	}
	t.Cleanup(release)
	return release
}

func TestProviderScriptedLoopWatchdogProcess(t *testing.T) {
	suite := newDirectProcessSuite(t)

	// Default-on, end to end: nobody armed this run. The override names ONE phase — the only
	// sanctioned way to watch a 10-minute deadline in a test, since it may shorten and nothing may
	// lengthen — and the phases it does not name keep coop's own values, which the announcement
	// prints. So a wedged provider CLI that would once have held the loop, the task lease, and the
	// credential until a human noticed is killed, retried, and the drain finishes on its own.
	t.Run("armed by default a silent provider cannot hold the loop", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=2s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-default-armed"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "wedged-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		// runLoopRecovery's own 20s ceiling is what "terminates within its budgets" means here:
		// nothing else stops an attempt that waits for a signal nobody sends, so a watchdog that
		// failed to fire would end this run as a harness kill instead of a finished drain.
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") ||
			!strings.Contains(output, "Starting a fresh attempt") {
			t.Fatalf("default-armed silence = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		// The kill names its clock AND the silence it observed, so the warning is actionable
		// without reading coop's source for what the outcome means.
		if !strings.Contains(output, "No first model action for 2s (start deadline 2s).") {
			t.Fatalf("timeout warning does not report the observed silence\nstdout:\n%s\nstderr:\n%s", result.Stdout, result.Stderr)
		}
		// The phases the override never named ran at the SHIPPED values — this is the default-on
		// proof: a disabled default would be announced as "disabled".
		if !strings.Contains(output, "start=2s idle=30m0s tool=2h0m0s attempt ceiling=48h0m0s") {
			t.Fatalf("unnamed phases did not keep the shipped armed defaults\nstdout:\n%s\nstderr:\n%s", result.Stdout, result.Stderr)
		}
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_start_timeout" || records[1].Outcome != "success" {
			t.Fatalf("default-armed telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	// The dangerous shape of a kill: the attempt had already moved the task to done and committed,
	// then went silent before the host could observe a trustworthy finish. A completion from an
	// attempt that had to be killed is not evidence, so it is restored — task actionable again, with
	// the informed-resume contract for the commit it left behind — and the retry closes it properly.
	t.Run("a killed attempt's completion is restored and reworked", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "idle=2s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-restored-completion"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "restore-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "complete-wait"},
			{Target: target, Stage: "work", Result: "repair-binding"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") ||
			!strings.Contains(output, "Starting a fresh attempt") {
			t.Fatalf("restored completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		log, err := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID, "log.md"))
		if err != nil || !strings.Contains(string(log), "the host watchdog killed this provider attempt after it stopped producing observable progress") {
			t.Fatalf("timed-out completion left no restore record in the task log: %q, %v", log, err)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_idle_timeout" || records[1].Outcome != "success" ||
			records[1].HeadBefore != records[0].HeadAfter {
			t.Fatalf("restored completion telemetry = %#v", records)
		}
		// The killed attempt's COMMIT survives its restored completion — only the completion was
		// untrustworthy — so the retry starts from it and amends it under the recovery contract:
		// the task ends done with exactly one binding whose parent is still the run's baseline.
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, true, records[0].HeadAfter)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("no first output rotates without cooling then completes", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=2s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-silent-start"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		targets := []string{
			loopRecoveryTarget("claude", "silent-model", "work"),
			loopRecoveryTarget("codex", "rescue-model", "work"),
		}
		writeLoopRecoveryPreset(t, suite.layout.Repo, "watchdog-start", targets)
		attempts := []loopProcessAttempt{
			{Target: targets[0], Stage: "work", Result: "wait"},
			{Target: targets[1], Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, "watchdog-start")
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") ||
			!strings.Contains(output, "Starting a fresh attempt with ") ||
			strings.Contains(output, "Task attempt failed") ||
			strings.Contains(output, "reached its usage limit") {
			t.Fatalf("silent start = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		parsed, _ := agents.ParseTarget(targets[1])
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Stage != "work" || records[0].Outcome != "provider_start_timeout" || records[0].Provider != "claude" ||
			records[1].Stage != "work" || records[1].Outcome != "success" || records[1].Provider != "codex" {
			t.Fatalf("silent start telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	// The same silence, through the two providers the process-level watchdog never covered. A
	// start timeout is decided from the provider's OWN first-output shape, so "claude went quiet"
	// proves nothing about antigravity: each client's stream is decoded by different code, and a decoder
	// that never reports activity would make a healthy provider look wedged (or a wedged one look
	// busy). Cheap to run, and it is the row the qualification map had marked unproven.
	for _, silent := range []struct{ quiet, rescue string }{
		{"antigravity", "codex"},
		{"grok", "codex"},
	} {
		t.Run("no first output from "+silent.quiet+" rotates and completes", func(t *testing.T) {
			setLoopWatchdogDeadlines(t, suite, "start=2s,idle=20s,tool=30s")
			resetLoopProcessRepo(t, suite)
			taskID := "watchdog-silent-" + silent.quiet
			seedLoopProcessTask(t, suite.layout.Repo, taskID)
			targets := []string{
				loopRecoveryTarget(silent.quiet, "silent-model", "work"),
				loopRecoveryTarget(silent.rescue, "rescue-model", "work"),
			}
			writeLoopRecoveryPreset(t, suite.layout.Repo, "watchdog-start-"+silent.quiet, targets)
			attempts := []loopProcessAttempt{
				{Target: targets[0], Stage: "work", Result: "wait"},
				{Target: targets[1], Stage: "work", Result: "complete"},
			}
			suite.reset(t, loopRecoveryScenario(taskID, attempts))
			result := runLoopRecovery(t, suite, "watchdog-start-"+silent.quiet)
			output := visibleProcessText(result.Stdout + result.Stderr)
			if result.Err != nil || result.ExitCode != 0 ||
				!strings.Contains(output, "Stopped an unresponsive task attempt") ||
				!strings.Contains(output, "Starting a fresh attempt with ") ||
				strings.Contains(output, "Task attempt failed") {
				t.Fatalf("%s silent start = exit %d err %v\nstdout:\n%s\nstderr:\n%s",
					silent.quiet, result.ExitCode, result.Err, result.Stdout, result.Stderr)
			}
			parsed, _ := agents.ParseTarget(targets[1])
			assertLoopProcessResult(t, suite, silent.rescue, taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
			records := readLoopStageRecords(t, suite)
			if len(records) != 2 ||
				records[0].Stage != "work" || records[0].Outcome != "provider_start_timeout" || records[0].Provider != silent.quiet ||
				records[1].Stage != "work" || records[1].Outcome != "success" || records[1].Provider != silent.rescue {
				t.Fatalf("%s silent start telemetry = %#v", silent.quiet, records)
			}
			assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
		})
	}

	t.Run("held host setup is not provider silence", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=2s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-held-setup"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		targets := []string{
			loopRecoveryTarget("claude", "held-setup-model", "work"),
			loopRecoveryTarget("codex", "rescue-model", "work"),
		}
		writeLoopRecoveryPreset(t, suite.layout.Repo, "watchdog-setup", targets)
		attempts := []loopProcessAttempt{
			{Target: targets[0], Stage: "work", Result: "wait"},
			{Target: targets[1], Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		release := holdLoopHostSetup(t, suite)
		process := startLoopRecovery(t, suite, "watchdog-setup")
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "runtime", "hold")
		// Hold the box's host setup well past the 2s start deadline. A clock armed before
		// box.Run would fire right here — against a box that has launched nothing, and that
		// cancellation cannot reach while its setup runs synchronously.
		time.Sleep(3 * time.Second)
		if started := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start"); len(started) != 0 {
			t.Fatalf("held host setup launched %d provider(s), want none", len(started))
		}
		release()
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") ||
			!strings.Contains(output, "Starting a fresh attempt with ") {
			t.Fatalf("held setup = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		// BOTH attempts launched a provider: the delayed first attempt was clocked from its own
		// launch and then killed for real silence, not written off while setup was still running.
		if started := processEvents(trace, "provider", "start"); len(started) != 2 {
			t.Fatalf("provider launches = %d, want two\ntrace:\n%s", len(started), readProcessFile(t, suite.layout.Trace))
		}
		parsed, _ := agents.ParseTarget(targets[1])
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Stage != "work" || records[0].Outcome != "provider_start_timeout" || records[0].Provider != "claude" ||
			records[1].Stage != "work" || records[1].Outcome != "success" || records[1].Provider != "codex" {
			t.Fatalf("held setup telemetry = %#v", records)
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("post-progress silence retries the sole rung", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=20s,idle=2s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-idle-silence"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "idle-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "progress-wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") ||
			!strings.Contains(output, "Starting a fresh attempt") ||
			strings.Contains(output, "switching to") {
			t.Fatalf("idle silence = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "codex", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 2, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_idle_timeout" || records[1].Outcome != "success" {
			t.Fatalf("idle silence telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("archived departure fails closed before timeout retry", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=1s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-archive-departure"
		archiveID := taskID + "-archive"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, archiveID)
		root := filepath.Join(suite.layout.Repo, tasksRoot)
		if err := os.Rename(filepath.Join(root, stateTodo, archiveID), filepath.Join(root, stateDone, archiveID)); err != nil {
			t.Fatal(err)
		}
		target := loopRecoveryTarget("codex", "departure-model", "work")
		attempt := loopProcessAttempt{Target: target, Stage: "work", Result: "reopen-archive-wait"}
		suite.reset(t, loopRecoveryScenario(taskID, []loopProcessAttempt{attempt}))
		result := runLoopRecovery(t, suite, target)
		if result.ExitCode != 1 ||
			!strings.Contains(result.Stderr, "work stage reopened unowned archived task(s) "+archiveID) {
			t.Fatalf("timed-out archive departure = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		if attempts := processEvents(trace, "provider", "start"); len(attempts) != 1 {
			t.Fatalf("archive departure provider attempts = %d, want one\ntrace:\n%s", len(attempts), readProcessFile(t, suite.layout.Trace))
		}
		if !pathExists(filepath.Join(root, stateInProgress, taskID)) ||
			!pathExists(filepath.Join(root, stateInProgress, archiveID)) {
			t.Fatal("timeout ownership failure did not leave both tasks actionable")
		}
		t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
		index, err := tasks.ReadCompletionWindowIndex(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(index.Windows) != 1 {
			t.Fatalf("timeout ownership failure retained %d completion windows, want one", len(index.Windows))
		}
		for _, window := range index.Windows {
			if window.WorkSubject != taskID {
				t.Fatalf("retained completion window subject = %q, want %q", window.WorkSubject, taskID)
			}
			if _, ok := window.Baseline[archiveID]; !ok {
				t.Fatalf("retained completion window lost archived baseline %s", archiveID)
			}
		}
		if _, err := tasks.ReconcileCompletionWindowsWithActivity([]string{root}); err == nil ||
			!strings.Contains(err.Error(), "archived task(s) "+archiveID+" left done") {
			t.Fatalf("startup recovery archive departure = %v", err)
		}
		assertProcessTraceGone(t, trace)
	})

	// The foreground-tool cases hold a tool open longer than the idle deadline, which proves an open
	// tool suspends it. When the tool ends the idle clock restarts and covers the fixture's commit and
	// task move, then the box teardown. Under a loaded full gate that work once took over a second and
	// a 1s deadline killed a healthy attempt, so idle gives it 4s and the hold outlasts idle by 2s.
	const toolGateDeadlines, toolGateHold = "start=20s,idle=4s,tool=30s", 6 * time.Second

	t.Run("open foreground tool suspends the idle deadline", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, toolGateDeadlines)
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-tool-gate"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("claude", "gate-model", "work")
		attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: "tool-gated-complete"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecovery(t, suite, target)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		// Hold the tool open well past the idle deadline; a false idle fire would kill the
		// provider and fail the run below.
		time.Sleep(toolGateHold)
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 || strings.Contains(output, "timed out (") {
			t.Fatalf("gated tool = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "claude", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 1, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 1 || records[0].Outcome != "success" {
			t.Fatalf("gated tool telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	// Grok's pinned client streams its tools under ids like the others, so a grok foreground gate
	// holds the idle deadline open the same way — through grok's own decoder and events.
	t.Run("a grok foreground tool suspends the idle deadline", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, toolGateDeadlines)
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-grok-tool-gate"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("grok", "gate-model", "work")
		attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: "tool-gated-complete"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecovery(t, suite, target)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		// Hold the tool open well past the idle deadline; a false idle fire would kill the
		// provider and fail the run below.
		time.Sleep(toolGateHold)
		if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 || strings.Contains(output, "timed out (") {
			t.Fatalf("gated grok tool = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		parsed, _ := agents.ParseTarget(target)
		assertLoopProcessResult(t, suite, "grok", taskID, parsed.Model, parsed.Effort, parsed.Account(), suite.repoHead, 1, false)
		records := readLoopStageRecords(t, suite)
		if len(records) != 1 || records[0].Outcome != "success" {
			t.Fatalf("gated grok tool telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	// And a grok tool that never finishes is the tool cap's, as for every provider with a lifecycle.
	t.Run("tool cap kills a wedged grok tool", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=20s,idle=2s,tool=4s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-grok-tool-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("grok", "cap-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "tool-wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		// With idle at 2s, an unsuspended idle deadline would have fired first and named the wrong
		// timeout: the tool-cap outcome is also the proof that grok's tool start was honoured.
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") {
			t.Fatalf("grok tool cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_tool_timeout" || records[1].Outcome != "success" {
			t.Fatalf("grok tool cap telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("tool cap kills a wedged foreground tool", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=20s,idle=2s,tool=4s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-tool-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "cap-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "tool-wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		// The tool-cap outcome doubles as the suspension proof: with idle at 2s, an
		// unsuspended idle deadline would have fired first and named the wrong timeout.
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") {
			t.Fatalf("tool cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_tool_timeout" || records[1].Outcome != "success" {
			t.Fatalf("tool cap telemetry = %#v", records)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("forged events injected into the provider's stdout cannot outlast the cap", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=20s,idle=2s,tool=4s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-forged-flood"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "flood-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "forged-flood-wait"},
			{Target: target, Stage: "work", Result: "complete"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		output := visibleProcessText(result.Stdout + result.Stderr)
		// The provider opens one real tool, then a CHILD process — not the provider CLI — floods
		// the same stdout with hundreds of forged, unique-ID tool starts. Every one of them is
		// schema-valid and content-bearing, so the host does accept them as activity; what it must
		// not do is let them move the absolute cap off the first tool or grow its own state. The
		// attempt therefore still dies on the tool deadline, and never on start or idle.
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive task attempt") {
			t.Fatalf("forged flood = exit %d err %v\nstderr:\n%s", result.ExitCode, result.Err, result.Stderr)
		}
		// Without this the subtest could pass on a flood that never left the box.
		if injected := strings.Count(result.Stdout, "forged"); injected < 100 {
			t.Fatalf("only %d forged events reached the host decoder — the injection channel did not open", injected)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 2 ||
			records[0].Outcome != "provider_tool_timeout" || records[1].Outcome != "success" {
			t.Fatalf("forged flood telemetry = %#v", records)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		if started := processEvents(trace, "provider", "start"); len(started) != 2 {
			t.Fatalf("forged flood provider launches = %d, want two\ntrace:\n%s", len(started), readProcessFile(t, suite.layout.Trace))
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("three timeout outcomes stop with the task actionable", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=1s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-timeout-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("claude", "cap-model", "work")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "wait"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopRecovery(t, suite, target)
		if result.ExitCode != 1 || !strings.Contains(result.Stderr, "Stopped after 3 provider timeouts") {
			t.Fatalf("timeout cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 {
			t.Fatalf("timeout cap telemetry = %#v", records)
		}
		for i, record := range records {
			if record.Outcome != "provider_start_timeout" {
				t.Fatalf("timeout cap record %d outcome = %q, want provider_start_timeout", i, record.Outcome)
			}
		}
		assertLoopTaskRecoverable(t, suite, taskID)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("unlike recoveries do not erase work recovery budgets", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			results     []string
			wantOutcome string
			wantMessage string
		}{
			{
				name:        "timeout budget",
				results:     []string{"wait", "background-drained", "wait", "background-timeout", "wait"},
				wantOutcome: "provider_start_timeout",
				wantMessage: "Stopped after 3 provider timeouts",
			},
			{
				name:        "handoff budget",
				results:     []string{"background-drained", "wait", "background-timeout", "wait", "background-drained"},
				wantOutcome: "background_drained",
				wantMessage: "Stopped after 3 live-background handoffs",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setLoopWatchdogDeadlines(t, suite, "start=1s,idle=20s,tool=30s")
				resetLoopProcessRepo(t, suite)
				taskID := "watchdog-work-aggregate-" + strings.ReplaceAll(tc.name, " ", "-")
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget("codex", "aggregate-model", "work")
				attempts := make([]loopProcessAttempt, 0, len(tc.results))
				for _, result := range tc.results {
					attempts = append(attempts, loopProcessAttempt{Target: target, Stage: "work", Result: result})
				}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				result := runLoopRecovery(t, suite, target)
				output := visibleProcessText(result.Stdout + result.Stderr)
				if result.Err != nil || result.ExitCode != 1 || !strings.Contains(output, tc.wantMessage) ||
					strings.Contains(output, "in a row") || strings.Contains(output, "consecutive") {
					t.Fatalf("aggregate work budget = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				records := readLoopStageRecords(t, suite)
				if len(records) != len(attempts) || records[len(records)-1].Outcome != tc.wantOutcome {
					t.Fatalf("aggregate work telemetry = %#v", records)
				}
				trace := readProcessTrace(t, suite.layout.Trace)
				if starts, exits := processEvents(trace, "provider", "start"), processEvents(trace, "provider", "exit"); len(starts) != len(attempts) || len(exits) != len(attempts) {
					t.Fatalf("aggregate work provider lifecycle = %d starts/%d exits, want %d/%d", len(starts), len(exits), len(attempts), len(attempts))
				}
				assertLoopTaskRecoverable(t, suite, taskID)
				assertProcessTraceGone(t, trace)
			})
		}
	})

	t.Run("user interrupt wins over an armed watchdog", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=8s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-interrupt-precedence"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := loopRecoveryTarget("codex", "interrupt-model", "work")
		attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: "wait"}}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		process := startLoopRecoveryPTY(t, suite, target)
		defer process.Cleanup()
		awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
		coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		awaitLoopProcessOutput(t, process, "Finishing this attempt and its review, then stopping")
		if err := syscall.Kill(coopPID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := process.Wait(ctx)
		cancel()
		if result.ExitCode == 0 {
			t.Fatalf("hard-interrupted loop unexpectedly succeeded: %#v", result)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 1 || records[0].Stage != "work" || records[0].Outcome != "interrupted" {
			t.Fatalf("interrupt precedence telemetry = %#v, want interrupted (never a provider timeout)", records)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		starts, runs := processEvents(trace, "provider", "start"), processEvents(trace, "runtime", "run")
		if len(starts) != 1 || len(runs) != 1 {
			t.Fatalf("interrupt started extra attempts: %d/%d", len(starts), len(runs))
		}
		for _, flag := range []string{"--json"} {
			if !slices.Contains(starts[0].Argv, flag) {
				t.Fatalf("interrupted work lost streaming flag %q: %q", flag, starts[0].Argv)
			}
		}
		assertLoopTaskRecoverable(t, suite, taskID)
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	for _, interactive := range []bool{true, false} {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
			mode := "redirected"
			if interactive {
				mode = "interactive"
			}
			t.Run(mode+" "+sig.String()+" tears down active provider", func(t *testing.T) {
				setLoopWatchdogDeadlines(t, suite, "start=8s,idle=20s,tool=30s")
				resetLoopProcessRepo(t, suite)
				taskID := "watchdog-" + mode + "-" + strings.ToLower(sig.String())
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := loopRecoveryTarget("codex", "termination-model", "work")
				attempts := []loopProcessAttempt{{Target: target, Stage: "work", Result: "wait"}}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				start := startLoopRecovery
				if interactive {
					start = startLoopRecoveryPTY
				}
				process := start(t, suite, target)
				defer process.Cleanup()
				awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
				coopPID := awaitDescendantPID(t, process.PID(), filepath.Base(suite.coopBin))
				if err := syscall.Kill(coopPID, sig); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				result := process.Wait(ctx)
				cancel()
				if result.ExitCode == 0 {
					t.Fatalf("%s-interrupted loop unexpectedly succeeded: %#v", sig, result)
				}
				records := readLoopStageRecords(t, suite)
				if len(records) != 1 || records[0].Outcome != "interrupted" {
					t.Fatalf("%s telemetry = %#v, want interrupted", sig, records)
				}
				assertLoopTaskRecoverable(t, suite, taskID)
				assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
			})
		}
	}

	t.Run("signoff timeout discards the receipt and retries", func(t *testing.T) {
		setLoopWatchdogDeadlines(t, suite, "start=2s,idle=20s,tool=30s")
		resetLoopProcessRepo(t, suite)
		taskID := "watchdog-signoff-timeout"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		work := loopRecoveryTarget("codex", "work-model", "work")
		signoff := loopRecoveryTarget("antigravity", "signoff-model", "work")
		writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{signoff}, nil, 3)
		attempts := []loopProcessAttempt{
			{Target: work, Stage: "work", Result: "complete"},
			{Target: signoff, Stage: "signoff", Result: "wait"},
			{Target: signoff, Stage: "signoff", Result: "pass"},
		}
		suite.reset(t, loopRecoveryScenario(taskID, attempts))
		result := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
		output := visibleProcessText(result.Stdout + result.Stderr)
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(output, "Stopped an unresponsive review attempt") {
			t.Fatalf("signoff timeout = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 ||
			records[0].Stage != "work" || records[0].Outcome != "success" ||
			records[1].Stage != "signoff" || records[1].Outcome != "provider_start_timeout" ||
			records[2].Stage != "signoff" || records[2].Outcome != "success" {
			t.Fatalf("signoff timeout telemetry = %#v", records)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("signoff-timed-out task did not stay completed after the retried pass")
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})

	t.Run("review timeout budget is aggregate across unlike recoveries", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			results     []string
			wantOutcome string
			wantMessage string
		}{
			{
				name:        "three timeouts",
				results:     []string{"wait", "wait", "wait"},
				wantOutcome: "provider_start_timeout",
				wantMessage: "review provider attempt timed out 3 times during recovery",
			},
			{
				name:        "timeout first",
				results:     []string{"wait", "background-drained-review", "wait", "background-timeout-review", "wait"},
				wantOutcome: "provider_start_timeout",
				wantMessage: "review provider attempt timed out 3 times during recovery",
			},
			{
				name:        "handoff first",
				results:     []string{"background-drained-review", "wait", "background-timeout-review", "wait", "background-drained-review"},
				wantOutcome: "background_drained",
				wantMessage: "review provider ended with live background work 3 times during recovery",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setLoopWatchdogDeadlines(t, suite, "start=1s,idle=20s,tool=30s")
				resetLoopProcessRepo(t, suite)
				taskID := "watchdog-review-aggregate-" + strings.ReplaceAll(tc.name, " ", "-")
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				work := loopRecoveryTarget("codex", "work-model", "work")
				signoff := loopRecoveryTarget("antigravity", "aggregate-model", "work")
				writeLoopReviewConfig(t, suite.layout.Repo, nil, []string{signoff}, nil, 3)
				attempts := []loopProcessAttempt{{Target: work, Stage: "work", Result: "complete"}}
				for _, result := range tc.results {
					attempts = append(attempts, loopProcessAttempt{Target: signoff, Stage: "signoff", Result: result})
				}
				suite.reset(t, loopRecoveryScenario(taskID, attempts))
				result := runLoopReview(t, suite, work, scriptedLoopBudget(t, suite))
				output := visibleProcessText(result.Stdout + result.Stderr)
				if result.Err != nil || result.ExitCode != 1 || !strings.Contains(output, tc.wantMessage) ||
					strings.Contains(output, "in a row") || strings.Contains(output, "consecutive") ||
					strings.Contains(output, "All tasks passed final review") {
					t.Fatalf("aggregate review budget = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				records := readLoopStageRecords(t, suite)
				if len(records) != len(attempts) || records[len(records)-1].Outcome != tc.wantOutcome {
					t.Fatalf("aggregate review telemetry = %#v", records)
				}
				if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
					t.Fatal("failed aggregate review disturbed the completed task")
				}
				trace := readProcessTrace(t, suite.layout.Trace)
				if starts, exits := processEvents(trace, "provider", "start"), processEvents(trace, "provider", "exit"); len(starts) != len(attempts) || len(exits) != len(attempts) {
					t.Fatalf("aggregate review provider lifecycle = %d starts/%d exits, want %d/%d", len(starts), len(exits), len(attempts), len(attempts))
				}
				assertProcessTraceGone(t, trace)
			})
		}
	})
}
