package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// A task a close outside a loop accepted with a follow-up commit carrying its trailer reopens on
// that exact pair: the loop finishes it again with one fix without the trailer, or none, and a
// third commit carrying the trailer still fails the completion.
func TestReopenTakesATaskTwoCommitsCarry(t *testing.T) {
	repo, git := gitRepo(t)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", name)
	}
	git("commit", "-q", "--allow-empty", "-m", "base")
	write("retry.go", "retry\n")
	git("commit", "-q", "-m", "Retry logins\n\nCoop-Task: fix")
	write("other.go", "other\n")
	git("commit", "-q", "-m", "Unrelated work")
	write("retry.go", "retry twice\n")
	git("commit", "-q", "-m", "Retry logins twice\n\nCoop-Task: fix")
	root := filepath.Join(repo, TasksRoot)
	task := doneTask(t, repo, root, "fix")

	got, err := ReopenTask(repo, root, task, "Stop retrying after a 401.", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got.Commit, " Retry logins twice") || got.Task.State != StateTodo {
		t.Fatalf("reopen = %#v, want it on the newer commit", got)
	}
	record, ok, err := ReadAuditReopenRecord(root, "fix")
	if err != nil || !ok || record.TaggedRepair == nil || record.Feedback != got.Round.SHA256 {
		t.Fatalf("reopen record = %#v, %v, %v", record, ok, err)
	}
	if !strings.HasPrefix(record.TaggedRepair.Subject.CommitMessage, "Retry logins\n") || !strings.HasPrefix(record.TaggedRepair.Repair.CommitMessage, "Retry logins twice") {
		t.Fatalf("pair = %#v", record.TaggedRepair)
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := ValidateLeasedAuditReopen(repo, head, "fix", &record); err != nil {
		t.Fatalf("a loop could not lease the reopened task: %v", err)
	}
	if missing, _ := CompletionUnbindableTasks(repo, head, head, []string{"fix"}, &record, nil); len(missing) != 0 {
		t.Fatalf("a re-close without a commit was refused: %v", missing)
	}
	write("retry.go", "no retry after 401\n")
	git("commit", "-q", "-m", "Stop retrying after a 401")
	repair := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if missing, _ := CompletionUnbindableTasks(repo, head, repair, []string{"fix"}, &record, nil); len(missing) != 0 {
		t.Fatalf("one fix without the trailer was refused: %v", missing)
	}
	if _, refused := AttemptBindingsRefused(repo, head, head, repair, "fix", &record, nil); refused != nil {
		t.Fatalf("the fix's attempt was refused: %v", refused)
	}
	// The loop's check before a final review does not name the pair as extra commits.
	if extra := ExtraBindings(repo, map[string]string{"fix": StateTodo}, nil, []string{root}); len(extra) != 0 {
		t.Fatalf("the reopened pair counts as extra commits: %v", extra[0].Commits)
	}
	// A third commit carrying the trailer is refused, as for a task one commit carries.
	git("reset", "-q", "--hard", head)
	write("retry.go", "tagged again\n")
	git("commit", "-q", "-m", "Tagged again\n\nCoop-Task: fix")
	tagged := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if missing, _ := CompletionUnbindableTasks(repo, head, tagged, []string{"fix"}, &record, nil); len(missing) != 1 {
		t.Fatalf("a third commit carrying the trailer was accepted")
	}
}

// Three commits carrying the trailer, or two where the newer one changes nothing, still refuse with
// the several-commits exit code and leave the task as it was.
func TestReopenStillRefusesCommitsALoopCannotFinishOn(t *testing.T) {
	for name, commits := range map[string][]string{
		"three":       {"a", "b", "c"},
		"empty newer": {"a", ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			for i, body := range commits {
				if body == "" {
					git("commit", "-q", "--allow-empty", "-m", "Nothing\n\nCoop-Task: many")
					continue
				}
				if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte(body+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				git("add", "f.txt")
				git("commit", "-q", "-m", "Step "+string(rune('1'+i))+"\n\nCoop-Task: many")
			}
			root := filepath.Join(repo, TasksRoot)
			doneTask(t, repo, root, "many")
			if code, err := CmdTasksFolder(repo, root, []string{"reopen", "many", "fix", "--json"}); code != ReopenExitSeveralCommits || err == nil {
				t.Fatalf("reopen = %d, %v", code, err)
			}
			if current, _ := mustCurrentTask(t, root, "many"); current.State != StateDone {
				t.Fatalf("refused task moved to %s", current.State)
			}
			if rounds, _ := TaskFeedback(root, "many"); len(rounds) != 0 {
				t.Fatalf("a refusal saved feedback: %#v", rounds)
			}
			if _, ok, _ := ReadAuditReopenRecord(root, "many"); ok {
				t.Fatal("a refusal left review authority")
			}
		})
	}
}
