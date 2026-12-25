//go:build providere2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

type loopProcessPlan struct {
	TaskID   string               `json:"task_id"`
	Attempts []loopProcessAttempt `json:"attempts"`
}

type loopProcessAttempt struct {
	TaskID string `json:"task_id,omitempty"`
	Target string `json:"target"`
	Stage  string `json:"stage"`
	Result string `json:"result"`
}

type loopProcessScenario struct {
	Version       int             `json:"version"`
	Provider      string          `json:"provider"`
	ProviderHomes []string        `json:"provider_homes"`
	Loop          loopProcessPlan `json:"loop"`
}

func TestProviderScriptedLoopProcess(t *testing.T) {
	suite := newLoopProcessSuite(t)
	t.Run("lifecycle matrix", func(t *testing.T) {
		for _, provider := range suite.providers {
			t.Run(provider, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				t.Cleanup(func() { logLoopProcessFailure(t, suite) })
				if err := os.MkdirAll(filepath.Join(suite.layout.Repo, ".agent"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(suite.layout.Repo, ".agent", "project.yaml"), []byte("serve:\n  ports: [4000, 9091]\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				loopProcessGit(t, suite, "add", ".agent/project.yaml")
				loopProcessGit(t, suite, "commit", "-q", "-m", "configure fixture serve ports")
				iterationHead := loopProcessGit(t, suite, "rev-parse", "HEAD")
				taskID := "loop-task-" + provider
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				model, effort := directLabelTarget(provider, "loop-model-"+provider)
				target := provider + ":" + model
				if effort != "" {
					target += "/" + effort
				}
				target += "@work"
				scenario := loopProcessScenario{
					Version: 6, Provider: provider, ProviderHomes: agents.Names(),
					Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "complete"}}},
				}

				suite.reset(t, scenario)
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				result := procharness.Run(ctx, procharness.Command{
					Path: suite.coopBin,
					Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
					Dir:  suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
				})
				cancel()
				trace := readProcessTrace(t, suite.layout.Trace)
				if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "fixture-loop-complete-"+provider) || !strings.Contains(result.Stderr, "Paused after 1 of 1 requested task") {
					t.Fatalf("coop loop %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", target, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
				}
				assertLoopOutputOrder(t, result.Stderr,
					"Using built-in defaults",
					"Preparing loop",
					"Task 1 - Attempt 1",
					"Scripted loop lifecycle",
					"Agent  "+target,
					"Queue  0 completed · 1 active",
					"Preparing task environment",
					"Protecting secrets",
					"Configuring network access",
					"Starting "+target,
					"Task completed: Scripted loop lifecycle",
					"Paused after 1 of 1 requested task",
				)
				assertLoopOutputOnce(t, result.Stderr,
					"Using built-in defaults", "Preparing loop", "Task 1 - Attempt 1",
					"Preparing task environment", "  Protecting secrets", "  Configuring network access",
					"Starting "+target, "Task completed: Scripted loop lifecycle",
				)
				if strings.Contains(result.Stderr, "\x1b") || strings.Contains(result.Stderr, "Publishing ports") || strings.Contains(result.Stderr, "Available on this host") || strings.Contains(result.Stderr, "· using ") {
					t.Fatalf("loop output retained superseded setup narration:\n%s", result.Stderr)
				}

				prompt := loop.LoopWorkPrompt(suite.layout.Repo, tasksRoot, taskID, provider, nil, nil, false)
				argv, streaming := loop.IterationCommand(provider, loopProcessArgv(provider, model, effort, prompt), nil)
				if !streaming {
					t.Fatalf("provider %s has no streaming loop command", provider)
				}
				// A loop start reaps boxes an earlier, killed coop left behind before adding its own.
				assertDirectRunContract(t, suite, trace, provider, "work", taskToolsArgv(provider, argv), model, effort, loopWorkBox)
				assertNoLoopServePublication(t, trace)
				assertWorkReviewBases(t, trace, scenario.Loop.Attempts, iterationHead)
				assertLoopProcessResult(t, suite, provider, taskID, model, effort, "work", iterationHead, 1, false)
				for _, event := range trace {
					awaitProcessGone(t, event.PID)
				}
			})
		}
	})
	t.Run("a chosen task runs and the task ahead of it stays", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		// The queue's own order would take "aaa-ahead" first.
		ahead, taskID := "aaa-ahead", "zzz-chosen"
		seedLoopProcessTask(t, suite.layout.Repo, ahead)
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := "codex:loop-model/high@work"
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "complete"}}},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin,
			Args: []string{"loop", target, "--task", taskID, "--no-preflight", "--no-mcp"},
			Dir:  suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "Paused after 1 of 1 requested task") {
			t.Fatalf("coop loop --task = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatalf("the chosen task was not completed\nstderr:\n%s", result.Stderr)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, ahead)) {
			t.Fatalf("the task ahead of the chosen one left Todo\nstderr:\n%s", result.Stderr)
		}
	})
	t.Run("background handoffs restore completion and keep explicit telemetry", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "loop-background-handoff"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := "codex:loop-model/high@work"
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "background-drained-complete"},
			{Target: target, Stage: "work", Result: "background-timeout-after-restored-completion"},
			{Target: target, Stage: "work", Result: "repair-binding"},
		}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin,
			Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir:  suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.Err != nil || result.ExitCode != 0 ||
			!strings.Contains(result.Stderr, "Background handoffs · 1 of 3.") ||
			!strings.Contains(result.Stderr, "Background handoffs · 2 of 3.") ||
			strings.Contains(result.Stderr, "iteration failed") || strings.Contains(result.Stderr, "no progress") {
			t.Fatalf("background handoff loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 ||
			records[0].Outcome != "background_drained" ||
			records[1].Outcome != "background_timeout" ||
			records[2].Outcome != "success" {
			t.Fatalf("background handoff telemetry = %#v", records)
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
			t.Fatal("fresh provider did not complete the restored task")
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		exits := processEvents(trace, "provider", "exit")
		wantExits := []int{190, 191, 0}
		if len(exits) != len(wantExits) {
			t.Fatalf("background handoff provider exits = %#v", exits)
		}
		for i, want := range wantExits {
			if exits[i].ExitCode == nil || *exits[i].ExitCode != want {
				t.Fatalf("background handoff provider exit[%d] = %#v, want %d", i, exits[i], want)
			}
		}
		assertProcessTraceGone(t, trace)
	})

	t.Run("three background handoffs stop without a failure strike", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "loop-background-handoff-cap"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		target := "codex:loop-model/high@work"
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "background-drained"},
			{Target: target, Stage: "work", Result: "background-drained"},
			{Target: target, Stage: "work", Result: "background-drained"},
		}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin,
			Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir:  suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.ExitCode != 1 ||
			!strings.Contains(result.Stderr, "Stopped after 3 live-background handoffs") ||
			strings.Contains(result.Stderr, "iteration failed") || strings.Contains(result.Stderr, "no progress") {
			t.Fatalf("background handoff cap = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		records := readLoopStageRecords(t, suite)
		if len(records) != 3 {
			t.Fatalf("background handoff cap telemetry = %#v", records)
		}
		for i, record := range records {
			if record.Outcome != "background_drained" {
				t.Fatalf("background handoff cap telemetry[%d] = %#v", i, record)
			}
		}
		if !pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)) {
			t.Fatal("capped background handoff did not leave the task actionable")
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, attempts)
		assertProcessTraceGone(t, trace)
	})
	t.Run("rejects unbound completion", func(t *testing.T) {
		for _, outcome := range []string{"unbound", "unbound-log-symlink", "unbound-state-symlink"} {
			t.Run(outcome, func(t *testing.T) {
				resetLoopProcessRepo(t, suite)
				t.Cleanup(func() { logLoopProcessFailure(t, suite) })
				provider := "codex"
				taskID := "loop-task-" + outcome
				seedLoopProcessTask(t, suite.layout.Repo, taskID)
				target := "codex:loop-model/high@work"
				sentinel := filepath.Join(suite.layout.State, "recovery-sentinel")
				wantSentinel := "outside recovery sentinel\n"
				if err := os.WriteFile(sentinel, []byte(wantSentinel), 0o600); err != nil {
					t.Fatal(err)
				}
				suite.reset(t, loopProcessScenario{
					Version: 6, Provider: provider, ProviderHomes: agents.Names(),
					Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: outcome}}},
				})
				ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
				result := procharness.Run(ctx, procharness.Command{
					Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
					Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
				})
				cancel()
				wantError := "completion rejected"
				if result.ExitCode == 0 || !strings.Contains(result.Stderr, wantError) {
					t.Fatalf("unbound loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
				}
				inProgress := filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)
				if outcome != "unbound-state-symlink" {
					state, err := os.ReadFile(filepath.Join(inProgress, "state.md"))
					if err != nil || !strings.Contains(string(state), "**Status:** in progress — completion rejected") ||
						!strings.Contains(string(state), "**Next action:** repair the commit binding") {
						t.Fatalf("restored task state = %q, %v", state, err)
					}
				}
				if outcome == "unbound-log-symlink" && !strings.Contains(result.Stderr, "recovery bookkeeping also failed") {
					t.Fatalf("log recovery failure omitted bookkeeping diagnostic:\n%s", result.Stderr)
				}
				if outcome != "unbound" {
					data, err := os.ReadFile(sentinel)
					if err != nil || string(data) != wantSentinel {
						t.Fatalf("recovery touched outside sentinel = %q, %v", data, err)
					}
				}
				doneEntries, err := os.ReadDir(filepath.Join(suite.layout.Repo, tasksRoot, stateDone))
				if err != nil || len(doneEntries) != 0 {
					t.Fatalf("unbound task remained done: %v, %v", doneEntries, err)
				}
				if _, err := os.Stat(inProgress); err != nil {
					t.Fatalf("unbound task was not restored to in_progress: %v", err)
				}
				if paths, err := filepath.Glob(filepath.Join(suite.layout.Repo, ".agent", "runs", "*.jsonl")); err != nil || len(paths) != 0 {
					t.Fatalf("unbound completion wrote success telemetry: %v, %v", paths, err)
				}
				if trailer := loopProcessGit(t, suite, "log", "-1", "--format=%(trailers:key=Coop-Task,valueonly)"); trailer != "" {
					t.Fatalf("unbound fixture wrote trailer %q", trailer)
				}
				firstTrace := readProcessTrace(t, suite.layout.Trace)
				for _, event := range firstTrace {
					awaitProcessGone(t, event.PID)
				}
				if outcome == "unbound-state-symlink" {
					draft := lastLoopWorker(t, suite)
					unboundHead := loopProcessGit(t, suite, "-C", draft, "rev-parse", "HEAD")
					unboundParent := loopProcessGit(t, suite, "rev-parse", "HEAD")
					if unboundHead == unboundParent || loopProcessGit(t, suite, "-C", draft, "rev-parse", "HEAD^") != unboundParent {
						t.Fatal("unbound worker changed the project branch")
					}
					statePath := filepath.Join(inProgress, "state.md")
					if err := os.Remove(statePath); err != nil {
						t.Fatal(err)
					}
					repairedState := "# State - repaired\n\n**Status:** in progress\n**Done so far:** commit exists without binding\n**Next action:** repair binding\n**Traps:** none\n"
					if err := os.WriteFile(statePath, []byte(repairedState), 0o600); err != nil {
						t.Fatal(err)
					}
					suite.reset(t, loopProcessScenario{
						Version: 6, Provider: provider, ProviderHomes: agents.Names(),
						Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "repair-binding"}}},
					})
					ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
					retry := procharness.Run(ctx, procharness.Command{
						Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
						Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
					})
					cancel()
					if retry.Err != nil || retry.ExitCode != 0 {
						t.Fatalf("repaired loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", retry.ExitCode, retry.Err, retry.Stdout, retry.Stderr)
					}
					assertLoopProcessResult(t, suite, provider, taskID, "loop-model", "high", "work", unboundParent, 1, false)
					if data, err := os.ReadFile(sentinel); err != nil || string(data) != wantSentinel {
						t.Fatalf("repaired loop touched outside sentinel = %q, %v", data, err)
					}
					for _, event := range readProcessTrace(t, suite.layout.Trace) {
						awaitProcessGone(t, event.PID)
					}
				}
			})
		}
	})
	t.Run("rejects an unassigned completion even when trailered", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "loop-unassigned"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, taskID+"-extra")
		target := "codex:loop-model/high@work"
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "complete-extra-finalized"}}},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.ExitCode != 1 || !strings.Contains(result.Stderr, "completion rejected for unleased task(s) "+taskID+"-extra") {
			t.Fatalf("unassigned completion = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		if _, err := os.Stat(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID+"-extra", "task.md")); err != nil {
			t.Fatalf("unassigned completion was not restored: %v", err)
		}
		assigned := filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)
		state, err := os.ReadFile(filepath.Join(assigned, "state.md"))
		if err != nil || !strings.Contains(string(state), "**Status:** in progress — completion rejected") || !strings.Contains(string(state), "**Next action:** repair the commit binding") {
			t.Fatalf("assigned completion was not deliberately restored: %q, %v", state, err)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, []loopProcessAttempt{{Target: target, Stage: "work", Result: "complete-extra-finalized"}})
		assertProcessTraceGone(t, trace)
	})
	t.Run("rejects an archived task reopened by work", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		t.Cleanup(func() { logLoopProcessFailure(t, suite) })
		taskID := "loop-work-reopen"
		archiveID := taskID + "-archive"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, archiveID)
		root := filepath.Join(suite.layout.Repo, tasksRoot)
		archiveTodo := filepath.Join(root, stateTodo, archiveID)
		archiveDone := filepath.Join(root, stateDone, archiveID)
		if err := os.Rename(archiveTodo, archiveDone); err != nil {
			t.Fatal(err)
		}
		target := "codex:loop-model/high@work"
		attempt := loopProcessAttempt{Target: target, Stage: "work", Result: "complete-reopen-archive"}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{attempt}},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.ExitCode != 1 || !strings.Contains(result.Stderr, "work stage reopened unowned archived task(s) "+archiveID) {
			t.Fatalf("work archive reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		assigned := filepath.Join(root, stateInProgress, taskID)
		state, err := os.ReadFile(filepath.Join(assigned, "state.md"))
		if err != nil || !strings.Contains(string(state), "**Status:** in progress — completion rejected") || !strings.Contains(string(state), "**Next action:** resume the assigned task") {
			t.Fatalf("assigned completion was not restored after archive reopen: %q, %v", state, err)
		}
		if _, err := os.Stat(filepath.Join(root, stateInProgress, archiveID, "task.md")); err != nil {
			t.Fatalf("reopened archive is not actionable: %v", err)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, []loopProcessAttempt{attempt})
		assertProcessTraceGone(t, trace)
	})
	t.Run("accepts a host-receipted foreign archived reopen during work", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "loop-work-host-reopen"
		archiveID := taskID + "-archive"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, archiveID)
		root := filepath.Join(suite.layout.Repo, tasksRoot)
		if err := os.Rename(filepath.Join(root, stateTodo, archiveID), filepath.Join(root, stateDone, archiveID)); err != nil {
			t.Fatal(err)
		}
		seedCtx, seedCancel := context.WithTimeout(context.Background(), wait.Deadline)
		seed := procharness.Run(seedCtx, procharness.Command{
			Path: suite.coopBin, Args: []string{"tasks", "done", archiveID}, Dir: suite.layout.Repo,
			Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		seedCancel()
		if seed.ExitCode != 0 {
			t.Fatalf("host-complete archive before work = exit %d err %v\nstdout:\n%s\nstderr:\n%s", seed.ExitCode, seed.Err, seed.Stdout, seed.Stderr)
		}
		target := "codex:loop-model/high@work"
		between := "codex:between-model/high@work"
		writeLoopReviewConfig(t, suite, []string{between}, nil, nil, 3)
		loopProcessGit(t, suite, "add", ".agent/loop.yaml")
		loopProcessGit(t, suite, "commit", "-qm", "fixture loop review config")
		attempts := []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "complete-host-reopen-archive"},
			{Target: between, Stage: "between", Result: "pass"},
		}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.ExitCode != 0 {
			t.Fatalf("host-receipted work reopen = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		doneState, err := os.ReadFile(filepath.Join(root, stateDone, taskID, "state.md"))
		if err != nil || !strings.Contains(string(doneState), "**Status:** complete") || !strings.Contains(string(doneState), "**Next action:** none") {
			t.Fatalf("assigned task did not reach the audit boundary as done: %q, %v", doneState, err)
		}
		if _, err := os.Stat(filepath.Join(root, stateInProgress, archiveID, "task.md")); err != nil {
			t.Fatalf("host-reopened archive is not actionable: %v", err)
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		if len(trace) < 2 {
			t.Fatalf("work did not continue into its between audit: trace = %#v", trace)
		}
		assertProcessTraceGone(t, trace)
	})
	t.Run("rejects unowned completion when assigned binding also fails", func(t *testing.T) {
		resetLoopProcessRepo(t, suite)
		taskID := "loop-combined-rejection"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, taskID+"-extra")
		target := "codex:loop-model/high@work"
		attempt := loopProcessAttempt{Target: target, Stage: "work", Result: "unbound-extra-finalized"}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{attempt}},
		})
		ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
		result := procharness.Run(ctx, procharness.Command{
			Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
			Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		cancel()
		if result.ExitCode != 1 || !strings.Contains(result.Stderr, "completion rejected for task(s) "+taskID) || !strings.Contains(result.Stderr, "completion rejected for unleased task(s) "+taskID+"-extra") {
			t.Fatalf("combined completion rejection = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		for _, id := range []string{taskID, taskID + "-extra"} {
			if _, err := os.Stat(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, id, "task.md")); err != nil {
				t.Fatalf("rejected task %s was not restored: %v", id, err)
			}
		}
		trace := readProcessTrace(t, suite.layout.Trace)
		assertLoopAttemptContracts(t, suite, trace, taskID, []loopProcessAttempt{attempt})
		assertProcessTraceGone(t, trace)
	})
	// coop eval tells a loop that could not start from one that ran and left work by the start
	// record the loop creates when its first box launches. Both runs here exit 1.
	t.Run("records its start for coop eval only once a box launches", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "loop-started")
		env := append(slices.Clone(suite.env), "COOP_EVAL_LOOP_STARTED_FILE="+started)
		target := "codex:loop-model/high@work"
		loopRun := func() procharness.Result {
			ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
			defer cancel()
			return procharness.Run(ctx, procharness.Command{
				Path: suite.coopBin, Args: []string{"loop", target, "--max-tasks", "1", "--no-preflight", "--no-mcp"},
				Dir: suite.layout.Repo, Env: env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
			})
		}

		resetLoopProcessRepo(t, suite) // no task queue at all
		suite.reset(t, loopProcessScenario{Version: 6, Provider: "codex", ProviderHomes: agents.Names()})
		refused := loopRun()
		if refused.ExitCode != 1 || !strings.Contains(refused.Stderr, "no task queue found") {
			t.Fatalf("loop without a queue = exit %d err %v\nstdout:\n%s\nstderr:\n%s", refused.ExitCode, refused.Err, refused.Stdout, refused.Stderr)
		}
		if _, err := os.Lstat(started); !os.IsNotExist(err) {
			t.Fatalf("a loop that never launched a box left a start record: %v", err)
		}

		taskID := "loop-eval-started"
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		seedLoopProcessTask(t, suite.layout.Repo, taskID+"-extra")
		attempt := loopProcessAttempt{Target: target, Stage: "work", Result: "unbound-extra-finalized"}
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: "codex", ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{attempt}},
		})
		ran := loopRun()
		if ran.ExitCode != 1 || !strings.Contains(ran.Stderr, "completion rejected for task(s) "+taskID) {
			t.Fatalf("loop that left work = exit %d err %v\nstdout:\n%s\nstderr:\n%s", ran.ExitCode, ran.Err, ran.Stdout, ran.Stderr)
		}
		if info, err := os.Lstat(started); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("a loop that launched a box left no start record: %v", err)
		}
		assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	})
}

