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
		{name: "changed after its commit", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "amended during the task", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "amended between runs", calls: []string{"subject", "subject", "zeta"}, done: true},
		{name: "signed again during the next task", calls: []string{"subject", "zeta", "zeta"}, done: true},
		{name: "another task changed the same file", calls: []string{"subject", "subject"}, done: true},
		{name: "edited and not committed", calls: []string{"subject", "zeta"}},
		{name: "on other history", calls: []string{"subject", "zeta"}},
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
			var private string // the subject's checkout
			sameFile := tc.name == "same file" || tc.name == "another task changed the same file"
			person := func() {
				name := fmt.Sprintf("person%d.txt", len(calls))
				if sameFile {
					name = "subject.txt"
				}
				if tc.name == "edited and not committed" {
					writeTaskFile(t, filepath.Join(repo, "work.txt"), "mine\n")
					return
				}
				if tc.name == "signed again during the next task" {
					git("update-ref", "HEAD", forkspace.GitOut(repo, "commit-tree", "HEAD^{tree}", "-p", "HEAD^", "-m", forkspace.GitOut(repo, "log", "-1", "--format=%B")+"\n"))
					return
				}
				if tc.name == "same file, deleted" {
					git("rm", "-q", "work.txt")
				} else {
					writeTaskFile(t, filepath.Join(repo, name), "mine\n")
					git("add", name)
				}
				if tc.name == "another task changed the same file" {
					git("commit", "-qm", "person\n\nCoop-Task: zeta")
					if err := os.Rename(filepath.Join(queue, stateTodo, "zeta"), filepath.Join(queue, tasks.StateInProgress, "zeta")); err != nil {
						t.Error(err)
					}
					item, _, err := tasks.CurrentTask(queue, "zeta")
					if err := errors.Join(err, tasks.CompleteTrustedTask(repo, queue, item)); err != nil {
						t.Error(err)
					}
				} else if strings.HasPrefix(tc.name, "amended") {
					git("commit", "-q", "--amend", "-m", "person")
				} else {
					git("commit", "-qm", "person")
				}
			}
			between := strings.HasSuffix(tc.name, "between runs") || tc.name == "on other history"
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
				if (tc.name == "same file, deleted" || tc.name == "edited and not committed") && id == "subject" {
					name = "work.txt"
				}
				if id == "subject" && len(own) > 0 {
					last := own[len(own)-1]
					if sameFile {
						body, err := os.ReadFile(filepath.Join(s.Repo, name))
						if err != nil || !strings.HasSuffix(string(body), "\nmine\n=======\nsubject\n>>>>>>> this task\n") {
							t.Errorf("the agent does not see both versions: %q %v", body, err)
						}
						if prompt := strings.Join(s.Cmd, " "); !strings.Contains(prompt, fmt.Sprintf("changed the same lines of %q", name)) {
							t.Errorf("the prompt does not name the conflict\n%s", prompt)
						}
						runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", name)
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); !refused || !strings.Contains(text, "resolve the conflict markers") {
							t.Errorf("closed with conflict markers: %s", text)
						}
						runWorkerGit(git, s.Repo, "reset", "-q", "--soft", "HEAD^")
						path := filepath.Join(s.Repo, name)
						if err := errors.Join(os.Remove(path), os.Symlink("elsewhere.txt", path)); err != nil {
							t.Error(err)
						}
						if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); !refused || !strings.Contains(text, fmt.Sprintf("make %q an ordinary file again, or delete it", name)) {
							t.Errorf("closed with a link in place of the file, or the agent is not told what to do: %s", text)
						}
						if err := os.Remove(path); err != nil {
							t.Error(err)
						}
						writeTaskFile(t, path, "subject\n")
					}
					if forkspace.GitOut(s.Repo, "rev-parse", "HEAD") != forkspace.GitOut(repo, "rev-parse", "HEAD") || !sameFile && forkspace.GitOut(s.Repo, "show", ":"+name) != "subject" {
						t.Error("the task's changes are not staged on the project's commit")
					}
					if tc.name == "changed after its commit" {
						if body, err := os.ReadFile(filepath.Join(s.Repo, name)); err != nil || string(body) != "later\n" {
							t.Errorf("the change after the commit is lost: %q %v", body, err)
						}
						writeTaskFile(t, filepath.Join(s.Repo, name), "subject\n")
					}
					if tc.name != "on other history" {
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
					private = s.Repo
					if tc.name == "on other history" && len(calls) == 1 {
						runWorkerGit(git, s.Repo, "update-ref", "HEAD", forkspace.GitOut(s.Repo, "commit-tree", "HEAD^{tree}", "-m", "orphan"))
					}
					own = append(own, forkspace.GitOut(s.Repo, "rev-parse", "HEAD"))
					if between && len(calls) == 1 {
						return 1, &box.LaunchRefused{Err: errors.New("the computer went to sleep")}
					}
					if len(calls) == 1 && tc.name != "signed again during the next task" || tc.name == "keeps moving" {
						person()
					}
				} else if tc.name == "signed again during the next task" && len(calls) == 2 {
					person()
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
			if between {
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
			// Only a commit that replaced the task's one and changed files is worth a line: a new signature
			// changes nothing for the task.
			if rewritten := strings.HasPrefix(tc.name, "amended"); strings.Contains(out, "which does not build on it") != rewritten || strings.Contains(string(log), "which does not build on it") != rewritten {
				t.Errorf("the run says that the project's history was rewritten: want %v\n%s\n%s", rewritten, out, log)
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
				if forkspace.GitOut(repo, "show", "HEAD:subject.txt") != "subject" || !sameFile && tc.name != "signed again during the next task" && forkspace.GitOut(repo, "show", "HEAD:person1.txt") != "mine" {
					t.Error("the project lost the task's change or the person's commit")
				}
				return
			}
			moved := "The project moved from"
			if tc.name == "edited and not committed" {
				moved = `The project has an uncommitted edit of "work.txt"`
				if body, err := os.ReadFile(filepath.Join(repo, "work.txt")); err != nil || string(body) != "mine\n" {
					t.Errorf("the person's edit is lost: %q %v", body, err)
				}
			}
			for _, want := range []string{"Set aside subject", moved, "is not in the project and stays in the private checkout", "coop loop claude"} {
				if !strings.Contains(strings.Join(strings.Fields(out), " "), want) {
					t.Errorf("output lacks %q\n%s", want, out)
				}
			}
			if got := forkspace.GitOut(repo, "log", "--format=%(trailers:key=Coop-Task,valueonly)"); strings.Contains(got, "subject") {
				t.Errorf("unfinished work reached the project\n%s", got)
			}
			if strings.Contains(out, "cannot follow") == (tc.name == "keeps moving" || tc.name == "edited and not committed") {
				t.Errorf("the cause does not tell a lost race from a checkout that cannot follow\n%s", out)
			}
			if tc.name == "edited and not committed" {
				// The person commits the edit, and the task's change joins it.
				writeTaskFile(t, filepath.Join(repo, "work.txt"), "mine\n")
				git("commit", "-qam", "person")
				tc.calls = append(tc.calls, "subject")
				sameFile = true
				if code, out, err := run(); code == 1 || err != nil || state("subject") != tasks.StateDone || len(calls) != 3 {
					t.Fatalf("after the edit is committed: run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
				}
				return
			}
			_, rest, ok := strings.Cut(out, "Uncommit it:")
			if ok != (tc.name == "on other history") {
				t.Fatalf("the recovery command is shown: %v\n%s", ok, out)
			}
			if !ok {
				return
			}
			command, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
			if !strings.Contains(string(log), command) {
				t.Errorf("log.md lacks the recovery command %q\n%s", command, log)
			}
			// The box writes that checkout's Git settings and hooks. Pasting the command must not run them.
			ran := filepath.Join(t.TempDir(), "ran")
			for _, path := range []string{"hooks/reference-transaction", "hooks/post-index-change", "planted"} {
				path = filepath.Join(private, ".git", path)
				writeTaskFile(t, path, "#!/bin/sh\ntouch '"+ran+"'\n")
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			git("-C", private, "config", "core.fsmonitor", filepath.Join(private, ".git", "planted"))
			pasted, err := exec.Command("sh", "-c", command).CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", command, err, pasted)
			}
			if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the command ran a program that the box chose: %v", err)
			}
			if err := os.RemoveAll(filepath.Join(private, ".git", "hooks")); err != nil {
				t.Fatal(err)
			}
			git("-C", private, "config", "--unset", "core.fsmonitor")
			if code, out, err := run(); state("subject") != tasks.StateDone || len(calls) != len(tc.calls)+1 {
				t.Fatalf("after the command: run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
			}
		})
	}
}

