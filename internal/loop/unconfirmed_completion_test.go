package loop

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A worker that commits its task's work and exits without closing the task leaves it in progress:
// co:op cannot tell whether the work is finished. The commit stays in the private checkout, a task
// that waits for this one does not start, the other tasks go on, and log.md says how to finish. The
// next run resumes from that commit.
func TestUnconfirmedCompletionIsSetAside(t *testing.T) {
	const id, waits, other = "a-say-hi", "b-waits", "c-other"
	for _, tc := range []struct {
		name, loopYAML, cause string
		alone                 bool
	}{
		{name: "built-in agent", cause: "Cannot resume the exact worker session for terminal task correction."},
		// A work command gets no terminal correction, so its exit reaches the later check.
		{name: "work command", loopYAML: "work:\n  command: [say-hi]\n", cause: "The agent ended without closing the task. "},
		{name: "next run", cause: "Cannot resume the exact worker session for terminal task correction.", alone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", id, 0)
			if tc.loopYAML != "" {
				writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), tc.loopYAML)
			}
			add := func(id, waitsOn string) {
				dir := filepath.Join(queue, stateTodo, id)
				writeTaskFile(t, filepath.Join(dir, "task.md"), waitsOn+"# "+id+"\n")
				writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
				if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "Run the gate", Done: id == other}}); err != nil {
					t.Fatal(err)
				}
			}
			add(id, "")
			if !tc.alone {
				add(waits, "---\nwaits_on: "+id+"\n---\n")
				add(other, "")
			}
			state := func(id string) string {
				item, ok, err := tasks.CurrentTask(queue, id)
				if !ok || err != nil {
					t.Fatal(id, err)
				}
				return item.State
			}
			var calls []string
			var private string
			run := func() (code int, out string, err error) {
				c, _ := reviewOnlyControl(t, repo, "")
				c.boxRun = func(s box.RunSpec) (int, error) {
					if s.TaskTools == nil {
						return passReview(t, repo, s)
					}
					calls = append(calls, s.AssignedTask)
					if len(calls) > 3 {
						return 1, &box.LaunchRefused{Err: errors.New("too many attempts")}
					}
					first := s.AssignedTask == id && len(calls) == 1
					if first || s.AssignedTask != id {
						writeTaskFile(t, filepath.Join(s.Repo, s.AssignedTask+".txt"), "done\n")
						runWorkerGit(git, s.Repo, "add", s.AssignedTask+".txt")
						runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+s.AssignedTask, "--only", "--", s.AssignedTask+".txt")
					}
					if first {
						private = s.Repo
					} else {
						if s.AssignedTask == id {
							item, _, err := tasks.CurrentTask(queue, id)
							if err != nil {
								t.Error(err)
							}
							if err := tasks.RewriteSubtasks(item.Dir, []tasks.Subtask{{Text: "Run the gate", Done: true}}); err != nil {
								t.Error(err)
							}
						}
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": s.AssignedTask, "entry": "Implemented the change and checked the resulting commit."}); refused {
							t.Error(text)
						}
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": s.AssignedTask, "unrun_checks": []string{}}); refused {
							t.Error(text)
						}
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				}
				out = captureStderr(t, func() {
					code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
				})
				return code, out, err
			}
			code, out, err := run()
			want := []string{id, other}
			if tc.alone {
				want = want[:1]
			}
			if code != 1 || !errors.Is(err, ui.ErrReported) || !slices.Equal(calls, want) {
				t.Fatalf("run = (%d, %v), calls %v, want 1, a reported stop and %v\n%s", code, err, calls, want, out)
			}
			if state(id) != tasks.StateInProgress || !tc.alone && (state(waits) != tasks.StateTodo || state(other) != tasks.StateDone) {
				t.Fatalf("%s is %s\n%s", id, state(id), out)
			}
			commit := forkspace.GitOut(private, "rev-parse", "HEAD")
			if len(tasks.CommitsForTask(repo, "", id)) != 0 || len(tasks.CommitsForTask(private, "", id)) != 1 {
				t.Fatal("the unconfirmed commit left its private checkout")
			}
			if !strings.Contains(out, "Set aside "+id) || !strings.Contains(out, "its completion was not confirmed") {
				t.Errorf("the run does not say what it set aside\n%s", out)
			}
			log, readErr := os.ReadFile(filepath.Join(queue, stateInProgress, id, "log.md"))
			for _, want := range []string{
				"\n- loop set this task aside: The task has a commit, but its completion was not confirmed. " + tc.cause,
				"Commit " + commit[:12] + " stays in the task's private checkout",
				"Checkout: " + private,
				"To finish it, run coop loop claude.",
			} {
				if readErr != nil || !strings.Contains(string(log), want) {
					t.Errorf("log.md does not record the stop, want %q:\n%s (%v)", want, log, readErr)
				}
			}
			if tc.name == "work command" && !strings.Contains(string(log), `open: "Run the gate"`) {
				t.Errorf("log.md does not name the open item:\n%s", log)
			}
			if !tc.alone {
				return
			}
			_, out, err = run()
			if state(id) != tasks.StateDone || len(calls) != 2 || forkspace.GitOut(repo, "rev-parse", "HEAD") != commit {
				t.Fatalf("the next run did not finish the task: %v, calls %v, %s\n%s", err, calls, state(id), out)
			}
		})
	}
}

