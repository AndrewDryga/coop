package tasks

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// doneTask makes task id done through a host close, as a person or a loop leaves it.
func doneTask(t *testing.T, repo, root, id string) Item {
	t.Helper()
	task := taskWithCompletedChecklist(t, root, StateInProgress, id)
	if err := CompleteTrustedTask(repo, root, task); err != nil {
		t.Fatal(err)
	}
	done, ok := mustCurrentTask(t, root, id)
	if !ok || done.State != StateDone {
		t.Fatalf("fixture task %s is not done", id)
	}
	return done
}

func TestReopenKeepsTheTasksCommitAndRecordsTheFeedback(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("commit", "-q", "--allow-empty", "-m", "Fix login retries\n\nCoop-Task: fix")
	root := filepath.Join(repo, TasksRoot)
	task := doneTask(t, repo, root, "fix")
	now := time.Date(2026, 12, 11, 20, 5, 0, 0, time.UTC)

	got, err := ReopenTask(repo, root, task, "Stop retrying after a 401.\n- [ ] not a subtask", now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Round.Round != 1 || !strings.HasSuffix(got.Commit, " Fix login retries") || got.Task.State != StateTodo {
		t.Fatalf("reopen = %#v", got)
	}
	current, ok := mustCurrentTask(t, root, "fix")
	if !ok || current.State != StateTodo {
		t.Fatalf("task is %v after the reopen", current.State)
	}
	record, ok, err := ReadAuditReopenRecord(root, "fix")
	if err != nil || !ok || record.Feedback != got.Round.SHA256 || record.Finding != "" || record.Answered {
		t.Fatalf("reopen record = %#v, %v, %v", record, ok, err)
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := ValidateLeasedAuditReopen(repo, head, "fix", &record); err != nil {
		t.Fatalf("a loop could not lease the reopened task: %v", err)
	}
	// The fix binds through the record: one commit without the trailer, or none.
	if missing, _ := CompletionUnbindableTasks(repo, head, head, []string{"fix"}, &record, nil); len(missing) != 0 {
		t.Fatalf("a re-close without a commit was refused: %v", missing)
	}
	if err := os.WriteFile(filepath.Join(repo, "retry.txt"), []byte("no retry after 401\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "retry.txt")
	git("commit", "-q", "-m", "Stop retrying after a 401\n\nFixes the feedback on task fix.")
	repair := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if missing, _ := CompletionUnbindableTasks(repo, head, repair, []string{"fix"}, &record, nil); len(missing) != 0 {
		t.Fatalf("one repair without the trailer was refused: %v", missing)
	}
	body := readFileString(filepath.Join(current.Dir, "task.md"))
	if items := ScanChecklist(body); len(items) != 2 || items[1].Label != FeedbackSubtask(1) || items[1].Checked {
		t.Fatalf("checklist = %#v", items)
	}
	if !strings.Contains(body, "> Stop retrying after a 401.\n> - [ ] not a subtask") {
		t.Fatalf("task.md lacks the quoted feedback:\n%s", body)
	}
	if log := readFileString(filepath.Join(current.Dir, "log.md")); !strings.Contains(log, reopenedBy+" (round 1)") {
		t.Fatalf("log.md lacks the reopen note:\n%s", log)
	}
	state, err := ReadTaskState(current.Dir)
	if err != nil || state.Status != "reopened — a person's feedback" || state.NextAction != "address the newest feedback in task.md" {
		t.Fatalf("state.md = %#v, %v", state, err)
	}
	if open, err := UnansweredFeedback(root, "fix"); err != nil || len(open) != 1 || open[0].Commit == "" {
		t.Fatalf("host feedback = %#v, %v", open, err)
	}
}

// A task no commit binds returns as ordinary work: no review authority, the feedback still saved.
func TestReopenWithoutACommitIsOrdinaryWork(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	root := filepath.Join(repo, TasksRoot)
	task := doneTask(t, repo, root, "checked")
	got, err := ReopenTask(repo, root, task, "Check it on Linux too.", time.Now())
	if err != nil || got.Commit != "" {
		t.Fatalf("reopen = %#v, %v", got, err)
	}
	if _, ok, err := ReadAuditReopenRecord(root, "checked"); err != nil || ok {
		t.Fatalf("a task with no commit got review authority: %v, %v", ok, err)
	}
	if open, _ := UnansweredFeedback(root, "checked"); len(open) != 1 {
		t.Fatalf("host feedback = %#v", open)
	}
	out := captureStdout(t, func() {
		if code, err := CmdTasksFolder(repo, root, []string{"reopen", "checked", "A second round.", "--json"}); code != 1 || err == nil {
			t.Errorf("reopen of a todo task = %d, %v", code, err)
		}
	})
	if out != "" {
		t.Errorf("a refusal printed on stdout: %q", out)
	}
}

func TestReopenJSONPrintsTheTask(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "Work\n\nCoop-Task: json-task")
	root := filepath.Join(repo, TasksRoot)
	doneTask(t, repo, root, "json-task")
	var code int
	var err error
	out := captureStdout(t, func() {
		code, err = CmdTasksFolder(repo, root, []string{"reopen", "json-task", "--json", "Fix the edge case."})
	})
	if code != 0 || err != nil {
		t.Fatalf("reopen = %d, %v", code, err)
	}
	var got struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
		State   string `json:"state"`
		Path    string `json:"path"`
		Round   int    `json:"round"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	if got.Version != 1 || got.ID != "json-task" || got.State != "todo" || got.Round != 1 || got.Commit == "" ||
		got.Path != filepath.Join(root, StateTodo, "json-task") {
		t.Fatalf("JSON = %#v", got)
	}
}

func TestReopenRefusals(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "One\n\nCoop-Task: twice")
	git("commit", "-q", "--allow-empty", "-m", "Two\n\nCoop-Task: twice")
	root := filepath.Join(repo, TasksRoot)
	twice := doneTask(t, repo, root, "twice")
	if _, err := ReopenTask(repo, root, twice, "fix", time.Now()); !isUsage(err) || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("reopen of a task with two commits = %v", err)
	} else if current, _ := mustCurrentTask(t, root, "twice"); current.State != StateDone {
		t.Fatalf("refused task moved to %s", current.State)
	}
	// The command says which refusal it is by its exit code, so a program can offer a new task.
	if code, err := CmdTasksFolder(repo, root, []string{"reopen", "twice", "fix", "--json"}); code != ReopenExitSeveralCommits || err == nil {
		t.Fatalf("reopen command of a task with two commits: code %d, %v", code, err)
	}
	if rounds, _ := TaskFeedback(root, "twice"); len(rounds) != 0 {
		t.Fatalf("a refusal saved feedback: %#v", rounds)
	}
	for _, state := range []string{StateTodo, StateInProgress, StateBlocked} {
		item := taskForLease(t, root, state, "in-"+state)
		_, err := ReopenTask(repo, root, item, "fix", time.Now())
		if !isUsage(err) {
			t.Errorf("reopen of a %s task = %v", state, err)
		}
		if state == StateBlocked && !strings.Contains(err.Error(), "coop tasks unblock") {
			t.Errorf("blocked refusal does not name unblock: %v", err)
		}
		// Every other refusal keeps exit code 1.
		if code, err := CmdTasksFolder(repo, root, []string{"reopen", "in-" + state, "fix"}); code != 1 || err == nil {
			t.Errorf("reopen command of a %s task: code %d, %v", state, code, err)
		}
	}
	for name, args := range map[string][]string{
		"no id":         {"reopen"},
		"no feedback":   {"reopen", "twice"},
		"blank":         {"reopen", "twice", "  "},
		"a control":     {"reopen", "twice", "bad\x07"},
		"too large":     {"reopen", "twice", strings.Repeat("a", FeedbackLimit+1)},
		"repeated json": {"reopen", "twice", "--json", "--json", "x"},
		"unknown flag":  {"reopen", "--bogus", "twice", "x"},
	} {
		if code, err := CmdTasksFolder(repo, root, args); code != 2 || err == nil {
			t.Errorf("%s: code %d, %v", name, code, err)
		}
	}
}

// A failure inside the move puts everything back: the folder, its files, the receipt and the host
// records.
func TestReopenRollsBackAFailedMove(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "Work\n\nCoop-Task: rollback")
	root := filepath.Join(repo, TasksRoot)
	task := doneTask(t, repo, root, "rollback")
	before := readFileString(filepath.Join(task.Dir, "task.md"))
	// A log.md that is a directory refuses the log note after the folder moved.
	if err := os.Remove(filepath.Join(task.Dir, "log.md")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.Dir, "log.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReopenTask(repo, root, task, "fix", time.Now()); err == nil {
		t.Fatal("the reopen went on past a broken log.md")
	}
	current, ok := mustCurrentTask(t, root, "rollback")
	if !ok || current.State != StateDone || !taskCompletionRecorded(root, current) {
		t.Fatalf("task after a failed reopen = %#v, ok=%v", current, ok)
	}
	if got := readFileString(filepath.Join(current.Dir, "task.md")); got != before {
		t.Fatalf("task.md changed:\n%s", got)
	}
	if _, ok, err := ReadAuditReopenRecord(root, "rollback"); err != nil || ok {
		t.Fatalf("a failed reopen left review authority: %v, %v", ok, err)
	}
	if rounds, err := TaskFeedback(root, "rollback"); err != nil || len(rounds) != 0 {
		t.Fatalf("a failed reopen left feedback: %#v, %v", rounds, err)
	}
}

func isUsage(err error) bool {
	var usage *ui.UsageError
	return errors.As(err, &usage)
}

// A fork takes no task a person reopened, with a commit or without one: the prompt quotes the
// feedback from this checkout's host record. The project's loop takes it, with its record.
func TestAForkTakesNoTaskAPersonReopened(t *testing.T) {
	for _, bound := range []bool{true, false} {
		t.Run(map[bool]string{true: "with its commit", false: "with no commit"}[bound], func(t *testing.T) {
			repo, run := gitRepo(t)
			message := "base"
			if bound {
				message = "Work\n\nCoop-Task: reopened"
			}
			run("commit", "-q", "--allow-empty", "-m", message)
			root := filepath.Join(repo, TasksRoot)
			task := doneTask(t, repo, root, "reopened")
			if _, err := ReopenTask(repo, root, task, "Fix the edge case.", time.Now()); err != nil {
				t.Fatal(err)
			}
			taskWithCompletedChecklist(t, root, StateTodo, "z-next")
			workspace, identity := testAssignmentFork(t, repo, "c")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			fork, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
				AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: head, LeaseOwner: testLeaseOwner(),
			})
			if err != nil || fork.Task.Item.ID != "z-next" {
				t.Fatalf("fork assignment = %q, %v; want z-next", fork.Task.Item.ID, err)
			}
			if err := fork.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			loop, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
			if loop.Lease != nil {
				defer loop.Lease.Release()
			}
			if err != nil || loop.Task.Item.ID != "reopened" || (loop.Lease.Reopen != nil) != bound {
				t.Fatalf("the project's loop = %q, %v; want the reopened task", loop.Task.Item.ID, err)
			}
			if bound && loop.Lease.Reopen.Feedback == "" {
				t.Fatal("the loop's lease lost the person's feedback mark")
			}
		})
	}
}
