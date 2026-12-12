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
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestProviderScriptedDetachedForkLifecycle(t *testing.T) {
	suite := newDirectProcessSuite(t)
	provider := suite.providers[0]
	t.Run(provider, func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		name := "detached-" + provider
		taskID := "detached-task-" + provider
		target := loopRecoveryTarget(provider, "detached-model-"+provider, "work")
		seedLoopProcessTask(t, suite.layout.Repo, taskID)
		suite.reset(t, loopProcessScenario{
			Version: 6, Provider: provider, ProviderHomes: agents.Names(),
			Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "wait"}}},
		})

		started := runDetachedCLI(t, suite, suite.layout.Repo, suite.env,
			"fork", name, target, "--loop", "--detach", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot))
		if started.Err != nil || started.ExitCode != 0 || !strings.Contains(started.Stderr, "Started fork "+name) {
			t.Fatalf("start detached fork = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", started.ExitCode, started.Err, started.Stdout, started.Stderr, readProcessFile(t, suite.layout.Trace))
		}
		t.Cleanup(func() {
			if pathExists(forkspace.PidPath(suite.layout.Repo, name)) {
				_ = runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
			}
		})
		ready := awaitProcessEventCount(t, suite.layout.Trace, "provider", "ready", 1)
		awaitPathState(t, forkspace.PidPath(suite.layout.Repo, name), true)

		duplicate := runDetachedCLI(t, suite, suite.layout.Repo, suite.env,
			"fork", name, target, "--loop", "--detach", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot))
		if duplicate.ExitCode == 0 || !strings.Contains(duplicate.Stderr, "already has a loop running") {
			t.Fatalf("duplicate detached start = exit %d err %v\nstderr:\n%s", duplicate.ExitCode, duplicate.Err, duplicate.Stderr)
		}
		if got := countProcessEvents(readProcessTrace(t, suite.layout.Trace), "provider", "ready"); got != 1 {
			t.Fatalf("duplicate start reached provider: %d ready events", got)
		}

		trace := readProcessTrace(t, suite.layout.Trace)
		run := oneProcessEvent(t, trace, "runtime", "run")
		identity := readProcessForkIdentity(t, suite.layout.Repo, name)
		wantLabels := []string{
			box.LabelFork + "=" + processTraceValue(name),
			box.LabelForkOwner + "=" + processTraceValue(forkctl.ForkContainerOwner(suite.layout.Repo, name, identity.Generation)),
			box.LabelForkGeneration + "=" + processTraceValue(string(identity.Generation)),
			box.LabelForkWorker + "=" + processTraceValue(box.LabelOn),
		}
		for _, label := range wantLabels {
			if run.Run == nil || !slices.Contains(run.Run.Labels, label) {
				t.Fatalf("detached runtime labels = %#v, missing %q", run.Run, label)
			}
		}
		status := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "ls")
		if status.Err != nil || status.ExitCode != 0 || !strings.Contains(status.Stdout, name) || !strings.Contains(status.Stdout, "background loop running") {
			t.Fatalf("fork ls status = exit %d err %v\nstdout:\n%s\nstderr:\n%s", status.ExitCode, status.Err, status.Stdout, status.Stderr)
		}

		stopped := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
		if stopped.Err != nil || stopped.ExitCode != 0 {
			t.Fatalf("stop detached fork = exit %d err %v\nstdout:\n%s\nstderr:\n%s", stopped.ExitCode, stopped.Err, stopped.Stdout, stopped.Stderr)
		}
		awaitPathState(t, forkspace.PidPath(suite.layout.Repo, name), false)
		awaitProcessGone(t, ready.PID)
		if entries, err := os.ReadDir(filepath.Join(suite.layout.State, "runtime-containers")); err == nil && len(entries) != 0 {
			t.Fatalf("runtime records survived stop: %v", entries)
		}
		taskLogs := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "logs", name, "--task", taskID)
		if taskLogs.ExitCode != 0 || !strings.HasPrefix(strings.TrimLeft(taskLogs.Stdout, "\n"), "━") ||
			!strings.Contains(taskLogs.Stdout, "Task 1 - Attempt 1") || strings.Contains(taskLogs.Stdout, "Preparing loop") {
			t.Fatalf("fork logs --task = exit %d\nstdout:\n%s\nstderr:\n%s", taskLogs.ExitCode, taskLogs.Stdout, taskLogs.Stderr)
		}
		again := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
		if again.Err != nil || again.ExitCode != 0 {
			t.Fatalf("second stop = exit %d err %v\nstderr:\n%s", again.ExitCode, again.Err, again.Stderr)
		}

		unconfirmed := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "rm", name, "--force")
		if unconfirmed.ExitCode != 2 || !pathExists(forkspace.Workspace(suite.layout.Repo, name)) || !strings.Contains(unconfirmed.Stderr, "--yes") {
			t.Fatalf("unconfirmed rm = exit %d err %v exists %v\nstderr:\n%s", unconfirmed.ExitCode, unconfirmed.Err, pathExists(forkspace.Workspace(suite.layout.Repo, name)), unconfirmed.Stderr)
		}
		confirmed := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "rm", name, "--force", "--yes")
		if confirmed.Err != nil || confirmed.ExitCode != 0 || pathExists(forkspace.Workspace(suite.layout.Repo, name)) {
			t.Fatalf("confirmed rm = exit %d err %v exists %v\nstdout:\n%s\nstderr:\n%s", confirmed.ExitCode, confirmed.Err, pathExists(forkspace.Workspace(suite.layout.Repo, name)), confirmed.Stdout, confirmed.Stderr)
		}
	})
}

