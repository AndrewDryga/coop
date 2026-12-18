package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// repeatFixture is the shape of 2026-12-18: task b is reopened by a person, then task a lands
// with two commits carrying its trailer (a follow-up outside a loop), then b's fix lands as one
// commit without a trailer. It returns the repo, the queue, b's reopen record, the HEAD b's record
// was read against after a's commits, and a commit helper.
func repeatFixture(t *testing.T) (repo, root string, record AuditReopenRecord, beforeFix string, commit func(file, body, message string) string) {
	t.Helper()
	repo, git := gitRepo(t)
	commit = func(file, body, message string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		// Verbatim, so a comment line stays in the message as Git reads it later.
		git("commit", "-q", "--cleanup=verbatim", "-m", message)
		return forkspace.GitOut(repo, "rev-parse", "HEAD")
	}
	git("commit", "-q", "--allow-empty", "-m", "base")
	commit("b.txt", "b\n", "Sidebar\n\nCoop-Task: b")
	root = filepath.Join(repo, TasksRoot)
	done := doneTask(t, repo, root, "b")
	if _, err := ReopenTask(repo, root, done, "Keep the projects above the list.", time.Now()); err != nil {
		t.Fatal(err)
	}
	var ok bool
	var err error
	if record, ok, err = ReadAuditReopenRecord(root, "b"); err != nil || !ok {
		t.Fatalf("no reopen record: %v", err)
	}
	commit("a.txt", "a\n", "Order the queue\n\nCoop-Task: a")
	beforeFix = commit("a.txt", "a fixed\n", "Keep the loop task's own wait\n\nCoop-Task: a")
	return repo, root, record, beforeFix, commit
}

// closeReopened ticks the reopened task's checklist, moves it to in progress and runs the host
// close coop tasks done runs.
func closeReopened(t *testing.T, repo, root, id string) error {
	t.Helper()
	current, _ := mustCurrentTask(t, root, id)
	if err := RewriteSubtasks(current.Dir, []Subtask{{Text: "fixture work verified", Done: true}}); err != nil {
		t.Fatal(err)
	}
	if current.State == StateTodo {
		if err := MoveTaskDir(root, current, StateInProgress); err != nil {
			t.Fatal(err)
		}
	}
	current, _ = mustCurrentTask(t, root, id)
	return CompleteTrustedTask(repo, root, current)
}

// Another task's follow-up commit after the reopened task's baseline no longer stops it closing.
func TestAReopenedTaskClosesAfterAnotherTasksFollowUpCommit(t *testing.T) {
	repo, root, record, beforeFix, commit := repeatFixture(t)
	fix := commit("b.txt", "b fixed\n", "Keep the projects above the list")
	if err := ValidateLeasedAuditReopen(repo, fix, "b", &record); err != nil {
		t.Fatalf("the reopened task's authority no longer matches: %v", err)
	}
	// The loop's check for the fix: one commit without a trailer, on top of the other task's two.
	if missing, _ := CompletionUnbindableTasks(repo, beforeFix, fix, []string{"b"}, &record, nil); len(missing) != 0 {
		t.Fatalf("the loop refused the fix: %v", missing)
	}
	if err := closeReopened(t, repo, root, "b"); err != nil {
		t.Fatalf("coop tasks done = %v", err)
	}
	if current, _ := mustCurrentTask(t, root, "b"); current.State != StateDone {
		t.Fatalf("task is %s", current.State)
	}
}

