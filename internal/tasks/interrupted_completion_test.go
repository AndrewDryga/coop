package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// acceptedFork is a fork whose loop accepted its task's completion: the task's one commit is HEAD of
// the fork's workspace, its copy of the task sits in done, and the host holds the completion receipt
// and the pending final review. Nothing has reviewed it yet.
type acceptedFork struct {
	repo, workspace, root, queue, id string
	owner                            ForkTaskOwner
	request                          ForkAssignmentRequest
	plan                             PendingReviewPlan
	accepted                         string // the commit the host accepted
}

func newAcceptedFork(t *testing.T) *acceptedFork {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	f := &acceptedFork{repo: filepath.Join(t.TempDir(), "project"), root: filepath.Join(t.TempDir(), "tasks"), id: "cover-parsing"}
	var identity forkspace.Identity
	f.workspace, identity = testAssignmentFork(t, f.repo, "versions")
	git(t, f.workspace, "init", "-q", "-b", "main")
	f.commit(t, "base.txt", "base\n", "base")
	taskWithCompletedChecklist(t, f.root, StateTodo, f.id)
	f.request = ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: identity, WorkspaceRoot: f.workspace,
		BaselineHead: f.head(), LeaseOwner: testLeaseOwner(),
	}
	assignment, err := AssignForkTask([]string{f.root}, f.request)
	if err != nil || assignment.Outcome != ForkAssignmentSelected {
		t.Fatalf("assign = %+v, %v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	f.queue, f.owner = assignment.Owner.Projection, assignment.Owner
	base := f.head()
	plan, err := NewPendingReviewPlan(f.workspace, []string{f.queue}, base, "abc123", "coop fork versions",
		PendingReviewStage{Targets: []string{"codex:test@personal"}, Prompt: "review", Writes: "tasks"}, 5,
		false, PendingReviewStage{}, false)
	if err != nil {
		t.Fatal(err)
	}
	f.plan = plan
	lease := f.lease(t)
	f.accepted = f.commit(t, "versions.txt", "parsed\n", "Cover version parsing\n\n"+CoopTaskTrailer+": "+f.id)
	f.close(t, lease, false)
	return f
}

func (f *acceptedFork) head() string { return forkspace.GitOut(f.workspace, "rev-parse", "HEAD") }

func (f *acceptedFork) commit(t *testing.T, name, body, message string) string {
	t.Helper()
	writeTaskFile(t, filepath.Join(f.workspace, name), body)
	git(t, f.workspace, "add", name)
	git(t, f.workspace, "commit", "-qm", message)
	return f.head()
}

func (f *acceptedFork) task(t *testing.T) Item {
	t.Helper()
	item, ok := mustCurrentTask(t, f.queue, f.id)
	if !ok {
		t.Fatalf("the fork's copy of %s is gone", f.id)
	}
	return item
}

// lease starts a work attempt on the fork's copy, as the fork's loop does.
func (f *acceptedFork) lease(t *testing.T) *TaskLease {
	t.Helper()
	lease, _, err := TryTaskLease(f.queue, f.task(t), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("lease the fork's copy: %v", err)
	}
	return lease
}

// close has the worker complete its task and the loop accept it, as loop.Run does once the binding
// check passed: finalize, record the receipt and the pending review, spend any reopen authority.
func (f *acceptedFork) close(t *testing.T, lease *TaskLease, unchanged bool) {
	t.Helper()
	if err := MoveTaskDir(f.queue, f.task(t), StateDone); err != nil {
		t.Fatal(err)
	}
	done := f.task(t)
	if err := FinalizeQueuedCompletion(QueuedTask{Root: f.queue, Item: done}); err != nil {
		t.Fatal(err)
	}
	if err := lease.MarkCompletedForReview(f.workspace, done, f.plan, unchanged); err != nil {
		t.Fatalf("record the accepted completion: %v", err)
	}
	if err := lease.ConsumeAuditReopen(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

// resume is the fork's next run taking its assignment again, after coop fork stop or a failed run.
func (f *acceptedFork) resume(t *testing.T) {
	t.Helper()
	if _, err := PauseForkAssignments(f.repo, f.request.Fork); err != nil {
		t.Fatal(err)
	}
	resumed, err := AssignForkTask([]string{f.root}, f.request)
	if err != nil || resumed.Outcome != ForkAssignmentSelected {
		t.Fatalf("resume = %+v, %v", resumed, err)
	}
	if err := resumed.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	f.owner = resumed.Owner
}

// prepare is the restore both fork paths run: after a failed run, and before the next one.
func (f *acceptedFork) prepare(t *testing.T) {
	t.Helper()
	f.resume(t)
	if err := PrepareForkProjectionForRun(f.repo, f.root, f.id, f.owner); err != nil {
		t.Fatalf("prepare = %v", err)
	}
	if got := f.task(t); got.State != StateInProgress {
		t.Fatalf("the fork's copy is %s after the restore, want in progress", got.State)
	}
}

// granted is the authority the restore left, or nil.
func (f *acceptedFork) granted(t *testing.T) *AuditReopenRecord {
	t.Helper()
	record, ok, err := ReadAuditReopenRecord(f.queue, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return &record
}

// loopStart is what the fork's next loop does before it takes a task.
func (f *acceptedFork) loopStart(t *testing.T) PendingReviewCohort {
	t.Helper()
	if err := ReconcileInterruptedCompletions([]string{f.queue}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileCompletionWindowsWithActivity([]string{f.queue}); err != nil {
		t.Fatal(err)
	}
	cohort, err := RecoverPendingReviews(f.workspace, []string{f.queue})
	if err != nil {
		t.Fatalf("recover pending reviews = %v", err)
	}
	return cohort
}

// refusedAtHead asserts the next attempt has no authority and so cannot close over the unchanged HEAD.
func (f *acceptedFork) refusedAtHead(t *testing.T, why string) {
	t.Helper()
	if record := f.granted(t); record != nil {
		t.Fatalf("%s: the restore granted authority %+v", why, *record)
	}
	lease := f.lease(t)
	defer lease.Release()
	if lease.Reopen != nil {
		t.Fatalf("%s: the next lease carries authority %+v", why, *lease.Reopen)
	}
	head := f.head()
	if missing, _ := CompletionUnbindableTasks(f.workspace, head, head, []string{f.id}, lease.Reopen, nil); len(missing) != 1 {
		t.Fatalf("%s: a close with no new commit was accepted", why)
	}
}

// MacBook QA finding 04, 2026-12-13: a fork's worker committed its task, the loop accepted it, and the
// run ended before the final review gave a verdict. The next run took the task back out of done with
// no authority, dropped the review, and the worker could close over its own accepted commit only by
// rewriting it. A symbolic link in the task folder stopped the hand-back on top of that. Now the
// restore records that the host accepted this commit, and the worker closes over it unchanged.
func TestInterruptedForkCompletionClosesOverItsAcceptedCommit(t *testing.T) {
	f := newAcceptedFork(t)
	f.resume(t)
	// A virtual environment in the task folder: both restores and the hand-back refuse it, and say
	// where it goes instead.
	venv := filepath.Join(f.task(t).Dir, "artifacts", "venv")
	if err := os.MkdirAll(filepath.Join(venv, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/python3", filepath.Join(venv, "bin", "python")); err != nil {
		t.Fatal(err)
	}
	for name, attempt := range map[string]func() error{
		"the restore after a failed run": func() error { return RestoreFailedForkProjection(f.repo, f.root, f.id, f.owner) },
		"the restore before the next run": func() error {
			return PrepareForkProjectionForRun(f.repo, f.root, f.id, f.owner)
		},
		"the hand-back": func() error { _, err := AcceptForkProjection(f.repo, f.root, f.id, f.owner); return err },
	} {
		err := attempt()
		if err == nil || !strings.Contains(err.Error(), `contains symlink "artifacts/venv/bin/python"`) ||
			!strings.Contains(err.Error(), "move it outside the task folder (for example /tmp), then run the fork again") {
			t.Fatalf("%s over a symbolic link = %v, want it refused by name with the way on", name, err)
		}
		if got := f.task(t); got.State != StateDone || f.granted(t) != nil {
			t.Fatalf("%s moved the task to %s or granted authority although it refused", name, got.State)
		}
	}
	if err := os.RemoveAll(venv); err != nil {
		t.Fatal(err)
	}

	f.prepare(t)
	record := f.granted(t)
	if record == nil || !record.Interrupted || !auditReopenRecordActive(*record) || record.BaselineHead != f.accepted ||
		record.ReviewedHead != "" || len(record.History) != 0 || record.Finding != "" {
		t.Fatalf("the restore left authority %+v, want the accepted commit %s alone", record, f.accepted)
	}
	// The review is kept as reopened, not dropped as one that left the archive.
	cohort := f.loopStart(t)
	if len(cohort.Dropped) != 0 || len(cohort.Subjects) != 1 || cohort.Subjects[0].Phase != PendingReviewReopened {
		t.Fatalf("loop start: dropped %v, subjects %+v; want the one review kept as reopened", cohort.Dropped, cohort.Subjects)
	}

	lease := f.lease(t)
	if lease.Reopen == nil || !lease.Reopen.Interrupted {
		t.Fatalf("the next lease carries %+v, want the interrupted-completion authority", lease.Reopen)
	}
	if err := ValidateLeasedAuditReopen(f.workspace, f.accepted, f.id, lease.Reopen); err != nil {
		t.Fatalf("the next attempt cannot start: %v", err)
	}
	if missing, _ := CompletionUnbindableTasks(f.workspace, f.accepted, f.accepted, []string{f.id}, lease.Reopen, nil); len(missing) != 0 {
		t.Fatalf("a close with no new commit was refused: %v", missing)
	}
	resume := ResumePrefixFor(f.workspace, f.id, StateInProgress, lease.Reopen, nil)
	for _, want := range []string{
		"co:op accepted this task's commit " + shortCommit(f.accepted) + " and was interrupted before handing it back.",
		"Verify it, then call tasks_complete without outcome and with no new commit; never amend it.",
	} {
		if !strings.Contains(resume, want) {
			t.Errorf("resume line lacks %q:\n%s", want, resume)
		}
	}
	for _, banned := range []string{"Coop-Recovery: <current UTC timestamp>", "STOP", "the review REOPENED it"} {
		if strings.Contains(resume, banned) {
			t.Errorf("resume line keeps %q:\n%s", banned, resume)
		}
	}
	f.close(t, lease, true)
	if head := f.head(); head != f.accepted {
		t.Fatalf("HEAD is %s after the re-close, want the accepted commit %s unchanged", head, f.accepted)
	}
	// The re-close owes a final review again, and is no answer to a finding: none was made.
	review, ok, err := readPendingReviewRecord(f.queue, f.id)
	if err != nil || !ok || review.Phase != PendingReviewSignoff || review.Prepared || review.EndHead != f.accepted ||
		review.Finding != "" || review.ReclosedWithoutCommit {
		t.Fatalf("the re-close left review %+v, ok=%v err=%v; want it awaiting signoff with no finding", review, ok, err)
	}
	if f.granted(t) != nil {
		t.Fatal("the accepted re-close left its authority behind")
	}
	// So a reviewer's first real finding reopens the task for rework like any other, and is not
	// taken for one repeated after a re-close.
	audit, _, err := PrepareReviewReopen(f.workspace, f.queue, f.id, "the parser accepts an empty version")
	if err != nil || audit.DisputedReceipt != "" || audit.Interrupted {
		t.Fatalf("the first finding after the re-close = %+v, %v; want an ordinary reopen", audit, err)
	}
}

// The same holds when the run that accepted the completion fails in its final review, a reviewer's
// provider error say: the fork restores its copy at once, hands the paused task back, and the next
// run closes over the accepted commit.
func TestFailedForkRunKeepsItsAcceptedCommitClosable(t *testing.T) {
	f := newAcceptedFork(t)
	if err := RestoreFailedForkProjection(f.repo, f.root, f.id, f.owner); err != nil {
		t.Fatalf("restore after the failed run = %v", err)
	}
	if _, err := AcceptForkProjection(f.repo, f.root, f.id, f.owner); err != nil {
		t.Fatalf("hand back the restored task = %v", err)
	}
	f.prepare(t) // the next run finds it in progress and changes nothing
	record := f.granted(t)
	if record == nil || !record.Interrupted || record.BaselineHead != f.accepted {
		t.Fatalf("the failed run left authority %+v, want the accepted commit %s", record, f.accepted)
	}
	if cohort := f.loopStart(t); len(cohort.Dropped) != 0 || len(cohort.Subjects) != 1 {
		t.Fatalf("loop start: dropped %v, subjects %+v", cohort.Dropped, cohort.Subjects)
	}
	lease := f.lease(t)
	if missing, _ := CompletionUnbindableTasks(f.workspace, f.accepted, f.accepted, []string{f.id}, lease.Reopen, nil); len(missing) != 0 {
		t.Fatalf("a close with no new commit was refused: %v", missing)
	}
	f.close(t, lease, true)
	if head := f.head(); head != f.accepted {
		t.Fatalf("HEAD is %s after the re-close, want the accepted commit %s unchanged", head, f.accepted)
	}
}

// The authority is spent by the close it allows. A task taken out of done again without the host,
// here by a box moving its folder, finds none and is refused at the unchanged HEAD.
func TestInterruptedForkCompletionAuthorityIsSingleUse(t *testing.T) {
	f := newAcceptedFork(t)
	f.prepare(t)
	f.loopStart(t)
	lease := f.lease(t)
	f.close(t, lease, true)
	if err := MoveTaskDir(f.queue, f.task(t), StateInProgress); err != nil {
		t.Fatal(err)
	}
	f.refusedAtHead(t, "a second close after the accepted one")
}

// Only the exact history the host accepted earns the authority. Each case leaves the task's folder
// and its receipt as the host recorded them, and changes Git alone.
func TestInterruptedForkCompletionGrantsNothingForAnotherHistory(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *acceptedFork){
		// The box replaced the accepted commit with another one carrying the trailer.
		"a foreign commit at HEAD": func(t *testing.T, f *acceptedFork) {
			writeTaskFile(t, filepath.Join(f.workspace, "versions.txt"), "something else\n")
			git(t, f.workspace, "commit", "-q", "-a", "--amend", "-m", "Another change\n\n"+CoopTaskTrailer+": "+f.id)
		},
		"HEAD moved after the receipt": func(t *testing.T, f *acceptedFork) {
			f.commit(t, "later.txt", "later\n", "A later commit with no task")
		},
		// The host's record ends at HEAD, as after a later attempt of the same run, but HEAD binds the
		// task a second time.
		"two bindings": func(t *testing.T, f *acceptedFork) {
			second := f.commit(t, "more.txt", "more\n", "More of it\n\n"+CoopTaskTrailer+": "+f.id)
			if err := CheckpointPendingReviewEnd(f.plan, second, nil); err != nil {
				t.Fatal(err)
			}
		},
		// A reviewer that may write the repository amended the accepted commit, keeping its trailer.
		// The host pins the review's end to the HEAD that box left, also when it then refuses the
		// rewrite, so the end names a commit the host never accepted.
		"an amended commit the review's end names": func(t *testing.T, f *acceptedFork) {
			writeTaskFile(t, filepath.Join(f.workspace, "versions.txt"), "something else\n")
			git(t, f.workspace, "commit", "-q", "-a", "--amend", "--no-edit")
			if err := CheckpointPendingReviewEnd(f.plan, f.head(), nil); err != nil {
				t.Fatal(err)
			}
		},
		// The same with only the message rewritten: the checkout is the accepted one, the commit is not.
		"a reworded commit the review's end names": func(t *testing.T, f *acceptedFork) {
			git(t, f.workspace, "commit", "-q", "--amend", "-m", "Something else entirely\n\n"+CoopTaskTrailer+": "+f.id)
			if err := CheckpointPendingReviewEnd(f.plan, f.head(), nil); err != nil {
				t.Fatal(err)
			}
		},
		// The same, with the task's own commit kept as it was and the commit below it changed: the
		// checkout is no longer the one the host accepted.
		"its commit replayed on another base": func(t *testing.T, f *acceptedFork) {
			git(t, f.workspace, "reset", "-q", "--hard", "HEAD~1")
			f.commit(t, "planted.txt", "planted\n", "A commit put below the task's")
			git(t, f.workspace, "cherry-pick", f.accepted)
			if err := CheckpointPendingReviewEnd(f.plan, f.head(), nil); err != nil {
				t.Fatal(err)
			}
		},
		// The same, with the task's one binding below a commit of other work.
		"its commit below HEAD": func(t *testing.T, f *acceptedFork) {
			later := f.commit(t, "later.txt", "later\n", "A later commit with no task")
			if err := CheckpointPendingReviewEnd(f.plan, later, nil); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachRestore(t, func(t *testing.T, restore func(*acceptedFork)) {
				f := newAcceptedFork(t)
				change(t, f)
				restore(f)
				if record := f.granted(t); record != nil {
					t.Fatalf("the restore granted authority %+v", *record)
				}
			})
		})
	}
	// With no authority the foreign commit closes nothing at the unchanged HEAD, as before.
	f := newAcceptedFork(t)
	writeTaskFile(t, filepath.Join(f.workspace, "versions.txt"), "something else\n")
	git(t, f.workspace, "commit", "-q", "-a", "--amend", "-m", "Another change\n\n"+CoopTaskTrailer+": "+f.id)
	f.prepare(t)
	f.refusedAtHead(t, "a foreign commit at HEAD")
}

// What the box can write proves nothing. A folder it moved to done by hand, with notes claiming the
// host accepted it and was interrupted, has no receipt and no pending review, so the restore grants
// nothing; nor does a receipt the pending review does not name.
func TestInterruptedForkCompletionIgnoresWhatTheBoxWrote(t *testing.T) {
	claim := func(t *testing.T, dir string) {
		t.Helper()
		writeTaskFile(t, filepath.Join(dir, "state.md"), "# State\n\n**Status:** in progress — completion signoff interrupted\n"+
			"**Done so far:** co:op accepted this task's commit and was interrupted before handing it back\n"+
			"**Next action:** call tasks_complete without outcome and with no new commit\n**Traps:** —\n")
		writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n\n- co:op accepted this task's commit and was interrupted before handing it back\n")
	}
	for name, check := range map[string]func(t *testing.T, restore func(*acceptedFork)){
		"no host acceptance": func(t *testing.T, restore func(*acceptedFork)) {
			f := newAcceptedFork(t)
			// Undo the host's acceptance, leaving only what a box could have produced: the commit, a
			// folder in done, and the claim.
			if err := removePendingReviewRecord(f.queue, f.id); err != nil {
				t.Fatal(err)
			}
			if err := clearTaskCompletionReceipt(f.queue, f.id); err != nil {
				t.Fatal(err)
			}
			claim(t, f.task(t).Dir)
			restore(f)
			f.refusedAtHead(t, "a completion the host never accepted")
		},
		"a receipt the review does not name": func(t *testing.T, restore func(*acceptedFork)) {
			f := newAcceptedFork(t)
			// A later host action replaced the receipt: the pending review is for another completion.
			authority, err := lockLeaseAuthorityExclusive(f.queue, f.id, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeLeaseCompletionReceipt(authority, f.task(t).Dir); err != nil {
				t.Fatal(err)
			}
			if err := unlockLeaseFile(authority); err != nil {
				t.Fatal(err)
			}
			claim(t, f.task(t).Dir)
			restore(f)
			if record := f.granted(t); record != nil {
				t.Fatalf("the restore granted authority %+v", *record)
			}
		},
		"a review still being published": func(t *testing.T, restore func(*acceptedFork)) {
			f := newAcceptedFork(t)
			// The loop stopped between the receipt and the record's activation: the load at the next
			// loop start settles that, and the restore does not decide it first.
			review, ok, err := readPendingReviewRecord(f.queue, f.id)
			if err != nil || !ok {
				t.Fatalf("read the pending review: ok=%v err=%v", ok, err)
			}
			review.Prepared = true
			if err := writePendingReviewRecord(f.queue, review); err != nil {
				t.Fatal(err)
			}
			restore(f)
			if record := f.granted(t); record != nil {
				t.Fatalf("the restore granted authority %+v", *record)
			}
		},
		"a review whose range is open": func(t *testing.T, restore func(*acceptedFork)) {
			f := newAcceptedFork(t)
			// A writable reviewer was running: the host no longer knows where the accepted work ends.
			if _, err := OpenPendingReviewRange(f.plan); err != nil {
				t.Fatal(err)
			}
			restore(f)
			if record := f.granted(t); record != nil {
				t.Fatalf("the restore granted authority %+v", *record)
			}
		},
	} {
		t.Run(name, func(t *testing.T) { eachRestore(t, check) })
	}
}

// The host's records must describe this completion and nothing else. Each case changes one of them
// and leaves Git and the task folder as the host accepted them.
func TestInterruptedForkCompletionGrantsNothingForAnotherRecord(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *acceptedFork, review *PendingReviewRecord){
		"a review already reopened": func(t *testing.T, f *acceptedFork, review *PendingReviewRecord) {
			review.Phase = PendingReviewReopened
		},
		"a review of an accepted repair": func(t *testing.T, f *acceptedFork, review *PendingReviewRecord) {
			repair := review.Accepted.Subject
			repair.ChangeTree = strings.Repeat("c", 40)
			review.TaggedRepair = &AcceptedTaskRepair{Subject: review.Accepted.Subject, Repair: repair}
		},
		"a review of another task instance": func(t *testing.T, f *acceptedFork, review *PendingReviewRecord) {
			review.Task.Ref.TaskID = strings.Repeat("d", len(review.Task.Ref.TaskID))
		},
		"a review recorded for another workspace": func(t *testing.T, f *acceptedFork, review *PendingReviewRecord) {
			review.Plan.Workspace = filepath.Join(filepath.Dir(review.Plan.Workspace), "another")
		},
		"a completion accepted at no commit of the task's": func(t *testing.T, f *acceptedFork, review *PendingReviewRecord) {
			review.Accepted = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachRestore(t, func(t *testing.T, restore func(*acceptedFork)) {
				f := newAcceptedFork(t)
				review, ok, err := readPendingReviewRecord(f.queue, f.id)
				if err != nil || !ok || review.Accepted == nil {
					t.Fatalf("read the pending review: %+v, ok=%v err=%v", review, ok, err)
				}
				change(t, f, &review)
				if err := writePendingReviewRecord(f.queue, review); err != nil {
					t.Fatal(err)
				}
				restore(f)
				if record := f.granted(t); record != nil {
					t.Fatalf("the restore granted authority %+v", *record)
				}
			})
		})
	}
	// Authority already recorded for the task, a review's here, is left exactly as it was.
	t.Run("an existing reopen record", func(t *testing.T) {
		eachRestore(t, func(t *testing.T, restore func(*acceptedFork)) {
			f := newAcceptedFork(t)
			existing, err := CaptureAuditReopen(f.workspace, f.id)
			if err != nil {
				t.Fatal(err)
			}
			existing.Finding = "the parser accepts an empty version"
			if err := WriteAuditReopenRecord(f.queue, existing); err != nil {
				t.Fatal(err)
			}
			restore(f)
			if record := f.granted(t); record == nil || record.Interrupted || !AuditReopenRecordsEqual(*record, existing) {
				t.Fatalf("the restore left authority %+v, want the existing record %+v untouched", record, existing)
			}
		})
	})
}

// A review's audit takes a task back when its archived folder changed while the review ran: a note
// the host appended to its log is enough. That restore removes the receipt first, so until
// 2026-12-14 it could vouch for nothing, and a fork's worker was left to rewrite the commit the host
// had accepted. Now the audit keeps the nonce of the receipt it removed, and the restore grants the
// same authority on the same proof.
func TestChangedReviewArchiveKeepsItsAcceptedCommitClosable(t *testing.T) {
	f := newAcceptedFork(t)
	err := f.reviewSeesArchiveChange(t)
	for _, want := range []string{"co:op had accepted each task's commit, which is still HEAD", "run the loop again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the review's error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "coop tasks done") {
		t.Errorf("the review's error sends a person to close a task the loop closes: %v", err)
	}
	record := f.granted(t)
	if record == nil || !record.Interrupted || !auditReopenRecordActive(*record) || record.BaselineHead != f.accepted ||
		record.ReviewedHead != "" || len(record.History) != 0 || record.Finding != "" {
		t.Fatalf("the restore left authority %+v, want the accepted commit %s alone", record, f.accepted)
	}
	if HasCompletionReceipt(f.queue, f.task(t)) {
		t.Fatal("the restored task kept its completion receipt")
	}
	dir := f.task(t).Dir
	for name, wants := range map[string][]string{
		"log.md": {"archive changed during the review", "fails closed", "No reviewer reported a problem",
			"co:op had accepted its commit " + shortCommit(f.accepted) + ", which is still HEAD", "with no new commit"},
		"state.md": {"archive changed during the review", "with no new commit", "never amends that commit"},
	} {
		body, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, want := range wants {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s lacks %q:\n%s", name, want, body)
			}
		}
		if strings.Contains(string(body), "coop tasks done") {
			t.Errorf("%s sends a person to close the task:\n%s", name, body)
		}
	}

	// The failed run restores and hands back its copy, and the next run closes over the accepted commit.
	if err := RestoreFailedForkProjection(f.repo, f.root, f.id, f.owner); err != nil {
		t.Fatalf("restore after the failed run = %v", err)
	}
	if _, err := AcceptForkProjection(f.repo, f.root, f.id, f.owner); err != nil {
		t.Fatalf("hand back the restored task = %v", err)
	}
	f.prepare(t)
	cohort := f.loopStart(t)
	if len(cohort.Dropped) != 0 || len(cohort.Subjects) != 1 || cohort.Subjects[0].Phase != PendingReviewReopened {
		t.Fatalf("loop start: dropped %v, subjects %+v; want the one review kept as reopened", cohort.Dropped, cohort.Subjects)
	}
	lease := f.lease(t)
	if lease.Reopen == nil || !lease.Reopen.Interrupted {
		t.Fatalf("the next lease carries %+v, want the interrupted-completion authority", lease.Reopen)
	}
	if err := ValidateLeasedAuditReopen(f.workspace, f.accepted, f.id, lease.Reopen); err != nil {
		t.Fatalf("the next attempt cannot start: %v", err)
	}
	if missing, _ := CompletionUnbindableTasks(f.workspace, f.accepted, f.accepted, []string{f.id}, lease.Reopen, nil); len(missing) != 0 {
		t.Fatalf("a close with no new commit was refused: %v", missing)
	}
	f.close(t, lease, true)
	if head := f.head(); head != f.accepted {
		t.Fatalf("HEAD is %s after the re-close, want the accepted commit %s unchanged", head, f.accepted)
	}
	if f.granted(t) != nil {
		t.Fatal("the accepted re-close left its authority behind")
	}
}

// The proof is the receipt the audit itself removed, and nothing else stands in for it.
func TestChangedReviewArchiveGrantsNothingWithoutTheReceiptItRemoved(t *testing.T) {
	// A review that carries no cohort plan does not know which checkout the commit is in.
	t.Run("a review with no plan", func(t *testing.T) {
		f := newAcceptedFork(t)
		windows, err := BeginReviewCompletionWindows([]string{f.queue}, []string{f.id})
		if err != nil {
			t.Fatal(err)
		}
		windows.QueueSealed()
		if err := AppendTaskLogStrict(f.task(t).Dir, "host gate: make check passed"); err != nil {
			t.Fatal(err)
		}
		_, err = windows.FinishReview()
		if err == nil || !strings.Contains(err.Error(), "coop tasks done") {
			t.Fatalf("the review = %v, want the archive change reported for a person to close", err)
		}
		f.refusedAtHead(t, "a review with no plan")
	})
	// The receipt was gone before the review began, so the audit removed none: the pending review
	// still names it, and that record alone proves nothing.
	t.Run("a receipt removed before the review", func(t *testing.T) {
		f := newAcceptedFork(t)
		if err := clearTaskCompletionReceipt(f.queue, f.id); err != nil {
			t.Fatal(err)
		}
		f.reviewSeesArchiveChange(t)
		f.refusedAtHead(t, "a receipt removed before the review")
	})
	// Something was written to the authority file after the audit removed the receipt: it may be
	// another completion's.
	t.Run("an authority file written since", func(t *testing.T) {
		f := newAcceptedFork(t)
		authority, err := lockLeaseAuthorityExclusive(f.queue, f.id, false)
		if err != nil {
			t.Fatal(err)
		}
		defer unlockLeaseFile(authority)
		receipt, ok := readLeaseCompletionReceipt(authority, f.task(t).Dir)
		if !ok {
			t.Fatal("the accepted completion has no receipt")
		}
		if err := writeLeaseCompletionReceipt(authority, t.TempDir()); err != nil { // another folder's
			t.Fatal(err)
		}
		if record, granted := changedArchiveCompletionReopen(f.workspace, f.queue, f.id, receipt.Nonce, authority); granted {
			t.Fatalf("authority %+v was granted over a written authority file", record)
		}
		if err := clearLeaseCompletionReceipt(authority); err != nil {
			t.Fatal(err)
		}
		if _, granted := changedArchiveCompletionReopen(f.workspace, f.queue, f.id, "", authority); granted {
			t.Fatal("authority was granted with no removed receipt")
		}
		if _, granted := changedArchiveCompletionReopen(f.workspace, f.queue, f.id, receipt.Nonce, authority); !granted {
			t.Fatal("the removed receipt over an empty authority file granted nothing: the refusals above prove nothing")
		}
	})
}

// eachRestore runs check once for each way the host takes back a completion it accepted: the fork's
// next run, and a review whose audit saw the archived folder change. Both grant on the same proof.
func eachRestore(t *testing.T, check func(t *testing.T, restore func(*acceptedFork))) {
	t.Helper()
	t.Run("the next run's restore", func(t *testing.T) { check(t, func(f *acceptedFork) { f.prepare(t) }) })
	t.Run("a review that saw the archive change", func(t *testing.T) {
		check(t, func(f *acceptedFork) { f.reviewSeesArchiveChange(t) })
	})
}

// reviewSeesArchiveChange is a final review of the fork's task during which the host appends a note
// to the archived task's log. The review's audit takes the task back, and its error is returned.
func (f *acceptedFork) reviewSeesArchiveChange(t *testing.T) error {
	t.Helper()
	windows, err := BeginReviewCompletionWindowsWithPending([]string{f.queue}, []string{f.id}, f.plan)
	if err != nil {
		t.Fatal(err)
	}
	windows.QueueSealed()
	if err := AppendTaskLogStrict(f.task(t).Dir, "host gate: make check passed"); err != nil {
		t.Fatal(err)
	}
	_, err = windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), "the archive changed during the review") {
		t.Fatalf("the review = %v, want the archive change reported", err)
	}
	if got := f.task(t); got.State != StateInProgress {
		t.Fatalf("the fork's copy is %s after the review's restore, want in progress", got.State)
	}
	return err
}

