//go:build providere2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	taskpkg "github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// The 2026-11-28 emisar incident: a finished task sat in 10_in_progress for 18 days. A loop had
// stopped before its final review and nothing showed that review, coop tasks done refused a later
// task two commits named because of it, the folder was moved by hand, and a loop running then
// rejected the move. Each fix has its own test; this one replays them interleaved against the real
// binary and checks after every step that the queue can still move on without a person's --force.
func TestProviderScriptedLoopInterleavedQueueStaysMovable(t *testing.T) {
	suite := newLoopProcessSuite(t)
	resetLoopProcessRepo(t, suite)
	t.Cleanup(func() { logLoopProcessFailure(t, suite) })

	// A loop takes in-progress tasks first, then todo tasks by name, so the prefixes set the order.
	paused, closed, worked := "a-paused-before-its-review", "b-closed-with-two-commits", "c-worked-while-a-folder-moved"
	moved, crashed, untouched := "d-moved-by-hand", "e-crashed-before-its-move", "f-left-in-todo"
	ids := []string{paused, closed, worked, moved, crashed, untouched}
	for _, id := range ids {
		seedLoopProcessTask(t, suite.layout.Repo, id)
	}
	// Each provider's fixture worker writes its own change file once, so each completing step gets one.
	work := loopRecoveryTarget("claude", "work-model", "work")
	signoff := loopRecoveryTarget("claude", "signoff-model", "work")
	during := loopRecoveryTarget("antigravity", "during-model", "work")
	crash := loopRecoveryTarget("codex", "crash-model", "work")
	writeLoopReviewConfig(t, suite, nil, []string{signoff}, nil, 3)
	in := func(state, id string) bool { return pathExists(filepath.Join(suite.layout.Repo, tasksRoot, state, id)) }
	commitsFor := func(id string) (n int) {
		for _, line := range strings.Split(loopProcessGit(t, suite, "log", "--format=%(trailers:key=Coop-Task,valueonly)"), "\n") {
			if strings.TrimSpace(line) == id {
				n++
			}
		}
		return n
	}

	// 1. A loop bounded to one task completes it and stops before its final review.
	suite.reset(t, loopRecoveryScenario(paused, []loopProcessAttempt{{TaskID: paused, Target: work, Stage: "work", Result: "complete"}}))
	first := runLoopRecovery(t, suite, work)
	if first.Err != nil || first.ExitCode != 0 || !in(stateDone, paused) {
		t.Fatalf("bounded loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", first.ExitCode, first.Err, first.Stdout, first.Stderr)
	}
	assertQueueMovable(t, suite, ids, paused)

	// 2. An agent outside the loop finishes the next task in two commits and closes it. The seeded
	// checklist is already ticked, as in the two-commit pending-review case.
	if claim := runQueueCommand(t, suite, "tasks", "claim", closed); claim.ExitCode != 0 {
		t.Fatalf("claim = exit %d\nstderr:\n%s", claim.ExitCode, claim.Stderr)
	}
	for _, step := range []string{"host work", "host follow-up"} {
		if err := os.WriteFile(filepath.Join(suite.layout.Repo, "host.txt"), []byte(step+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loopProcessGit(t, suite, "add", "host.txt")
		loopProcessGit(t, suite, "commit", "-q", "-m", step, "-m", "Coop-Task: "+closed)
	}
	done := runQueueCommand(t, suite, "tasks", "done", closed)
	if said := visibleProcessText(done.Stdout + done.Stderr); done.ExitCode != 0 || !in(stateDone, closed) ||
		!strings.Contains(said, "A final review is still waiting on task "+paused+", which was committed earlier.") {
		t.Fatalf("close while a review waits on an earlier task = exit %d\nstdout:\n%s\nstderr:\n%s", done.ExitCode, done.Stdout, done.Stderr)
	}
	assertQueueMovable(t, suite, ids, paused)

	// 3. A person moves a todo folder to done by hand while a loop's work box runs. That loop first
	// settles the paused task's review, then keeps its own verified completion while restoring the
	// foreign move. A plain close moves the restored task on.
	marker := "drafted the outline by hand before any loop ran"
	handState := "# State - moved by hand\n\n**Status:** in progress\n**Done so far:** " + marker + "\n**Next action:** finish section two\n**Traps:** none\n"
	if err := os.WriteFile(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, moved, "state.md"), []byte(handState), 0o600); err != nil {
		t.Fatal(err)
	}
	suite.reset(t, loopRecoveryScenario(paused, []loopProcessAttempt{
		{TaskID: paused, Target: signoff, Stage: "signoff", Result: "pass"},
		{TaskID: worked, Target: during, Stage: "work", Result: "complete-gated"},
	}))
	handMove := startLoopRecovery(t, suite, during)
	defer handMove.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready") // the work box waits for its release
	if err := os.Rename(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, moved), filepath.Join(suite.layout.Repo, tasksRoot, stateDone, moved)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suite.layout.State, "loop-release-"+worked), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	rejected := handMove.Wait(ctx)
	cancel()
	rejectionOutput := visibleProcessText(rejected.Stdout + rejected.Stderr)
	if rejected.Err != nil || rejected.ExitCode != 0 || !in(stateDone, worked) || commitsFor(worked) != 1 || !in(stateInProgress, moved) || in(stateDone, moved) ||
		!strings.Contains(rejectionOutput, "Completion rejected for unleased task(s) "+moved) {
		t.Fatalf("loop beside a hand move = exit %d err %v, %d commits for %s\nstdout:\n%s\nstderr:\n%s", rejected.ExitCode, rejected.Err, commitsFor(worked), worked, rejected.Stdout, rejected.Stderr)
	}
	stateText, _ := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, moved, "state.md"))
	logText, _ := os.ReadFile(filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, moved, "log.md"))
	if !strings.Contains(string(stateText)+string(logText), marker) {
		t.Fatalf("the hand-moved task lost its text:\nstate.md:\n%s\nlog.md:\n%s", stateText, logText)
	}
	assertProcessTraceGone(t, readProcessTrace(t, suite.layout.Trace))
	closeMoved := runQueueCommand(t, suite, "tasks", "done", moved)
	if said := closeMoved.Stdout + closeMoved.Stderr; closeMoved.ExitCode != 0 || !in(stateDone, moved) || strings.Contains(said, "--force") {
		t.Fatalf("close of the rejected hand move = exit %d\nstdout:\n%s\nstderr:\n%s", closeMoved.ExitCode, closeMoved.Stdout, closeMoved.Stderr)
	}
	assertQueueMovable(t, suite, ids, worked)

	// 4. The controller dies after the worker's commit and its own folder move, before the host
	// accepts that move; settle worked's review first, then a plain restart repairs the task.
	suite.reset(t, loopRecoveryScenario(crashed, []loopProcessAttempt{
		{TaskID: worked, Target: signoff, Stage: "signoff", Result: "pass"},
		{TaskID: crashed, Target: crash, Stage: "work", Result: "complete-wait"},
	}))
	crashing := startLoopRecovery(t, suite, crash)
	defer crashing.Cleanup()
	awaitProcessEvent(t, suite.layout.Trace, "provider", "ready")
	bindings := taskpkg.CommitsForTask(lastLoopWorker(t, suite), "", crashed)
	if _, metadata := processLeaseRecordPaths(t, suite.layout, crashed); commitsFor(crashed) != 0 || len(bindings) != 1 || !fileExists(metadata) {
		t.Fatalf("before the kill: %d commits for %s, host lease metadata %v; want one commit the host has not accepted", commitsFor(crashed), crashed, fileExists(metadata))
	}
	// Kill only the controller; the box survives it as a real container would, so reap it as the
	// runtime would.
	if err := syscall.Kill(crashing.PID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	killed := crashing.Wait(ctx)
	cancel()
	killedTrace := readProcessTrace(t, suite.layout.Trace)
	terminateOrphanedProviders(t, killedTrace)
	assertProcessTraceGone(t, killedTrace)
	if killed.ExitCode == 0 {
		t.Fatalf("killed loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s", killed.ExitCode, killed.Err, killed.Stdout, killed.Stderr)
	}
	assertQueueMovable(t, suite, ids)
	suite.reset(t, loopRecoveryScenario(crashed, []loopProcessAttempt{{TaskID: crashed, Target: crash, Stage: "work", Result: "repair-binding"}}))
	restart := runLoopRecovery(t, suite, crash)
	if restart.Err != nil || restart.ExitCode != 0 || !in(stateDone, crashed) || commitsFor(crashed) != 1 {
		t.Fatalf("restart = exit %d err %v, %d commits for %s\nstdout:\n%s\nstderr:\n%s", restart.ExitCode, restart.Err, commitsFor(crashed), crashed, restart.Stdout, restart.Stderr)
	}
	reviewLine := assertQueueMovable(t, suite, ids, crashed)

	// 5. The command coop tasks printed settles that review and starts nothing else. Should the run
	// start the untouched todo task, its scripted attempt fails sign-in at once, so the run ends
	// instead of retrying a step nobody scripted.
	args := strings.Fields(reviewLine[strings.LastIndex(reviewLine, ": coop ")+len(": coop "):])
	suite.reset(t, loopProcessScenario{Version: 6, Provider: "claude", ProviderHomes: agents.Names(), Loop: loopProcessPlan{TaskID: crashed, Attempts: []loopProcessAttempt{
		{TaskID: crashed, Target: signoff, Stage: "signoff", Result: "pass"},
		{TaskID: untouched, Target: crash, Stage: "work", Result: "authentication"},
	}}})
	ctx, cancel = context.WithTimeout(context.Background(), scriptedLoopBudget(t, suite))
	settled := procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: args, Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
	cancel()
	if settled.Err != nil || settled.ExitCode != 0 || !strings.Contains(settled.Stderr, "✓ Final review passed") {
		t.Fatalf("coop %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), settled.ExitCode, settled.Err, settled.Stdout, settled.Stderr)
	}
	starts := processEvents(readProcessTrace(t, suite.layout.Trace), "provider", "start")
	if len(starts) != 1 || processEnvironmentValue(starts[0].Environment, "ANTHROPIC_MODEL") != "signoff-model" || !in(stateTodo, untouched) {
		t.Fatalf("the review-only run started %d agents and left %s in todo: %v; want the signoff alone", len(starts), untouched, in(stateTodo, untouched))
	}
	assertQueueMovable(t, suite, ids)
	for _, id := range []string{paused, closed, worked, moved, crashed} {
		if !in(stateDone, id) {
			t.Errorf("task %s did not end in %s", id, stateDone)
		}
	}
	if pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, worked, "decision.md")) {
		t.Fatal("the reviewed worked task gained a decision.md")
	}
}

