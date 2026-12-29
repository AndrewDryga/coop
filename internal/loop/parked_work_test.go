package loop

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A person commits in the project while a task is in progress. The run undoes the task's private
// commit, stages its changes on the person's commit, and has the agent check and commit them again
// before anything reaches the project. A task whose changes cannot move safely, or a project that
// keeps moving, sets that task aside with its commit kept, and the other tasks run.
func TestPersonsCommitMovesTheTasksChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		calls []string
		done  bool // whether the run finishes the task
	}{
		{name: "during the task", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "stopped after the move", calls: []string{"subject", "subject", "subject", "zeta"}, done: true},
		{name: "between runs", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "same file", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "same file, deleted", calls: []string{"subject", "zeta"}},
		{name: "changed after its commit", calls: []string{"subject", "zeta"}},
		{name: "keeps moving", calls: []string{"subject", "subject", "subject", "subject", "zeta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
			for _, id := range []string{"subject", "zeta"} {
				dir := filepath.Join(queue, stateTodo, id)
				writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n")
				writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
				if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
					t.Fatal(err)
				}
			}
			var calls, own []string
			person := func() {
				name := fmt.Sprintf("person%d.txt", len(calls))
				if tc.name == "same file" {
					name = "subject.txt"
				}
				if tc.name == "same file, deleted" {
					git("rm", "-q", "work.txt")
				} else {
					writeTaskFile(t, filepath.Join(repo, name), "mine\n")
					git("add", name)
				}
				git("commit", "-qm", "person")
			}
			work := func(s box.RunSpec) (int, error) {
				if s.TaskTools == nil {
					return passReview(t, repo, s)
				}
				id := s.AssignedTask
				calls = append(calls, id)
				if len(calls) > len(tc.calls)+1 {
					return 1, &box.LaunchRefused{Err: errors.New("too many attempts")}
				}
				name := id + ".txt"
				if tc.name == "same file, deleted" && id == "subject" {
					name = "work.txt"
				}
				if id == "subject" && len(own) > 0 {
					last := own[len(own)-1]
					if tc.name == "same file" {
						body, err := os.ReadFile(filepath.Join(s.Repo, name))
						if err != nil || !strings.HasSuffix(string(body), "\nmine\n=======\nsubject\n>>>>>>> this task\n") {
							t.Errorf("the agent does not see both versions: %q %v", body, err)
						}
						if prompt := strings.Join(s.Cmd, " "); !strings.Contains(prompt, `changed the same lines of "subject.txt"`) {
							t.Errorf("the prompt does not name the conflict\n%s", prompt)
						}
						runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", name)
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); !refused || !strings.Contains(text, "resolve the conflict markers") {
							t.Errorf("closed with conflict markers: %s", text)
						}
						runWorkerGit(git, s.Repo, "reset", "-q", "--soft", "HEAD^")
						path := filepath.Join(s.Repo, name)
						if err := errors.Join(os.Remove(path), os.Symlink("work.txt", path)); err != nil {
							t.Error(err)
						}
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); !refused || !strings.Contains(text, `make "subject.txt" an ordinary file again, or delete it`) {
							t.Errorf("closed with a link in place of the file, or the agent is not told what to do: %s", text)
						}
						if err := os.Remove(path); err != nil {
							t.Error(err)
						}
						writeTaskFile(t, path, "subject\n")
					}
					if forkspace.GitOut(s.Repo, "rev-parse", "HEAD") != forkspace.GitOut(repo, "rev-parse", "HEAD") || tc.name != "same file" && forkspace.GitOut(s.Repo, "show", ":"+name) != "subject" {
						t.Error("the task's changes are not staged on the project's commit")
					}
					if tc.name != "changed after its commit" {
						if prompt := strings.Join(s.Cmd, " "); !strings.Contains(prompt, "undid this task's earlier commit "+last) {
							t.Errorf("the prompt does not say what happened to %s\n%s", last, prompt)
						}
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}, "outcome": "already_satisfied", "reason": "done before", "evidence": "the earlier commit"}); !refused {
							t.Errorf("closed without checking the moved changes: %s", text)
						}
					}
				} else {
					writeTaskFile(t, filepath.Join(s.Repo, name), id+"\n")
					git("-C", s.Repo, "add", name)
				}
				if tc.name == "stopped after the move" && len(calls) == 2 {
					return 1, &box.LaunchRefused{Err: errors.New("the person pressed Ctrl-C")}
				}
				runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", name)
				if id == "subject" {
					own = append(own, forkspace.GitOut(s.Repo, "rev-parse", "HEAD"))
					if tc.name == "between runs" && len(calls) == 1 {
						return 1, &box.LaunchRefused{Err: errors.New("the computer went to sleep")}
					}
					if len(calls) == 1 || tc.name == "keeps moving" {
						person()
					}
				}
				if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": id, "entry": "Implemented the change and checked the resulting commit."}); refused {
					t.Error(text)
				}
				if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
					t.Error(text)
				}
				if tc.name == "changed after its commit" && len(calls) == 1 {
					writeTaskFile(t, filepath.Join(s.Repo, name), "later\n")
				}
				_, err := io.WriteString(s.Stdout, workDone)
				return 0, err
			}
			run := func() (code int, out string, err error) {
				c, _ := reviewOnlyControl(t, repo, "")
				c.boxRun = work
				out = captureStderr(t, func() {
					code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
				})
				return code, out, err
			}
			state := func(id string) string {
				item, ok, err := tasks.CurrentTask(queue, id)
				if !ok || err != nil {
					t.Fatal(id, err)
				}
				return item.State
			}
			if tc.name == "between runs" {
				if code, out, err := run(); code != 1 || len(calls) != 1 {
					t.Fatalf("first run = (%d, %v), calls %v\n%s", code, err, calls, out)
				}
				person()
			}
			if tc.name == "stopped after the move" {
				if code, out, err := run(); code != 1 || len(calls) != 2 {
					t.Fatalf("first run = (%d, %v), calls %v\n%s", code, err, calls, out)
				}
			}
			code, out, err := run()
			want := tasks.StateInProgress
			if tc.done {
				want = tasks.StateDone
			}
			if (code != 1) != tc.done || (err == nil) != tc.done || !slices.Equal(calls, tc.calls) || state("subject") != want || state("zeta") != tasks.StateDone {
				t.Fatalf("run = (%d, %v), calls %v, subject is %s, zeta is %s\n%s", code, err, calls, state("subject"), state("zeta"), out)
			}
			item, _, _ := tasks.CurrentTask(queue, "subject")
			log, err := os.ReadFile(filepath.Join(item.Dir, "log.md"))
			if err != nil {
				t.Fatal(err)
			}
			for _, commit := range own[:len(own)-1] {
				if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", commit, "HEAD"); err == nil {
					t.Errorf("the project got %s, which was never checked on its new commit", commit)
				}
				if strings.Count(string(log), "Its earlier commit "+commit+" was undone") != 1 {
					t.Errorf("log.md does not name the undone commit %s once\n%s", commit, log)
				}
			}
			if tc.done {
				if forkspace.GitOut(repo, "show", "HEAD:subject.txt") != "subject" || tc.name != "same file" && forkspace.GitOut(repo, "show", "HEAD:person1.txt") != "mine" {
					t.Error("the project lost the task's change or the person's commit")
				}
				return
			}
			for _, want := range []string{"Set aside subject", "The project moved from", "is not in the project and stays in the private checkout", "coop loop claude"} {
				if !strings.Contains(strings.Join(strings.Fields(out), " "), want) {
					t.Errorf("output lacks %q\n%s", want, out)
				}
			}
			if got := forkspace.GitOut(repo, "log", "--format=%(trailers:key=Coop-Task,valueonly)"); strings.Contains(got, "subject") {
				t.Errorf("unfinished work reached the project\n%s", got)
			}
			if strings.Contains(out, "cannot follow") == (tc.name == "keeps moving") {
				t.Errorf("the cause does not tell a lost race from a checkout that cannot follow\n%s", out)
			}
			_, rest, ok := strings.Cut(out, "Uncommit it:")
			if ok != (tc.name == "changed after its commit") {
				t.Fatalf("the recovery command is shown: %v\n%s", ok, out)
			}
			if !ok {
				return
			}
			command, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
			if !strings.Contains(string(log), command) {
				t.Errorf("log.md lacks the recovery command %q\n%s", command, log)
			}
			if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", command, err, out)
			}
			if code, out, err := run(); state("subject") != tasks.StateDone || len(calls) != len(tc.calls)+1 {
				t.Fatalf("after the command: run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
			}
		})
	}
}