// An interruption does not reset the count of a repeated finding. The interrupted review was judging
// a re-close that answered a finding with no commit; the next unchanged re-close is that same answer,
// so the reviewer repeating the finding still reaches a person.
func TestInterruptedForkCompletionKeepsARepeatedFinding(t *testing.T) {
	const finding = "the parser accepts an empty version"
	f := newAcceptedFork(t)
	audit, pending, err := PrepareReviewReopen(f.workspace, f.queue, f.id, finding)
	if err != nil || pending == nil {
		t.Fatalf("review reopen = %+v, %v", audit, err)
	}
	if err := MoveTrustedTasksFromDoneWith([]TrustedTaskMove{{
		Root: f.queue, Task: f.task(t), NewState: StateInProgress, Reopen: &audit, PendingReview: pending,
	}}); err != nil {
		t.Fatal(err)
	}
	f.loopStart(t)
	f.close(t, f.lease(t), true) // the worker answers the finding with no commit
	review, ok, err := readPendingReviewRecord(f.queue, f.id)
	if err != nil || !ok || !review.ReclosedWithoutCommit || review.Finding != finding {
		t.Fatalf("the unchanged re-close left review %+v, ok=%v err=%v", review, ok, err)
	}

	f.prepare(t) // and that review is interrupted
	record := f.granted(t)
	if record == nil || !record.Interrupted || record.Finding != finding {
		t.Fatalf("the restore left authority %+v, want it to carry the finding the re-close answered", record)
	}
	f.loopStart(t)
	f.close(t, f.lease(t), true)
	repeated, _, err := PrepareReviewReopen(f.workspace, f.queue, f.id, finding)
	if err != nil || repeated.DisputedReceipt == "" {
		t.Fatalf("the repeated finding = %+v, %v; want it disputed for a person", repeated, err)
	}
}

