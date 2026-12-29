package loop

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// notBeforeReview is the provider stream line of a final reviewer that accepts zeta-bridge.
const notBeforeReview = `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"018f6352-6281-7ae1-a1d5-07c3399de43d","result":"AUDIT EVIDENCE — zeta-bridge — gate: make check — findings: none\nREVIEW COMPLETE — PASS — reopened: none"}` + "\n"

// notBeforeLoop runs the wait fixture's loop with alpha-docs, which sorts first, carrying front in
// its frontmatter, and the todo tasks extra adds, by id and frontmatter. It returns the boxes the
// run started, in order ("review" for the final review).
func notBeforeLoop(t *testing.T, front string, maxTasks int, extra map[string]string) (worked []string, queue, body, output string, code int, err error) {
	t.Helper()
	repo, git, queue, c := waitLoopFixture(t)
	body = "---\n" + front + "\n---\n# alpha-docs\n- [x] required acceptance checks passed\n"
	writeTaskFile(t, filepath.Join(queue, stateTodo, "alpha-docs", "task.md"), body)
	for id, front := range extra {
		writeTaskFile(t, filepath.Join(queue, stateTodo, id, "task.md"), "---\n"+front+"\n---\n# "+id+"\n- [x] required acceptance checks passed\n")
	}
	c.boxRun = func(s box.RunSpec) (int, error) {
		if s.TaskTools == nil {
			worked = append(worked, "review")
			_, err := io.WriteString(s.Stdout, notBeforeReview)
			return 0, err
		}
		id := "zeta-bridge"
		if strings.Contains(strings.Join(s.Cmd, "\n"), "Work task alpha-docs") {
			id = "alpha-docs"
		}
		worked = append(worked, id)
		writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), "implemented\n")
		runWorkerGit(git, s.Repo, "add", id+".txt")
		runWorkerGit(git, s.Repo, "commit", "-m", "Implement "+id+"\n\nCoop-Task: "+id)
		callWaitTestTaskTool(t, s, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}})
		_, err := io.WriteString(s.Stdout, waitTestResult)
		return 0, err
	}
	output = captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: maxTasks,
			Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	return worked, queue, body, output, code, err
}

// notBeforeStart is the time the fixtures' task cannot start before. A closing line says it in this
// machine's zone, as the loop reads it.
var notBeforeStart = time.Date(2999, 6, 15, 12, 0, 0, 0, time.UTC)

func notBeforeStartWords() string { return ui.DayAndTime(time.Now(), notBeforeStart) }

// A task that is not due is never opened. The run works the other task, says when the waiting one
// can start, and still gives its own work the final review: nobody else holds the task, so nothing
// about it makes this run's work unfinished. The run passes and exits 0, its last line says when
// the task can start, and there is nothing to continue. The task itself is left exactly as it was.
func TestLoopSkipsATaskBeforeItsTimeAndStillReviewsItsWork(t *testing.T) {
	worked, queue, body, output, code, err := notBeforeLoop(t, "not_before: 2999-06-15T12:00:00Z", 0, nil)
	if code != 0 || err != nil || strings.Join(worked, " ") != "zeta-bridge review" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	for _, want := range []string{"\n1 task cannot start yet. It can start " + notBeforeStartWords() + ": coop tasks ls\n", "Final review · Round 1"} {
		if !strings.Contains(output, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, output)
		}
	}
	closing := "\n✓ All tasks passed final review · 1/2 done\n  1 task cannot start yet. It can start " + notBeforeStartWords() + ".\n"
	if !strings.HasSuffix(output, closing) {
		t.Errorf("the run's closing lines are not\n%s\nin:\n%s", closing, output)
	}
	for _, unwanted := range []string{"No task is available to this loop", "left to finish", "still in the queue", "Continue:"} {
		if strings.Contains(output, unwanted) {
			t.Errorf("a task that only waits for its time read as work left (%q):\n%s", unwanted, output)
		}
	}
	waiting, ok, err := tasks.CurrentTask(queue, "alpha-docs")
	if err != nil || !ok || waiting.State != tasks.StateTodo {
		t.Fatalf("alpha-docs after the run = %+v, %v, %v; want it still todo", waiting, ok, err)
	}
	if left, err := os.ReadFile(filepath.Join(waiting.Dir, "task.md")); err != nil || string(left) != body {
		t.Errorf("the run changed the waiting task's task.md: %v\n%s", err, left)
	}
}

