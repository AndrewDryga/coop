package tasks

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestTaggedRepairSurvivesInterruptedUnblockAndSigning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		moveToTodo bool
		change     string
	}{
		{name: "before folder move"},
		{name: "after folder move", moveToTodo: true},
		{name: "changed repair before move", change: "repair"},
		{name: "changed repair after move", moveToTodo: true, change: "repair"},
		{name: "third binding", change: "binding"},
		{name: "changed intervening work", moveToTodo: true, change: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
			if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
				t.Fatal(err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}

			const finding = "handle the interrupted tagged-repair signing path"
			reopen := reopenForRework(t, repo, root, done)
			reopen.Finding = finding
			if err := WriteAuditReopenRecord(root, reopen); err != nil {
				t.Fatal(err)
			}
			current, ok := mustCurrentTask(t, root, done.ID)
			if !ok || current.State != StateTodo {
				t.Fatalf("reopened task = %#v ok=%v, want todo", current, ok)
			}
			if err := MoveTaskDir(root, current, StateBlocked); err != nil {
				t.Fatal(err)
			}
			blocked, ok := mustCurrentTask(t, root, done.ID)
			if !ok || blocked.State != StateBlocked {
				t.Fatalf("blocked task = %#v ok=%v", blocked, ok)
			}
			writeTaskFile(t, filepath.Join(blocked.Dir, "decision.md"), "# Decision\n\n**Resolution:** accept the tagged repair\n")

			writeTaskFile(t, filepath.Join(repo, "change.txt"), "repair handles the finding\n")
			git(t, repo, "add", "change.txt")
			git(t, repo, "commit", "-qm", "repair the finding\n\nCoop-Task: "+done.ID)
			if tc.change == "other" {
				writeTaskFile(t, filepath.Join(repo, "other.txt"), "unbound work\n")
				git(t, repo, "add", "other.txt")
				git(t, repo, "commit", "-qm", "other work")
			}

			transition, err := prepareBlockedAuditReopenUnblock(repo, root, blocked, false)
			if err != nil {
				t.Fatal(err)
			}
			if transition.pending == nil || transition.pending.TaggedRepair == nil {
				_ = transition.finish(nil)
				t.Fatalf("prepared pending unblock lost the accepted repair: %#v", transition.pending)
			}
			pendingBeforeSigning := *transition.pending
			if err := transition.markPending(); err != nil {
				_ = transition.finish(nil)
				t.Fatal(err)
			}
			if tc.moveToTodo {
				if err := MoveTaskDir(root, blocked, StateTodo); err != nil {
					_ = transition.finish(nil)
					t.Fatal(err)
				}
			}
			if err := transition.finish(nil); err != nil {
				t.Fatal(err)
			}

			oldHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
			switch tc.change {
			case "repair", "other":
				path := "change.txt"
				if tc.change == "other" {
					path = "other.txt"
				}
				writeTaskFile(t, filepath.Join(repo, path), "changed after host acceptance\n")
				git(t, repo, "add", path)
				git(t, repo, "commit", "--amend", "--no-edit", "-q")
			case "binding":
				writeTaskFile(t, filepath.Join(repo, "third.txt"), "third binding\n")
				git(t, repo, "add", "third.txt")
				git(t, repo, "commit", "-qm", "extra binding\n\nCoop-Task: "+done.ID)
			}
			resignSince(t, repo, base, "2036-07-08T09:10:11Z")
			if err := CarryReopenedReviewsAfterSigning(repo, oldHead); err != nil {
				t.Fatal(err)
			}

			pending, ok, err := ReadAuditReopenRecord(root, done.ID)
			if err != nil || !ok || !pending.UnblockPending || pending.Version != auditReopenPendingVersion ||
				pending.Generation != reopen.Generation || pending.Finding != finding ||
				!acceptedTaskRepairsEqual(pending.TaggedRepair, pendingBeforeSigning.TaggedRepair) {
				t.Fatalf("authority after signing = %#v ok=%v err=%v; want unchanged, non-authorizing pending pair", pending, ok, err)
			}
			if AuditReopenCurrentValid(repo, "HEAD", done.ID, pending) {
				t.Fatal("interrupted tagged repair became active during signing")
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if missing, _ := CompletionUnbindableTasks(repo, base, head, []string{done.ID}, &pending, nil); !slices.Equal(missing, []string{done.ID}) {
				t.Fatalf("pending tagged repair completion missing = %v, want [%s]", missing, done.ID)
			}
			current, ok = mustCurrentTask(t, root, done.ID)
			if !ok {
				t.Fatal("task disappeared before retry")
			}
			if lease, _, err := TryTaskLease(root, current, testLeaseOwner()); lease != nil || err == nil ||
				!strings.Contains(err.Error(), "non-authorizing pending audit unblock") {
				if lease != nil {
					_ = lease.Release()
				}
				t.Fatalf("pending task lease = %#v, %v; want denial", lease, err)
			}
			if ids, err := UnblockResolved([]string{root}); err != nil || len(ids) != 0 {
				t.Fatalf("automatic unblock = %v, %v; want no activation", ids, err)
			}
			if err := CompleteTrustedTask(repo, root, current); err == nil {
				t.Fatal("completion accepted the non-authorizing pending tagged repair")
			}
			if got, ok, err := ReadAuditReopenRecord(root, done.ID); err != nil || !ok ||
				!got.UnblockPending || got.Generation != pending.Generation || got.Finding != pending.Finding ||
				!acceptedTaskRepairsEqual(got.TaggedRepair, pending.TaggedRepair) {
				t.Fatalf("denied paths changed pending authority: %#v ok=%v err=%v", got, ok, err)
			}
			current, ok = mustCurrentTask(t, root, done.ID)
			wantState := StateBlocked
			if tc.moveToTodo {
				wantState = StateTodo
			}
			if !ok || current.State != wantState {
				t.Fatalf("task after denied paths = %#v ok=%v, want %s", current, ok, wantState)
			}

			code, err := tasksFolderUnblock(repo, root, []string{done.ID})
			if tc.change != "" {
				if code == 0 || err == nil {
					t.Fatalf("explicit retry accepted changed history: code %d, %v", code, err)
				}
				got, ok, err := ReadAuditReopenRecord(root, done.ID)
				if err != nil || !ok || !AuditReopenRecordsEqual(got, pendingBeforeSigning) {
					t.Fatalf("denied signing/retry changed pending authority: %#v, %v", got, err)
				}
				current, ok = mustCurrentTask(t, root, done.ID)
				if !ok || current.State != wantState {
					t.Fatalf("denied retry moved task: %#v", current)
				}
				return
			}
			if code != 0 || err != nil {
				t.Fatalf("explicit host retry = code %d, %v", code, err)
			}
			active, ok, err := ReadAuditReopenRecord(root, done.ID)
			if err != nil || !ok || active.UnblockPending || active.Version != auditReopenVersion ||
				active.Generation != reopen.Generation || active.Finding != finding ||
				!acceptedTaskRepairsEqual(active.TaggedRepair, pendingBeforeSigning.TaggedRepair) ||
				!AuditReopenCurrentValid(repo, "HEAD", done.ID, active) {
				t.Fatalf("active authority after retry = %#v ok=%v err=%v", active, ok, err)
			}
			current, ok = mustCurrentTask(t, root, done.ID)
			if !ok || current.State != StateTodo {
				t.Fatalf("task after retry = %#v ok=%v, want todo", current, ok)
			}
			if missing, _ := CompletionUnbindableTasks(repo, head, head, []string{done.ID}, &active, nil); len(missing) != 0 {
				t.Fatalf("activated tagged repair completion missing = %v", missing)
			}
			if err := CompleteTrustedTask(repo, root, current); err != nil {
				t.Fatalf("complete accepted repair: %v", err)
			}

			cohort, err := LoadPendingReviews(repo, []string{root})
			if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].TaggedRepair == nil ||
				cohort.Subjects[0].Finding != finding || cohort.Subjects[0].ReclosedWithoutCommit {
				t.Fatalf("completed debt lost accepted repair/finding: %+v, %v", cohort, err)
			}
			resolved, err := PendingReviewCommits(repo, "HEAD", cohort.Subjects)
			want := pendingReviewTaskCommitSHAs(t, repo, done.ID)
			if err != nil || !slices.Equal(resolved[done.ID], want) || len(resolved[done.ID]) != 2 {
				t.Fatalf("accepted pending-review pair = %v, %v; want %v", resolved, err, want)
			}
			if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID}, 2); err != nil {
				t.Fatal(err)
			}
			second, _, err := PrepareReviewReopen(repo, root, done.ID, "another edge case")
			if err != nil || second.TaggedRepair == nil || second.Finding != "another edge case" {
				t.Fatalf("next final review did not retain both-commit repair context: %+v, %v", second, err)
			}
		})
	}
}