// stuckFork is a fork whose run ended after Coop accepted its task's commit, before 7149ad404: the
// pending review records no accepted commit, so the restore left the fork's copy in progress with
// no authority. It returns the review as the host recorded it, accepted commit included.
func stuckFork(t *testing.T) (*acceptedFork, PendingReviewRecord) {
	t.Helper()
	f := newAcceptedFork(t)
	review, ok, err := readPendingReviewRecord(f.queue, f.id)
	if err != nil || !ok || review.Accepted == nil {
		t.Fatalf("read the pending review: %+v, ok=%v err=%v", review, ok, err)
	}
	stuck := review
	stuck.Accepted = nil
	if err := writePendingReviewRecord(f.queue, stuck); err != nil {
		t.Fatal(err)
	}
	f.prepare(t)
	if record := f.granted(t); record != nil {
		t.Fatalf("the restore granted authority %+v to a review with no accepted commit", *record)
	}
	return f, review
}

// unblock is a person's coop tasks unblock of the task in the project, at a terminal or not.
func (f *acceptedFork) unblock(t *testing.T, terminal bool, args ...string) (int, error) {
	t.Helper()
	old := stdinIsTerminal
	stdinIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { stdinIsTerminal = old })
	return tasksFolderUnblock(f.repo, f.root, append([]string{f.id}, args...))
}