// What the rule still refuses, each on the same shape.
func TestAReopenedTaskStillRefusesItsOwnSecondBindingAndRewrites(t *testing.T) {
	t.Run("a second commit carrying the reopened task's trailer", func(t *testing.T) {
		repo, root, record, beforeFix, commit := repeatFixture(t)
		fix := commit("b.txt", "b fixed\n", "Keep the projects above the list\n\nCoop-Task: b")
		if AuditReopenCurrentValid(repo, fix, "b", record) {
			t.Fatal("a second binding of the reopened task was accepted")
		}
		if missing, _ := CompletionUnbindableTasks(repo, beforeFix, fix, []string{"b"}, &record, nil); len(missing) != 1 {
			t.Fatal("the loop accepted a second binding of the reopened task")
		}
		if err := closeReopened(t, repo, root, "b"); err == nil || !strings.Contains(err.Error(), "audit authority no longer matches") {
			t.Fatalf("coop tasks done = %v", err)
		}
	})
	t.Run("a fix that repeats the other task's trailer inside the loop", func(t *testing.T) {
		repo, _, record, beforeFix, commit := repeatFixture(t)
		fix := commit("b.txt", "b fixed\n", "Keep the projects above the list\n\nCoop-Task: a")
		if missing, _ := CompletionUnbindableTasks(repo, beforeFix, fix, []string{"b"}, &record, nil); len(missing) != 1 {
			t.Fatal("the loop accepted a fix that binds another task")
		}
	})
	t.Run("a rewritten baseline", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "b.txt")
		git("commit", "-q", "-m", "Sidebar\n\nCoop-Task: b")
		root := filepath.Join(repo, TasksRoot)
		done := doneTask(t, repo, root, "b")
		if _, err := ReopenTask(repo, root, done, "Again.", time.Now()); err != nil {
			t.Fatal(err)
		}
		record, _, _ := ReadAuditReopenRecord(root, "b")
		git("commit", "-q", "--amend", "-m", "Sidebar, reworded\n\nCoop-Task: b")
		if AuditReopenCurrentValid(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), "b", record) {
			t.Fatal("a rewritten subject was accepted")
		}
	})
	t.Run("the other task's first commit before the reopened task's", func(t *testing.T) {
		repo, git := gitRepo(t)
		write := func(file, body, message string) {
			if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", file)
			git("commit", "-q", "-m", message)
		}
		write("a.txt", "a\n", "Order the queue\n\nCoop-Task: a")
		write("b.txt", "b\n", "Sidebar\n\nCoop-Task: b")
		root := filepath.Join(repo, TasksRoot)
		done := doneTask(t, repo, root, "b")
		if _, err := ReopenTask(repo, root, done, "Again.", time.Now()); err != nil {
			t.Fatal(err)
		}
		record, _, _ := ReadAuditReopenRecord(root, "b")
		write("a.txt", "a fixed\n", "Follow-up\n\nCoop-Task: a")
		// One of a's commits lies outside the history this audit replays, so nothing pins it.
		if AuditReopenCurrentValid(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), "b", record) {
			t.Fatal("a repeated binding reaching outside the audited history was accepted")
		}
	})
	t.Run("the other task bound for Git alone", func(t *testing.T) {
		repo, _, record, _, commit := repeatFixture(t)
		// Git reads this trailer above a comment line; the raw parse takes the last paragraph.
		head := commit("c.txt", "c\n", "Third\n\nCoop-Task: a\n\n# a comment")
		if AuditReopenCurrentValid(repo, head, "b", record) {
			t.Fatal("a binding Git alone reads was accepted")
		}
	})
}

