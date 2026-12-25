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
			var handedOff box.TaskToolServer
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
					handedOff = s.TaskTools
					callWaitTestTaskTool(t, s, "tasks_update_state", map[string]any{"id": id, "needs_host": "check the live editor", "next_action": "Run editor check on host"})
				} else {
					writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), "implemented\n")
					runWorkerGit(git, s.Repo, "add", id+".txt")
					runWorkerGit(git, s.Repo, "commit", "-m", "Implement "+id+"\n\nCoop-Task: "+id)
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
			if refused, reply := callTaskTool(t, handedOff, "tasks_append_log", map[string]any{"id": "alpha-docs", "entry": "late"}); !refused || !strings.Contains(reply, "session has ended") {
				t.Fatalf("previous iteration still active: %s", reply)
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
		writeTaskFile(t, filepath.Join(s.Repo, "candidate.txt"), "candidate\n")
		runWorkerGit(git, s.Repo, "add", "candidate.txt")
		runWorkerGit(git, s.Repo, "commit", "-m", "Invalid binding\n\nCoop-Task: alpha-docs\nCoop-Task: zeta-bridge")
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

// A --task run whose worker hands its task to a host session started that task: it closes on the
// host wait, with the resume command, never on "could not start". A chosen task that settled is
// reported as the pause it is, and the run still exits unfinished while the host work waits.
func TestChosenTaskHandedToTheHostIsReportedAsAHostWait(t *testing.T) {
	for _, chosen := range [][]string{{"alpha-docs"}, {"alpha-docs", "zeta-bridge"}} {
		t.Run(strings.Join(chosen, "+"), func(t *testing.T) {
			repo, git, queue, c := waitLoopFixture(t)
			var worked []string
			c.boxRun = func(s box.RunSpec) (int, error) {
				if s.TaskTools == nil {
					t.Fatal("a --task run reviewed its work")
				}
				id := "zeta-bridge"
				if strings.Contains(strings.Join(s.Cmd, "\n"), "Work task alpha-docs") {
					id = "alpha-docs"
				}
				worked = append(worked, id)
				if id == "alpha-docs" {
					callWaitTestTaskTool(t, s, "tasks_update_state", map[string]any{"id": id, "needs_host": "live editor check"})
				} else {
					writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), "implemented\n")
					runWorkerGit(git, s.Repo, "add", id+".txt")
					runWorkerGit(git, s.Repo, "commit", "-m", "Implement "+id+"\n\nCoop-Task: "+id)
					callWaitTestTaskTool(t, s, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}})
				}
				_, err := io.WriteString(s.Stdout, waitTestResult)
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, OnlyTasks: chosen, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if err != nil || code != 1 || strings.Join(worked, " ") != strings.Join(chosen, " ") {
				t.Fatalf("loop %d %v %v\n%s", code, err, worked, output)
			}
			handed, ok, err := tasks.CurrentTask(queue, "alpha-docs")
			if err != nil || !ok {
				t.Fatalf("handed-over task %+v %v", handed, err)
			}
			closing := output[max(0, strings.LastIndex(output, "Waiting for a host session")):]
			for _, want := range []string{"Waiting for a host session", "live editor check", "Task file:    " + filepath.Join(handed.Dir, "task.md"), "Resume:       coop tasks resume alpha-docs"} {
				if !strings.Contains(closing, want) {
					t.Errorf("the closing lines lack %q:\n%s", want, output)
				}
			}
			for _, unwanted := range []string{"could not start", "Not started"} {
				if strings.Contains(output, unwanted) {
					t.Errorf("the output says %q:\n%s", unwanted, output)
				}
			}
			if len(chosen) == 2 && !strings.Contains(output, "Paused after 1 of 2 requested tasks") {
				t.Errorf("the settled chosen task is not reported:\n%s", output)
			}
		})
	}
}

// A chosen task that already waited for the host when the run began never started, and is
// reported so.
func TestChosenTaskWaitingForTheHostBeforeTheRunIsNotStarted(t *testing.T) {
	repo, _, queue, c := waitLoopFixture(t)
	writeTaskFile(t, filepath.Join(queue, stateTodo, "alpha-docs", "task.md"), "---\nneeds_host: host check\n---\n# alpha-docs\n")
	c.boxRun = func(box.RunSpec) (int, error) { t.Fatal("a box started"); return 1, nil }
	var code int
	var err error
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, OnlyTasks: []string{"alpha-docs"}, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if err != nil || code != 1 || !strings.Contains(output, "None of the requested tasks could start") ||
		!strings.Contains(output, "Not started:   alpha-docs") || strings.Contains(output, "Waiting for a host session") {
		t.Fatalf("loop %d %v\n%s", code, err, output)
	}
}
