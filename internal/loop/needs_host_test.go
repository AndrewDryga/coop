package loop

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestHostWaitSkippedAndCompletedWorkReviewed(t *testing.T) {
	worked, _, _, output, code, err := notBeforeLoop(t, "needs_host: check the live editor", 0, nil)
	if err != nil || code != 1 || strings.Join(worked, " ") != "zeta-bridge review" {
		t.Fatalf("loop %d %v %v\n%s", code, err, worked, output)
	}
	if !strings.Contains(output, "check the live editor") || !strings.Contains(output, "host session") || strings.Contains(output, "All tasks") {
		t.Fatal(output)
	}
}

func TestHostHandoffContinuesOtherWork(t *testing.T) {
	for _, limit := range []int{0, 1} {
		t.Run(map[int]string{0: "review", 1: "task limit"}[limit], func(t *testing.T) {
			repo, git, queue, c := waitLoopFixture(t)
			var worked []string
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

				if len(worked) > 3 {
					t.Fatalf("repeated host work: %v", worked)
				}
				if id == "alpha-docs" {
					callWaitTestTaskTool(t, s, "tasks_update_state", map[string]any{"id": id, "needs_host": "check the live editor", "next_action": "Run editor check on host"})
				} else {
					writeTaskFile(t, filepath.Join(repo, id+".txt"), "implemented\n")
					git("add", id+".txt")
					git("commit", "-m", "Implement "+id+"\n\nCoop-Task: "+id)
					callWaitTestTaskTool(t, s, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}})
				}
				_, err := io.WriteString(s.Stdout, waitTestResult)
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: limit, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			want, exit := "alpha-docs zeta-bridge review", 1
			if limit == 1 {
				want, exit = "alpha-docs zeta-bridge", 0
			}
			if err != nil || code != exit || strings.Join(worked, " ") != want {
				t.Fatalf("loop %d %v %v\n%s", code, err, worked, output)
			}
			item, ok, err := tasks.CurrentTask(queue, "alpha-docs")
			if err != nil || !ok || item.State != tasks.StateInProgress || item.NeedsHost == "" {
				t.Fatalf("task %+v %v", item, err)
			}
		})
	}
}

// The closing report names the task.md a person edits to end the wait. A fork's run names none: its
// task has a second copy, and coop fork prints both files after the run.
func TestHostWaitOnlyQueueDoesNotLaunchBox(t *testing.T) {
	for _, forkOwner := range []string{"", "fork-owner"} {
		t.Run(map[bool]string{true: "checkout", false: "fork"}[forkOwner == ""], func(t *testing.T) {
			repo, _, queue, c := waitLoopFixture(t)
			for _, id := range []string{"alpha-docs", "zeta-bridge"} {
				writeTaskFile(t, filepath.Join(queue, stateTodo, id, "task.md"), "---\nneeds_host: check the live editor\n---\n# "+id+"\n- [ ] host check\n")
			}
			c.boxRun = func(box.RunSpec) (int, error) { t.Fatal("host-only queue launched box"); return 1, nil }
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Agent: "claude", ForkOwner: forkOwner, Queues: []string{tasksRoot}, Sink: io.Discard, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if err != nil || code != 1 || !strings.Contains(output, "check the live editor") || strings.Contains(output, "All tasks") ||
				!strings.Contains(output, "Continue the task there, then resume it") {
				t.Fatalf("loop %d %v\n%s", code, err, output)
			}
			for _, id := range []string{"alpha-docs", "zeta-bridge"} {
				if !strings.Contains(output, "coop tasks resume "+id) {
					t.Fatalf("no resume command for %s\n%s", id, output)
				}
				file := "Task file:    " + filepath.Join(queue, stateTodo, id, "task.md")
				if named := strings.Contains(output, file); named != (forkOwner == "") {
					t.Fatalf("names %q = %v\n%s", file, named, output)
				}
			}
		})
	}
}

func TestHostHandoffTaskLimitReportsUnfinishedWork(t *testing.T) {
	repo, _, queue, c := waitLoopFixture(t)
	writeTaskFile(t, filepath.Join(queue, stateTodo, "zeta-bridge", "task.md"), "---\nneeds_host: host check\n---\n# Zeta\n")
	calls := 0
	c.boxRun = func(s box.RunSpec) (int, error) {
		calls++
		if calls != 1 {
			t.Fatal("host handoff was retried")
		}
		callWaitTestTaskTool(t, s, "tasks_update_state", map[string]any{"id": "alpha-docs", "needs_host": "live editor check"})
		_, err := io.WriteString(s.Stdout, waitTestResult)
		return 0, err
	}
	var code int
	var err error
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if err != nil || code != 1 || calls != 1 || !strings.Contains(output, "Waiting for a host session") || strings.Contains(output, "No tasks ready") {
		t.Fatalf("loop %d %v\n%s", code, err, output)
	}
	// The task the worker handed over moved to in progress: the file named is where it is now.
	handed, ok, err := tasks.CurrentTask(queue, "alpha-docs")
	if err != nil || !ok || !strings.Contains(output, "Task file:    "+filepath.Join(handed.Dir, "task.md")) || !strings.Contains(output, "coop tasks resume alpha-docs") {
		t.Fatalf("handed-over task %+v %v is not named\n%s", handed, err, output)
	}
}

func TestHostHandoffDoesNotHideInvalidCommitBinding(t *testing.T) {
	repo, git, queue, c := waitLoopFixture(t)
	calls := 0
	c.boxRun = func(s box.RunSpec) (int, error) {
		calls++
		if calls != 1 {
			t.Fatal("invalid history reached another worker")
		}
		writeTaskFile(t, filepath.Join(repo, "candidate.txt"), "candidate\n")
		git("add", "candidate.txt")
		git("commit", "-m", "Invalid binding\n\nCoop-Task: alpha-docs\nCoop-Task: zeta-bridge")
		callWaitTestTaskTool(t, s, "tasks_update_state", map[string]any{"id": "alpha-docs", "needs_host": "host check"})
		_, err := io.WriteString(s.Stdout, waitTestResult)
		return 0, err
	}
	var code int
	var err error
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if code != 1 || err == nil || calls != 1 || !strings.Contains(output, "rejected") {
		t.Fatalf("audit %d %v\n%s", code, err, output)
	}
	if item, _, err := tasks.CurrentTask(queue, "alpha-docs"); err != nil || item.State == tasks.StateDone {
		t.Fatalf("task %+v %v", item, err)
	}
}