// A loop attempt that committed the reopened task's fix and then blocked rebases the authority onto
// it (PreserveBlockedAuditReopen). With the other task bound twice after the review, History cannot
// hold those commits, so the record is moved past them instead: it is written, valid, and after the
// person's unblock the task closes.
func TestABlockedFixOverARepeatedTaskKeepsAValidRecord(t *testing.T) {
	repo, root, record, beforeFix, commit := repeatFixture(t)
	fix := commit("b.txt", "b fixed\n", "Keep the projects above the list")
	todo, _ := mustCurrentTask(t, root, "b")
	if err := MoveTaskDir(root, todo, StateInProgress); err != nil {
		t.Fatal(err)
	}
	inProgress, _ := mustCurrentTask(t, root, "b")
	lease, _, err := TryTaskLease(root, inProgress, testLeaseOwner())
	if err != nil || lease == nil || lease.Reopen == nil {
		t.Fatalf("lease = %#v, %v", lease, err)
	}
	if err := MoveTaskDir(root, inProgress, StateBlocked); err != nil {
		t.Fatal(err)
	}
	blocked, _ := mustCurrentTask(t, root, "b")
	if err := ReplaceDecision(blocked.Dir, "b", "b", Decision{Question: "Ship it?", Why: "The worker wants a person.",
		Options: []string{"Ship it."}, Recommendation: "Ship it."}); err != nil {
		t.Fatal(err)
	}
	if err := lease.PreserveBlockedAuditReopen(repo, beforeFix, fix); err != nil {
		t.Fatalf("rebase onto the fix = %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	stored, ok, err := ReadAuditReopenRecord(root, "b")
	if err != nil || !ok {
		t.Fatalf("stored record = %v, %v", ok, err)
	}
	if err := validateAuditReopenRecord(stored, "b"); err != nil || !stored.Repaired || stored.Generation != record.Generation {
		t.Fatalf("stored record %#v is not a valid repaired record of the same generation: %v", stored, err)
	}
	if !AuditReopenCurrentValid(repo, fix, "b", stored) {
		t.Fatal("the rebased record does not hold at the fix")
	}
	if code, err := tasksFolderUnblock(repo, root, []string{"b", "Ship it."}); code != 0 || err != nil {
		t.Fatalf("unblock = %d, %v", code, err)
	}
	if err := closeReopened(t, repo, root, "b"); err != nil {
		t.Fatalf("coop tasks done = %v", err)
	}
}

// A record an earlier unblock moved (ReviewedHead set) takes the same rule: the other task's two
// commits after it do not stop the close.
func TestAMovedRecordClosesAfterAnotherTasksFollowUpCommit(t *testing.T) {
	repo, git := gitRepo(t)
	write := func(file, body, message string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-q", "-m", message)
	}
	write("b.txt", "b\n", "Sidebar\n\nCoop-Task: b")
	// Task c, bound twice after b, makes the reopen pin b's commit alone (a moved record).
	write("c.txt", "c\n", "Other\n\nCoop-Task: c")
	write("c.txt", "c2\n", "Other again\n\nCoop-Task: c")
	root := filepath.Join(repo, TasksRoot)
	done := doneTask(t, repo, root, "b")
	if _, err := ReopenTask(repo, root, done, "Again.", time.Now()); err != nil {
		t.Fatal(err)
	}
	record, _, _ := ReadAuditReopenRecord(root, "b")
	if record.ReviewedHead == "" {
		t.Fatalf("fixture: record %#v is not moved", record)
	}
	write("a.txt", "a\n", "Order the queue\n\nCoop-Task: a")
	write("a.txt", "a2\n", "Follow-up\n\nCoop-Task: a")
	write("b.txt", "b fixed\n", "Keep the projects above the list")
	if err := closeReopened(t, repo, root, "b"); err != nil {
		t.Fatalf("coop tasks done = %v", err)
	}
}

// Where the rule still refuses (the other task's first commit before the reopened task's), the
// recovery the refusal prints works: block, then unblock with the answer it names, then done.
func TestThePrintedRecoveryClosesAStillRefusedTask(t *testing.T) {
	repo, git := gitRepo(t)
	write := func(file, body, message string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-q", "-m", message)
	}
	write("a.txt", "a\n", "Order the queue\n\nCoop-Task: a")
	write("b.txt", "b\n", "Sidebar\n\nCoop-Task: b")
	root := filepath.Join(repo, TasksRoot)
	done := doneTask(t, repo, root, "b")
	if _, err := ReopenTask(repo, root, done, "Again.", time.Now()); err != nil {
		t.Fatal(err)
	}
	write("a.txt", "a2\n", "Follow-up\n\nCoop-Task: a")
	write("b.txt", "b fixed\n", "Keep the projects above the list")
	err := closeReopened(t, repo, root, "b")
	const answer = "restored or validated audited baseline"
	if err == nil || !strings.Contains(err.Error(), "coop tasks block b") || !strings.Contains(err.Error(), answer) {
		t.Fatalf("coop tasks done = %v, want the block-then-unblock recovery", err)
	}
	if code, err := CmdTasksFolder(repo, root, []string{"block", "b"}); code != 0 || err != nil {
		t.Fatalf("block = %d, %v", code, err)
	}
	if code, err := tasksFolderUnblock(repo, root, []string{"b", answer}); code != 0 || err != nil {
		t.Fatalf("unblock = %d, %v", code, err)
	}
	if err := closeReopened(t, repo, root, "b"); err != nil {
		t.Fatalf("coop tasks done after the recovery = %v", err)
	}
}