// coop loop -d runs the project's own loop in the background: it returns once the worker is
// recorded, refuses a second loop in the checkout, shows in coop status --json with its box's task
// and stage, and coop loop stop ends it and leaves the note of how it ended.
func TestProviderScriptedDetachedLoopLifecycle(t *testing.T) {
	suite := newDirectProcessSuite(t)
	provider := suite.providers[0]
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })
	repo := suite.layout.Repo
	taskID := "background-task-" + provider
	target := loopRecoveryTarget(provider, "background-model-"+provider, "work")
	seedLoopProcessTask(t, repo, taskID)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "work", Result: "wait"}}},
	})

	started := runDetachedCLI(t, suite, repo, suite.env, "loop", target, "--task", taskID, "--no-preflight", "--no-mcp", "-d")
	if started.Err != nil || started.ExitCode != 0 || !strings.Contains(started.Stderr, "Started the loop in the background") ||
		!strings.Contains(started.Stderr, "coop loop stop") {
		t.Fatalf("start background loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", started.ExitCode, started.Err, started.Stdout, started.Stderr, readProcessFile(t, suite.layout.Trace))
	}
	t.Cleanup(func() { _ = runDetachedCLI(t, suite, repo, suite.env, "loop", "stop") })
	ready := awaitProcessEventCount(t, suite.layout.Trace, "provider", "ready", 1)

	duplicate := runDetachedCLI(t, suite, repo, suite.env, "loop", target, "--no-preflight", "--no-mcp", "-d")
	if duplicate.ExitCode != 1 || !strings.Contains(duplicate.Stderr, "already running") {
		t.Fatalf("second background start = exit %d err %v\nstderr:\n%s", duplicate.ExitCode, duplicate.Err, duplicate.Stderr)
	}
	foreground := runDetachedCLI(t, suite, repo, suite.env, "loop", target, "--no-preflight", "--no-mcp")
	if foreground.ExitCode != 1 || !strings.Contains(foreground.Stderr, "already working") {
		t.Fatalf("foreground start beside it = exit %d err %v\nstderr:\n%s", foreground.ExitCode, foreground.Err, foreground.Stderr)
	}
	if got := countProcessEvents(readProcessTrace(t, suite.layout.Trace), "provider", "ready"); got != 1 {
		t.Fatalf("refused starts reached the provider: %d ready events", got)
	}

	type statusDoc struct {
		Runs []struct {
			Kind  string `json:"kind"`
			Role  string `json:"role"`
			Task  string `json:"task"`
			Stage string `json:"stage"`
		} `json:"runs"`
		Loop *struct {
			Running  bool `json:"running"`
			ExitCode *int `json:"exit_code"`
		} `json:"loop"`
	}
	readStatus := func() statusDoc {
		t.Helper()
		result := runDetachedCLI(t, suite, repo, suite.env, "status", "--json")
		var doc statusDoc
		if result.ExitCode != 0 || json.Unmarshal([]byte(result.Stdout), &doc) != nil {
			t.Fatalf("status = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
		}
		return doc
	}
	doc := readStatus()
	worker, working := false, false
	for _, run := range doc.Runs {
		worker = worker || (run.Kind == "local-loop" && run.Role == "detached-worker")
		working = working || (run.Kind == "local-loop" && run.Task == taskID && run.Stage == "work")
	}
	if doc.Loop == nil || !doc.Loop.Running || !worker || !working {
		t.Fatalf("status while running = %+v", doc)
	}

	stopped := runDetachedCLI(t, suite, repo, suite.env, "loop", "stop")
	if stopped.ExitCode != 0 || !strings.Contains(stopped.Stderr, "Stopped the background loop") {
		t.Fatalf("stop = exit %d err %v\nstderr:\n%s", stopped.ExitCode, stopped.Err, stopped.Stderr)
	}
	awaitProcessGone(t, ready.PID)
	doc = readStatus()
	if doc.Loop == nil || doc.Loop.Running || doc.Loop.ExitCode == nil || len(doc.Runs) != 0 {
		t.Fatalf("status after stop = %+v", doc)
	}
	logs := runDetachedCLI(t, suite, repo, suite.env, "loop", "logs")
	if logs.ExitCode != 0 || !strings.Contains(logs.Stdout, "Task 1 - Attempt 1") || !strings.Contains(logs.Stdout, "Preparing loop") {
		t.Fatalf("logs = exit %d\nstdout:\n%s\nstderr:\n%s", logs.ExitCode, logs.Stdout, logs.Stderr)
	}
	// The worker marks its task's attempt in the log it writes, so --task shows the attempt alone.
	taskLogs := runDetachedCLI(t, suite, repo, suite.env, "loop", "logs", "--task", taskID)
	if taskLogs.ExitCode != 0 || !strings.HasPrefix(strings.TrimLeft(taskLogs.Stdout, "\n"), "━") ||
		!strings.Contains(taskLogs.Stdout, "Task 1 - Attempt 1") || strings.Contains(taskLogs.Stdout, "Preparing loop") {
		t.Fatalf("logs --task = exit %d\nstdout:\n%s\nstderr:\n%s", taskLogs.ExitCode, taskLogs.Stdout, taskLogs.Stderr)
	}
	again := runDetachedCLI(t, suite, repo, suite.env, "loop", "stop")
	if again.ExitCode != 0 || !strings.Contains(again.Stderr, "No background loop is running") {
		t.Fatalf("second stop = exit %d\nstderr:\n%s", again.ExitCode, again.Stderr)
	}
}

