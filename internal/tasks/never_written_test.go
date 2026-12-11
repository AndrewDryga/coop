package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

const (
	unwrittenChecklist = "- [ ] <a small step with a way to check it worked>\n"
	templateState      = "# State — Test task\n\n**Status:** not started\n**Done so far:** —\n**Next action:** <the next concrete step>\n**Traps:** <anything the next session needs to watch for, or —>\n"
	filledState        = "# State — Test task\n\n**Status:** in progress\n**Done so far:** read the code\n**Next action:** write the fix\n**Traps:** —\n"
)

// unwrittenTask writes a task as `coop tasks add "<title>"` leaves it, with the given checklist and
// state.md; an empty state leaves the file out.
func unwrittenTask(t *testing.T, root, taskState, id, checklist, state string) string {
	t.Helper()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, taskState, id)
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Test task\n\n**Context:** <the problem>\n\n## Subtasks\n\n"+checklist)
	if state != "" {
		writeTaskFile(t, filepath.Join(dir, "state.md"), state)
	}
	return dir
}

// The host's plain `coop tasks done` closes a task nobody ever wrote, without a terminal: the
// scaffold `coop tasks add` itself leaves, a hand-written one with its state.md missing, one a
// person parked, and one already moved to done. task.md stays as it was, log.md says once that it
// was never written, and neither lint nor a second run reports the archived task.
func TestDoneClosesATaskNobodyWrote(t *testing.T) {
	old := stdinIsTerminal
	stdinIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdinIsTerminal = old })
	for name, tc := range map[string]struct {
		taskState, checklist, state string
		added                       bool
	}{
		"as coop tasks add leaves it": {added: true},
		"template state, todo":        {taskState: StateTodo, checklist: unwrittenChecklist, state: templateState},
		"no state.md, in progress":    {taskState: StateInProgress, checklist: unwrittenChecklist},
		"two placeholders, blocked":   {taskState: StateBlocked, checklist: unwrittenChecklist + "- [x] <another step>\n", state: templateState},
		"already in done":             {taskState: StateDone, checklist: unwrittenChecklist, state: templateState},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
			repo := initRepo(t)
			root := filepath.Join(repo, TasksRoot)
			id := "test-task"
			if tc.added {
				if code, err := CmdTasksFolder(repo, root, []string{"add", "Test task"}); code != 0 || err != nil {
					t.Fatalf("add = %d, %v", code, err)
				}
				items := mustReadTaskTree(t, root)
				if len(items) != 1 {
					t.Fatalf("add left %d tasks, want 1", len(items))
				}
				id = items[0].ID
			} else {
				unwrittenTask(t, root, tc.taskState, id, tc.checklist, tc.state)
			}
			before, _ := mustCurrentTask(t, root, id)
			body := readFileString(filepath.Join(before.Dir, "task.md"))
			var code int
			var err error
			out := captureStderr(t, func() { code, err = CmdTasksFolder(repo, root, []string{"done", id}) })
			if code != 0 || err != nil {
				t.Fatalf("done = %d, %v; want the never-written task closed", code, err)
			}
			if !strings.Contains(out, "Closed without ever being written. Its log.md says so.") {
				t.Errorf("output does not say the task was never written:\n%s", out)
			}
			done := filepath.Join(root, StateDone, id)
			if got := readFileString(filepath.Join(done, "task.md")); got != body {
				t.Fatalf("task.md changed:\n%s", got)
			}
			log := readFileString(filepath.Join(done, "log.md"))
			if n := strings.Count(log, "- "+neverWrittenNote); n != 1 {
				t.Fatalf("log.md has %d never-written notes, want 1:\n%s", n, log)
			}
			if LogHasEntry(log) {
				t.Errorf("the note reads as a worker's entry:\n%s", log)
			}
			current, ok := mustCurrentTask(t, root, id)
			if !ok || current.State != StateDone || !taskCompletionRecorded(root, current) {
				t.Fatal("the close did not receive trusted completion")
			}
			if state := readFileString(filepath.Join(done, "state.md")); !strings.Contains(state, "**Status:** complete") {
				t.Fatalf("state.md not finalized: %q", state)
			}
			var lintCode int
			lint := captureStdout(t, func() { _ = captureStderr(t, func() { lintCode, _ = tasksFolderLint(root) }) })
			if lintCode != 0 || strings.Contains(lint, id) {
				t.Errorf("lint = %d, want the archived task accepted:\n%s", lintCode, lint)
			}
			// A second run finds it done, or refuses it as any done task with an open checklist; it
			// never writes a second note.
			_ = captureStderr(t, func() { _, _ = CmdTasksFolder(repo, root, []string{"done", id}) })
			if n := strings.Count(readFileString(filepath.Join(done, "log.md")), neverWrittenNote); n != 1 {
				t.Fatalf("a second run left %d notes, want 1", n)
			}
		})
	}
}