// A task that waits for an unfinished task is work left over, as before, even when the task it
// waits for only waits for its time. The line the run prints when it stops taking work names each
// wait apart. The closing report counts it, names the task that cannot start yet beside it, offers
// the command that continues, and the run exits 1.
func TestLoopLeavesAWaitBesideATaskThatCannotStartYetUnfinished(t *testing.T) {
	worked, _, _, output, code, err := notBeforeLoop(t, "not_before: 2999-06-15T12:00:00Z", 0, map[string]string{"gamma-docs": "waits_on: alpha-docs"})
	if code != 1 || err != nil || strings.Join(worked, " ") != "zeta-bridge review" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	if stop := "\n1 task waits for another task to finish. 1 task cannot start yet. It can start " + notBeforeStartWords() + ": coop tasks ls\n"; !strings.Contains(output, stop) {
		t.Errorf("the run's output lacks the line it stops on,\n%s\nin:\n%s", stop, output)
	}
	closing := "\n⚠ Final review left 1 task to finish\n\n" +
		"      1 task is still in the queue.\n" +
		"      1 task cannot start yet. It can start " + notBeforeStartWords() + ".\n\n" +
		"  Continue: coop loop\n"
	if !strings.HasSuffix(output, closing) {
		t.Errorf("the run's closing lines are not\n%s\nin:\n%s", closing, output)
	}
}

// A run that stops because another agent holds a task still gives the work it finished the final
// review when a third task waits for the held one, needs a host session or cannot start yet. That
// third task is left unfinished, so the run exits 1 unless only its start time holds it back.
func TestLoopReviewsItsWorkBesideHeldAndWaitingTasks(t *testing.T) {
	for front, exit := range map[string]int{"waits_on: held-docs": 1, "needs_host: check the live editor": 1, "not_before: 2999-06-15T12:00:00Z": 0} {
		t.Run(front, func(t *testing.T) {
			repo, git, queue, c := waitLoopFixture(t)
			writeTaskFile(t, filepath.Join(queue, stateTodo, "alpha-docs", "task.md"), "---\n"+front+"\n---\n# alpha-docs\n")
			writeTaskFile(t, filepath.Join(queue, stateInProgress, "held-docs", "task.md"), "# held-docs\n")
			item, ok, err := tasks.CurrentTask(queue, "held-docs")
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			lease, _, err := tasks.TryTaskLease(queue, item, tasks.TaskLeaseOwner{RunID: "other", PID: os.Getpid(), Provider: "codex"})
			if err != nil || lease == nil {
				t.Fatal(lease, err)
			}
			t.Cleanup(func() { _ = lease.Release() })
			var worked []string
			c.boxRun = func(s box.RunSpec) (int, error) {
				if s.TaskTools == nil {
					worked = append(worked, "review")
					_, err := io.WriteString(s.Stdout, notBeforeReview)
					return 0, err
				}
				worked = append(worked, s.AssignedTask)
				writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "implemented\n")
				runWorkerGit(git, s.Repo, "add", "work.txt")
				runWorkerGit(git, s.Repo, "commit", "-m", "Implement\n\nCoop-Task: "+s.AssignedTask)
				callWaitTestTaskTool(t, s, "tasks_complete", map[string]any{"id": s.AssignedTask, "unrun_checks": []string{}})
				_, err := io.WriteString(s.Stdout, waitTestResult)
				return 0, err
			}
			var code int
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
					Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if code != exit || err != nil || strings.Join(worked, " ") != "zeta-bridge review" {
				t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
			}
			if ending := "✓ Final review passed\n  1 task "; strings.Contains(output, ending) != (exit == 1) || exit == 1 && !strings.HasSuffix(output, ": coop tasks ls\n") {
				t.Errorf("the run's last line does not say what waits\n%s", output)
			}
			for _, left := range []string{"alpha-docs", "held-docs"} {
				if _, rest, _ := strings.Cut(output, "Tasks still in the queue:"); !strings.Contains(rest, left) {
					t.Errorf("the run does not say that it left %s\n%s", left, output)
				}
			}
		})
	}
}

// A queue whose only todo work cannot start yet gives the run nothing to do: like an empty queue it
// needs no image, starts no configured preflight agent and claims no review, with or without
// --max-tasks. It says when the next task can start and exits 0.
func TestLoopWithOnlyTasksThatCannotStartYetNeedsNoImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-01-later", "task.md"), "---\nnot_before: 2999-06-15T12:00:00Z\n---\n# Later\n")
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateDone, "2026-01-01-done", "task.md"), "# Done\n")
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "preflight:\n  enabled: true\n  prompt: should not launch a box\n")
	c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{Name: "false"}, "test", Host{})
	c.boxRun = func(box.RunSpec) (int, error) { t.Error("a box started"); return 0, nil }
	for _, maxTasks := range []int{0, 2} {
		var code int
		var err error
		out := captureStderr(t, func() {
			code, err = c.Run(RunSpec{Repo: repo, Image: "no-such-image", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Preflight: true, MaxTasks: maxTasks})
		})
		closing := "No tasks ready to work on.\n  1 task cannot start yet. It can start " + notBeforeStartWords() + ".\n"
		if err != nil || code != 0 || !strings.HasSuffix(out, closing) {
			t.Fatalf("--max-tasks %d: loop = (%d, %v), want exit 0 without an image, ending\n%s\noutput:\n%s", maxTasks, code, err, closing, out)
		}
		for _, unwanted := range []string{"final review", "✓", "Continue:"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("--max-tasks %d: the output says %q:\n%s", maxTasks, unwanted, out)
			}
		}
	}
}

