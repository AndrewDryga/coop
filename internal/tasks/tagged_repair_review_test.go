package tasks

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestTaggedRepairSurvivesCompletionAndAnotherReview(t *testing.T) {
	for _, sign := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "signed"}[sign], func(t *testing.T) {
			repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
			if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
				t.Fatal(err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			initial, err := LoadPendingReviews(repo, []string{root})
			if err != nil || len(initial.Subjects) != 1 {
				t.Fatalf("initial review debt = %+v, %v", initial, err)
			}
			ordinary, err := PendingReviewCommits(repo, "HEAD", initial.Subjects)
			if err != nil || !slices.Equal(ordinary[done.ID], pendingReviewTaskCommitSHAs(t, repo, done.ID)) || len(ordinary[done.ID]) != 1 {
				t.Fatalf("ordinary pending-review commits = %v, %v", ordinary, err)
			}
			reopen := reopenForRework(t, repo, root, done)
			reopen.Finding = "handle the error path"
			if err := WriteAuditReopenRecord(root, reopen); err != nil {
				t.Fatal(err)
			}
			current, _ := mustCurrentTask(t, root, done.ID)
			if err := MoveTaskDir(root, current, StateBlocked); err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(repo, "change.txt"), "handle the error path\n")
			git(t, repo, "add", "change.txt")
			git(t, repo, "commit", "-qm", "repair\n\nCoop-Task: "+done.ID)
			if code, err := tasksFolderUnblock(repo, root, []string{done.ID, "accept this repair"}); code != 0 || err != nil {
				t.Fatalf("unblock = %d, %v", code, err)
			}
			cohort, err := LoadPendingReviews(repo, []string{root})
			if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].Phase != PendingReviewReopened {
				t.Fatalf("reopened debt = %+v, %v", cohort, err)
			}
			if sign {
				oldHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
				resignSince(t, repo, base, "2031-02-03T04:05:06Z")
				if err := CarryReopenedReviewsAfterSigning(repo, oldHead); err != nil {
					t.Fatal(err)
				}
			}
			current, _ = mustCurrentTask(t, root, done.ID)
			audit, ok, err := ReadAuditReopenRecord(root, done.ID)
			if err != nil || !ok || !AuditReopenCurrentValid(repo, "HEAD", done.ID, audit) {
				t.Fatalf("accepted authority = %+v, %v", audit, err)
			}
			if missing, _ := CompletionUnbindableTasks(repo, "HEAD", "HEAD", []string{done.ID}, &audit, nil); len(missing) != 0 {
				t.Fatalf("loop completion refuses %v", missing)
			}
			if err := CompleteTrustedTask(repo, root, current); err != nil {
				t.Fatalf("complete accepted repair: %v", err)
			}
			if _, ok, err := ReadAuditReopenRecord(root, done.ID); ok || err != nil {
				t.Fatalf("completion did not consume reopen authority: %v, %v", ok, err)
			}
			cohort, err = LoadPendingReviews(repo, []string{root})
			if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].TaggedRepair == nil ||
				cohort.Subjects[0].Finding != reopen.Finding || cohort.Subjects[0].ReclosedWithoutCommit {
				t.Fatalf("completed debt lost accepted repair/finding: %+v, %v", cohort, err)
			}
			resolved, err := PendingReviewCommits(repo, "HEAD", cohort.Subjects)
			want := pendingReviewTaskCommitSHAs(t, repo, done.ID)
			if err != nil || !slices.Equal(resolved[done.ID], want) || len(resolved[done.ID]) != 2 {
				t.Fatalf("accepted pending-review pair = %v, %v; want %v", resolved, err, want)
			}
			outside := cohort.Subjects[0]
			outside.Base = resolved[done.ID][0]
			if _, err := PendingReviewCommits(repo, "HEAD", []PendingReviewRecord{outside}); err == nil {
				t.Fatal("pending-review API accepted a range that excludes the original commit")
			}
			if extra := ExtraBindings(repo, map[string]string{done.ID: StateDone}, []string{done.ID}, []string{root}); len(extra) != 0 {
				t.Fatalf("accepted pair reported as extra bindings: %v", extra)
			}
			// A failed prepared publication restores the exact approval and finding.
			priorCompletion := cohort.Subjects[0]
			prepared := priorCompletion
			prepared.Prepared = true
			prepared.Previous = &PendingReviewPrevious{
				Task: priorCompletion.Task, Fingerprint: priorCompletion.Fingerprint, EndHead: priorCompletion.EndHead, Phase: priorCompletion.Phase,
				Round: priorCompletion.Round, Finding: priorCompletion.Finding, TaggedRepair: priorCompletion.TaggedRepair,
			}
			if err := writePendingReviewRecord(root, prepared); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("injected publication failure")
			if err := activatePreparedPendingReview(root, prepared, func(string, PendingReviewRecord) error { return failure }); !errors.Is(err, failure) {
				t.Fatalf("publication failure = %v", err)
			}
			if restored, ok, err := readPendingReviewRecord(root, done.ID); err != nil || !ok || !pendingReviewRecordMatchesExpected(restored, priorCompletion) {
				t.Fatalf("rollback changed approval: %+v, %v, %v", restored, ok, err)
			}
			outside = priorCompletion
			outside.Base = audit.BaselineHead
			if _, err := pendingReviewSubjectCommits(repo, "HEAD", []PendingReviewRecord{outside}); err == nil {
				t.Fatal("review accepted a range that omits its pair")
			}
			if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID}, 2); err != nil {
				t.Fatalf("next final review: %v", err)
			}
			second, prior, err := PrepareReviewReopen(repo, root, done.ID, "another edge case")
			if err != nil || prior == nil || second.TaggedRepair == nil || second.Repaired || second.Finding != "another edge case" {
				t.Fatalf("next failed review = %+v, prior=%v, %v", second, prior, err)
			}
			if err := WriteAuditReopenRecord(root, second); err != nil {
				t.Fatal(err)
			}
			if err := MarkPendingReviewReopened([]string{root}, []string{done.ID}); err != nil {
				t.Fatal(err)
			}
			current, _ = mustCurrentTask(t, root, done.ID)
			if err := MoveTaskDir(root, current, StateTodo); err != nil {
				t.Fatal(err)
			}
			// The next worker may append an ordinary untagged repair, preserving both bindings.
			before := forkspace.GitOut(repo, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(repo, "change.txt"), "another edge case handled\n")
			git(t, repo, "add", "change.txt")
			git(t, repo, "commit", "-qm", "second review repair without a trailer")
			if missing, _ := CompletionUnbindableTasks(repo, before, "HEAD", []string{done.ID}, &second, nil); len(missing) != 0 {
				t.Fatalf("subsequent untagged repair refuses %v", missing)
			}
			current, _ = mustCurrentTask(t, root, done.ID)
			if err := CompleteTrustedTask(repo, root, current); err != nil {
				t.Fatalf("complete subsequent repair: %v", err)
			}
			// A verdict on the earlier generation cannot clear this recompletion unseen.
			if err := ClearPendingReviews([]string{root}, []PendingReviewRecord{*prior}); err == nil {
				t.Fatal("old verdict cleared the new completion")
			}
			if pending, ok, err := readPendingReviewRecord(root, done.ID); err != nil || !ok || pending.Phase != PendingReviewSignoff {
				t.Fatalf("new content was cleared unseen: %+v, %v, %v", pending, ok, err)
			}
			if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID}, 3); err != nil {
				t.Fatal(err)
			}
			if sign {
				resignSince(t, repo, base, "2032-02-03T04:05:06Z")
			}
			cohort, err = LoadPendingReviews(repo, []string{root})
			if err != nil {
				t.Fatal(err)
			}
			if err := ClearPendingReviews([]string{root}, cohort.Subjects); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := readPendingReviewRecord(root, done.ID); err != nil || ok {
				t.Fatalf("passing review did not settle debt: %v, %v", ok, err)
			}
		})
	}
}

