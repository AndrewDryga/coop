package loop

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestPendingReviewChangesStopAtRecordedEndAfterLaterMerge(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("task.txt", "task work\n")
	git("add", "task.txt")
	git("commit", "-qm", "complete task\n\nCoop-Task: task-a")
	end := forkspace.GitOut(repo, "rev-parse", "HEAD")

	git("branch", "later-work", base)
	git("checkout", "-q", "later-work")
	write("later-merge.txt", "work merged after the run\n")
	git("add", "later-merge.txt")
	git("commit", "-qm", "later unbound work")
	git("checkout", "-q", "--detach", end)
	git("merge", "-q", "--no-ff", "--no-edit", "later-work")
	liveHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if files, err := rangeFiles(repo, base+".."+liveHead); err != nil ||
		!slices.Equal(files, []string{"later-merge.txt", "task.txt"}) {
		t.Fatalf("fixture range files = %v, %v; want both task and later merge files", files, err)
	}

	subject := tasks.PendingReviewRecord{
		Plan:    tasks.PendingReviewPlan{BaseHead: base},
		Task:    tasks.TaskInstance{Ref: tasks.TaskRef{ID: "task-a"}},
		Base:    base,
		EndHead: end,
	}
	assertBounded := func(name string, changes loopChangeSet, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s changes: %v", name, err)
		}
		if len(changes.tasks) != 1 || changes.tasks[0].id != "task-a" ||
			!slices.Equal(changes.tasks[0].files, []string{"task.txt"}) || len(changes.misc) != 0 {
			t.Fatalf("%s included work after %s: tasks=%+v misc=%+v", name, end, changes.tasks, changes.misc)
		}
	}

	signoff, err := signoffChanges(repo, base, liveHead, nil, []tasks.PendingReviewRecord{subject})
	assertBounded("signoff", signoff, err)
	verification, err := finalVerificationChanges(repo, base, nil, subject)
	assertBounded("final verification", verification, err)
}

func TestSignoffChangesValidatesBindingsAtLiveHead(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "first completion\n\nCoop-Task: task-a")
	end := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "duplicate completion\n\nCoop-Task: task-a")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	subject := tasks.PendingReviewRecord{
		Plan:    tasks.PendingReviewPlan{BaseHead: base},
		Task:    tasks.TaskInstance{Ref: tasks.TaskRef{ID: "task-a"}},
		Base:    base,
		EndHead: end,
	}
	if _, err := signoffChanges(repo, base, head, nil, []tasks.PendingReviewRecord{subject}); err == nil {
		t.Fatal("signoff accepted duplicate live task bindings after the recorded end")
	}
}
