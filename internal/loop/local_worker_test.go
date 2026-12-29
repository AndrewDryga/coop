package loop

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func runWorkerGit(git func(...string), repo string, args ...string) {
	git(append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.org"}, args...)...)
}

func TestLocalWorkerCompletion(t *testing.T) {
	for _, kind := range []string{"ordinary", "approval", "decline", "changed", "empty", "no-change", "staged", "receipt", "lost-tree"} {
		t.Run(kind, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(queue, stateTodo, "subject", "state.md"), "# State — Subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			if err := tasks.RewriteSubtasks(filepath.Join(queue, stateTodo, "subject"), []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
				t.Fatal(err)
			}
			if kind == "staged" {
				writeTaskFile(t, filepath.Join(repo, "owner"), "staged\n")
				git("add", "owner")
				writeTaskFile(t, filepath.Join(repo, "owner"), "editor\n")
			}
			calls := 0
			tip := base
			review := kind == "approval" || kind == "decline" || kind == "changed"
			run := func() (int, error) {
				c, _ := reviewOnlyControl(t, repo, "AUDIT EVIDENCE — subject — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
				if kind == "receipt" && calls == 0 {
					c.beforeLocalReceipt = func() error { return io.ErrShortWrite }
				}
				if kind == "lost-tree" {
					tree := forkspace.GitOut(repo, "rev-parse", "HEAD^{tree}")
					object := filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])
					c.beforeLocalReceipt = func() error {
						return os.Rename(object, object+".hidden")
					}
				}
				respond := c.boxRun
				c.boxRun = func(s box.RunSpec) (int, error) {
					if s.TaskTools == nil {
						return respond(s)
					}
					calls++
					if calls > 1 || s.Repo == repo || s.PolicyRepo != repo || s.ActivityTask == nil || s.ActivityTask.QueueID == "" || s.ActivityTask.TaskID == "" || s.AssignedTask != "subject" {
						t.Fatalf("invalid local attempt %q %q", s.Repo, s.PolicyRepo)
					}
					args := map[string]any{"id": "subject", "unrun_checks": []string{}}
					if kind == "no-change" {
						args["outcome"] = "already_satisfied"
						args["reason"] = "The existing base implementation meets the task."
						args["evidence"] = "The required checklist and focused inspection passed."
					} else {
						if kind != "empty" {
							writeTaskFile(t, filepath.Join(s.Repo, "source"), "implemented\n")
							git("-C", s.Repo, "add", "source")
						}
						if review {
							writeTaskFile(t, filepath.Join(s.Repo, ".claude/settings.json"), "{}\n")
							git("-C", s.Repo, "add", "-f", ".claude/settings.json")
						}
						commit := []string{"-C", s.Repo, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-qm", "worker\n\nCoop-Task: subject"}
						if kind != "empty" {
							commit = append(commit, "--only", "--", "source")
						}
						if review {
							commit = append(commit, ".claude/settings.json")
						}
						git(commit...)
						tip = forkspace.GitOut(s.Repo, "rev-parse", "HEAD")
					}
					if forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
						t.Fatal("early publication")
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
						t.Fatal(text)
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", args); refused {
						t.Fatal(text)
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				}
				return c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work"), MaxTasks: 1})
			}
			if kind == "lost-tree" {
				output := captureStderr(t, func() {
					if code, err := run(); code != 1 || err == nil {
						t.Fatalf("accepted unreadable range %d %v", code, err)
					}
				})
				if !strings.Contains(output, "Could not list the files this task changed") || !strings.Contains(output, "Continue:") {
					t.Fatal(output)
				}
				return
			}
			code, err := run()
			if kind == "receipt" {
				if !errors.Is(err, io.ErrShortWrite) || tip == base || forkspace.GitOut(repo, "rev-parse", "HEAD") != tip {
					t.Fatalf("expected installed change without receipt, %d %v", code, err)
				}
				code, err = run()
			}
			if review {
				if !errors.Is(err, box.ErrLocalApproval) {
					t.Fatalf("expected approval, %d %v", code, err)
				}
				item, ok, errItem := tasks.CurrentTask(queue, "subject")
				if !ok || errItem != nil || item.State != tasks.StateInProgress {
					t.Fatalf("waiting task %q %v", item.State, errItem)
				}
				groups, e := box.ReviewApprovalGroups(nil, repo)
				if e != nil || len(groups) != 1 || !groups[0].LocalWorker() {
					t.Fatalf("groups %d %v", len(groups), e)
				}
				if kind == "decline" {
					_, e = groups[0].Dismiss(t.Context())
				} else {
					_, e = groups[0].Publish(t.Context())
				}
				if e != nil {
					t.Fatal(e)
				}
				if kind == "changed" {
					writeTaskFile(t, filepath.Join(item.Dir, "log.md"), "different")
				}
				if forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
					t.Fatal("approval moved the branch")
				}
				code, err = run()
				if kind != "approval" {
					if err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != base || kind == "decline" && !errors.Is(err, box.ErrLocalDeclined) {
						t.Fatalf("unexpected resume %d %v", code, err)
					}
					return
				}
			}
			if err != nil || code != 0 || calls != 1 {
				t.Fatalf("loop %d calls %d %v", code, calls, err)
			}
			if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != tip {
				t.Fatalf("wrong head %q want %q", got, tip)
			}
			if kind == "staged" {
				body, err := os.ReadFile(filepath.Join(repo, "owner"))
				if err != nil || string(body) != "editor\n" || forkspace.GitOut(repo, "show", ":owner") != "staged" {
					t.Fatal("outside changes lost", err)
				}
			}
			if item, ok, e := tasks.CurrentTask(queue, "subject"); !ok || e != nil || item.State != tasks.StateDone {
				t.Fatalf("task %q %v", item.State, e)
			}
		})
	}
}