func pendingReviewTaskCommitSHAs(t *testing.T, repo, id string) []string {
	t.Helper()
	commits, err := TaskTrailerCommits(repo, "HEAD", true)
	if err != nil {
		t.Fatal(err)
	}
	var shas []string
	for _, commit := range commits {
		if commit.Malformed || len(commit.Values) != 1 || commit.Values[0] != id {
			continue
		}
		sha := forkspace.GitOut(repo, "rev-parse", commit.Info.SHA)
		if !validAuditReopenHead(sha) {
			t.Fatalf("resolved task commit %q is not a full SHA", sha)
		}
		shas = append(shas, sha)
	}
	return shas
}

func TestTaggedRepairCannotBeGrantedByAutomaticUnblock(t *testing.T) {
	f := newReanchorFixture(t, false)
	f.commit(t, "a.txt", "repair\n", "repair\n\nCoop-Task: "+f.id)
	writeTaskFile(t, filepath.Join(f.task.Dir, "decision.md"), "**Resolution:** accept repair\n")
	if ids, err := UnblockResolved([]string{f.root}); err != nil || len(ids) != 0 {
		t.Fatalf("automatic unblock = %v, %v", ids, err)
	}
	if _, err := unblockOrdinaryTask(f.root, f.task, ClaimActor{}, 0, "accept repair"); err == nil || !strings.Contains(err.Error(), "host audit-reopen authority") {
		t.Fatalf("session unblock = %v", err)
	}
	if got, _, _ := ReadAuditReopenRecord(f.root, f.id); !AuditReopenRecordsEqual(got, f.record) {
		t.Fatal("automatic/session unblock granted authority")
	}
}