// An agent dies in the middle of a merge in its task's private checkout, and the project then gets a
// commit. That checkout cannot follow while the merge is open, and only its agent may end the merge:
// the next attempt starts there, and its commit then moves onto the project's new one.
func TestAnUnfinishedMergeIsLeftToItsAgent(t *testing.T) {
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
			if len(calls) > 4 {
				return 1, &box.LaunchRefused{Err: errors.New("too many attempts")}
			}
			if _, err := os.Stat(filepath.Join(s.Repo, ".git", "MERGE_HEAD")); (err == nil) != (len(calls) == 2) {
				t.Errorf("attempt %d of %v sees an open merge: %v", len(calls), calls, err == nil)
			} else if err == nil {
				git("-C", s.Repo, "merge", "--abort")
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
	if code == 1 || err != nil || !slices.Equal(calls, []string{"subject", "subject", "subject", "zeta"}) ||
		state("subject") != tasks.StateDone || state("zeta") != tasks.StateDone {
		t.Fatalf("run = (%d, %v), calls %v, subject is %s\n%s", code, err, calls, state("subject"), out)
	}
	if strings.Contains(out, "--abort") || strings.Contains(out, "Set aside") {
		t.Errorf("the run leaves the merge to a person\n%s", out)
	}
	for file, want := range map[string]string{"subject.txt": "subject", "person.txt": "mine"} {
		if got := forkspace.GitOut(repo, "show", "HEAD:"+file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
}

// An agent that ends its attempt with the merge still open leaves the task set aside. The report then
// names a command that ends the merge without running what the box wrote in its Git settings, and the
// next run goes on from the conflicted files.
func TestAMergeItsAgentLeavesOpenNamesTheWayOut(t *testing.T) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	dir := filepath.Join(queue, stateTodo, "subject")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# subject\n")
	writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
	if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
		t.Fatal(err)
	}
	var calls int
	var private string
	run := func() (int, string, error) {
		c, _ := reviewOnlyControl(t, repo, "")
		c.boxRun = func(s box.RunSpec) (int, error) {
			if s.TaskTools == nil {
				return passReview(t, repo, s)
			}
			calls++
			private = s.Repo
			prompt := strings.Join(s.Cmd, " ")
			if told := strings.Contains(prompt, "stopped in the middle of Git work"); told != (calls == 2 || calls == 3) {
				t.Errorf("attempt %d is told about the open merge: %v", calls, told)
			}
			switch calls {
			case 1:
				writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "side\n")
				tree := forkspace.GitOut(s.Repo, "rev-parse", "HEAD^{tree}")
				runWorkerGit(git, s.Repo, "commit", "-qam", "side")
				side := forkspace.GitOut(s.Repo, "rev-parse", "HEAD")
				runWorkerGit(git, s.Repo, "reset", "-q", "--hard", "HEAD^")
				writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "task\n")
				runWorkerGit(git, s.Repo, "commit", "-qam", "task")
				merge := exec.Command("git", "-C", s.Repo, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "merge.conflictStyle=merge", "merge", "-q", side)
				if out, err := merge.CombinedOutput(); err == nil || tree == "" {
					t.Fatalf("the merge has no conflict: %s", out)
				}
				runWorkerGit(git, s.Repo, "update-ref", "HEAD", "HEAD^")
				return 1, &box.LaunchRefused{Err: errors.New("the agent died")}
			case 2:
				_, err := io.WriteString(s.Stdout, workDone)
				return 0, err
			case 3:
				if body, err := os.ReadFile(filepath.Join(s.Repo, "work.txt")); err != nil || !strings.Contains(string(body), "side\n") || !strings.Contains(string(body), "task\n") {
					t.Errorf("the conflicted file is lost: %q %v", body, err)
				}
			}
			writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "resolved\n")
			git("-C", s.Repo, "add", "work.txt")
			if calls == 3 {
				runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: subject")
			} else {
				runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: subject", "--only", "--", "work.txt")
			}
			if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
				t.Error(text)
			}
			if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": "subject", "unrun_checks": []string{}}); refused {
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
	if code, out, err := run(); code != 1 || calls != 1 {
		t.Fatalf("first run = (%d, %v), %d calls\n%s", code, err, calls, out)
	}
	writeTaskFile(t, filepath.Join(repo, "person.txt"), "mine\n")
	git("add", "person.txt")
	git("commit", "-qm", "person")
	code, out, err := run()
	_, rest, ok := strings.Cut(out, "Leave the merge:")
	if code != 1 || err == nil || calls != 2 || !ok || !strings.Contains(out, "A merge is still open there.") {
		t.Fatalf("second run = (%d, %v), %d calls\n%s", code, err, calls, out)
	}
	command, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	item, _, _ := tasks.CurrentTask(queue, "subject")
	if log, err := os.ReadFile(filepath.Join(item.Dir, "log.md")); err != nil || !strings.Contains(string(log), command) {
		t.Errorf("log.md lacks %q (%v)\n%s", command, err, log)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	planted := filepath.Join(private, ".git", "planted")
	for _, path := range []string{planted, filepath.Join(private, ".git/hooks/reference-transaction"), filepath.Join(private, ".git/hooks/post-index-change")} {
		writeTaskFile(t, path, "#!/bin/sh\ntouch '"+ran+"'\ncat\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTaskFile(t, filepath.Join(private, ".git/info/attributes"), "* filter=planted\n")
	for _, key := range []string{"core.fsmonitor", "filter.planted.clean", "filter.planted.smudge"} {
		git("-C", private, "config", key, planted)
	}
	if pasted, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", command, err, pasted)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran a program that the box chose: %v", err)
	}
	for _, key := range []string{"core.fsmonitor", "filter.planted.clean", "filter.planted.smudge"} {
		git("-C", private, "config", "--unset", key)
	}
	if err := errors.Join(os.Remove(filepath.Join(private, ".git/info/attributes")), os.RemoveAll(filepath.Join(private, ".git/hooks"))); err != nil {
		t.Fatal(err)
	}
	if code, out, err := run(); code == 1 || err != nil || forkspace.GitOut(repo, "show", "HEAD:work.txt") != "resolved" || forkspace.GitOut(repo, "show", "HEAD:person.txt") != "mine" {
		t.Fatalf("after the command: run = (%d, %v), %d calls\n%s", code, err, calls, out)
	}
}