// assertQueueMovable checks that nothing in the queue needs a person's --force: each task sits in
// exactly one state folder and nothing outside them, every in-progress task closes or says why not,
// the watch JSON reads without problems and lists exactly the pending reviews, coop tasks names a
// pending review with its --review-only command while one exists and not otherwise, and no tracked
// file changed. A close that goes through moves its task to done. It returns the review line.
func assertQueueMovable(t *testing.T, suite *directProcessSuite, ids []string, pending ...string) string {
	t.Helper()
	root := filepath.Join(suite.layout.Repo, tasksRoot)
	placed := func() map[string][]string {
		t.Helper()
		where := map[string][]string{}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() && !slices.Contains(taskStates, entry.Name()) {
				t.Fatalf("folder %s sits outside the task states", entry.Name())
			}
		}
		for _, state := range taskStates {
			tasks, err := os.ReadDir(filepath.Join(root, state))
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range tasks {
				if !task.IsDir() || !slices.Contains(ids, task.Name()) {
					t.Fatalf("%s holds %s, which is not one of the tasks", state, task.Name())
				}
				where[task.Name()] = append(where[task.Name()], state)
			}
		}
		for _, id := range ids {
			if len(where[id]) != 1 {
				t.Fatalf("task %s is in %v, want exactly one state", id, where[id])
			}
		}
		return where
	}
	for id, states := range placed() {
		if states[0] != stateInProgress {
			continue
		}
		done := runQueueCommand(t, suite, "tasks", "done", id)
		said := visibleProcessText(done.Stdout + done.Stderr)
		if strings.Contains(said, "--force") || (done.ExitCode != 0 && !strings.Contains(said, id) && !strings.Contains(said, "coop ")) {
			t.Fatalf("coop tasks done %s = exit %d, want a close or a refusal that names what to do without --force:\n%s", id, done.ExitCode, said)
		}
	}
	placed()

	watch := runQueueCommand(t, suite, "tasks", "watch", "--json")
	var board struct {
		Problems       []string `json:"problems"`
		PendingReviews []struct {
			ID string `json:"id"`
		} `json:"pending_reviews"`
	}
	if err := json.Unmarshal([]byte(watch.Stdout), &board); watch.ExitCode != 0 || err != nil || len(board.Problems) != 0 {
		t.Fatalf("coop tasks watch --json = exit %d, %v, problems %q\n%s", watch.ExitCode, err, board.Problems, watch.Stdout)
	}
	var listed []string
	for _, review := range board.PendingReviews {
		listed = append(listed, review.ID)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, pending) {
		t.Fatalf("pending reviews = %v, want %v", listed, pending)
	}
	tasks := runQueueCommand(t, suite, "tasks")
	line := ""
	for _, l := range strings.Split(tasks.Stdout, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Finish the final review of") {
			line = strings.TrimSpace(l)
		}
	}
	if tasks.ExitCode != 0 || (line != "") != (len(pending) > 0) || (line != "" && !strings.HasSuffix(line, " --review-only")) {
		t.Fatalf("coop tasks with pending reviews %v = exit %d, review line %q:\n%s", pending, tasks.ExitCode, line, tasks.Stdout)
	}
	if status := loopProcessGit(t, suite, "status", "--porcelain", "--untracked-files=no"); status != "" {
		t.Fatalf("tracked files changed:\n%s", status)
	}
	return line
}

func runQueueCommand(t *testing.T, suite *directProcessSuite, args ...string) procharness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	return procharness.Run(ctx, procharness.Command{
		Path: suite.coopBin, Args: args, Dir: suite.layout.Repo, Env: suite.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
	})
}