func TestProviderScriptedDetachedPresetLifecycle(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetForkProcessRepo(t, suite)
	name, taskID := "preset-rotation", "preset-rotation-task"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	var targets []string
	var attempts []loopProcessAttempt
	for i, provider := range suite.providers {
		target := loopRecoveryTarget(provider, "preset-model-"+provider, "work")
		targets = append(targets, target)
		result := "rate-limit"
		if i == len(suite.providers)-1 {
			result = "wait"
		}
		attempts = append(attempts, loopProcessAttempt{Target: target, Stage: "work", Result: result})
	}
	writeLoopRecoveryPreset(t, suite.layout.Repo, "rotation-all", targets)
	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: suite.providers[0], ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
	})

	startArgs := []string{"fork", name, "rotation-all", "--loop", "--detach", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot)}
	started := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, startArgs...)
	if started.Err != nil || started.ExitCode != 0 {
		t.Fatalf("detached preset start = exit %d err %v\nstdout:\n%s\nstderr:\n%s", started.ExitCode, started.Err, started.Stdout, started.Stderr)
	}
	t.Cleanup(func() {
		if pathExists(forkspace.PidPath(suite.layout.Repo, name)) {
			_ = runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
		}
	})
	ready := awaitProcessEventCount(t, suite.layout.Trace, "provider", "ready", 1)
	awaitPathState(t, forkspace.PidPath(suite.layout.Repo, name), true)

	trace := readProcessTrace(t, suite.layout.Trace)
	var gotProviders []string
	for _, record := range trace {
		if record.Source == "runtime" && record.Event == "run" && record.Run != nil {
			gotProviders = append(gotProviders, record.Run.Provider)
		}
	}
	if !slices.Equal(gotProviders, suite.providers) {
		t.Fatalf("detached preset provider order = %v, want %v\ntrace:\n%s", gotProviders, suite.providers, readProcessFile(t, suite.layout.Trace))
	}

	second := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, startArgs...)
	if second.ExitCode == 0 || !strings.Contains(second.Stderr, "already has a loop running") {
		t.Fatalf("duplicate detached preset start = exit %d err %v\nstdout:\n%s\nstderr:\n%s", second.ExitCode, second.Err, second.Stdout, second.Stderr)
	}
	if got := countProcessEvents(readProcessTrace(t, suite.layout.Trace), "provider", "ready"); got != 1 {
		t.Fatalf("duplicate start launched another terminal provider: %d ready events", got)
	}
	status := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "ls")
	if status.Err != nil || status.ExitCode != 0 || !strings.Contains(status.Stdout, name) || !strings.Contains(status.Stdout, "background loop running") {
		t.Fatalf("fork ls = exit %d err %v\nstdout:\n%s\nstderr:\n%s", status.ExitCode, status.Err, status.Stdout, status.Stderr)
	}
	stopped := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
	if stopped.Err != nil || stopped.ExitCode != 0 {
		t.Fatalf("fork stop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", stopped.ExitCode, stopped.Err, stopped.Stdout, stopped.Stderr)
	}
	awaitPathState(t, forkspace.PidPath(suite.layout.Repo, name), false)
	awaitProcessGone(t, ready.PID)
	assertRuntimeRegistryEmpty(t, suite)
	again := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
	if again.Err != nil || again.ExitCode != 0 {
		t.Fatalf("second fork stop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", again.ExitCode, again.Err, again.Stdout, again.Stderr)
	}
	assertRuntimeRegistryEmpty(t, suite)

	orphan, err := forkspace.Setup(suite.layout.Repo, "prune-orphan")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "dirty.txt"), []byte("discard\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unconfirmed := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "rm", "prune-orphan", "--force")
	if unconfirmed.ExitCode != 2 || !strings.Contains(unconfirmed.Stderr, "--yes") || !pathExists(orphan) {
		t.Fatalf("unconfirmed fork rm = exit %d err %v exists %v\nstderr:\n%s", unconfirmed.ExitCode, unconfirmed.Err, pathExists(orphan), unconfirmed.Stderr)
	}
	confirmed := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "rm", "prune-orphan", "--force", "--yes")
	if confirmed.Err != nil || confirmed.ExitCode != 0 || pathExists(orphan) {
		t.Fatalf("confirmed fork rm = exit %d err %v exists %v\nstdout:\n%s\nstderr:\n%s", confirmed.ExitCode, confirmed.Err, pathExists(orphan), confirmed.Stdout, confirmed.Stderr)
	}
}

