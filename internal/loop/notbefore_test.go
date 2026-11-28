package loop

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// notBeforeReview is the provider stream line of a final reviewer that accepts zeta-bridge.
const notBeforeReview = `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"018f6352-6281-7ae1-a1d5-07c3399de43d","result":"AUDIT EVIDENCE — zeta-bridge — gate: make check — findings: none\nREVIEW COMPLETE — PASS — reopened: none"}` + "\n"

// notBeforeLoop runs the wait fixture's loop with alpha-docs, which sorts first, carrying front in
// its frontmatter. It returns the boxes the run started, in order ("review" for the final review).
func notBeforeLoop(t *testing.T, front string, maxTasks int) (worked []string, queue, body, output string, code int, err error) {
	t.Helper()
	repo, git, queue, c := waitLoopFixture(t)
	body = "---\n" + front + "\n---\n# alpha-docs\n- [x] required acceptance checks passed\n"
	writeTaskFile(t, filepath.Join(queue, stateTodo, "alpha-docs", "task.md"), body)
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
		writeTaskFile(t, filepath.Join(repo, id+".txt"), "implemented\n")
		git("add", id+".txt")
		git("commit", "-m", "Implement "+id+"\n\nCoop-Task: "+id)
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

// A task that is not due is never opened. The run works the other task, says when the waiting one
// can start, and still gives its own work the final review: nobody else holds the task, so nothing
// about it makes this run's work unfinished. The task itself is left exactly as it was.
func TestLoopSkipsATaskBeforeItsTimeAndStillReviewsItsWork(t *testing.T) {
	worked, queue, body, output, code, err := notBeforeLoop(t, "not_before: 2999-06-15T12:00:00Z", 0)
	// A todo task is left, so the run does not report a finished queue.
	if code != 1 || err != nil || strings.Join(worked, " ") != "zeta-bridge review" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	for _, want := range []string{"\n1 task cannot start yet. It can start ", ", 2999 at ", ": coop tasks ls\n", "Final review · Round 1"} {
		if !strings.Contains(output, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "No task is available to this loop") {
		t.Errorf("a task that only waits for its time read as work another agent holds:\n%s", output)
	}
	waiting, ok, err := tasks.CurrentTask(queue, "alpha-docs")
	if err != nil || !ok || waiting.State != tasks.StateTodo {
		t.Fatalf("alpha-docs after the run = %+v, %v, %v; want it still todo", waiting, ok, err)
	}
	if left, err := os.ReadFile(filepath.Join(waiting.Dir, "task.md")); err != nil || string(left) != body {
		t.Errorf("the run changed the waiting task's task.md: %v\n%s", err, left)
	}
}

// With --max-tasks the same run pauses as it does when the queue has nothing more that is ready,
// instead of reporting work held by another agent.
func TestLoopWithATaskLimitPausesBeforeATaskThatIsNotDue(t *testing.T) {
	worked, _, _, output, code, err := notBeforeLoop(t, "not_before: 2999-06-15T12:00:00Z", 2)
	if code != 0 || err != nil || strings.Join(worked, " ") != "zeta-bridge" {
		t.Fatalf("loop = %d, %v, started %v\n%s", code, err, worked, output)
	}
	for _, want := range []string{"1 task cannot start yet. It can start ", "Paused after 1 task — no more tasks are ready"} {
		if !strings.Contains(output, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, output)
		}
	}
}

// A not_before time that has passed changes nothing: the task is worked in its turn, first here,
// and the run says nothing about a start time.
func TestLoopWorksATaskWhoseTimeHasPassed(t *testing.T) {
	worked, queue, _, output, code, err := notBeforeLoop(t, "not_before: 2000-01-01T00:00:00Z", 2)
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