// Anything someone wrote keeps the full contract: a real checklist item beside the placeholder, a
// filled state.md, a state.md Coop cannot read, a commit carrying the task's trailer, or a decision
// waiting for an answer. Each refuses in place and leaves no note.
func TestDoneStillRefusesATaskSomeoneWrote(t *testing.T) {
	for name, tc := range map[string]struct {
		taskState, checklist, state string
		commit, decision            bool
		want                        string
	}{
		"a real item beside the placeholder": {StateTodo, unwrittenChecklist + "- [ ] Run the gate\n", templateState, false, false, "Run the gate"},
		"a checked real item":                {StateTodo, "- [x] Read the code\n" + unwrittenChecklist, templateState, false, false, ""},
		"no checklist":                       {StateTodo, "", templateState, false, false, ""},
		"a filled state.md":                  {StateInProgress, unwrittenChecklist, filledState, false, false, ""},
		"a state.md Coop cannot read":        {StateInProgress, unwrittenChecklist, "notes someone kept\n", false, false, ""},
		"a commit carrying its trailer":      {StateInProgress, unwrittenChecklist, templateState, true, false, ""},
		"an open decision":                   {StateBlocked, unwrittenChecklist, templateState, false, true, "Its decision is waiting for a person's answer."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
			t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "init")
			root := filepath.Join(repo, TasksRoot)
			const id = "test-task"
			dir := unwrittenTask(t, root, tc.taskState, id, tc.checklist, tc.state)
			if tc.decision {
				writeTaskFile(t, filepath.Join(dir, "decision.md"), renderDecisionScaffold(id, "Test task"))
			}
			if tc.commit {
				git("commit", "-q", "--allow-empty", "-m", "Start the work\n\nCoop-Task: "+id)
			}
			code, err := CmdTasksFolder(repo, root, []string{"done", id})
			if code == 0 || err == nil {
				t.Fatalf("done = %d, %v; want a refusal", code, err)
			}
			if tc.want == "" && !errors.Is(err, ErrIncompleteChecklist) {
				t.Errorf("refusal = %v, want the checklist refusal", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal lacks %q:\n%s", tc.want, err)
			}
			current, ok := mustCurrentTask(t, root, id)
			if !ok || current.State != tc.taskState {
				t.Fatalf("the refused close moved the task to %s", current.State)
			}
			if strings.Contains(readFileString(filepath.Join(current.Dir, "log.md")), "never being written") || closedUnwritten(current.Dir) {
				t.Fatal("the refused close left a never-written note")
			}
		})
	}
}