func assertLoopOutputOrder(t *testing.T, output string, parts ...string) {
	t.Helper()
	offset := 0
	for _, part := range parts {
		i := strings.Index(output[offset:], part)
		if i < 0 {
			t.Fatalf("loop output missing %q after byte %d:\n%s", part, offset, output)
		}
		offset += i + len(part)
	}
}

func assertLoopOutputOnce(t *testing.T, output string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if count := strings.Count(output, part); count != 1 {
			t.Fatalf("loop output contains %q %d times, want once:\n%s", part, count, output)
		}
	}
}

func assertNoLoopServePublication(t *testing.T, trace []*processTrace) {
	t.Helper()
	for _, event := range trace {
		var env []processEnv
		if event.Run != nil {
			env = event.Run.Environment
		} else if event.Source == "provider" && event.Event == "start" {
			env = event.Environment
		}
		for _, item := range env {
			if strings.HasPrefix(item.Name, "COOP_SERVE_URL_") {
				t.Fatalf("loop with configured project ports published %s in %#v", item.Name, event)
			}
		}
	}
}

// assertWorkReviewBases checks the COOP_REVIEW_BASE each attempt's provider saw: want, the commit the
// task started from, in every work box, and none in a review box.
func assertWorkReviewBases(t *testing.T, trace []*processTrace, attempts []loopProcessAttempt, want string) {
	t.Helper()
	var starts []*processTrace
	for _, event := range trace {
		if event.Source == "provider" && event.Event == "start" {
			starts = append(starts, event)
		}
	}
	if len(starts) != len(attempts) {
		t.Fatalf("provider starts = %d, want one per attempt %#v", len(starts), attempts)
	}
	for i, attempt := range attempts {
		wantHere := ""
		if attempt.Stage == "work" {
			wantHere = want
		}
		if got := processEnvironmentValue(starts[i].Environment, "COOP_REVIEW_BASE"); got != wantHere {
			t.Fatalf("%s attempt %d saw COOP_REVIEW_BASE %q, want %q", attempt.Stage, i+1, got, wantHere)
		}
	}
}