// The box writes the checkout's .git. When it points at another repository, the report must not print a
// command that would end that repository's merge.
func TestNoCommandForAGitFolderElsewhere(t *testing.T) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	item, ok, err := tasks.CurrentTask(queue, "subject")
	if err != nil || !ok {
		t.Fatal(err)
	}
	assigned := tasks.QueuedTask{Root: queue, Item: item}
	writeTaskFile(t, filepath.Join(repo, ".git", "MERGE_HEAD"), forkspace.GitOut(repo, "rev-parse", "HEAD")+"\n")
	report := func(dir string) string {
		return captureStderr(t, func() { _ = printUnfinishedAttempt(assigned, "subject", "", dir, "coop loop", nil) })
	}
	if out := report(repo); !strings.Contains(out, "Leave the merge:") {
		t.Fatalf("the open merge is not reported\n%s", out)
	}
	for name, plant := range map[string]func(dir string) error{
		"gitdir file": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(repo, ".git")+"\n"), 0o644)
		},
		"link": func(dir string) error { return os.Symlink(filepath.Join(repo, ".git"), filepath.Join(dir, ".git")) },
		"commondir": func(dir string) error {
			git("init", "-q", dir)
			return errors.Join(os.WriteFile(filepath.Join(dir, ".git", "commondir"), []byte(filepath.Join(repo, ".git")+"\n"), 0o644),
				os.WriteFile(filepath.Join(dir, ".git", "MERGE_HEAD"), []byte(forkspace.GitOut(repo, "rev-parse", "HEAD")+"\n"), 0o644))
		},
		"no .git": func(string) error { return nil },
	} {
		dir := t.TempDir()
		if name == "no .git" {
			dir = filepath.Join(repo, "inside")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := plant(dir); err != nil {
			t.Fatal(err)
		}
		if out := report(dir); strings.Contains(out, "--quit") {
			t.Errorf("%s: the report names a command for another repository\n%s", name, out)
		}
		parked := &box.ParkedWork{Dir: dir, Base: forkspace.GitOut(repo, "rev-parse", "HEAD^"), Err: box.ErrOwnCommits}
		if out := captureStderr(t, func() { _ = printParkedWork(assigned, "subject", repo, parked, "coop loop") }); strings.Contains(out, "reset --soft") {
			t.Errorf("%s: the report would reset another repository\n%s", name, out)
		}
	}
}