// A never-written close keeps what a forced close keeps: it waits for a running final review, which
// would have no commit to judge the task by, is not enrolled in a dead one, and is refused while
// another controller holds the task's lease, as a loop working it does.
func TestNeverWrittenCloseWaitsForAReviewAndALease(t *testing.T) {
	t.Run("final review running", func(t *testing.T) {
		repo := initRepo(t)
		root := filepath.Join(repo, TasksRoot)
		subject := taskWithCompletedChecklist(t, root, StateDone, "review-subject")
		if err := CompleteTrustedTask("", root, subject); err != nil {
			t.Fatal(err)
		}
		unwrittenTask(t, root, StateTodo, "test-task", unwrittenChecklist, templateState)
		plan := pendingReviewTestPlan(t, repo, root, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		windows, err := BeginReviewCompletionWindowsWithPending([]string{root}, []string{subject.ID}, plan)
		if err != nil {
			t.Fatal(err)
		}
		code, err := CmdTasksFolder(repo, root, []string{"done", "test-task"})
		if code == 0 || err == nil || !strings.Contains(err.Error(), "final review is running") ||
			!strings.Contains(err.Error(), "Try again when that review ends: coop tasks done test-task") || strings.Contains(err.Error(), "--force") {
			t.Fatalf("done during a final review = %d, %v", code, err)
		}
		if current, _ := mustCurrentTask(t, root, "test-task"); current.State != StateTodo || closedUnwritten(current.Dir) {
			t.Fatal("the refused close moved the task or left a note")
		}
		if _, err := windows.FinishReview(); err != nil {
			t.Fatal(err)
		}
		if code, err := CmdTasksFolder(repo, root, []string{"done", "test-task"}); code != 0 || err != nil {
			t.Fatalf("done after the review = %d, %v", code, err)
		}
		if _, enrolled, err := readPendingReviewRecord(root, "test-task"); err != nil || enrolled {
			t.Fatalf("never-written close enrolled for review: %t, %v", enrolled, err)
		}
	})
	t.Run("final review of a killed loop", func(t *testing.T) {
		repo := initRepo(t)
		root := filepath.Join(repo, TasksRoot)
		subject := taskWithCompletedChecklist(t, root, StateDone, "review-subject")
		if err := CompleteTrustedTask("", root, subject); err != nil {
			t.Fatal(err)
		}
		unwrittenTask(t, root, StateTodo, "test-task", unwrittenChecklist, templateState)
		plan := pendingReviewTestPlan(t, repo, root, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		windows, err := BeginReviewCompletionWindowsWithPending([]string{root}, []string{subject.ID}, plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.Abandon(); err != nil { // what a killed process leaves
			t.Fatal(err)
		}
		if code, err := CmdTasksFolder(repo, root, []string{"done", "test-task"}); code != 0 || err != nil {
			t.Fatalf("done after a killed loop = %d, %v", code, err)
		}
		if _, enrolled, err := readPendingReviewRecord(root, "test-task"); err != nil || enrolled {
			t.Fatalf("never-written close enrolled in a dead review: %t, %v", enrolled, err)
		}
	})
	t.Run("leased", func(t *testing.T) {
		t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
		repo := initRepo(t)
		root := filepath.Join(repo, TasksRoot)
		unwrittenTask(t, root, StateInProgress, "test-task", unwrittenChecklist, templateState)
		item, _ := mustCurrentTask(t, root, "test-task")
		lease, _, err := TryTaskLease(root, item, testLeaseOwner())
		if err != nil || lease == nil {
			t.Fatalf("lease fixture: %v, %v", lease, err)
		}
		defer func() { _ = lease.Release() }()
		code, err := CmdTasksFolder(repo, root, []string{"done", "test-task"})
		if code == 0 || !errors.Is(err, ErrTaskLeased) {
			t.Fatalf("done on a leased task = %d, %v; want the lease refusal", code, err)
		}
		if current, _ := mustCurrentTask(t, root, "test-task"); current.State != StateInProgress || closedUnwritten(current.Dir) {
			t.Fatal("the refused close moved the task or left a note")
		}
	})
}

// Only the host command closes a never-written task. The completion a box's tools and the loop
// reach refuses it for its open checklist, and the loop's finalizer returns a folder moved to done
// to in progress.
func TestOnlyTheHostCommandClosesATaskNobodyWrote(t *testing.T) {
	setup := func(t *testing.T, taskState string) (repo, root string, item Item) {
		t.Helper()
		t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
		repo = initRepo(t)
		root = filepath.Join(repo, TasksRoot)
		unwrittenTask(t, root, taskState, "test-task", unwrittenChecklist, templateState)
		item, _ = mustCurrentTask(t, root, "test-task")
		if !neverWritten(repo, item) {
			t.Fatal("fixture is not a never-written task")
		}
		return repo, root, item
	}
	refused := func(t *testing.T, root, taskState string, err error) {
		t.Helper()
		if !errors.Is(err, ErrIncompleteChecklist) {
			t.Fatalf("completion = %v, want the checklist refusal", err)
		}
		current, ok := mustCurrentTask(t, root, "test-task")
		if !ok || current.State != taskState || closedUnwritten(current.Dir) || taskCompletionRecorded(root, current) {
			t.Fatalf("the refused completion left the task %s, noted or accepted", current.State)
		}
	}
	t.Run("the loop's trusted completion", func(t *testing.T) {
		repo, root, item := setup(t, StateInProgress)
		refused(t, root, StateInProgress, CompleteTrustedTask(repo, root, item))
	})
	t.Run("a box's completion of another task", func(t *testing.T) {
		repo, root, item := setup(t, StateTodo)
		_, err := CompleteBoxTask(repo, root, item, ClaimActor{})
		refused(t, root, StateTodo, err)
	})
	t.Run("the loop's finalizer after a folder move", func(t *testing.T) {
		_, root, item := setup(t, StateInProgress)
		if err := MoveTaskDir(root, item, StateDone); err != nil {
			t.Fatal(err)
		}
		moved, _ := mustCurrentTask(t, root, "test-task")
		refused(t, root, StateInProgress, FinalizeQueuedCompletion(QueuedTask{Root: root, Item: moved}))
	})
	t.Run("the task changed before the close took it", func(t *testing.T) {
		repo, root, item := setup(t, StateTodo)
		if err := os.WriteFile(filepath.Join(item.Dir, "state.md"), []byte(filledState), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := completeTrustedTask(repo, root, item, completionOptions{unwritten: true})
		if !errors.Is(err, errWrittenSinceCheck) {
			t.Fatalf("close of a task written meanwhile = %v, want it refused", err)
		}
		if current, _ := mustCurrentTask(t, root, "test-task"); current.State != StateTodo || closedUnwritten(current.Dir) {
			t.Fatal("the refused close moved the task or left a note")
		}
	})
}

// --force on a never-written task stays a forced close, with its own note.
func TestForceOnATaskNobodyWroteIsAForcedClose(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	forceAtTerminal(t)
	repo := initRepo(t)
	root := filepath.Join(repo, TasksRoot)
	unwrittenTask(t, root, StateTodo, "test-task", unwrittenChecklist, "")
	if code, err := CmdTasksFolder(repo, root, []string{"done", "test-task", "--force"}); code != 0 || err != nil {
		t.Fatalf("done --force = %d, %v", code, err)
	}
	log := readFileString(filepath.Join(root, StateDone, "test-task", "log.md"))
	if !strings.Contains(log, "Closed with coop tasks done --force") || strings.Contains(log, neverWrittenNote) {
		t.Fatalf("log.md = %q, want the forced note alone", log)
	}
}
