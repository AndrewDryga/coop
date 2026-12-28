package loop

import (
	"errors"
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

// A person commits in the project while a worker finishes its own commit. The run leaves that task
// in progress with its private commit, does the other tasks, and names the command that lets a later
// run finish it. Without the command, later runs still do the other tasks.
func TestPersonsCommitSetsOnlyTheRunningTaskAside(t *testing.T) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	add := func(id string) {
		dir := filepath.Join(queue, stateTodo, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n")
		writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
		if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
			t.Fatal(err)
		}
	}
	add("subject")
	add("zeta")
	var calls []string
	run := func() (int, string, error) {
		c, _ := reviewOnlyControl(t, repo, "")
		c.boxRun = func(s box.RunSpec) (int, error) {
			if s.TaskTools == nil {
				verdict := ""
				for _, id := range s.ReviewSubjects {
					verdict += "AUDIT EVIDENCE — " + id + " — gate: checked — findings: none\n"
				}
				reviewer, _ := reviewOnlyControl(t, repo, verdict+"REVIEW COMPLETE — PASS — reopened: none")
				return reviewer.boxRun(s)
			}
			id := s.AssignedTask
			calls = append(calls, id)
			if len(calls) > 4 {
				return 1, &box.LaunchRefused{Err: errors.New("too many attempts")}
			}
			name := id + ".txt"
			if _, err := os.Stat(filepath.Join(s.Repo, name)); err != nil {
				writeTaskFile(t, filepath.Join(s.Repo, name), id+"\n")
				git("-C", s.Repo, "add", name)
			}
			runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", name)
			if len(calls) == 1 {
				writeTaskFile(t, filepath.Join(repo, "person.txt"), "mine\n")
				git("add", "person.txt")
				git("commit", "-qm", "person")
			}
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
	check := func(when, other string, wantCalls ...string) (command string) {
		t.Helper()
		code, out, err := run()
		if code != 1 || !errors.Is(err, ui.ErrReported) || !slices.Equal(calls, wantCalls) {
			t.Fatalf("%s: run = (%d, %v), calls %v, want 1, a reported stop and %v\n%s", when, code, err, calls, wantCalls, out)
		}
		if state("subject") != tasks.StateInProgress || state(other) != tasks.StateDone {
			t.Fatalf("%s: subject is %s, %s is %s\n%s", when, state("subject"), other, state(other), out)
		}
		for _, want := range []string{"Set aside subject", "The project moved from", "outside this task", "Continue:", "coop loop claude"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output lacks %q\n%s", when, want, out)
			}
		}
		_, rest, ok := strings.Cut(out, "Uncommit it:")
		if !ok {
			t.Fatalf("%s: no recovery command\n%s", when, out)
		}
		command, _, _ = strings.Cut(strings.TrimSpace(rest), "\n")
		item, _, _ := tasks.CurrentTask(queue, "subject")
		log, err := os.ReadFile(filepath.Join(item.Dir, "log.md"))
		if err != nil || !strings.Contains(string(log), command) {
			t.Errorf("%s: log.md lacks the recovery command %q (%v)\n%s", when, command, err, log)
		}
		return command
	}
	check("person's commit", "zeta", "subject", "zeta")
	add("third")
	command := check("later run", "third", "subject", "zeta", "third")

	if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	code, out, err := run()
	if state("subject") != tasks.StateDone || len(calls) != 4 {
		t.Fatalf("after the command: run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
	}
	for _, name := range []string{"subject.txt", "person.txt", "zeta.txt", "third.txt"} {
		if forkspace.GitOut(repo, "show", "HEAD:"+name) == "" {
			t.Errorf("the project lost %s", name)
		}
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