func resetLoopProcessRepo(t *testing.T, suite *directProcessSuite) {
	t.Helper()
	if err := os.RemoveAll(processLeaseAuthorityRoot(suite.layout)); err != nil {
		t.Fatal(err)
	}
	loopProcessGit(t, suite, "reset", "--hard", suite.repoHead)
	loopProcessGit(t, suite, "clean", "-fdx")
}

func seedLoopProcessTask(t *testing.T, repo, id string) {
	t.Helper()
	seedLoopProcessTaskIn(t, repo, stateTodo, id)
}

func seedLoopProcessTaskIn(t *testing.T, repo, state, id string) {
	t.Helper()
	root := filepath.Join(repo, tasksRoot)
	for _, dir := range []string{stateTodo, stateInProgress, stateBlocked, stateDone} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	task := filepath.Join(root, state, id)
	if err := os.Mkdir(task, 0o755); err != nil {
		t.Fatal(err)
	}
	// These scenarios isolate commit/authority recovery after fixture verification;
	// unfinished-checklist scenarios supply their own open task body.
	files := map[string]string{
		"task.md":  "# Scripted loop lifecycle\n\n**Context:** prove the external loop path.\n**Acceptance criteria:** commit and complete this task.\n**Approach:** use the closed fixture action.\n\n## Subtasks\n- [x] Verify the closed fixture action\n",
		"state.md": "# State - Scripted loop lifecycle\n\n**Status:** not started\n**Done so far:** none\n**Next action:** complete the fixture task\n**Traps:** none\n",
		"log.md":   "# Log - Scripted loop lifecycle\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(task, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// taskToolsArgv is the argv a box that serves task tools actually runs — a loop WORK box, or an
// agent session in a project with a task queue: its command plus what the box appends because coop
// binds its task tools into the MCP snapshot (mcp.BindTaskTools) — claude's adapter names that file
// on its command line, the others read it from a mounted config file and add nothing. Review,
// between and preflight boxes get no task tools, so their argv is the bare iteration command.
func taskToolsArgv(provider string, argv []string) []string {
	ag, ok := agents.Get(provider)
	if !ok {
		return argv
	}
	if provider != "claude" {
		return argv // MCP rides a mounted config file, never argv
	}
	cfg := &config.Config{MCPFile: "shared.json", HomeInBox: "/home/node"}
	cfg.MCPInBox = cfg.HomeInBox + "/.mcp.json"
	wiring, err := ag.MCP(cfg, "")
	if err != nil {
		return argv
	}
	return append(append([]string(nil), argv...), wiring.CommandArgs...)
}

func loopProcessArgv(provider, model, effort, prompt string) []string {
	base := directExpectedArgv(directProviderContracts[provider], model, effort, nil)
	if provider == "codex" {
		base = append([]string{base[0], "exec"}, base[1:]...)
		return append(base, "--", prompt)
	}
	return append(base, "-p", prompt)
}

func assertLoopProcessResult(t *testing.T, suite *directProcessSuite, provider, taskID, model, effort, account, commitParent string, wantRecords int, wantRecovery bool, stageHeads ...string) {
	t.Helper()
	done := filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)
	if _, err := os.Stat(filepath.Join(done, "task.md")); err != nil {
		t.Fatalf("done task missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(done, "tmp")); !os.IsNotExist(err) {
		t.Fatalf("done task retained tmp: %v", err)
	}
	state, err := os.ReadFile(filepath.Join(done, "state.md"))
	if err != nil || !strings.Contains(string(state), "**Status:** complete") || !strings.Contains(string(state), "**Next action:** none") || !strings.Contains(string(state), provider+" loop lifecycle") {
		t.Fatalf("final task state = %q, %v", state, err)
	}
	log, err := os.ReadFile(filepath.Join(done, "log.md"))
	if err != nil || !strings.Contains(string(log), provider+" completed the closed loop lifecycle") {
		t.Fatalf("final task log = %q, %v", log, err)
	}
	change, err := os.ReadFile(filepath.Join(suite.layout.Repo, "loop-"+provider+".txt"))
	if err != nil || string(change) != "completed by "+provider+"\n" {
		t.Fatalf("loop change = %q, %v", change, err)
	}
	message := loopProcessGit(t, suite, "log", "-1", "--format=%B")
	wantMessage := "fixture: complete " + provider + " loop task\n\nCoop-Task: " + taskID
	gotMessage := strings.TrimSpace(message)
	if wantRecovery {
		if !strings.HasPrefix(gotMessage, wantMessage+"\nCoop-Recovery: fixture-") || strings.Count(gotMessage, "Coop-Recovery:") != 1 || strings.Count(gotMessage, "Coop-Task:") != 1 {
			t.Fatalf("recovered task commit message = %q", message)
		}
	} else if gotMessage != wantMessage {
		t.Fatalf("task commit message = %q", message)
	}
	parent := loopProcessGit(t, suite, "rev-parse", "HEAD^")
	if parent != commitParent {
		t.Fatalf("loop commit parent = %s, want %s", parent, commitParent)
	}
	paths := loopProcessGit(t, suite, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")
	if paths != "loop-"+provider+".txt" {
		t.Fatalf("loop commit paths = %q", paths)
	}
	if status := loopProcessGit(t, suite, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("loop worktree is dirty:\n%s", status)
	}
	queueRoot := filepath.Join(suite.layout.Repo, tasksRoot)
	for _, state := range []string{stateTodo, stateInProgress, stateBlocked} {
		entries, err := os.ReadDir(filepath.Join(queueRoot, state))
		if err != nil || len(entries) != 0 {
			t.Fatalf("loop queue %s = %v, %v", state, entries, err)
		}
	}
	doneEntries, err := os.ReadDir(filepath.Join(queueRoot, stateDone))
	if err != nil || len(doneEntries) != 1 || doneEntries[0].Name() != taskID {
		t.Fatalf("loop done queue = %v, %v", doneEntries, err)
	}

	telemetryPaths, err := loopStageTelemetryPaths(suite.layout.Repo)
	if err != nil || len(telemetryPaths) != 1 {
		t.Fatalf("loop telemetry files = %v, %v", telemetryPaths, err)
	}
	data, err := os.ReadFile(telemetryPaths[0])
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
	if len(records) != wantRecords {
		t.Fatalf("loop telemetry records = %#v", records)
	}
	record := records[len(records)-1]
	head := loopProcessGit(t, suite, "rev-parse", "HEAD")
	stageHead := commitParent
	if len(stageHeads) > 0 {
		stageHead = stageHeads[0]
	}
	if record.Stage != "work" || record.Outcome != "success" || record.Provider != provider || record.Model != model || record.Effort != effort || record.Account != account || record.Exit != 0 || record.Retries != 0 || record.Reopened != 0 || record.HeadBefore != stageHead || record.HeadAfter != head || !slices.Equal(record.Finished, []string{taskID}) || len(record.GateFiles) != 0 || record.QueueTodo != 0 || record.QueueDoing != 0 || record.QueueDone != 1 {
		t.Fatalf("loop telemetry = %#v", record)
	}
}

func loopStageTelemetryPaths(repo string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(repo, ".agent", "runs", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(paths, func(path string) bool { return strings.HasSuffix(path, ".peers.jsonl") }), nil
}

func lastLoopWorker(t *testing.T, suite *directProcessSuite) string {
	t.Helper()
	for _, event := range slices.Backward(readProcessTrace(t, suite.layout.Trace)) {
		if event.Run != nil {
			return localProcessCheckout(t, suite.layout, event.Run)
		}
	}
	t.Fatal("missing worker launch")
	return ""
}

func loopProcessGit(t *testing.T, suite *directProcessSuite, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = suite.layout.Repo, suite.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func logLoopProcessFailure(t *testing.T, suite *directProcessSuite) {
	t.Helper()
	if !t.Failed() {
		return
	}
	trace, _ := os.ReadFile(suite.layout.Trace)
	t.Logf("provider trace:\n%s", trace)
	for _, args := range [][]string{{"status", "--porcelain", "--untracked-files=all"}, {"log", "--oneline", "--decorate", "-5"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = suite.layout.Repo, suite.env
		output, _ := cmd.CombinedOutput()
		t.Logf("git %s:\n%s", strings.Join(args, " "), output)
	}
	var queue strings.Builder
	_ = filepath.WalkDir(filepath.Join(suite.layout.Repo, tasksRoot), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			fmt.Fprintf(&queue, "ERROR %s: %v\n", path, err)
			return nil
		}
		rel, _ := filepath.Rel(suite.layout.Repo, path)
		fmt.Fprintln(&queue, rel)
		if !entry.IsDir() && entry.Type().IsRegular() {
			if data, readErr := os.ReadFile(path); readErr == nil && len(data) <= 64<<10 {
				queue.Write(data)
				if len(data) > 0 && data[len(data)-1] != '\n' {
					queue.WriteByte('\n')
				}
			}
		}
		return nil
	})
	t.Logf("task queue evidence:\n%s", queue.String())
}