func TestProviderScriptedDetachedCrashCleanupIsRepoScoped(t *testing.T) {
	suite := newDirectProcessSuite(t)
	resetForkProcessRepo(t, suite)
	provider, name, taskID := "codex", "same-name", "repo-scoped-cleanup"
	target := loopRecoveryTarget(provider, "crash-model", "work")
	seedLoopProcessTask(t, suite.layout.Repo, taskID)

	secondRepo := filepath.Join(suite.layout.Root, "repo-second")
	if err := os.MkdirAll(secondRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	initProcessRepo(t, gitBin, secondRepo, suite.env)
	seedLoopProcessTask(t, secondRepo, taskID)
	secondEnv := replaceProcessEnv(suite.env, "COOP_REPO", secondRepo)

	suite.reset(t, loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{
			{Target: target, Stage: "work", Result: "wait"},
			{Target: target, Stage: "work", Result: "wait"},
		}},
	})
	started := runDetachedCLI(t, suite, suite.layout.Repo, suite.env,
		"fork", name, target, "--loop", "--detach", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot))
	if started.Err != nil || started.ExitCode != 0 {
		t.Fatalf("start %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", suite.layout.Repo, started.ExitCode, started.Err, started.Stdout, started.Stderr)
	}
	firstReady := awaitProcessEventCount(t, suite.layout.Trace, "provider", "ready", 1)
	started = runDetachedCLI(t, suite, secondRepo, secondEnv,
		"fork", name, target, "--loop", "--detach", "--tasks", filepath.Join(secondRepo, tasksRoot))
	if started.Err != nil || started.ExitCode != 0 {
		t.Fatalf("start %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", secondRepo, started.ExitCode, started.Err, started.Stdout, started.Stderr)
	}
	secondReady := awaitProcessEventCount(t, suite.layout.Trace, "provider", "ready", 2)
	t.Cleanup(func() {
		for _, row := range []struct {
			repo string
			env  []string
		}{{suite.layout.Repo, suite.env}, {secondRepo, secondEnv}} {
			if pathExists(forkspace.PidPath(row.repo, name)) {
				_ = runDetachedCLI(t, suite, row.repo, row.env, "fork", "stop", name)
			}
		}
	})
	if firstReady.PID == secondReady.PID {
		t.Fatal("two repos shared one provider process")
	}

	trace := readProcessTrace(t, suite.layout.Trace)
	var runs []*processRun
	for _, record := range trace {
		if record.Source == "runtime" && record.Event == "run" && record.Run != nil {
			runs = append(runs, record.Run)
		}
	}
	if len(runs) != 2 {
		t.Fatalf("runtime runs = %d, want 2", len(runs))
	}
	firstIdentity := readProcessForkIdentity(t, suite.layout.Repo, name)
	secondIdentity := readProcessForkIdentity(t, secondRepo, name)
	readable := box.LabelFork + "=" + processTraceValue(name)
	firstOwner := box.LabelForkOwner + "=" + processTraceValue(forkctl.ForkContainerOwner(suite.layout.Repo, name, firstIdentity.Generation))
	secondOwner := box.LabelForkOwner + "=" + processTraceValue(forkctl.ForkContainerOwner(secondRepo, name, secondIdentity.Generation))
	firstGeneration := box.LabelForkGeneration + "=" + processTraceValue(string(firstIdentity.Generation))
	secondGeneration := box.LabelForkGeneration + "=" + processTraceValue(string(secondIdentity.Generation))
	if firstOwner == secondOwner || !slices.Contains(runs[0].Labels, readable) || !slices.Contains(runs[1].Labels, readable) ||
		!slices.Contains(runs[0].Labels, firstOwner) || !slices.Contains(runs[1].Labels, secondOwner) ||
		!slices.Contains(runs[0].Labels, firstGeneration) || !slices.Contains(runs[1].Labels, secondGeneration) {
		t.Fatalf("repo-scoped labels = %#v / %#v, want readable %q and owners %q / %q", runs[0].Labels, runs[1].Labels, readable, firstOwner, secondOwner)
	}

	stateData, err := os.ReadFile(forkspace.PidPath(suite.layout.Repo, name))
	if err != nil {
		t.Fatal(err)
	}
	workerState, err := forkspace.ParseWorkerState(string(stateData))
	if err != nil || workerState.Pid <= 1 || workerState.Token == "" {
		t.Fatalf("first worker state = %+v, %v", workerState, err)
	}
	if err := syscall.Kill(workerState.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	awaitProcessGone(t, workerState.Pid)
	// Nobody runs a command: the killed worker's lifeline proves it gone and removes its box, which
	// ends that box's provider. The namesake in the second repo keeps running.
	awaitProcessGone(t, firstReady.PID)
	if procharness.ProcessAlive(firstReady.PID) || !procharness.ProcessAlive(secondReady.PID) {
		t.Fatalf("after the kill, provider %d alive %t (want its box removed), namesake %d alive %t (want kept)",
			firstReady.PID, procharness.ProcessAlive(firstReady.PID), secondReady.PID, procharness.ProcessAlive(secondReady.PID))
	}

	unrelated := exec.Command("sleep", "30")
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = unrelated.Process.Kill()
		_ = unrelated.Wait()
	})
	reused, err := (forkspace.WorkerState{Pid: unrelated.Process.Pid, Token: workerState.Token, Generation: workerState.Generation}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forkspace.PidPath(suite.layout.Repo, name), reused, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(forkspace.Workspace(suite.layout.Repo, name)); err != nil {
		t.Fatal(err)
	}
	status := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "ls")
	if status.Err != nil || status.ExitCode != 0 || !strings.Contains(status.Stdout, name) || !strings.Contains(status.Stdout, "cleanup") {
		t.Fatalf("pidfile-only cleanup status = exit %d err %v\nstdout:\n%s\nstderr:\n%s", status.ExitCode, status.Err, status.Stdout, status.Stderr)
	}

	cleaned := runDetachedCLI(t, suite, suite.layout.Repo, suite.env, "fork", "stop", name)
	// The box is gone already, so stop finds none to remove; it still clears the worker's state.
	if cleaned.Err != nil || cleaned.ExitCode != 0 || strings.Contains(cleaned.Stderr, "orphaned box container") {
		t.Fatalf("repo-scoped crash cleanup = exit %d err %v\nstdout:\n%s\nstderr:\n%s", cleaned.ExitCode, cleaned.Err, cleaned.Stdout, cleaned.Stderr)
	}
	if !procharness.ProcessAlive(unrelated.Process.Pid) || !procharness.ProcessAlive(secondReady.PID) {
		t.Fatalf("cleanup signaled unrelated pid %d or namesake provider %d", unrelated.Process.Pid, secondReady.PID)
	}
	if pathExists(forkspace.PidPath(suite.layout.Repo, name)) {
		t.Fatal("repo-scoped crash cleanup retained pidfile")
	}
	awaitProcessGone(t, firstReady.PID)
	// A worker whose lifeline died first (a reboot, the whole host session killed) leaves its box to
	// stop, which removes it by proving the worker gone.
	secondData, err := os.ReadFile(forkspace.PidPath(secondRepo, name))
	if err != nil {
		t.Fatal(err)
	}
	secondWorker, err := forkspace.ParseWorkerState(string(secondData))
	if err != nil {
		t.Fatal(err)
	}
	lifeline := lifelineOf(t, secondWorker.Pid)
	for _, pid := range []int{lifeline, secondWorker.Pid} {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		awaitProcessGone(t, pid)
	}
	if !procharness.ProcessAlive(secondReady.PID) {
		t.Fatalf("namesake provider %d ended with its worker and no lifeline", secondReady.PID)
	}
	// Its pid now names an unrelated process: stop must judge the worker dead by its start token,
	// remove its box, and never signal the process that reused the pid.
	secondReused, err := (forkspace.WorkerState{Pid: unrelated.Process.Pid, Token: secondWorker.Token, Generation: secondWorker.Generation}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forkspace.PidPath(secondRepo, name), secondReused, 0o600); err != nil {
		t.Fatal(err)
	}
	secondStop := runDetachedCLI(t, suite, secondRepo, secondEnv, "fork", "stop", name)
	if secondStop.Err != nil || secondStop.ExitCode != 0 || !strings.Contains(secondStop.Stderr, "removed 1 orphaned box container") {
		t.Fatalf("stop second repo namesake = exit %d err %v\nstdout:\n%s\nstderr:\n%s", secondStop.ExitCode, secondStop.Err, secondStop.Stdout, secondStop.Stderr)
	}
	if !procharness.ProcessAlive(unrelated.Process.Pid) {
		t.Fatalf("stop signaled pid %d, which only reused the dead worker's pid", unrelated.Process.Pid)
	}
	awaitProcessGone(t, secondReady.PID)
	assertRuntimeRegistryEmpty(t, suite)
}