// An agent dies in the middle of a merge in its task's private checkout, and the project then gets a
// commit. That checkout cannot follow, so its task is set aside with the command that gives the merge
// up, and the other tasks run. After the command, the next run finishes the task.
func TestAnUnfinishedMergeSetsOnlyItsTaskAside(t *testing.T) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	for _, id := range []string{"subject", "zeta"} {
		dir := filepath.Join(queue, stateTodo, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n")
		writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
		if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	run := func() (int, string, error) {
		c, _ := reviewOnlyControl(t, repo, "")
		c.boxRun = func(s box.RunSpec) (int, error) {
			if s.TaskTools == nil {
				return passReview(t, repo, s)
			}
			id := s.AssignedTask
			calls = append(calls, id)
			if len(calls) == 1 {
				side := forkspace.GitOut(s.Repo, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "side")
				runWorkerGit(git, s.Repo, "merge", "--no-ff", "--no-commit", side)
				return 1, &box.LaunchRefused{Err: errors.New("the agent died")}
			}
			if len(calls) > 3 {
				return 1, &box.LaunchRefused{Err: errors.New("too many attempts")}
			}
			writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), id+"\n")
			git("-C", s.Repo, "add", id+".txt")
			runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", id+".txt")
			if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": id, "entry": "Implemented the change and checked the resulting commit."}); refused {
				t.Error(text)
			}
			if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
				t.Error(text)
			}
			_, err := io.WriteString(s.Stdout, workDone)
			return 0, err
		}
		var code int
		var err error
		out := captureStderr(t, func() {
			code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
		})
		return code, out, err
	}
	state := func(id string) string {
		item, ok, err := tasks.CurrentTask(queue, id)
		if !ok || err != nil {
			t.Fatal(id, err)
		}
		return item.State
	}
	if code, out, err := run(); code != 1 || len(calls) != 1 {
		t.Fatalf("first run = (%d, %v), calls %v\n%s", code, err, calls, out)
	}
	writeTaskFile(t, filepath.Join(repo, "person.txt"), "mine\n")
	git("add", "person.txt")
	git("commit", "-qm", "person")

	code, out, err := run()
	if code != 1 || !errors.Is(err, ui.ErrReported) || !slices.Equal(calls, []string{"subject", "zeta"}) ||
		state("subject") != tasks.StateInProgress || state("zeta") != tasks.StateDone {
		t.Fatalf("run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
	}
	_, rest, ok := strings.Cut(out, "Undo it:")
	if !ok || !strings.Contains(out, "a merge is in progress") || strings.Contains(out, "Uncommit it:") {
		t.Fatalf("the run does not name the unfinished merge and its command\n%s", out)
	}
	command, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	item, _, _ := tasks.CurrentTask(queue, "subject")
	if log, err := os.ReadFile(filepath.Join(item.Dir, "log.md")); err != nil || !strings.Contains(string(log), command) {
		t.Errorf("log.md lacks the command %q (%v)\n%s", command, err, log)
	}
	if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	if _, out, err = run(); state("subject") != tasks.StateDone {
		t.Fatalf("after the command: %v, calls %v, subject is %s\n%s", err, calls, state("subject"), out)
	}
}