// Owner decision, 2026-12-14: a fork task stuck on its own accepted commit before the recovery fix
// has no record Coop could vouch from, so a person at a terminal vouches for the commit at the
// fork's HEAD with coop tasks unblock. The fork's copy gets the record the restore writes, and the
// next worker closes over that commit with no new one and goes to the final review.
func TestUnblockAcceptsAForkTasksStuckCommit(t *testing.T) {
	f, _ := stuckFork(t)
	if code, err := f.unblock(t, true); code != 0 || err != nil {
		t.Fatalf("unblock = %d, %v", code, err)
	}
	record := f.granted(t)
	if record == nil || !record.Interrupted || !auditReopenRecordActive(*record) || record.BaselineHead != f.accepted ||
		record.ReviewedHead != "" || len(record.History) != 0 {
		t.Fatalf("unblock left authority %+v, want the commit %s alone", record, f.accepted)
	}
	if code, err := f.unblock(t, true); code != 1 || err == nil || !strings.Contains(err.Error(), "already reopened") {
		t.Fatalf("a second unblock = %d, %v; want it refused", code, err)
	}
	f.prepare(t)
	f.loopStart(t)
	lease := f.lease(t)
	if lease.Reopen == nil || !lease.Reopen.Interrupted {
		t.Fatalf("the next lease carries %+v, want the interrupted-completion authority", lease.Reopen)
	}
	if missing, _ := CompletionUnbindableTasks(f.workspace, f.accepted, f.accepted, []string{f.id}, lease.Reopen, nil); len(missing) != 0 {
		t.Fatalf("a close with no new commit was refused: %v", missing)
	}
	f.close(t, lease, true)
	review, ok, err := readPendingReviewRecord(f.queue, f.id)
	if err != nil || !ok || review.Phase != PendingReviewSignoff || review.EndHead != f.accepted {
		t.Fatalf("the re-close left review %+v, ok=%v err=%v; want it awaiting signoff at %s", review, ok, err, f.accepted)
	}
	if f.granted(t) != nil {
		t.Fatal("the re-close left its authority behind")
	}
}