func TestLocalWorkerPendingApprovalLetsOtherTasksFinish(t *testing.T) {
	for _, scenario := range []string{"independent", "two reviews", "declined", "cannot write"} {
		t.Run(scenario, func(t *testing.T) { testPendingApproval(t, scenario) })
	}
}

func testPendingApproval(t *testing.T, scenario string) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	for _, id := range []string{"subject", "zeta"} {
		dir := filepath.Join(queue, stateTodo, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n")
		writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
		if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
			t.Fatal(err)
		}
	}
	writeTaskFile(t, filepath.Join(queue, stateTodo, "third", "task.md"), "---\nwaits_on: subject\n---\n# third\n")
	var calls []string
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	other := "other.txt"
	if scenario == "two reviews" {
		other = ".codex/config.toml"
	}
	var original box.HostFilesReview
	wantCalls := 2
	wantSettings := "{}"
	var stage string // where co:op prepares the subject's update again on the other task's commit
	run := func(maxTasks int, reviewed string) (int, error) {
		c, _ := reviewOnlyControl(t, repo, "AUDIT EVIDENCE — "+reviewed+" — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
		respond := c.boxRun
		c.boxRun = func(s box.RunSpec) (int, error) {
			if s.TaskTools == nil {
				return respond(s)
			}
			id := s.AssignedTask
			calls = append(calls, id)
			if id == "subject" {
				stage = s.Repo + "-edits"
			}
			if len(calls) > wantCalls || id != "subject" && id != "zeta" {
				t.Fatalf("unexpected provider turn %v", calls)
			}
			name := ".claude/settings.json"
			if id == "zeta" {
				name = other
				groups, err := box.ReviewApprovalGroups(nil, repo)
				if err != nil || len(groups) != 1 {
					t.Fatalf("missing held review: %v %v", len(groups), err)
				}
				original = groups[0]
				if scenario == "cannot write" {
					if err := os.Chmod(stage, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(stage, 0o700) })
				}
				if scenario == "declined" {
					if _, err := original.Dismiss(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := os.Stat(filepath.Join(s.Repo, ".claude/settings.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("independent task inherited held settings")
				}
			}
			if wantCalls == 3 {
				writeTaskFile(t, filepath.Join(s.Repo, name), wantSettings+"\n")
				runWorkerGit(git, s.Repo, "commit", "--amend", "-q", "--no-edit", "--only", "--", name)
			} else {
				writeTaskFile(t, filepath.Join(s.Repo, name), "{}\n")
				git("-C", s.Repo, "add", "-f", name)
				runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: "+id, "--only", "--", name)
			}
			if failed, msg := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": id, "entry": "Implemented the change and checked the resulting commit."}); failed {
				t.Fatal(msg)
			}
			if failed, msg := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); failed {
				t.Fatal(msg)
			}
			_, err := io.WriteString(s.Stdout, workDone)
			return 0, err
		}
		return c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work"), MaxTasks: maxTasks})
	}
	code, err := run(0, "zeta")
	if code != 1 || !errors.Is(err, box.ErrLocalApproval) || strings.Join(calls, ",") != "subject,zeta" {
		t.Fatalf("%v %v %v", calls, code, err)
	}
	if scenario == "cannot write" {
		// That is no commit of anybody else. The error reaches the person and the update stays.
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("the failure is hidden: %v", err)
		}
		if err := os.Chmod(stage, 0o700); err != nil {
			t.Fatal(err)
		}
		code, err = run(0, "zeta")
		if code != 1 || !errors.Is(err, box.ErrLocalApproval) || len(calls) != 2 {
			t.Fatalf("second run %d %v, calls %v", code, err, calls)
		}
	}
	if scenario == "two reviews" {
		groups, e := box.ReviewApprovalGroups(nil, repo)
		if e != nil || len(groups) != 2 {
			t.Fatalf("two reviews: %d %v %v", len(groups), e, err)
		}
		for _, g := range groups {
			if g.Digest() != original.Digest() {
				if _, e := g.Publish(t.Context()); e != nil {
					t.Fatal(e)
				}
			}
		}
		code, err = run(0, "zeta")
		if code != 1 || !errors.Is(err, box.ErrLocalApproval) {
			t.Fatalf("second run %d %v", code, err)
		}
	}
	for id, want := range map[string]string{"subject": tasks.StateInProgress, "third": tasks.StateTodo, "zeta": tasks.StateDone} {
		item, ok, e := tasks.CurrentTask(queue, id)
		if !ok || e != nil || item.State != want {
			t.Fatalf("%s: %v %v", id, item.State, e)
		}
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	// Lose all in-memory bindings as a restarted controller would.
	cold := tasks.NoChangeCompletionAuthority{QueueRoots: []string{queue}}
	if err := cold.CheckAcceptedAdvance(repo, base, head); err != nil {
		t.Fatal(err)
	}
	groups, e := box.ReviewApprovalGroups(nil, repo)
	if scenario == "declined" {
		if !errors.Is(err, box.ErrLocalDeclined) || len(groups) != 0 || e != nil {
			t.Fatalf("decline %v %v %v", err, len(groups), e)
		}
		return
	}
	if e != nil || len(groups) != 1 || groups[0].Digest() == original.Digest() {
		t.Fatalf("expected fresh proposal: %d %v (loop: %v)", len(groups), e, err)
	}
	if _, err := original.Publish(t.Context()); err == nil {
		t.Fatal("accepted stale approval")
	}
	if scenario == "two reviews" {
		declined := groups[0]
		if _, err := declined.Dismiss(t.Context()); err != nil {
			t.Fatal(err)
		}
		if code, err := run(1, "subject"); code != 1 || !errors.Is(err, box.ErrLocalDeclined) {
			t.Fatalf("decline %d %v", code, err)
		}
		wantCalls, wantSettings = 3, "{ }"
		if code, err := run(1, "subject"); code != 1 || !errors.Is(err, box.ErrLocalApproval) {
			t.Fatalf("correction %d %v", code, err)
		}
		groups, e = box.ReviewApprovalGroups(nil, repo)
		if e != nil || len(groups) != 1 || groups[0].Digest() == declined.Digest() {
			t.Fatalf("correction review %d %v", len(groups), e)
		}
	}
	if _, err := groups[0].Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	code, err = run(1, "subject")
	if code != 0 || err != nil || len(calls) != wantCalls || forkspace.GitOut(repo, "rev-parse", "HEAD^") != head {
		t.Fatalf("resume %v %v %v", calls, code, err)
	}
	for name, want := range map[string]string{other: "{}", ".claude/settings.json": wantSettings} {
		if got := forkspace.GitOut(repo, "show", "HEAD:"+name); got != want {
			t.Fatalf("%s = %q", name, got)
		}
	}
}