// An agent that ends with no commit and no close leaves its task in progress with its edits in the
// private checkout, and the run goes on. Three such tasks in a row stop the run: then the agent, not
// the task, is the likely cause. A task it finished, committed for or blocked in between shows that
// the agent works.
func TestAgentThatDoesNothingLeavesOnlyItsTaskAside(t *testing.T) {
	for _, tc := range []struct {
		name     string
		idle     []string
		block    string
		unclosed string // committed, never closed
		calls    []string
	}{
		{name: "one", idle: []string{"b-idle"}, calls: []string{"a-first", "b-idle", "c-next", "d-last"}},
		{name: "not in a row", idle: []string{"a-first", "b-idle", "d-last"}, calls: []string{"a-first", "b-idle", "c-next", "d-last"}},
		{name: "a blocked task between", idle: []string{"a-first", "b-idle", "d-last"}, block: "c-next", calls: []string{"a-first", "b-idle", "c-next", "d-last"}},
		{name: "a commit between", idle: []string{"a-first", "b-idle", "d-last"}, unclosed: "c-next", calls: []string{"a-first", "b-idle", "c-next", "d-last"}},
		{name: "three in a row", idle: []string{"a-first", "b-idle", "c-next"}, calls: []string{"a-first", "b-idle", "c-next"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "a-first", 0)
			ids := []string{"a-first", "b-idle", "c-next", "d-last"}
			for _, id := range ids {
				dir := filepath.Join(queue, stateTodo, id)
				writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n")
				writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
				if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			private := map[string]string{}
			c, _ := reviewOnlyControl(t, repo, "")
			c.boxRun = func(s box.RunSpec) (int, error) {
				if s.TaskTools == nil {
					return passReview(t, repo, s)
				}
				id := s.AssignedTask
				calls, private[id] = append(calls, id), s.Repo
				writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), "started\n")
				if id == tc.block {
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_block", map[string]any{"id": id, "question": "Which store?", "why": "The choice changes persistence.", "options": []string{"SQLite", "Postgres"}, "recommendation": "A"}); refused {
						t.Error(text)
					}
				} else if !slices.Contains(tc.idle, id) {
					runWorkerGit(git, s.Repo, "add", id+".txt")
					runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", id+".txt")
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": id, "entry": "Implemented the change and checked it."}); refused {
						t.Error(text)
					}
					if id == tc.unclosed {
						_, err := io.WriteString(s.Stdout, workDone)
						return 0, err
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
						t.Error(text)
					}
				}
				_, err := io.WriteString(s.Stdout, workDone)
				return 0, err
			}
			var code int
			var err error
			out := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
			})
			if code != 1 || !errors.Is(err, ui.ErrReported) || !slices.Equal(calls, tc.calls) {
				t.Fatalf("run = (%d, %v), calls %v, want 1, a reported stop and %v\n%s", code, err, calls, tc.calls, out)
			}
			stopped := strings.Contains(out, "Task terminal correction stopped")
			if stopped != (tc.name == "three in a row") {
				t.Errorf("the run stopped: %v\n%s", stopped, out)
			}
			for _, id := range tc.calls {
				item, ok, err := tasks.CurrentTask(queue, id)
				if !ok || err != nil {
					t.Fatal(id, err)
				}
				if !slices.Contains(tc.idle, id) {
					want := tasks.StateDone
					switch id {
					case tc.block:
						want = tasks.StateBlocked
					case tc.unclosed:
						want = tasks.StateInProgress
					}
					if item.State != want {
						t.Errorf("%s is %s, want %s", id, item.State, want)
					}
					continue
				}
				body, readErr := os.ReadFile(filepath.Join(private[id], id+".txt"))
				log, logErr := os.ReadFile(filepath.Join(item.Dir, "log.md"))
				if item.State != tasks.StateInProgress || readErr != nil || string(body) != "started\n" || logErr != nil ||
					!strings.Contains(string(log), "Cannot resume the exact worker session") {
					t.Errorf("%s is %s with %q and log\n%s (%v, %v)", id, item.State, body, log, readErr, logErr)
				}
			}
		})
	}
}