// Only a person at a terminal accepts the commit, only the commit this task made at HEAD, and only
// while nothing else holds authority over the task. Each refusal writes nothing.
func TestUnblockRefusesToAcceptAForkCommitItCannotVouchFor(t *testing.T) {
	for name, c := range map[string]struct {
		terminal bool
		args     []string
		change   func(t *testing.T, f *acceptedFork, accepted PendingReviewRecord)
		want     string
	}{
		"no terminal": {false, nil, nil, "needs a person at a terminal"},
		"an answer":   {true, []string{"accept this commit"}, nil, "takes no answer"},
		"HEAD carries another task's trailer": {true, nil, func(t *testing.T, f *acceptedFork, _ PendingReviewRecord) {
			f.commit(t, "other.txt", "other\n", "Other work\n\n"+CoopTaskTrailer+": another-task")
		}, "is not the one commit carrying"},
		"HEAD is a commit the task did not make": {true, nil, func(t *testing.T, f *acceptedFork, _ PendingReviewRecord) {
			f.commit(t, "other.txt", "other\n", "Untagged work")
		}, "is not the one commit carrying"},
		"HEAD was there when the fork took the task": {true, nil, func(t *testing.T, f *acceptedFork, _ PendingReviewRecord) {
			record, ok, err := ReadTaskOwnerRecord(f.root, f.id)
			if err != nil || !ok || record.Fork == nil {
				t.Fatalf("read the owner record: %+v, %v, %v", record, ok, err)
			}
			record.Fork.BaselineHead = f.accepted
			writeOwnerRecordForTest(t, f.root, record)
		}, "already there when the fork took the task"},
		"an accepted completion": {true, nil, func(t *testing.T, f *acceptedFork, accepted PendingReviewRecord) {
			if err := writePendingReviewRecord(f.queue, accepted); err != nil {
				t.Fatal(err)
			}
		}, "co:op recorded the commit it accepted"},
		"a reopen record": {true, nil, func(t *testing.T, f *acceptedFork, _ PendingReviewRecord) {
			existing, err := CaptureAuditReopen(f.workspace, f.id)
			if err != nil {
				t.Fatal(err)
			}
			existing.Finding = "the parser accepts an empty version"
			if err := WriteAuditReopenRecord(f.queue, existing); err != nil {
				t.Fatal(err)
			}
		}, "already reopened"},
	} {
		t.Run(name, func(t *testing.T) {
			f, accepted := stuckFork(t)
			if c.change != nil {
				c.change(t, f, accepted)
			}
			before := f.granted(t)
			code, err := f.unblock(t, c.terminal, c.args...)
			if code == 0 || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("unblock = %d, %v; want a refusal saying %q", code, err, c.want)
			}
			if after := f.granted(t); (before == nil) != (after == nil) || (after != nil && !AuditReopenRecordsEqual(*before, *after)) {
				t.Fatalf("the refusal changed the authority from %+v to %+v", before, after)
			}
		})
	}
	t.Run("a lease", func(t *testing.T) {
		f, _ := stuckFork(t)
		lease := f.lease(t)
		defer lease.Release()
		if code, err := f.unblock(t, true); code != 1 || err == nil || !strings.Contains(err.Error(), "A worker holds") {
			t.Fatalf("unblock under a lease = %d, %v; want it refused", code, err)
		}
		if f.granted(t) != nil {
			t.Fatal("unblock under a lease granted authority")
		}
	})
	// A box has no coop command and its shell no terminal ("no terminal" above); its task tools are
	// the way it unblocks, and they grant nothing on either copy of the task.
	t.Run("the box's task tools", func(t *testing.T) {
		f, _ := stuckFork(t)
		for _, root := range []string{f.queue, f.root} {
			item, ok := mustCurrentTask(t, root, f.id)
			if !ok {
				t.Fatalf("no task in %s", root)
			}
			if _, err := UnblockSessionTask(root, item, selfActor(t, "claude"), 0, "Accept the commit."); err == nil {
				t.Fatalf("the box's tasks_unblock on %s succeeded", root)
			}
		}
		if f.granted(t) != nil {
			t.Fatal("the box's task tools granted authority")
		}
	})
}

func ReconcileInterruptedCompletions(hosts []string) error {
	return RecoverInterruptedCompletions(hosts, nil)
}