// lifelineOf is the pid of the box lifeline a coop process started.
func lifelineOf(t *testing.T, parent int) int {
	t.Helper()
	var out []byte
	for deadline := time.Now().Add(wait.Deadline); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if out, err = exec.Command("ps", "-A", "-o", "pid=,ppid=,command=").Output(); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			var pid, ppid int
			if _, err := fmt.Sscan(line, &pid, &ppid); err == nil && ppid == parent && strings.Contains(line, box.LifelineCommand) {
				return pid
			}
		}
	}
	t.Fatalf("coop %d has no box lifeline:\n%s", parent, out)
	return 0
}

func readProcessForkIdentity(t *testing.T, repo, name string) forkspace.Identity {
	t.Helper()
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		t.Fatalf("read fork generation %s/%s = (%+v, %v, %v)", repo, name, identity, ok, err)
	}
	return identity
}

func runDetachedCLI(t *testing.T, suite *directProcessSuite, repo string, env []string, args ...string) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	return procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: args, Dir: repo, Env: env,
		MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
}

func awaitProcessEventCount(t *testing.T, path, source, event string, count int) *processTrace {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard: the suite's hundreds of process starts slow with load
	for time.Now().Before(deadline) {
		var matches []*processTrace
		data, err := os.ReadFile(path)
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var record processTrace
				if line != "" && json.Unmarshal([]byte(line), &record) == nil && record.Source == source && record.Event == event {
					copy := record
					matches = append(matches, &copy)
				}
			}
		}
		if len(matches) >= count {
			return matches[count-1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s/%s #%d\ntrace:\n%s", wait.Deadline, source, event, count, readProcessFile(t, path))
	return nil
}

func awaitPathState(t *testing.T, path string, exists bool) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for time.Now().Before(deadline) {
		if pathExists(path) == exists {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("path %s exists=%v, want %v", path, pathExists(path), exists)
}

func assertRuntimeRegistryEmpty(t *testing.T, suite *directProcessSuite) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(suite.layout.State, "runtime-containers"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("runtime records survived cleanup: %v", entries)
	}
}

func countProcessEvents(trace []*processTrace, source, event string) int {
	count := 0
	for _, record := range trace {
		if record.Source == source && record.Event == event {
			count++
		}
	}
	return count
}