// The person commits while a task's update waits for their approval. The task was never checked on
// that commit, so its changes move there, its agent checks them again, and the person is asked again.
// A no stays a no.
func TestAPersonsCommitWhileAnUpdateWaits(t *testing.T) {
	for _, kind := range []string{"commit", "amend", "same file", "declined"} {
		t.Run(kind, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
			dir := filepath.Join(queue, stateTodo, "subject")
			writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — Subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			run := func() (int, error) {
				c, _ := reviewOnlyControl(t, repo, "AUDIT EVIDENCE — subject — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
				respond := c.boxRun
				c.boxRun = func(s box.RunSpec) (int, error) {
					if s.TaskTools == nil {
						return respond(s)
					}
					calls++
					if calls == 2 && !strings.Contains(strings.Join(s.Cmd, " "), "undid this task's earlier commit") {
						t.Error("the agent is not told to check its changes again")
					}
					writeTaskFile(t, filepath.Join(s.Repo, ".claude/settings.json"), "{}\n")
					writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "task\n")
					git("-C", s.Repo, "add", "-f", ".claude/settings.json", "work.txt")
					runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: subject", "--only", "--", ".claude/settings.json", "work.txt")
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
						t.Error(text)
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": "subject", "unrun_checks": []string{}}); refused {
						t.Error(text)
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				}
				return c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
			}
			waiting := func() box.HostFilesReview {
				t.Helper()
				groups, err := box.ReviewApprovalGroups(nil, repo)
				if err != nil || len(groups) != 1 {
					t.Fatalf("%d updates wait: %v", len(groups), err)
				}
				return groups[0]
			}
			if code, err := run(); code != 1 || !errors.Is(err, box.ErrLocalApproval) {
				t.Fatalf("first run = (%d, %v)", code, err)
			}
			first := waiting()
			if kind == "declined" {
				if _, err := first.Dismiss(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			name := "person.txt"
			if kind == "same file" {
				name = "work.txt"
			}
			writeTaskFile(t, filepath.Join(repo, name), "person\n")
			git("add", name)
			if kind == "amend" {
				git("commit", "-q", "--amend", "--no-edit")
			} else {
				git("commit", "-qm", "person")
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if kind == "declined" {
				if code, err := run(); code != 1 || !errors.Is(err, box.ErrLocalDeclined) || calls != 1 {
					t.Fatalf("after a no: run = (%d, %v), %d calls", code, err, calls)
				}
			}
			if code, err := run(); code != 1 || !errors.Is(err, box.ErrLocalApproval) || calls != 2 || forkspace.GitOut(repo, "rev-parse", "HEAD") != head {
				t.Fatalf("after the commit: run = (%d, %v), %d calls", code, err, calls)
			}
			if _, err := first.Publish(t.Context()); err == nil {
				t.Fatal("an answer for the old update still counts")
			}
			if _, err := waiting().Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			if code, err := run(); code == 1 || err != nil || calls != 2 || forkspace.GitOut(repo, "rev-parse", "HEAD^") != head {
				t.Fatalf("after the approval: run = (%d, %v), %d calls", code, err, calls)
			}
			if got := forkspace.GitOut(repo, "show", "HEAD:work.txt"); got != "task" {
				t.Errorf("work.txt = %q", got)
			}
		})
	}
}

func TestDebugReopensOnlyTheFailedAssignment(t *testing.T) {
	repo, root, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	c, _ := reviewOnlyControl(t, repo, "")
	c.runID = "debug"
	c.net = newNetworkLog()
	owner := tasks.TaskLeaseOwner{RunID: c.runID, PID: os.Getpid(), Provider: "claude"}
	a, err := tasks.AssignLoopTaskExcept([]string{root}, owner, "subject", nil)
	if err != nil || a.Lease == nil {
		t.Fatalf("assign: %v", err)
	}
	worker, err := c.beginLocalWorker(t.Context(), repo, a.Task, []string{root}, a.Lease, tasks.PendingReviewPlan{}, tasks.NoChangeCompletionAuthority{})
	if err != nil {
		t.Fatal(err)
	}
	runWorkerGit(git, worker.source, "config", "coop.private", "failed")
	if err := worker.park(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.boxRun = func(spec box.RunSpec) (int, error) {
		calls++
		if spec.Repo != worker.source || spec.TaskTools != nil || spec.PolicyRepo != repo || spec.ActivityTask == nil || spec.ActivityTask.ID != "subject" || spec.Ctx != t.Context() {
			t.Fatal("lost debug binding")
		}
		return 0, nil
	}
	debug := func() error { return c.debugShell(t.Context(), repo, "img", "claude", "", worker) }
	if err := debug(); err == nil || calls != 0 {
		t.Fatal("debug raced an active worker")
	}
	if err := a.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := debug(); err != nil || calls != 1 {
		t.Fatalf("debug attempt %d: %v", calls, err)
	}
	if err := os.Rename(filepath.Join(root, stateInProgress, "subject"), filepath.Join(root, stateDone, "subject")); err != nil {
		t.Fatal(err)
	}
	if err := debug(); err == nil || calls != 1 {
		t.Fatal("debug reopened a completed task")
	}
}

// co:op stopped right after it put a task's commit in the project and before it recorded that, and the
// person then committed on top. The commit is in the project, so the next run starts from the person's
// commit and lets the agent close the task there, instead of stopping on the update it cannot finish.
func TestAPersonsCommitOnAnInstalledUpdate(t *testing.T) {
	for _, name := range []string{"person.txt", "work.txt"} {
		t.Run(name, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
			dir := filepath.Join(queue, stateTodo, "subject")
			writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — Subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			run := func(stop error) (int, error) {
				c, _ := reviewOnlyControl(t, repo, "AUDIT EVIDENCE — subject — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
				c.beforeLocalReceipt = func() error { return stop }
				respond := c.boxRun
				c.boxRun = func(s box.RunSpec) (int, error) {
					if s.TaskTools == nil {
						return respond(s)
					}
					calls++
					args := map[string]any{"id": "subject", "unrun_checks": []string{}}
					if calls == 1 {
						writeTaskFile(t, filepath.Join(s.Repo, "work.txt"), "task\n")
						git("-C", s.Repo, "add", "work.txt")
						runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: subject", "--only", "--", "work.txt")
					} else {
						args["outcome"], args["reason"], args["evidence"] = "already_satisfied", "The task's commit is in the project.", "Read the commit and ran the focused checks."
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
						t.Error(text)
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", args); refused {
						t.Error(text)
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				}
				return c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
			}
			if code, err := run(io.ErrShortWrite); code != 1 || !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("first run = (%d, %v)", code, err)
			}
			landed := forkspace.GitOut(repo, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(repo, name), "person\n")
			git("add", name)
			git("commit", "-qm", "person")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			code, err := run(nil)
			if code == 1 || err != nil || calls != 2 {
				t.Fatalf("second run = (%d, %v), %d calls", code, err, calls)
			}
			if item, ok, err := tasks.CurrentTask(queue, "subject"); !ok || err != nil || item.State != tasks.StateDone {
				t.Fatalf("the task is %q (%v)", item.State, err)
			}
			if forkspace.GitOut(repo, "rev-parse", "HEAD") != head || forkspace.GitOut(repo, "rev-parse", "HEAD^") != landed || forkspace.GitOut(repo, "show", "HEAD:"+name) != "person" {
				t.Error("the project's history changed")
			}
		})
	}
}