// With --max-tasks the same run pauses as it does when the queue has nothing more that is ready,
// instead of reporting work held by another agent.
func TestLoopWithATaskLimitPausesBeforeATaskThatIsNotDue(t *testing.T) {
	worked, _, _, output, code, err := notBeforeLoop(t, "not_before: 2999-06-15T12:00:00Z", 2, nil)
	if code != 0 || err != nil || strings.Join(worked, " ") != "zeta-bridge" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	for _, want := range []string{"1 task cannot start yet. It can start ", "Paused after 1 task — no more tasks are ready"} {
		if !strings.Contains(output, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, output)
		}
	}
}

// A resumed final review whose queue holds only a task that cannot start yet has no queue to continue
// with, so the run does not say it is continuing. It settles the review, says when the task can
// start, passes and exits 0, as it did before, and never starts a work box.
func TestResumedReviewDoesNotContinueIntoATaskThatCannotStartYet(t *testing.T) {
	const reviewed, queued = "reviewed-task", "queued-task"
	repo, root := pendingReviewRepo(t, reviewed, queued, 3)
	writeTaskFile(t, filepath.Join(root, stateTodo, queued, "task.md"), "---\nnot_before: 2999-06-15T12:00:00Z\n---\n# "+queued+"\n")
	if err := os.RemoveAll(filepath.Join(root, stateBlocked, answeredTask)); err != nil {
		t.Fatal(err)
	}
	c, reviews := reviewOnlyControl(t, repo, // its boxes fail the test if one is a work box
		"AUDIT EVIDENCE — "+reviewed+" — gate: focused tests passed — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude",
			Rotation: ladder.NewRotation([]agents.Target{target("claude", "work")})})
	})
	if code != 0 || err != nil || *reviews != 1 {
		t.Fatalf("loop = (%d, %v) after %d reviews, want exit 0 after one\n%s", code, err, *reviews, out)
	}
	if strings.Contains(out, "Continuing with the current queue") || strings.Contains(out, "The earlier final review is settled") {
		t.Errorf("the run said it continues with a queue it can start nothing in:\n%s", out)
	}
	for _, want := range []string{"Resuming final review for 1 task completed in an earlier loop.", "\n1 task cannot start yet. It can start " + notBeforeStartWords() + ": coop tasks ls\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, out)
		}
	}
	if closing := "\n✓ All tasks passed final review · 1/2 done\n  1 task cannot start yet. It can start " + notBeforeStartWords() + ".\n"; !strings.HasSuffix(out, closing) {
		t.Errorf("the run's closing lines are not\n%s\nin:\n%s", closing, out)
	}
	if current, ok, err := tasks.CurrentTask(root, queued); err != nil || !ok || current.State != stateTodo {
		t.Errorf("task %s = %+v, %v, %v; want it still in todo", queued, current, ok, err)
	}
}

// A not_before time that has passed changes nothing: the task is worked in its turn, first here,
// and the run says nothing about a start time.
func TestLoopWorksATaskWhoseTimeHasPassed(t *testing.T) {
	worked, queue, _, output, code, err := notBeforeLoop(t, "not_before: 2000-01-01T00:00:00Z", 2, nil)
	if code != 0 || err != nil || strings.Join(worked, " ") != "alpha-docs zeta-bridge" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	if strings.Contains(output, "cannot start yet") {
		t.Errorf("a time that has passed was reported as a wait:\n%s", output)
	}
	done, ok, err := tasks.CurrentTask(queue, "alpha-docs")
	if err != nil || !ok || done.State != tasks.StateDone {
		t.Fatalf("alpha-docs after the run = %+v, %v, %v; want it done", done, ok, err)
	}
	// The line is still there: nothing clears it.
	if left, err := os.ReadFile(filepath.Join(done.Dir, "task.md")); err != nil || !strings.Contains(string(left), "not_before: 2000-01-01T00:00:00Z") {
		t.Errorf("the finished task's task.md lost its not_before line: %v\n%s", err, left)
	}
}