func TestTaggedRepairAcceptanceKeepsOtherReviewedWork(t *testing.T) {
	f := newReanchorFixture(t, true)
	f.commit(t, "b.txt", "B followup\n", "other reviewed task followup\n\nCoop-Task: "+reanchorReviewedLater)
	f.commit(t, "a.txt", "repair\n", "repair\n\nCoop-Task: "+f.id)
	got := f.unblock(t, "accept repair")
	if got.TaggedRepair == nil || !AuditReopenCurrentValid(f.repo, f.head(), f.id, got) {
		t.Fatal("later task followup prevented acceptance")
	}
	if _, err := rawAuditCommitsBetween(f.repo, f.record.BaselineHead, f.head()); err != nil {
		t.Fatalf("acceptance lost reviewed work: %v", err)
	}
}

func TestTaggedRepairUnblockFinishesAfterFolderMove(t *testing.T) {
	f := newReanchorFixture(t, false)
	f.commit(t, "a.txt", "repair\n", "repair\n\nCoop-Task: "+f.id)
	u, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.markPending(); err != nil {
		_ = u.finish(nil)
		t.Fatal(err)
	}
	if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
		_ = u.finish(nil)
		t.Fatal(err)
	}
	if err := u.finish(nil); err != nil {
		t.Fatal(err)
	}
	pending, _, _ := ReadAuditReopenRecord(f.root, f.id)
	if AuditReopenCurrentValid(f.repo, f.head(), f.id, pending) {
		t.Fatal("folder move activated pending authority")
	}
	if code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id}); code != 0 || err != nil {
		t.Fatalf("finish unblock after folder move = %d, %v", code, err)
	}
	active, _, _ := ReadAuditReopenRecord(f.root, f.id)
	if active.Generation != pending.Generation || !acceptedTaskRepairsEqual(active.TaggedRepair, pending.TaggedRepair) ||
		!AuditReopenCurrentValid(f.repo, f.head(), f.id, active) {
		t.Fatal("retry lost or broadened the pending grant")
	}
}

func TestTaggedRepairMustDescendFromWholeReviewedBaseline(t *testing.T) {
	f := newReanchorFixture(t, true)
	f.merge(t, "repair-before-review", "repair\n\nCoop-Task: "+f.id)
	if _, err := tasksFolderUnblock(f.repo, f.root, []string{f.id, "accept repair"}); err == nil {
		t.Fatal("accepted a repair on a side branch below the reviewed baseline")
	}
	if got, _, _ := ReadAuditReopenRecord(f.root, f.id); !AuditReopenRecordsEqual(got, f.record) {
		t.Fatal("refusal changed authority")
	}
}

func TestTaggedRepairPreflightRefusalNamesCommit(t *testing.T) {
	repo, git := gitRepo(t)
	f := reanchorFixture{repo: repo, id: "reopened", git: git}
	git("commit", "-q", "--allow-empty", "-m", "base")
	f.commit(t, "a.txt", "original\n", "original\n\nCoop-Task: "+f.id)
	record, err := CaptureAuditReopen(repo, f.id)
	if err != nil {
		t.Fatal(err)
	}
	repair := f.commit(t, "a.txt", "repair\n", "repair\n\nCoop-Task: "+f.id)
	err = ValidateLeasedAuditReopen(repo, f.head(), f.id, &record)
	if err == nil || !strings.Contains(err.Error(), shortCommit(repair)) {
		t.Fatalf("preflight refusal does not name repair %s: %v", shortCommit(repair), err)
	}
}
