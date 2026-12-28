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
