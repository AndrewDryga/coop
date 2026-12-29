package tasks

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestAggregateDuplicateTaskIDs(t *testing.T) {
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	writeTaskFile(t, filepath.Join(first, StateTodo, "actionable", "task.md"), "# actionable\n")
	writeTaskFile(t, filepath.Join(second, StateDone, "actionable", "task.md"), "# actionable archive\n")
	for _, root := range []string{first, second} {
		writeTaskFile(t, filepath.Join(root, StateBlocked, "blocked", "task.md"), "# blocked\n")
		writeTaskFile(t, filepath.Join(root, StateBlocked, "blocked", "decision.md"), "# decision\n")
		writeTaskFile(t, filepath.Join(root, StateDone, "archived", "task.md"), "# archived\n")
	}
	hosts := []string{first, second}
	if got, want := mustAggregateDuplicateTaskIDs(t, hosts), []string{"actionable", "archived", "blocked"}; !slices.Equal(got, want) {
		t.Fatalf("aggregate duplicate ids = %v, want %v", got, want)
	}
	if got, want := mustNonArchivedDuplicateTaskIDs(t, hosts), []string{"actionable", "blocked"}; !slices.Equal(got, want) {
		t.Fatalf("non-archived duplicate ids = %v, want %v", got, want)
	}
}

func TestCompletionWindowAndRestoreRespectForeignLease(t *testing.T) {
	root := t.TempDir()
	old := taskWithCompletedChecklist(t, root, StateDone, "old")
	assigned := taskWithCompletedChecklist(t, root, StateInProgress, "assigned")
	rogue := taskWithCompletedChecklist(t, root, StateInProgress, "rogue")
	spoofed := taskWithCompletedChecklist(t, root, StateInProgress, "spoofed")
	foreign := taskWithCompletedChecklist(t, root, StateInProgress, "foreign")
	finalized := taskWithCompletedChecklist(t, root, StateInProgress, "finalized")
	foreignLease, _, err := TryTaskLease(root, foreign, testLeaseOwner())
	if err != nil || foreignLease == nil {
		t.Fatalf("foreign lease = %v, %v", foreignLease, err)
	}
	t.Cleanup(func() { _ = foreignLease.Release() })
	finalizedLease, _, err := TryTaskLease(root, finalized, testLeaseOwner())
	if err != nil || finalizedLease == nil {
		t.Fatalf("finalized lease = %v, %v", finalizedLease, err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.Close() })
	for _, task := range []Item{assigned, rogue, spoofed, foreign, finalized} {
		if err := MoveTaskDir(root, task, StateDone); err != nil {
			t.Fatal(err)
		}
	}
	if err := normalizeCompletedTaskState(spoofed.ID, filepath.Join(root, StateDone, spoofed.ID)); err != nil {
		t.Fatal(err)
	}
	finalizedDir := filepath.Join(root, StateDone, finalized.ID)
	if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: Item{ID: finalized.ID, Dir: finalizedDir, State: StateDone}}); err != nil {
		t.Fatal(err)
	}
	if err := finalizedLease.MarkCompleted(finalizedDir); err != nil {
		t.Fatal(err)
	}
	if err := finalizedLease.Release(); err != nil {
		t.Fatal(err)
	}
	completed, err := windows.candidates()
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]string, len(completed))
	for i := range completed {
		gotIDs[i] = completed[i].Item.ID
	}
	if want := []string{"assigned", "finalized", "foreign", "rogue", "spoofed"}; !slices.Equal(gotIDs, want) {
		t.Fatalf("window completions = %v, want %v", gotIDs, want)
	}
	rejected, err := rejectUnownedCompletions(completed, QueuedTask{Root: root, Item: assigned}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rejected, []string{"rogue", "spoofed"}) {
		t.Fatalf("rejected unowned completions = %v, want rogue and spoofed", rejected)
	}
	if !pathExists(filepath.Join(root, StateDone, assigned.ID)) {
		t.Fatal("unowned scan touched this controller's assigned completion")
	}
	if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) || pathExists(filepath.Join(root, StateDone, rogue.ID)) {
		t.Error("unowned completion was not restored")
	}
	if !pathExists(filepath.Join(root, StateInProgress, spoofed.ID)) || pathExists(filepath.Join(root, StateDone, spoofed.ID)) {
		t.Error("provider-writable finalized state bypassed unowned completion rejection")
	}
	if !pathExists(filepath.Join(root, StateDone, foreign.ID)) {
		t.Fatal("restore stole a completion from its foreign lease owner")
	}
	if !pathExists(filepath.Join(root, StateDone, finalized.ID)) {
		t.Fatal("restore stole an already-finalized completion from another controller")
	}
	if !pathExists(filepath.Join(root, StateDone, old.ID)) {
		t.Fatal("restore touched a task that was already done before the iteration")
	}
}

func TestCompletionWindowDoesNotRedetectDuplicateArchives(t *testing.T) {
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	for _, root := range []string{first, second} {
		writeTaskFile(t, filepath.Join(root, StateDone, "same-id", "task.md"), "# archive\n")
	}
	hosts := []string{first, second}
	windows, err := BeginCompletionWindows(hosts)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.Close()
	if completed, err := windows.candidates(); err != nil || len(completed) != 0 {
		t.Fatalf("duplicate archives redetected as new = %#v, %v", completed, err)
	}
}

func TestCompletionWindowDetectsNewArchiveAndReceiptClearedSamePath(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "archived")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer windows.Close()

	rogue := taskWithCompletedChecklist(t, root, StateInProgress, "rogue-in-window")
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	if err := clearTaskCompletionReceipt(root, archived.ID); err != nil {
		t.Fatal(err)
	}
	returned := Item{ID: archived.ID, Dir: filepath.Join(root, StateInProgress, archived.ID), State: StateInProgress}
	if err := MoveTaskDir(root, returned, StateDone); err != nil {
		t.Fatal(err)
	}
	candidates, err := windows.candidates()
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 {
		t.Fatalf("completion window candidates = %#v, want two", candidates)
	}
	got := []string{candidates[0].Item.ID, candidates[1].Item.ID}
	slices.Sort(got)
	if want := []string{archived.ID, rogue.ID}; !slices.Equal(got, want) {
		t.Fatalf("completion window candidates = %v, want %v", got, want)
	}
}

func TestCompletionWindowDetectsReplacedArchiveAtSamePath(t *testing.T) {
	root := t.TempDir()
	archived := taskForLease(t, root, StateDone, "replaced-archive")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer windows.Close()

	displaced := filepath.Join(root, "displaced-archive")
	if err := os.Rename(archived.Dir, displaced); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(archived.Dir, "task.md"), "# replacement\n")
	candidates, err := windows.candidates()
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].Item.ID != archived.ID {
		t.Fatalf("replacement candidates = %#v, want %s", candidates, archived.ID)
	}
}

func TestReviewCompletionWindowDetectsNewReceiptGeneration(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "recompleted-during-review")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	before, ok := taskCompletionReceipt(root, archived)
	if !ok {
		t.Fatal("trusted completion did not record its first receipt")
	}
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}

	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := CompleteTrustedTask("", root, reopened); err != nil {
		t.Fatal(err)
	}
	recompleted, _ := mustCurrentTask(t, root, archived.ID)
	after, ok := taskCompletionReceipt(root, recompleted)
	if !ok || after.Nonce == before.Nonce {
		t.Fatalf("completion generation was not refreshed: before=%q after=%q", before.Nonce, after.Nonce)
	}
	if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("review completion audit = %v, want changed generation failure", err)
	}
	if !pathExists(recompleted.Dir) {
		t.Fatal("review audit restored a completion carrying valid host evidence")
	}
}

func TestReviewCompletionWindowRejectsRawSameInodeOutAndBack(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "raw-review-recompletion")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}

	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := MoveTaskDir(root, reopened, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("raw out-and-back review audit = %v, want changed generation failure", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) || pathExists(filepath.Join(root, StateDone, archived.ID)) {
		t.Fatal("raw same-inode review completion was not restored")
	}
}

func TestWorkCompletionWindowRejectsRawSameInodeOutAndBack(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "raw-work-recompletion")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}

	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := MoveTaskDir(root, reopened, StateDone); err != nil {
		t.Fatal(err)
	}
	_, rejected, err := windows.AuditDoneCandidates(QueuedTask{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rejected, []string{archived.ID}) {
		t.Fatalf("work audit rejected %v, want %s", rejected, archived.ID)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) || pathExists(filepath.Join(root, StateDone, archived.ID)) {
		t.Fatal("raw same-inode work completion was not restored")
	}
	if err := windows.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkCompletionWindowWaitsToInvalidateStaleReceipt(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "contended-work-recompletion")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := MoveTaskDir(root, reopened, StateDone); err != nil {
		t.Fatal(err)
	}
	authority, err := OpenLeaseAuthority(root, archived.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	type auditResult struct {
		rejected []string
		err      error
	}
	done := make(chan auditResult, 1)
	go func() {
		_, rejected, err := windows.AuditDoneCandidates(QueuedTask{})
		done <- auditResult{rejected: rejected, err: err}
	}()
	select {
	case result := <-done:
		t.Fatalf("work audit returned while stale-receipt reader held its lock: %+v", result)
	case <-time.After(30 * time.Millisecond):
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	result := <-done
	if result.err != nil || !slices.Equal(result.rejected, []string{archived.ID}) {
		t.Fatalf("contended work audit = rejected %v err %v", result.rejected, result.err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("contended stale receipt let a raw completion remain done")
	}
	if err := windows.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkCompletionWindowRejectsArchivedTaskDeparture(t *testing.T) {
	root := t.TempDir()
	archived := taskForLease(t, root, StateDone, "raw-work-reopen")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("work departure audit = %v, want ownership failure", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("work departure audit lost the reopened task")
	}
}

func TestWorkCompletionWindowAcceptsHostReceiptedForeignArchivedDeparture(t *testing.T) {
	root := t.TempDir()
	assigned := taskWithCompletedChecklist(t, root, StateInProgress, "work-subject")
	archived := taskWithCompletedChecklist(t, root, StateDone, "host-reopened-archive")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	if departed, err := windows.Departures(); err != nil || len(departed) != 0 {
		t.Fatalf("host-receipted foreign departure = %v, %v", departed, err)
	}
	if err := windows.rejectAndClose(QueuedTask{Root: root, Item: assigned}); err != nil {
		t.Fatalf("host-receipted foreign departure rejected: %v", err)
	}
}

// `coop tasks rm` of an archived task during a live window is host authority, not a task leaving the
// queue: the work and review windows both accept it. The same folder deleted from a box, with the
// host index untouched, still fails closed.
func TestLiveCompletionWindowHonorsAHostDeletion(t *testing.T) {
	for _, review := range []bool{false, true} {
		for _, host := range []bool{true, false} {
			root := t.TempDir()
			assigned := taskWithCompletedChecklist(t, root, StateInProgress, "work-subject")
			archived := taskWithCompletedChecklist(t, root, StateDone, "pruned-archive")
			var windows *CompletionWindowSet
			var err error
			if review {
				windows, err = BeginReviewCompletionWindows([]string{root}, []string{"other-subject"})
			} else {
				windows, err = BeginWorkCompletionWindows([]string{root}, assigned.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if host {
				if code, err := tasksFolderRemove(root, []string{archived.ID, "--yes"}); code != 0 || err != nil {
					t.Fatalf("rm = (%d, %v)", code, err)
				}
			} else if err := os.RemoveAll(archived.Dir); err != nil {
				t.Fatal(err)
			}
			if review {
				_, err = windows.FinishReview()
			} else {
				var departed []string
				departed, err = windows.Departures()
				if err == nil && len(departed) != 0 {
					t.Errorf("review=%v host=%v: departures = %v, want none", review, host, departed)
				}
				err = errors.Join(err, windows.Close())
			}
			left := err != nil && strings.Contains(err.Error(), "left the queue during this completion window")
			if host && err != nil {
				t.Errorf("review=%v: a host rm during the window failed it: %v", review, err)
			}
			if !host && !left {
				t.Errorf("review=%v: a box-side delete = %v, want the left-the-queue refusal", review, err)
			}
		}
	}
}

// TestWorkCompletionWindowBaselineDoneIDs pins BaselineDoneIDs' contract: every task already
// archived when the window's baseline is captured is named, and nothing else is — this is the
// host-side "already closed" authority surface internal/loop folds into unbindableTasks' touched set
// (.agent/kb/loop-range-rejects-outside-commits.md), so a forged Coop-Task trailer for an already-done
// task rejects even when that task's folder never moves during the iteration.
func TestWorkCompletionWindowBaselineDoneIDs(t *testing.T) {
	root := t.TempDir()
	assigned := taskForLease(t, root, StateInProgress, "work-subject")
	archived := taskForLease(t, root, StateDone, "already-archived")
	windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	ids := windows.BaselineDoneIDs()
	if !ids[archived.ID] {
		t.Fatalf("baselineDoneIDs = %v, want %q present", ids, archived.ID)
	}
	if ids[assigned.ID] {
		t.Fatalf("baselineDoneIDs = %v, the in-progress leased task must not appear", ids)
	}
	if len(ids) != 1 {
		t.Fatalf("baselineDoneIDs = %v, want exactly one id", ids)
	}
}

// A nil set's BaselineDoneIDs is empty, not a nil-pointer panic — every other CompletionWindowSet
// method (Departures, candidates, Close) is nil-safe the same way.
func TestNilCompletionWindowSetBaselineDoneIDs(t *testing.T) {
	var windows *CompletionWindowSet
	if ids := windows.BaselineDoneIDs(); len(ids) != 0 {
		t.Fatalf("nil windows baselineDoneIDs = %v, want empty", ids)
	}
}

func TestWorkCompletionWindowRejectsSubjectAndWrongDepartureRecord(t *testing.T) {
	t.Run("subject", func(t *testing.T) {
		root := t.TempDir()
		assigned := taskWithCompletedChecklist(t, root, StateDone, "work-subject-departure")
		if err := CompleteTrustedTask("", root, assigned); err != nil {
			t.Fatal(err)
		}
		assigned, _ = mustCurrentTask(t, root, assigned.ID)
		windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := moveTrustedTaskFromDone(root, assigned, StateInProgress); err != nil {
			t.Fatal(err)
		}
		if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), assigned.ID) {
			t.Fatalf("subject departure audit = %v, want rejection", err)
		}
	})
	t.Run("wrong nonce", func(t *testing.T) {
		root := t.TempDir()
		assigned := taskWithCompletedChecklist(t, root, StateInProgress, "work-subject-wrong-nonce")
		archived := taskWithCompletedChecklist(t, root, StateDone, "wrong-nonce-archive")
		if err := CompleteTrustedTask("", root, archived); err != nil {
			t.Fatal(err)
		}
		archived, _ = mustCurrentTask(t, root, archived.ID)
		windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
			t.Fatal(err)
		}
		if err := writeTrustedDoneDeparture(root, trustedDoneDeparture{
			Version: trustedDoneDepartureVersion, TaskID: archived.ID, Nonces: []string{strings.Repeat("0", 32)},
		}); err != nil {
			t.Fatal(err)
		}
		if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), archived.ID) {
			t.Fatalf("wrong departure record audit = %v, want rejection", err)
		}
	})
}

func TestWorkCompletionWindowReplayAcceptsHostReceiptedForeignDeparture(t *testing.T) {
	root := t.TempDir()
	assigned := taskWithCompletedChecklist(t, root, StateInProgress, "replay-work-subject")
	archived := taskWithCompletedChecklist(t, root, StateDone, "replay-host-reopened")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("replay host departure: %v", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("replay retained a settled work window")
	}
}

func TestReviewCompletionWindowRejectsInPlaceArchiveMutation(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "mutated-review-archive")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(archived.Dir, "state.md")
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	state[0] = '!'
	if err := os.WriteFile(statePath, state, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("in-place archive mutation audit = %v, want changed generation failure", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("in-place review mutation was not restored for inspection")
	}
}

// The 2026-11-05 emisar incident: the supervisor appended gate evidence to an archived subject's
// log.md while the final review ran. The audit says the archive changed and names the folder, and
// the task's log says the same. A task moved to done beside it is named as a move from outside the
// loop, since the review box cannot move one, and is not called unleased.
func TestReviewCompletionWindowNamesAnArchiveThatChangedDuringTheReview(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "evidence-added-during-review")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	rogue := taskWithCompletedChecklist(t, root, StateInProgress, "rogue-during-review")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}
	windows.QueueSealed() // writes: tasks: the review box could not move the rogue task
	if err := AppendTaskLogStrict(archived.Dir, "host gate: make check passed"); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	_, err = windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), "the archive changed during the review: task folder(s) /") ||
		!strings.Contains(err.Error(), string(filepath.Separator)+filepath.Join(StateDone, archived.ID)+" changed after it started") {
		t.Fatalf("archive change audit = %v, want the changed folder named", err)
	}
	for _, blame := range []string{"unleased task(s) " + archived.ID, "lifecycle changed for " + archived.ID, "completion set changed for " + archived.ID, rogue.ID} {
		if strings.Contains(err.Error(), blame) {
			t.Errorf("archive change audit reports %q: %v", blame, err)
		}
	}
	if moved := windows.MovedOutside(); !slices.Equal(moved, []string{rogue.ID}) {
		t.Errorf("tasks moved outside the loop = %v, want [%s]", moved, rogue.ID)
	}
	logs := map[string]string{
		archived.ID: "archive changed during the review",
		rogue.ID:    "a process outside this loop moved this task to done while a review ran",
	}
	for id, want := range logs {
		log, readErr := os.ReadFile(filepath.Join(root, StateInProgress, id, "log.md"))
		if readErr != nil || !strings.Contains(string(log), want) {
			t.Errorf("restored %s log = %q, %v; want %q", id, log, readErr, want)
		}
	}
}

func TestReviewCompletionWindowNamesReceiptedArchiveChangesAcrossWindows(t *testing.T) {
	recoveryInOrder := func(text string) bool {
		closeAt := strings.Index(text, "coop tasks done")
		loopAt := strings.Index(text, "coop loop")
		return closeAt >= 0 && loopAt > closeAt
	}
	cases := []struct {
		name             string
		archiveIsSubject bool
		noSubjects       bool
		queueSealed      bool
	}{
		{name: "subject, writable", archiveIsSubject: true},
		{name: "subject, queue sealed", archiveIsSubject: true, queueSealed: true},
		{name: "non-subject, writable"},
		{name: "non-subject, queue sealed", queueSealed: true},
		{name: "no subjects", noSubjects: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			archived := taskWithCompletedChecklist(t, root, StateDone, "receipted-archive-changed-during-review")
			if err := CompleteTrustedTask("", root, archived); err != nil {
				t.Fatal(err)
			}
			archived, _ = mustCurrentTask(t, root, archived.ID)
			if !HasCompletionReceipt(root, archived) {
				t.Fatal("archive has no host completion receipt before the review")
			}

			var subjects []string
			switch {
			case tc.archiveIsSubject:
				subjects = []string{archived.ID}
			case !tc.noSubjects:
				subject := taskWithCompletedChecklist(t, root, StateDone, "separate-review-subject")
				if err := CompleteTrustedTask("", root, subject); err != nil {
					t.Fatal(err)
				}
				subjects = []string{subject.ID}
			}
			windows, err := BeginReviewCompletionWindows([]string{root}, subjects)
			if err != nil {
				t.Fatal(err)
			}
			if tc.queueSealed {
				windows.QueueSealed()
			}
			const appended = "host gate: make check passed during review"
			if err := AppendTaskLogStrict(archived.Dir, appended); err != nil {
				t.Fatal(err)
			}
			_, err = windows.FinishReview()
			if err == nil {
				t.Fatal("changed archived folder was accepted")
			}
			for _, want := range []string{
				filepath.Join(root, StateDone, archived.ID),
				"archive changed during the review",
				"fails closed",
				"coop tasks done",
				"coop loop",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("archive change error = %v, want %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "unleased task(s) "+archived.ID) {
				t.Errorf("archive change was blamed on an unleased move: %v", err)
			}
			if !recoveryInOrder(err.Error()) {
				t.Errorf("archive change error gives recovery out of order: %v", err)
			}
			if moved := windows.MovedOutside(); len(moved) != 0 {
				t.Errorf("changed archive was named as moved outside the loop: %v", moved)
			}

			current, ok := mustCurrentTask(t, root, archived.ID)
			if !ok || current.State != StateInProgress || pathExists(filepath.Join(root, StateDone, archived.ID)) {
				t.Fatalf("changed archive after review = %+v, ok=%v; want restored in progress", current, ok)
			}
			if HasCompletionReceipt(root, current) {
				t.Fatal("restored archive retained its completion receipt")
			}
			for _, name := range []string{"log.md", "state.md"} {
				body, readErr := os.ReadFile(filepath.Join(current.Dir, name))
				if readErr != nil {
					t.Errorf("read restored %s: %v", name, readErr)
					continue
				}
				wants := []string{"archive changed during the review", "fails closed", "coop tasks done", "coop loop"}
				if name == "log.md" {
					wants = append(wants, appended)
				}
				for _, want := range wants {
					if !strings.Contains(string(body), want) {
						t.Errorf("restored %s = %q, want %q", name, body, want)
					}
				}
				if !recoveryInOrder(string(body)) {
					t.Errorf("restored %s gives recovery out of order: %s", name, body)
				}
				for _, blame := range []string{"moved to done while a loop ran", "without its lease"} {
					if strings.Contains(string(body), blame) {
						t.Errorf("restored %s falsely blames %q: %s", name, blame, body)
					}
				}
			}
		})
	}
}

func TestReviewCompletionWindowNamesArchiveChangeAlongsideUnleasedMove(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "archive-change-and-raw-move-subject")
	archive := taskWithCompletedChecklist(t, root, StateDone, "edited-non-subject-archive")
	for _, task := range []Item{subject, archive} {
		if err := CompleteTrustedTask("", root, task); err != nil {
			t.Fatal(err)
		}
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	archive, _ = mustCurrentTask(t, root, archive.ID)
	raw := taskWithCompletedChecklist(t, root, StateTodo, "raw-move-during-writable-review")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	const appended = "host gate: make check passed during review"
	if err := AppendTaskLogStrict(archive.Dir, appended); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, raw, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := windows.FinishReview(); err == nil {
		t.Fatal("review accepted an edited archive and unleased move")
	} else {
		for _, want := range []string{
			filepath.Join(root, StateDone, archive.ID),
			"archive changed during the review",
			"unleased task(s) " + raw.ID,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("writable review error = %v, want %q", err, want)
			}
		}
		if strings.Contains(err.Error(), "unleased task(s) "+archive.ID) {
			t.Errorf("edited archive was blamed on an unleased move: %v", err)
		}
	}
	if moved := windows.MovedOutside(); len(moved) != 0 {
		t.Errorf("writable review named tasks moved outside the loop: %v", moved)
	}

	archivedNow, ok := mustCurrentTask(t, root, archive.ID)
	if !ok || archivedNow.State != StateInProgress || pathExists(filepath.Join(root, StateDone, archive.ID)) {
		t.Fatalf("edited non-subject archive = %+v, ok=%v; want restored in progress", archivedNow, ok)
	}
	if HasCompletionReceipt(root, archivedNow) {
		t.Fatal("restored edited archive retained its completion receipt")
	}
	archiveLog, err := os.ReadFile(filepath.Join(archivedNow.Dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{appended, "archive changed during the review", "fails closed", "coop tasks done", "coop loop"} {
		if !strings.Contains(string(archiveLog), want) {
			t.Errorf("edited archive log = %q, want %q", archiveLog, want)
		}
	}
	for _, blame := range []string{"moved to done while a loop ran", "without its lease"} {
		if strings.Contains(string(archiveLog), blame) {
			t.Errorf("edited archive log falsely blames %q: %s", blame, archiveLog)
		}
	}

	rawNow, ok := mustCurrentTask(t, root, raw.ID)
	if !ok || rawNow.State != StateInProgress || pathExists(filepath.Join(root, StateDone, raw.ID)) {
		t.Fatalf("raw moved task = %+v, ok=%v; want restored in progress", rawNow, ok)
	}
	rawLog, err := os.ReadFile(filepath.Join(rawNow.Dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"completion rejected: this task was moved to done while a loop ran", "without its lease", "coop tasks done"} {
		if !strings.Contains(string(rawLog), want) {
			t.Errorf("raw moved task log = %q, want original unleased-move note %q", rawLog, want)
		}
	}
}

func TestReviewCompletionWindowRejectsDirectTaskReopen(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "direct-review-reopen")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), "reviews must report verdicts for host application") {
		t.Fatalf("direct review reopen audit = %v, want host-application failure", err)
	}
	if len(reopened) != 0 {
		t.Fatalf("direct review reopen was accepted as host-applied: %v", reopened)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("rejected direct review reopen lost the actionable task")
	}
}

func TestReviewCompletionWindowRejectsReplacedSubject(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "replaced-review-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	displaced := filepath.Join(root, "displaced-review-subject")
	if err := os.Rename(subject.Dir, displaced); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(subject.Dir, "task.md"), "# replacement\n")
	concurrent, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), subject.ID) {
		t.Fatalf("replaced subject audit = %v, want subject failure", err)
	}
	if len(concurrent) != 0 {
		t.Fatalf("replaced subject was reported as concurrent host activity: %v", concurrent)
	}
}

func TestReviewCompletionWindowRejectsDeletedSubject(t *testing.T) {
	root := t.TempDir()
	subject := taskForLease(t, root, StateDone, "deleted-review-subject")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(subject.Dir); err != nil {
		t.Fatal(err)
	}
	concurrent, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), subject.ID) {
		t.Fatalf("deleted subject audit = %v, want subject failure", err)
	}
	if len(concurrent) != 0 {
		t.Fatalf("deleted subject was reported as concurrent host activity: %v", concurrent)
	}
}

// TestReviewCompletionWindowReportsConcurrentHostCompletion: a parallel host session finishing an
// UNRELATED task (`coop tasks done`) while a review of another exact subject runs is concurrent
// host activity — the audit reports it for the next review round instead of killing the run, and
// the completion keeps its host receipt.
func TestReviewCompletionWindowReportsConcurrentHostCompletion(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "review-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "foreign-host-completion")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask("", root, foreign); err != nil {
		t.Fatal(err)
	}
	concurrent, err := windows.FinishReview()
	if err != nil {
		t.Fatalf("concurrent host completion killed the review audit: %v", err)
	}
	if !slices.Equal(concurrent, []string{foreign.ID}) {
		t.Fatalf("concurrent completions = %v, want [%s]", concurrent, foreign.ID)
	}
	completed, ok := mustCurrentTask(t, root, foreign.ID)
	if !ok || completed.State != StateDone {
		t.Fatalf("foreign host completion = %+v, want done", completed)
	}
	if !taskCompletionRecorded(root, completed) {
		t.Fatal("tolerated foreign completion lost its host receipt")
	}
	if kept, _ := mustCurrentTask(t, root, subject.ID); kept.State != StateDone {
		t.Fatal("review subject was disturbed by concurrent host activity")
	}
}

func TestReviewCompletionWindowReportsCompletionAfterInitialAudit(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "handoff-review-subject")
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "handoff-host-completion")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	scans := 0
	windows.scan = func(root string, baseline map[string]CompletionFingerprint, only string) ([]QueuedTask, error) {
		scans++
		if scans == 2 {
			if err := CompleteTrustedTask("", root, foreign); err != nil {
				return nil, err
			}
		}
		return changedDoneCompletions(root, baseline, only)
	}
	concurrent, err := windows.FinishReview()
	if err != nil {
		t.Fatalf("post-close host completion killed review: %v", err)
	}
	if scans != 2 || !slices.Equal(concurrent, []string{foreign.ID}) {
		t.Fatalf("post-close audit = scans %d concurrent %v, want 2 and [%s]", scans, concurrent, foreign.ID)
	}
}

func TestReviewCompletionWindowRejectsSubjectIDThatBecomesAmbiguous(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	subject := taskForLease(t, first, StateDone, "ambiguous-review-subject")
	windows, err := BeginReviewCompletionWindows([]string{first, second}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	taskForLease(t, second, StateTodo, subject.ID)
	concurrent, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), "became ambiguous") || !strings.Contains(err.Error(), subject.ID) {
		t.Fatalf("ambiguous review subject audit = %v, want task-specific failure", err)
	}
	if len(concurrent) != 0 {
		t.Fatalf("ambiguous review subject reported concurrent completions: %v", concurrent)
	}
}

// TestReviewCompletionWindowSubjectStaysStrictBesideConcurrentActivity: tolerating foreign
// completions must not weaken subject tamper detection — a mutated subject still fails closed in
// the same window, and the audit reports no concurrent activity on the failure path.
func TestReviewCompletionWindowSubjectStaysStrictBesideConcurrentActivity(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "strict-review-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "foreign-beside-subject")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask("", root, foreign); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(subject.Dir, "task.md"), "# tampered subject\n")
	concurrent, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), subject.ID) {
		t.Fatalf("tampered subject audit = %v, want subject failure", err)
	}
	if len(concurrent) != 0 {
		t.Fatalf("failed review audit still reported concurrent completions: %v", concurrent)
	}
	if done, _ := mustCurrentTask(t, root, foreign.ID); done.State != StateDone {
		t.Fatal("subject tampering revoked an unrelated host completion")
	}
}

// A task moved to done by hand while a loop box runs is never accepted, whichever box it is. A work
// box can move a task folder, so its audit rejects the move as the box's and the run stops, as it
// always has. A review box mounts every queue read-only, so under a subject contract the same move
// came from a process outside the loop: the task goes back to in progress with its notes kept and a
// log note that says so, and the review does not fail over it.
func TestCompletionWindowReturnsAHandMoveWithoutBlamingAReview(t *testing.T) {
	const notes = "drafted the outline by hand"
	seed := func(t *testing.T) (root string, subject, moved Item) {
		root = t.TempDir()
		subject = taskWithCompletedChecklist(t, root, StateDone, "reviewed-subject")
		if err := CompleteTrustedTask("", root, subject); err != nil {
			t.Fatal(err)
		}
		subject, _ = mustCurrentTask(t, root, subject.ID)
		moved = taskWithCompletedChecklist(t, root, StateTodo, "moved-by-hand")
		writeTaskFile(t, filepath.Join(moved.Dir, "state.md"), "# State\n\n**Status:** in progress\n**Done so far:** "+notes+"\n**Next action:** finish section two\n**Traps:** none\n")
		return root, subject, moved
	}
	restored := func(t *testing.T, root, id, wantStatus, wantNote, never string) {
		t.Helper()
		current, ok := mustCurrentTask(t, root, id)
		if !ok || current.State != StateInProgress {
			t.Fatalf("moved task = %+v, ok=%v; want it back in progress", current, ok)
		}
		if fields, err := ReadTaskState(current.Dir); err != nil || fields.DoneSoFar != notes || fields.Status != wantStatus {
			t.Fatalf("moved task state.md = %+v, %v; want its notes kept and status %q", fields, err, wantStatus)
		}
		log := readFileString(filepath.Join(current.Dir, "log.md"))
		if !strings.Contains(log, wantNote) || strings.Contains(log, never) {
			t.Fatalf("moved task log.md = %q; want %q and never %q", log, wantNote, never)
		}
	}
	const workNote = "this task was moved to done while a loop ran, without its lease and without `coop tasks done`"
	const outsideNote = "a process outside this loop moved this task to done while a review ran"

	t.Run("work box", func(t *testing.T) {
		root, _, moved := seed(t)
		assigned := taskWithCompletedChecklist(t, root, StateInProgress, "assigned")
		windows, err := BeginWorkCompletionWindows([]string{root}, assigned.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(root, moved, StateDone); err != nil {
			t.Fatal(err)
		}
		err = windows.rejectAndClose(QueuedTask{Root: root, Item: assigned})
		if err == nil || !strings.Contains(err.Error(), "completion rejected for unleased task(s) "+moved.ID) {
			t.Fatalf("work audit = %v, want the unleased move rejected", err)
		}
		restored(t, root, moved.ID, "in progress — completion rejected", workNote, outsideNote)
	})

	t.Run("review box", func(t *testing.T) {
		root, subject, moved := seed(t)
		windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
		if err != nil {
			t.Fatal(err)
		}
		windows.QueueSealed() // writes: tasks, the default: the box mounted the repository read-only
		if err := MoveTaskDir(root, moved, StateDone); err != nil {
			t.Fatal(err)
		}
		concurrent, err := windows.FinishReview()
		if err != nil {
			t.Fatalf("a move outside the loop failed the review audit: %v", err)
		}
		if len(concurrent) != 0 {
			t.Fatalf("a move outside the loop was taken as a host completion: %v", concurrent)
		}
		if got := windows.MovedOutside(); !slices.Equal(got, []string{moved.ID}) {
			t.Fatalf("tasks moved outside the loop = %v, want [%s]", got, moved.ID)
		}
		restored(t, root, moved.ID, "in progress — moved to done outside the loop", outsideNote, workNote)
		if kept, ok := mustCurrentTask(t, root, subject.ID); !ok || kept.State != StateDone || !taskCompletionRecorded(root, kept) {
			t.Fatalf("review subject = %+v, ok=%v; want it archived with its receipt", kept, ok)
		}
	})
}

// A review whose box could write the repository (writes: repo) reaches the real workspace through
// its project services, so a move during it may be the reviewer's own: the audit stays strict, the
// review fails and the moved task is restored as after a work box.
func TestReviewWithAWritableRepositoryStaysStrictForAMoveToDone(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "writable-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	moved := taskWithCompletedChecklist(t, root, StateTodo, "moved-during-writable-review")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, moved, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), "unleased task(s) "+moved.ID) {
		t.Fatalf("review audit with a writable repository = %v, want the move rejected", err)
	}
	if got := windows.MovedOutside(); len(got) != 0 {
		t.Fatalf("a writable review named %v as moved outside the loop", got)
	}
	if current, ok := mustCurrentTask(t, root, moved.ID); !ok || current.State != StateInProgress {
		t.Fatalf("moved task = %+v, ok=%v; want it back in progress", current, ok)
	}
}

// Only a task that reached done during a review with subjects is a move from outside the loop. An
// archived task that changed in place, and any move during a box with no subjects (pre-flight,
// rebase), still fail the audit.
func TestReviewCompletionWindowStaysStrictForOtherChanges(t *testing.T) {
	t.Run("archived task changed in place", func(t *testing.T) {
		root := t.TempDir()
		subject := taskWithCompletedChecklist(t, root, StateDone, "strict-subject")
		archived := taskWithCompletedChecklist(t, root, StateDone, "changed-in-place")
		for _, task := range []Item{subject, archived} {
			if err := CompleteTrustedTask("", root, task); err != nil {
				t.Fatal(err)
			}
		}
		archived, _ = mustCurrentTask(t, root, archived.ID)
		windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
		if err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(archived.Dir, "task.md"), "# changed in place\n")
		if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), "archive changed during the review") {
			t.Fatalf("changed archive audit = %v, want archive-change rejection", err)
		} else if strings.Contains(err.Error(), "unleased task(s) "+archived.ID) {
			t.Fatalf("changed archive audit falsely blames an unleased move: %v", err)
		}
		if moved := windows.MovedOutside(); len(moved) != 0 {
			t.Fatalf("a changed archive was named as moved outside the loop: %v", moved)
		}
	})
	t.Run("no subjects", func(t *testing.T) {
		root := t.TempDir()
		rogue := taskWithCompletedChecklist(t, root, StateTodo, "moved-without-subjects")
		windows, err := BeginReviewCompletionWindows([]string{root}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(root, rogue, StateDone); err != nil {
			t.Fatal(err)
		}
		if _, err := windows.FinishReview(); err == nil || !strings.Contains(err.Error(), "unleased task(s) "+rogue.ID) {
			t.Fatalf("subject-free audit = %v, want the move rejected", err)
		}
		if moved := windows.MovedOutside(); len(moved) != 0 {
			t.Fatalf("a subject-free window named a move outside the loop: %v", moved)
		}
		if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) || pathExists(filepath.Join(root, StateDone, rogue.ID)) {
			t.Fatal("the move was not restored")
		}
	})
}

// TestReviewCompletionWindowWithoutSubjectsStaysStrict: concurrent-activity tolerance exists only
// under an explicit subject contract — a review window opened with NO subjects (preflight, a
// subject-free verify) must fail closed on any completion, even a host-receipted one, instead of
// reading the empty set as blanket permission to absorb queue churn.
func TestReviewCompletionWindowWithoutSubjectsStaysStrict(t *testing.T) {
	root := t.TempDir()
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "foreign-without-subjects")
	windows, err := BeginReviewCompletionWindows([]string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask("", root, foreign); err != nil {
		t.Fatal(err)
	}
	concurrent, err := windows.FinishReview()
	if err == nil || !strings.Contains(err.Error(), foreign.ID) {
		t.Fatalf("subject-free review audit = %v, want strict completion failure", err)
	}
	if len(concurrent) != 0 {
		t.Fatalf("subject-free review reported concurrent completions: %v", concurrent)
	}
}

func TestTrustedTaskReopenRollsBackMetadataAndReceipt(t *testing.T) {
	injected := errors.New("injected metadata failure")
	cases := []struct {
		name     string
		complete bool
		update   func(string) error
	}{
		{
			name:     "failure after log write",
			complete: true,
			update: func(dir string) error {
				if err := AppendTaskLogStrict(dir, "partial review note"); err != nil {
					return err
				}
				return injected
			},
		},
		{
			name:     "failure after state write",
			complete: true,
			update: func(dir string) error {
				if err := NormalizeTaskState(
					"atomic-review-reopen",
					dir,
					"reopened",
					"partial state",
					"partial done",
					"partial trap",
				); err != nil {
					return err
				}
				return injected
			},
		},
		{
			name: "new metadata files are removed",
			update: func(dir string) error {
				if err := AppendTaskLogStrict(dir, "new review note"); err != nil {
					return err
				}
				if err := NormalizeTaskState(
					"atomic-review-reopen",
					dir,
					"reopened",
					"new state",
					"new done",
					"new trap",
				); err != nil {
					return err
				}
				return injected
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			task := taskWithCompletedChecklist(t, root, StateDone, "atomic-review-reopen")
			if tc.complete {
				writeTaskFile(t, filepath.Join(task.Dir, "log.md"), "# original log\n")
				writeTaskFile(t, filepath.Join(task.Dir, "state.md"),
					"# State\n\n**Status:** complete\n**Done so far:** original\n**Next action:** none\n**Traps:** original\n")
				if err := CompleteTrustedTask("", root, task); err != nil {
					t.Fatal(err)
				}
				task, _ = mustCurrentTask(t, root, task.ID)
			}
			beforeFiles := map[string][]byte{}
			beforeExists := map[string]bool{}
			for _, name := range []string{"log.md", "state.md"} {
				body, err := os.ReadFile(filepath.Join(task.Dir, name))
				if err == nil {
					beforeFiles[name], beforeExists[name] = body, true
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			beforeReceipt, beforeReceiptOK := taskCompletionReceipt(root, task)

			err := moveTrustedTaskFromDoneWith(root, task, StateInProgress, tc.update)
			if !errors.Is(err, injected) {
				t.Fatalf("trusted reopen error = %v, want injected failure", err)
			}
			current, ok := mustCurrentTask(t, root, task.ID)
			if !ok || current.State != StateDone || current.Dir != task.Dir {
				t.Fatalf("task after rollback = %+v, %v; want original done task", current, ok)
			}
			if pathExists(filepath.Join(root, StateInProgress, task.ID)) {
				t.Fatal("failed host reopen left an in-progress task")
			}
			for _, name := range []string{"log.md", "state.md"} {
				body, err := os.ReadFile(filepath.Join(current.Dir, name))
				if beforeExists[name] {
					if err != nil || string(body) != string(beforeFiles[name]) {
						t.Fatalf("%s after rollback = %q, %v; want %q", name, body, err, beforeFiles[name])
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s was created by failed reopen: %v", name, err)
				}
			}
			afterReceipt, afterReceiptOK := taskCompletionReceipt(root, current)
			if afterReceiptOK != beforeReceiptOK || (afterReceiptOK && afterReceipt != beforeReceipt) {
				t.Fatalf("completion receipt after rollback = %+v/%v, want %+v/%v",
					afterReceipt, afterReceiptOK, beforeReceipt, beforeReceiptOK)
			}
			if err := ReconcileCompletionWindows([]string{root}); err != nil {
				t.Fatalf("failed reopen left a recovery window: %v", err)
			}
		})
	}
}

func TestTrustedTaskReopenRollsBackEverySubject(t *testing.T) {
	root := t.TempDir()
	var tasks []Item
	beforeFiles := map[string]map[string][]byte{}
	beforeReceipts := map[string]leaseCompletionReceipt{}
	for _, id := range []string{"atomic-review-a", "atomic-review-b"} {
		task := taskWithCompletedChecklist(t, root, StateDone, id)
		writeTaskFile(t, filepath.Join(task.Dir, "log.md"), "# original "+id+" log\n")
		writeTaskFile(t, filepath.Join(task.Dir, "state.md"),
			"# State\n\n**Status:** complete\n**Done so far:** original\n**Next action:** none\n**Traps:** original\n")
		if err := CompleteTrustedTask("", root, task); err != nil {
			t.Fatal(err)
		}
		task, _ = mustCurrentTask(t, root, id)
		tasks = append(tasks, task)
		beforeFiles[id] = map[string][]byte{}
		for _, name := range []string{"log.md", "state.md"} {
			body, err := os.ReadFile(filepath.Join(task.Dir, name))
			if err != nil {
				t.Fatal(err)
			}
			beforeFiles[id][name] = body
		}
		receipt, ok := taskCompletionReceipt(root, task)
		if !ok {
			t.Fatalf("task %s has no completion receipt", id)
		}
		beforeReceipts[id] = receipt
	}
	injected := errors.New("second task metadata failed")
	moves := []TrustedTaskMove{
		{
			Root: root, Task: tasks[0], NewState: StateInProgress,
			AfterMove: func(dir string) error {
				return AppendTaskLogStrict(dir, "first task partial review")
			},
		},
		{
			Root: root, Task: tasks[1], NewState: StateInProgress,
			AfterMove: func(dir string) error {
				if err := AppendTaskLogStrict(dir, "second task partial review"); err != nil {
					return err
				}
				return injected
			},
		},
	}
	if err := MoveTrustedTasksFromDoneWith(moves); !errors.Is(err, injected) {
		t.Fatalf("multi-task reopen = %v, want injected failure", err)
	}
	for _, task := range tasks {
		current, ok := mustCurrentTask(t, root, task.ID)
		if !ok || current.State != StateDone {
			t.Fatalf("task %s after rollback = %+v/%v, want done", task.ID, current, ok)
		}
		if pathExists(filepath.Join(root, StateInProgress, task.ID)) {
			t.Fatalf("task %s remained in progress after transaction rollback", task.ID)
		}
		for _, name := range []string{"log.md", "state.md"} {
			body, err := os.ReadFile(filepath.Join(current.Dir, name))
			if err != nil || string(body) != string(beforeFiles[task.ID][name]) {
				t.Fatalf("%s/%s after rollback = %q, %v; want %q",
					task.ID, name, body, err, beforeFiles[task.ID][name])
			}
		}
		receipt, ok := taskCompletionReceipt(root, current)
		if !ok || receipt != beforeReceipts[task.ID] {
			t.Fatalf("task %s receipt after rollback = %+v/%v, want %+v",
				task.ID, receipt, ok, beforeReceipts[task.ID])
		}
	}
}

func TestTrustedTaskMoveRollsBackDeclaredMetadata(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "decision-rollback")
	original := []byte("# Original decision\n")
	writeTaskFile(t, filepath.Join(task.Dir, "decision.md"), string(original))
	injected := errors.New("decision callback failed")
	err := MoveTrustedTasksFromDoneWith([]TrustedTaskMove{{
		Root: root, Task: Item{ID: task.ID}, NewState: StateBlocked,
		SourceStates:  []string{StateInProgress},
		MetadataNames: []string{"decision.md"},
		AfterMove: func(dir string) error {
			if err := os.WriteFile(filepath.Join(dir, "decision.md"), []byte("# Partial replacement\n"), 0o644); err != nil {
				return err
			}
			return injected
		},
	}})
	if !errors.Is(err, injected) {
		t.Fatalf("trusted move = %v, want injected callback failure", err)
	}
	current, ok := mustCurrentTask(t, root, task.ID)
	if !ok || current.State != StateInProgress {
		t.Fatalf("task after rollback = %+v/%v, want in progress", current, ok)
	}
	body, err := os.ReadFile(filepath.Join(current.Dir, "decision.md"))
	if err != nil || string(body) != string(original) {
		t.Fatalf("decision after rollback = %q, %v; want %q", body, err, original)
	}
}

func TestStaleReceiptClearDoesNotEraseFreshGeneration(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "fresh-receipt")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	old, ok := taskCompletionReceipt(root, archived)
	if !ok {
		t.Fatal("trusted completion did not record its first receipt")
	}
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	fresh, ok := taskCompletionReceipt(root, archived)
	if !ok || fresh.Nonce == old.Nonce {
		t.Fatalf("trusted recompletion did not publish a fresh nonce: old=%q fresh=%q", old.Nonce, fresh.Nonce)
	}
	cleared, err := clearTaskCompletionReceiptIfMatches(root, archived, old.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	if cleared {
		t.Fatal("stale generation unexpectedly cleared a fresh receipt")
	}
	got, ok := taskCompletionReceipt(root, archived)
	if !ok || got.Nonce != fresh.Nonce {
		t.Fatalf("fresh receipt changed after stale clear: got=%q want=%q", got.Nonce, fresh.Nonce)
	}
}

func TestCompletionWindowAuditsBusyReceiptBaseline(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "busy-baseline")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	authority, err := OpenLeaseAuthority(root, archived.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := MoveTaskDir(root, reopened, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("busy-baseline completion audit = %v, want ownership failure", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("busy-baseline unowned completion was not restored")
	}
}

func TestTrustedReopenMoveFailureRestoresExactReceipt(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "failed-trusted-reopen")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	before, ok := taskCompletionReceipt(root, archived)
	if !ok {
		t.Fatal("trusted completion did not record its receipt")
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, StateInProgress), []byte("obstruction\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err == nil {
		t.Fatal("trusted reopen unexpectedly moved through a non-directory destination")
	}
	after, ok := taskCompletionReceipt(root, archived)
	if !ok || after.Nonce != before.Nonce {
		t.Fatalf("failed trusted reopen changed receipt: before=%q after=%q", before.Nonce, after.Nonce)
	}
	if _, err := windows.candidates(); err == nil || !strings.Contains(err.Error(), StateInProgress) {
		t.Fatalf("unreadable lifecycle state did not stop completion audit: %v", err)
	}
	if err := os.Remove(filepath.Join(root, StateInProgress)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, StateInProgress), 0o755); err != nil {
		t.Fatal(err)
	}
	if candidates, err := windows.candidates(); err != nil || len(candidates) != 0 {
		t.Fatalf("repaired failed reopen looked like a completion generation: %#v, %v", candidates, err)
	}
	if err := windows.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTrustedReopenCrashWindowRestoresClearedReceipt(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateDone, "crashed-trusted-reopen")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := beginCompletionWindowsAllowing([]string{root}, archived.ID)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := OpenLeaseAuthority(root, archived.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	// Simulate death after receipt invalidation but before the intended done-to-actionable rename.
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) || pathExists(filepath.Join(root, StateDone, archived.ID)) {
		t.Fatal("crash-left trusted reopen was not recovered to actionable")
	}
}

func TestCompletionWindowScanFailureKeepsJournalForReplay(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "scan-failure-replay")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	windows.scan = func(string, map[string]CompletionFingerprint, string) ([]QueuedTask, error) {
		return nil, errors.New("injected completion scan failure")
	}
	if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), "injected completion scan failure") {
		t.Fatalf("failed completion audit = %v", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; !ok {
		t.Fatal("failed completion scan deleted its durable replay journal")
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) || pathExists(filepath.Join(root, StateDone, rogue.ID)) {
		t.Fatal("startup replay did not restore the completion left by the failed scan")
	}
}

func TestCompletionWindowCloseRemovesLivenessLock(t *testing.T) {
	root := t.TempDir()
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := windows.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := OpenLeaseAuthority(root, completionWindowLockPrefix+windowID, false)
	if file != nil {
		_ = file.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed completion window lock = %v, want not exist", err)
	}
}

func TestCompletionWindowSetupFailureRemovesUnregisteredLivenessLock(t *testing.T) {
	root := t.TempDir()
	indexName, err := CompletionWindowIndexName(root)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteTaskFile(registry, indexName, []byte("{not-json\n")); err != nil {
		_ = registry.Close()
		t.Fatal(err)
	}
	_ = registry.Close()
	before, err := os.ReadDir(os.Getenv(TestLeaseAuthorityRootEnv))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BeginCompletionWindows([]string{root}); err == nil || !strings.Contains(err.Error(), "read completion window index") {
		t.Fatalf("completion window setup = %v, want corrupt-index failure", err)
	}
	after, err := os.ReadDir(os.Getenv(TestLeaseAuthorityRootEnv))
	if err != nil {
		t.Fatal(err)
	}
	// The stable index lock stays, with the identity record that lets the daily sweep judge it.
	if len(after) != len(before)+2 {
		t.Fatalf("setup failure left %d authority files, want only the stable index lock and its identity added to %d", len(after), len(before))
	}
	indexKey, err := LeaseAuthorityKey(root, completionWindowIndexID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{indexKey + ".lock", indexKey + ".task.json"} {
		if !slices.ContainsFunc(after, func(entry os.DirEntry) bool { return entry.Name() == name }) {
			t.Fatalf("setup failure did not retain %s", name)
		}
	}
}

// TestRunIterationStopsBeforeLaunchOnCompletionWindowSetupFailure lives in
// internal/loop/iteration_test.go: its subject, runIteration, is the loop engine's own method, which
// this package must not import back (internal/importdag_test.go invariant 1).

func TestCompletionWindowReplayRejectsCrashLeftUnownedCompletion(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "rogue-before-crash")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	// Simulate controller death: the kernel releases the live lock, but the durable index remains.
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("crash replay: %v", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) || pathExists(filepath.Join(root, StateDone, rogue.ID)) {
		t.Fatal("crash-left unowned completion was not restored")
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("replayed completion window was not removed: %v", err)
	}
}

func TestCompletionWindowReplayLeavesChangedBaselineArchivesDone(t *testing.T) {
	root := t.TempDir()
	trustedArchive := func(id string) Item {
		t.Helper()
		task := taskWithCompletedChecklist(t, root, StateInProgress, id)
		if err := CompleteTrustedTask("", root, task); err != nil {
			t.Fatal(err)
		}
		task, _ = mustCurrentTask(t, root, id)
		return task
	}
	first := trustedArchive("baseline-first")
	second := trustedArchive("baseline-second")
	rogue := taskWithCompletedChecklist(t, root, StateInProgress, "new-unowned-completion")
	firstWindow, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	secondWindow, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowIDs := []string{firstWindow.windows[0].id, secondWindow.windows[0].id}
	for _, archived := range []Item{first, second} {
		if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	for _, windows := range []*CompletionWindowSet{firstWindow, secondWindow} {
		if err := unlockLeaseFile(windows.windows[0].live); err != nil {
			t.Fatal(err)
		}
		windows.windows[0].live = nil
	}

	err = ReconcileCompletionWindows([]string{root})
	if err == nil || !strings.Contains(err.Error(), first.ID) || !strings.Contains(err.Error(), second.ID) ||
		!strings.Contains(err.Error(), "remain done") {
		t.Fatalf("baseline mutation replay error = %v", err)
	}
	for _, archived := range []Item{first, second} {
		current, ok := mustCurrentTask(t, root, archived.ID)
		if !ok || current.State != StateDone {
			t.Fatalf("baseline archive %s was reopened: %#v", archived.ID, current)
		}
		if taskCompletionRecorded(root, current) {
			t.Fatalf("baseline archive %s retained stale completion receipt", archived.ID)
		}
	}
	current, ok := mustCurrentTask(t, root, rogue.ID)
	if !ok || current.State != StateInProgress {
		t.Fatalf("new unowned completion was not restored: %#v", current)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, windowID := range windowIDs {
		if _, ok := index.Windows[windowID]; ok {
			t.Fatalf("deterministic baseline mutation retained stale recovery journal %s", windowID)
		}
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("second startup recovery = %v, want clean", err)
	}
}

// A completion window left open across a reboot records a device the volume no longer has. Startup
// recovery must not see every baseline archive as changed, call it a protected mutation and clear its
// receipt. A real change made after the reboot is still caught.
func TestCompletionWindowSurvivesADeviceRenumber(t *testing.T) {
	t.Run("current tree format", func(t *testing.T) {
		for _, changed := range []bool{false, true} {
			root := t.TempDir()
			archived := taskWithCompletedChecklist(t, root, StateInProgress, "archived-before-reboot")
			if err := CompleteTrustedTask("", root, archived); err != nil {
				t.Fatal(err)
			}
			archived, _ = mustCurrentTask(t, root, archived.ID)
			windows, err := BeginCompletionWindows([]string{root})
			if err != nil {
				t.Fatal(err)
			}
			// The controller died with the window open, and the host rebooted.
			id := windows.windows[0].id
			if err := unlockLeaseFile(windows.windows[0].live); err != nil {
				t.Fatal(err)
			}
			windows.windows[0].live = nil
			index, err := ReadCompletionWindowIndex(root)
			if err != nil {
				t.Fatal(err)
			}
			record := index.Windows[id]
			recorded := record.Baseline[archived.ID]
			recorded.Device++
			record.Baseline[archived.ID] = recorded
			index.Windows[id] = record
			if err := writeCompletionWindowIndex(root, index); err != nil {
				t.Fatal(err)
			}
			if changed {
				writeTaskFile(t, filepath.Join(archived.Dir, "late-audit.log"), "changed after the reboot\n")
			}

			err = ReconcileCompletionWindows([]string{root})
			if !changed && (err != nil || !taskCompletionRecorded(root, archived)) {
				t.Fatalf("recovery after a reboot = %v, receipt kept %v: an untouched archive looked changed",
					err, taskCompletionRecorded(root, archived))
			}
			if changed && (err == nil || !strings.Contains(err.Error(), archived.ID)) {
				t.Fatalf("recovery after a reboot and a real change = %v, want the mutation reported", err)
			}
		}
	})
}

func TestCompletionWindowReplayArrivalPrecedesLaterMutation(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "staggered-unowned-completion")
	older, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	rogue, _ = mustCurrentTask(t, root, rogue.ID)
	newer, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rogue.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, windows := range []*CompletionWindowSet{older, newer} {
		if err := unlockLeaseFile(windows.windows[0].live); err != nil {
			t.Fatal(err)
		}
		windows.windows[0].live = nil
	}

	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("staggered recovery: %v", err)
	}
	current, ok := mustCurrentTask(t, root, rogue.ID)
	if !ok || current.State != StateInProgress {
		t.Fatalf("older window's unowned arrival was suppressed by later mutation: %#v", current)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("second staggered recovery = %v", err)
	}
}

func TestCompletionWindowReplayOwnedArrivalDoesNotHideLaterMutation(t *testing.T) {
	root := t.TempDir()
	arrival := taskWithCompletedChecklist(t, root, StateInProgress, "owned-arrival-before-mutation")
	older, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask("", root, arrival); err != nil {
		t.Fatal(err)
	}
	arrival, _ = mustCurrentTask(t, root, arrival.ID)
	newer, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(arrival.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, windows := range []*CompletionWindowSet{older, newer} {
		if err := unlockLeaseFile(windows.windows[0].live); err != nil {
			t.Fatal(err)
		}
		windows.windows[0].live = nil
	}

	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), arrival.ID) ||
		!strings.Contains(err.Error(), "remain done") {
		t.Fatalf("owned staggered recovery error = %v", err)
	}
	current, ok := mustCurrentTask(t, root, arrival.ID)
	if !ok || current.State != StateDone {
		t.Fatalf("owned arrival mutation was reopened: %#v", current)
	}
	if taskCompletionRecorded(root, current) {
		t.Fatal("owned arrival mutation retained stale completion authority")
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("second owned staggered recovery = %v", err)
	}
}

func TestCompletionWindowReplayPersistsRecoveredDepartureAcrossCrash(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "crash-persisted-recovery-departure")
	older, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	rogue, _ = mustCurrentTask(t, root, rogue.ID)
	newer, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	for _, windows := range []*CompletionWindowSet{older, newer} {
		if err := unlockLeaseFile(windows.windows[0].live); err != nil {
			t.Fatal(err)
		}
		windows.windows[0].live = nil
	}

	// Simulate death after the recovery provenance and older-window retirement became durable,
	// and after the task was restored, but before the newer baseline window was retired.
	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	newerID := newer.windows[0].id
	record := index.Windows[newerID]
	record.RecoveredDepartures = []string{rogue.ID}
	index.Windows[newerID] = record
	delete(index.Windows, older.windows[0].id)
	if err := errors.Join(writeCompletionWindowIndex(root, index), unlockLeaseFile(indexFile)); err != nil {
		t.Fatal(err)
	}
	if err := restoreUnownedCompletion(QueuedTask{Root: root, Item: rogue}); err != nil {
		t.Fatal(err)
	}

	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("recovered-departure retry: %v", err)
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[newerID]; ok {
		t.Fatal("recovered-departure retry retained the newer journal")
	}
	current, ok := mustCurrentTask(t, root, rogue.ID)
	if !ok || current.State != StateInProgress {
		t.Fatalf("recovered departure changed state on retry: %#v", current)
	}
}

func TestCompletionWindowReplayLeavesReplacedBaselineArchiveDone(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "replaced-baseline")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), archived.ID)
	if err := os.Rename(archived.Dir, backup); err != nil {
		t.Fatal(err)
	}
	replacement := taskWithCompletedChecklist(t, root, StateDone, archived.ID)
	if taskCompletionRecorded(root, replacement) {
		t.Fatal("replacement unexpectedly inherited the inode-bound completion receipt")
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("replaced baseline recovery error = %v", err)
	}
	current, ok := mustCurrentTask(t, root, archived.ID)
	if !ok || current.State != StateDone {
		t.Fatalf("replaced baseline archive was reopened: %#v", current)
	}
}

func TestCompletionWindowReplayLeavesBusyBaselineWithoutReceiptDone(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "busy-baseline-replay")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	authority, err := OpenLeaseAuthority(root, archived.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("busy baseline recovery error = %v", err)
	}
	current, ok := mustCurrentTask(t, root, archived.ID)
	if !ok || current.State != StateDone {
		t.Fatalf("busy receiptless baseline archive was reopened: %#v", current)
	}
}

func TestCompletionWindowReplayAcceptsReceiptCompletedFromBusyBaseline(t *testing.T) {
	root := t.TempDir()
	archived := taskForLease(t, root, StateDone, "busy-baseline-completed-receipt")
	authority, err := OpenLeaseAuthority(root, archived.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseCompletionReceipt(authority, archived.Dir); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("completed busy-baseline receipt recovery: %v", err)
	}
	current, ok := mustCurrentTask(t, root, archived.ID)
	if !ok || current.State != StateDone || !taskCompletionRecorded(root, current) {
		t.Fatalf("completed busy-baseline receipt was not accepted: %#v", current)
	}
}

func TestCompletionWindowReplayResumesPersistedBaselineMutation(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "persisted-baseline-mutation")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[windowID]
	record.BaselineMutations = []string{archived.ID}
	index.Windows[windowID] = record
	if err := errors.Join(writeCompletionWindowIndex(root, index), unlockLeaseFile(indexFile)); err != nil {
		t.Fatal(err)
	}
	authority, err := OpenLeaseAuthority(root, archived.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(clearLeaseCompletionReceipt(authority), unlockLeaseFile(authority)); err != nil {
		t.Fatal(err)
	}

	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("persisted baseline mutation recovery error = %v", err)
	}
	current, ok := mustCurrentTask(t, root, archived.ID)
	if !ok || current.State != StateDone {
		t.Fatalf("persisted baseline mutation was reopened: %#v", current)
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("persisted baseline mutation journal was not consumed")
	}
}

func TestCompletionWindowReplayFreshReceiptSupersedesPersistedMutation(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "recompleted-marked-baseline")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	before, ok := taskCompletionReceipt(root, archived)
	if !ok {
		t.Fatal("initial trusted completion has no receipt")
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[windowID]
	record.BaselineMutations = []string{archived.ID}
	index.Windows[windowID] = record
	if err := errors.Join(writeCompletionWindowIndex(root, index), unlockLeaseFile(indexFile)); err != nil {
		t.Fatal(err)
	}
	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, archived.ID)
	if err := CompleteTrustedTask("", root, reopened); err != nil {
		t.Fatal(err)
	}

	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("fresh trusted re-completion recovery: %v", err)
	}
	current, ok := mustCurrentTask(t, root, archived.ID)
	if !ok || current.State != StateDone {
		t.Fatalf("fresh trusted re-completion was reopened: %#v", current)
	}
	after, ok := taskCompletionReceipt(root, current)
	if !ok || after.Nonce == before.Nonce {
		t.Fatalf("fresh trusted receipt = %q, want generation after %q", after.Nonce, before.Nonce)
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("fresh trusted re-completion retained its stale journal")
	}
}

func TestCompletionWindowReplayRetainsMarkedMutationWhileReceiptOwned(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "owned-marked-baseline-mutation")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[windowID]
	record.BaselineMutations = []string{archived.ID}
	index.Windows[windowID] = record
	if err := errors.Join(writeCompletionWindowIndex(root, index), unlockLeaseFile(indexFile)); err != nil {
		t.Fatal(err)
	}
	lease, _, err := TryTaskLease(root, archived, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("live receipt owner = %v, err %v", lease, err)
	}
	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), "authoritative owner") {
		_ = lease.Release()
		t.Fatalf("owned marked mutation recovery = %v", err)
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		_ = lease.Release()
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; !ok {
		_ = lease.Release()
		t.Fatal("owned marked mutation consumed its recovery journal")
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCompletionWindows([]string{root}); err == nil ||
		!strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("released marked mutation recovery = %v", err)
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("released marked mutation retained its recovery journal")
	}
}

func TestBaselineMutationLockRejectsOwnerAcquiredAfterClassification(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "post-classification-owner")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	baseline, err := snapshotDoneCompletions(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-audit.log"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	candidates, err := changedDoneCompletions(root, baseline, "")
	if err != nil {
		t.Fatal(err)
	}
	replay, mutations, err := completionReplayCandidates(
		root,
		CompletionWindowRecord{Baseline: baseline},
		candidates,
	)
	if err != nil || len(replay) != 0 || len(mutations) != 1 || mutations[0].Item.ID != archived.ID {
		t.Fatalf("classified replay=%v mutations=%v err=%v", replay, mutations, err)
	}

	lease, _, err := TryTaskLease(root, archived, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("post-classification owner = %v, err %v", lease, err)
	}
	mutationTasks := map[string]QueuedTask{archived.ID: mutations[0]}
	if locked, err := lockCompletionCandidates(root, mutationTasks); err == nil || len(locked) != 0 ||
		!strings.Contains(err.Error(), "authoritative owner") {
		_ = releaseLockedCompletionCandidates(locked)
		_ = lease.Release()
		t.Fatalf("post-classification mutation lock = %v, err %v", locked, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	locked, err := lockCompletionCandidates(root, mutationTasks)
	if err != nil || len(locked) != 1 {
		t.Fatalf("released mutation lock = %v, err %v", locked, err)
	}
	if err := releaseLockedCompletionCandidates(locked); err != nil {
		t.Fatal(err)
	}
}

func TestCompletionWindowRecoveryDetectsSameIDMetadataHandoff(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "same-id-metadata-handoff")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	archived, _ = mustCurrentTask(t, root, archived.ID)
	candidates := map[string]QueuedTask{
		archived.ID: {Root: root, Item: archived},
	}
	locked, err := lockCompletionCandidates(root, candidates)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archived.Dir, "late-provider-write.log"), []byte("changed\n"), 0o600); err != nil {
		_ = releaseLockedCompletionCandidates(locked)
		t.Fatal(err)
	}
	if err := verifyLockedCompletionCandidates(locked); err == nil ||
		!strings.Contains(err.Error(), archived.ID) {
		_ = releaseLockedCompletionCandidates(locked)
		t.Fatalf("same-id metadata handoff verification = %v", err)
	}
	if err := releaseLockedCompletionCandidates(locked); err != nil {
		t.Fatal(err)
	}
}

func TestCompletionWindowReplayWaitsForTransientReceiptReader(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "reader-contended-replay")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil

	authority, err := OpenLeaseAuthority(root, rogue.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- ReconcileCompletionWindows([]string{root}) }()
	select {
	case err := <-done:
		t.Fatalf("replay returned while the receipt reader held its lock: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) || pathExists(filepath.Join(root, StateDone, rogue.ID)) {
		t.Fatal("replay skipped the completion after transient reader contention")
	}
}

func TestCompletionWindowReplayReportsArchivedTaskDepartureOnce(t *testing.T) {
	root := t.TempDir()
	archived := taskForLease(t, root, StateDone, "departed-before-replay")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := MoveTaskDir(root, archived, StateInProgress); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("departure replay = %v, want task-specific ownership failure", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("recognized departure replay retained a stale journal")
	}
	if !pathExists(filepath.Join(root, StateInProgress, archived.ID)) {
		t.Fatal("departure replay lost the actionable task")
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("second departure replay = %v, want clean", err)
	}
}

func TestReviewCompletionWindowReplayRejectsDeletedArchive(t *testing.T) {
	root := t.TempDir()
	archived := taskForLease(t, root, StateDone, "deleted-during-review")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{archived.ID})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := os.RemoveAll(archived.Dir); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err == nil || !strings.Contains(err.Error(), archived.ID) {
		t.Fatalf("deleted review replay = %v, want missing-task failure", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; !ok {
		t.Fatal("missing review task deleted its recovery journal")
	}
	if record := index.Windows[windowID]; !record.ReviewWindow || !slices.Equal(record.ReviewSubjects, []string{archived.ID}) {
		t.Fatalf("deleted review journal scope = %#v, want exact review subject", record)
	}
}

func TestReviewCompletionWindowReplayRejectsSubjectRecompletion(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "recompleted-review-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := moveTrustedTaskFromDone(root, subject, StateInProgress); err != nil {
		t.Fatal(err)
	}
	reopened, _ := mustCurrentTask(t, root, subject.ID)
	if err := CompleteTrustedTask("", root, reopened); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err == nil || !strings.Contains(err.Error(), subject.ID) {
		t.Fatalf("subject recompletion replay = %v, want subject failure", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; !ok {
		t.Fatal("subject recompletion replay discarded its recovery journal")
	}
}

func TestSubjectFreeReviewCompletionWindowReplayStaysStrict(t *testing.T) {
	root := t.TempDir()
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "subject-free-review-completion")
	windows, err := BeginReviewCompletionWindows([]string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := CompleteTrustedTask("", root, foreign); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	if err := ReconcileCompletionWindows([]string{root}); err == nil || !strings.Contains(err.Error(), foreign.ID) {
		t.Fatalf("subject-free review replay = %v, want strict completion failure", err)
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := index.Windows[windowID]
	if !ok || !record.ReviewWindow || len(record.ReviewSubjects) != 0 {
		t.Fatalf("subject-free review replay journal = %#v, present %v", record, ok)
	}
}

// TestReviewCompletionWindowReplayPreservesConcurrentHostCompletion: the journal record carries
// the review's subject scope, and replaying a crashed review window applies the same rules the
// live audit does — a host-receipted foreign completion stays done with its receipt while the
// journal entry is retired cleanly.
func TestReviewCompletionWindowReplayPreservesConcurrentHostCompletion(t *testing.T) {
	root := t.TempDir()
	subject := taskWithCompletedChecklist(t, root, StateDone, "crashed-review-subject")
	if err := CompleteTrustedTask("", root, subject); err != nil {
		t.Fatal(err)
	}
	subject, _ = mustCurrentTask(t, root, subject.ID)
	foreign := taskWithCompletedChecklist(t, root, StateTodo, "crashed-review-foreign")
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{subject.ID})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := CompleteTrustedTask("", root, foreign); err != nil {
		t.Fatal(err)
	}
	// Simulate controller death: the kernel releases the live lock, but the durable index remains.
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if record, ok := index.Windows[windowID]; !ok || !record.ReviewWindow || !slices.Equal(record.ReviewSubjects, []string{subject.ID}) {
		t.Fatalf("review window journal = %#v, want exact subject [%s]", record, subject.ID)
	}
	concurrent, err := ReconcileCompletionWindowsWithActivity([]string{root})
	if err != nil {
		t.Fatalf("crash replay: %v", err)
	}
	if !slices.Equal(concurrent, []string{foreign.ID}) {
		t.Fatalf("crash replay concurrent completions = %v, want [%s]", concurrent, foreign.ID)
	}
	done, ok := mustCurrentTask(t, root, foreign.ID)
	if !ok || done.State != StateDone || !taskCompletionRecorded(root, done) {
		t.Fatal("crash replay revoked a host-receipted concurrent completion")
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID]; ok {
		t.Fatal("replayed review window retained a stale journal")
	}
}

func TestCompletionWindowReplayLeavesLiveWindowToItsController(t *testing.T) {
	root := t.TempDir()
	rogue := taskForLease(t, root, StateInProgress, "live-window-task")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, rogue, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateDone, rogue.ID)) {
		t.Fatal("startup replay stole a completion from a live controller window")
	}
	if err := windows.rejectAndClose(QueuedTask{}); err == nil || !strings.Contains(err.Error(), rogue.ID) {
		t.Fatalf("live controller ownership audit = %v, want rejection", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, rogue.ID)) {
		t.Fatal("live controller did not restore its unowned completion")
	}
}

func TestTrustedCompletionDoesNotStealActiveLease(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "actively-leased")
	lease, _, err := TryTaskLease(root, task, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("lease = %v, err %v", lease, err)
	}
	defer lease.Release()
	if err := CompleteTrustedTask("", root, task); err == nil || !strings.Contains(err.Error(), "leased by another controller") {
		t.Fatalf("trusted completion against active lease = %v", err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, task.ID)) || pathExists(filepath.Join(root, StateDone, task.ID)) {
		t.Fatal("trusted completion moved an actively leased task")
	}
}

// TestLoopRejectsActionableDuplicateIDsAcrossQueues lives in internal/loop/loop_test.go: its
// subject, Run, is the loop engine's own method, which this package must not import back
// (internal/importdag_test.go invariant 1).

func TestFinalizeQueuedCompletion(t *testing.T) {
	root := t.TempDir()
	doneID := "2026-01-01-done"
	liveID := "2026-01-02-live"
	writeTaskFile(t, filepath.Join(root, StateDone, doneID, "task.md"), "# done\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(root, StateDone, doneID, "state.md"), "# State — done\n\n**Status:** commit next\n**Done so far:** kept summary\n**Next action:** move to done\n**Traps:** kept trap\n")
	writeTaskFile(t, filepath.Join(root, StateDone, doneID, "tmp", "scratch"), "remove\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, liveID, "task.md"), "# live\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, liveID, "tmp", "scratch"), "retain\n")

	doneDir := filepath.Join(root, StateDone, doneID)
	if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: Item{ID: doneID, Dir: doneDir, State: StateDone}}); err != nil {
		t.Fatal(err)
	}
	if pathExists(filepath.Join(doneDir, "tmp")) {
		t.Error("observed done task kept its tmp")
	}
	if !fileExists(filepath.Join(root, StateInProgress, liveID, "tmp", "scratch")) {
		t.Error("cleanup touched an unfinished task's tmp")
	}
	state := readFileString(filepath.Join(doneDir, "state.md"))
	if !strings.Contains(state, "**Status:** complete") || !strings.Contains(state, "**Next action:** none") {
		t.Errorf("done task was not finalized:\n%s", state)
	}
	if !strings.Contains(state, "**Done so far:** kept summary") || !strings.Contains(state, "**Traps:** kept trap") {
		t.Errorf("finalization discarded agent-authored fields:\n%s", state)
	}
}

func TestReconcileInterruptedCompletions(t *testing.T) {
	newRepo := func(t *testing.T) (string, func(...string)) {
		t.Helper()
		repo := t.TempDir()
		env := append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
			"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
		git := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir, cmd.Env = repo, env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		git("init", "-q")
		git("config", "user.email", "t@t")
		git("config", "user.name", "T")
		git("commit", "-q", "--allow-empty", "-m", "base")
		return repo, git
	}
	seedDone := func(t *testing.T, repo, id string) string {
		t.Helper()
		host := filepath.Join(repo, TasksRoot)
		dir := filepath.Join(host, StateDone, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# task\n")
		writeTaskFile(t, filepath.Join(dir, "log.md"), "# log\n")
		writeTaskFile(t, filepath.Join(dir, "state.md"), "# state\n\n**Status:** in progress\n**Next action:** finish\n")
		now := time.Now().Add(-leaseStaleAfter - time.Second)
		if err := writeLeaseAuthorityMetadata(host, id, taskLeaseMetadata{
			Version: leaseMetadataVersion, RunID: "interrupted", ControllerPID: 999999,
			Provider: "codex", Target: "codex", AcquiredAt: now, HeartbeatAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("bound completion restores for range validation", func(t *testing.T) {
		repo, git := newRepo(t)
		id := "interrupted-bound"
		seedDone(t, repo, id)
		git("commit", "-q", "--allow-empty", "-m", "done\n\nCoop-Task: "+id)
		if err := ReconcileInterruptedCompletions([]string{filepath.Join(repo, TasksRoot)}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(repo, TasksRoot, StateInProgress, id)
		state := readFileString(filepath.Join(dir, "state.md"))
		if !strings.Contains(state, "**Status:** in progress") || !strings.Contains(state, "**Next action:** repair the commit binding") {
			t.Fatalf("bound interrupted completion state:\n%s", state)
		}
	})

	t.Run("audit completion restores with host-authority remedy", func(t *testing.T) {
		repo, _ := newRepo(t)
		id := "interrupted-audit"
		seedDone(t, repo, id)
		host := filepath.Join(repo, TasksRoot)
		if err := WriteAuditReopenRecord(host, testAuditReopenRecord(id, "generation-interrupted")); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileInterruptedCompletions([]string{host}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(host, StateInProgress, id)
		log := readFileString(filepath.Join(dir, "log.md"))
		state := readFileString(filepath.Join(dir, "state.md"))
		for _, want := range []string{"host-authorized review rework", "zero new commits", "one real repair commit", "without a Coop-Task trailer"} {
			if !strings.Contains(log, want) {
				t.Errorf("reconciled audit log missing %q:\n%s", want, log)
			}
		}
		if strings.Contains(log, "Coop-Recovery: <current UTC timestamp>") ||
			!strings.Contains(state, "never add a Coop-Task or Coop-Recovery trailer") {
			t.Errorf("reconciled audit completion received ordinary recovery guidance:\nlog:\n%s\nstate:\n%s", log, state)
		}
	})

	t.Run("unbound completion restores", func(t *testing.T) {
		repo, _ := newRepo(t)
		id := "interrupted-unbound"
		seedDone(t, repo, id)
		host := filepath.Join(repo, TasksRoot)
		authority, err := OpenLeaseAuthority(host, id, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		staleDir := filepath.Join(repo, "old-completion")
		if err := os.Mkdir(staleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeLeaseCompletionReceipt(authority, staleDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(staleDir); err != nil {
			t.Fatal(err)
		}
		if err := unlockLeaseFile(authority); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileInterruptedCompletions([]string{host}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(host, StateInProgress, id)
		if !fileExists(filepath.Join(dir, "task.md")) || pathExists(filepath.Join(repo, TasksRoot, StateDone, id)) {
			t.Fatal("unbound interrupted completion was not restored")
		}
		authority, err = OpenLeaseAuthority(host, id, false)
		if err != nil {
			t.Fatal(err)
		}
		info, err := authority.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 {
			t.Fatal("startup restore retained a stale completion receipt")
		}
		_ = authority.Close()
	})

	t.Run("ordinary archive is untouched", func(t *testing.T) {
		repo, _ := newRepo(t)
		id := "ordinary-archive"
		dir := filepath.Join(repo, TasksRoot, StateDone, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# task\n")
		writeTaskFile(t, filepath.Join(dir, "tmp", "artifact"), "keep\n")
		if err := ReconcileInterruptedCompletions([]string{filepath.Join(repo, TasksRoot)}); err != nil {
			t.Fatal(err)
		}
		if !fileExists(filepath.Join(dir, "tmp", "artifact")) {
			t.Fatal("startup reconciliation touched an archive without lease metadata")
		}
	})

	t.Run("duplicate ids restore the exact queue", func(t *testing.T) {
		first, _ := newRepo(t)
		second, _ := newRepo(t)
		id := "same-id"
		writeTaskFile(t, filepath.Join(first, TasksRoot, StateInProgress, id, "task.md"), "# active\n")
		seedDone(t, second, id)
		hosts := []string{filepath.Join(first, TasksRoot), filepath.Join(second, TasksRoot)}
		if err := ReconcileInterruptedCompletions(hosts); err != nil {
			t.Fatal(err)
		}
		if pathExists(filepath.Join(second, TasksRoot, StateDone, id)) ||
			!fileExists(filepath.Join(second, TasksRoot, StateInProgress, id, "task.md")) {
			t.Fatal("startup reconciliation restored the same id from the wrong queue")
		}
	})

	t.Run("active completion lease is untouched", func(t *testing.T) {
		repo, _ := newRepo(t)
		id := "active-completion"
		host := filepath.Join(repo, TasksRoot)
		item := taskWithCompletedChecklist(t, host, StateInProgress, id)
		lease, _, err := TryTaskLease(host, item, testLeaseOwner())
		if err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(host, item, StateDone); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileInterruptedCompletions([]string{host}); err != nil {
			t.Fatal(err)
		}
		if !pathExists(filepath.Join(host, StateDone, id)) {
			t.Fatal("startup reconciliation moved a completion while its lease was held")
		}
		// Simulate process death: the kernel drops the host flock while crash metadata remains.
		lease.Quiesce()
		if err := unlockLeaseFile(lease.authority); err != nil {
			t.Fatal(err)
		}
		lease.authority = nil
		if err := ReconcileInterruptedCompletions([]string{host}); err != nil {
			t.Fatal(err)
		}
		if pathExists(filepath.Join(host, StateDone, id)) || !pathExists(filepath.Join(host, StateInProgress, id)) {
			t.Fatal("released crash-left completion was not restored")
		}
	})

	t.Run("accepted completion cleans stale lease metadata", func(t *testing.T) {
		repo, _ := newRepo(t)
		host := filepath.Join(repo, TasksRoot)
		id := "accepted-before-release"
		item := taskWithCompletedChecklist(t, host, StateInProgress, id)
		lease, _, err := TryTaskLease(host, item, testLeaseOwner())
		if err != nil || lease == nil {
			t.Fatalf("lease = %v, err %v", lease, err)
		}
		if err := MoveTaskDir(host, item, StateDone); err != nil {
			t.Fatal(err)
		}
		doneDir := filepath.Join(host, StateDone, id)
		lease.Quiesce()
		if err := FinalizeQueuedCompletion(QueuedTask{Root: host, Item: Item{ID: id, Dir: doneDir, State: StateDone}}); err != nil {
			t.Fatal(err)
		}
		if err := lease.MarkCompleted(doneDir); err != nil {
			t.Fatal(err)
		}
		// Simulate death after the receipt is durable but before release removes metadata.
		if err := unlockLeaseFile(lease.authority); err != nil {
			t.Fatal(err)
		}
		lease.authority = nil
		if !leaseAuthorityMetadataExists(host, id) {
			t.Fatal("test did not retain crash-left authority metadata")
		}
		if err := ReconcileInterruptedCompletions([]string{host}); err != nil {
			t.Fatal(err)
		}
		if !pathExists(doneDir) || pathExists(filepath.Join(host, StateInProgress, id)) {
			t.Fatal("accepted completion was restored despite its host receipt")
		}
		if leaseAuthorityMetadataExists(host, id) {
			t.Fatal("accepted completion kept stale authority metadata")
		}
		authority, err := OpenLeaseAuthority(host, id, false)
		if err != nil {
			t.Fatal(err)
		}
		if !leaseCompletionReceiptMatches(authority, doneDir) {
			t.Fatal("accepted completion lost its host receipt")
		}
		_ = authority.Close()
	})

	t.Run("recovery lock covers rename and bookkeeping window", func(t *testing.T) {
		repo, _ := newRepo(t)
		id := "serialized-recovery"
		seedDone(t, repo, id)
		host := filepath.Join(repo, TasksRoot)
		item := mustReadTaskTree(t, host)[0]
		lock, current, acquired, err := lockCrashCompletion(host, item)
		if err != nil || !acquired {
			t.Fatalf("lock crash completion = acquired %v, err %v", acquired, err)
		}
		if err := MoveTaskDir(host, current, StateInProgress); err != nil {
			_ = lock.release()
			t.Fatal(err)
		}
		moved := mustReadTaskTree(t, host)[0]
		lease, observed, err := TryTaskLease(host, moved, testLeaseOwner())
		if err != nil || lease != nil || observed.State != leaseBusy {
			_ = lock.release()
			t.Fatalf("contender during recovery = lease %v observed %+v err %v", lease, observed, err)
		}
		if err := lock.release(); err != nil {
			t.Fatal(err)
		}
		lease, observed, err = TryTaskLease(host, moved, testLeaseOwner())
		if err != nil || lease == nil || observed.State != leaseUnleased {
			t.Fatalf("contender after recovery release = lease %v observed %+v err %v", lease, observed, err)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFinalizeQueuedCompletionCleanupFailureRestoresActionableState(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-cleanup-obstructed"
	doneDir := filepath.Join(root, StateDone, id)
	writeTaskFile(t, filepath.Join(doneDir, "task.md"), "# done\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(doneDir, "state.md"), "# State\n\n**Status:** complete\n**Done so far:** implementation complete\n**Next action:** none\n**Traps:** cleanup must succeed\n")
	writeTaskFile(t, filepath.Join(doneDir, "tmp", "scratch"), "retain\n")
	oldCleaner := taskTmpCleaner
	taskTmpCleaner = func(string) error { return errors.New("loop cleanup failed") }
	t.Cleanup(func() { taskTmpCleaner = oldCleaner })

	item := QueuedTask{Root: root, Item: Item{ID: id, Dir: doneDir, State: StateDone}}
	if err := FinalizeQueuedCompletion(item); err == nil || !strings.Contains(err.Error(), "loop cleanup failed") {
		t.Fatalf("loop cleanup failure = %v, want propagated error", err)
	}
	restored := filepath.Join(root, StateInProgress, id)
	if !fileExists(filepath.Join(restored, "tmp", "scratch")) {
		t.Fatal("cleanup failure did not restore the task with diagnostic scratch")
	}
	state := readFileString(filepath.Join(restored, "state.md"))
	for _, want := range []string{"**Status:** in progress — finalization failed", "**Done so far:** implementation complete", "**Next action:** fix the task metadata or cleanup obstruction", "**Traps:** cleanup must succeed"} {
		if !strings.Contains(state, want) {
			t.Errorf("restored cleanup state missing %q:\n%s", want, state)
		}
	}
}

func TestFinalizeQueuedCompletionStateFailureIsRetryable(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-state-obstructed"
	taskDir := filepath.Join(root, StateDone, id)
	writeTaskFile(t, filepath.Join(taskDir, "task.md"), "# done\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(taskDir, "tmp", "scratch"), "retain\n")
	if err := os.MkdirAll(filepath.Join(taskDir, "state.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	item := QueuedTask{Root: root, Item: Item{ID: id, Dir: taskDir, State: StateDone}}
	if err := FinalizeQueuedCompletion(item); err == nil || !strings.Contains(err.Error(), "state finalization failed") {
		t.Fatalf("loop finalization state failure = %v, want propagated error", err)
	}
	taskDir = filepath.Join(root, StateInProgress, id)
	if !fileExists(filepath.Join(taskDir, "tmp", "scratch")) {
		t.Fatal("loop state failure did not restore the actionable task with its tmp")
	}
	if err := os.RemoveAll(filepath.Join(taskDir, "state.md")); err != nil {
		t.Fatal(err)
	}
	doneDir := filepath.Join(root, StateDone, id)
	if err := os.Rename(taskDir, doneDir); err != nil {
		t.Fatal(err)
	}
	item.Item.Dir = doneDir
	if err := FinalizeQueuedCompletion(item); err != nil {
		t.Fatalf("loop finalization retry: %v", err)
	}
	if pathExists(filepath.Join(doneDir, "tmp")) {
		t.Fatal("loop finalization retry left tmp")
	}
	state := readFileString(filepath.Join(doneDir, "state.md"))
	if !strings.Contains(state, "**Status:** complete") || !strings.Contains(state, "**Next action:** none") {
		t.Errorf("loop finalization retry did not create safe state:\n%s", state)
	}
}

func TestResumeLine(t *testing.T) {
	// No landed commit → empty (blind-resume path stays byte-identical).
	if resumeLine("x", nil, true) != "" {
		t.Error("no commits should yield no resume line")
	}
	// A landed commit → a line that names the sha and BOTH cases (finish-the-move vs reopened-rework),
	// so it never falsely asserts the task is done.
	l := resumeLine("my-task", []string{"abc123"}, true)
	for _, want := range []string{"my-task", "abc123", "log.md", "REOPENED", "Coop-Recovery", "finish the move", "exactly one reachable", "do not add a second",
		// Fork workers committed rework as a follow-up, which no completion accepts.
		"(at HEAD: `git commit --amend --no-edit --only -- <changed paths>`", "a follow-up commit cannot bind"} {
		if !strings.Contains(l, want) {
			t.Errorf("resume line missing %q:\n%s", want, l)
		}
	}
	if strings.Contains(l, "STOP") {
		t.Errorf("a bound commit AT head is amendable and must not be blocked:\n%s", l)
	}
	// The amend recipe is safe only while the bound commit IS HEAD. Deeper, the same instruction
	// reparents every descendant — it rewrote a whole 286-commit branch once — so the line must
	// forbid it by name and route to a block instead.
	deep := resumeLine("my-task", []string{"abc123"}, false)
	for _, want := range []string{"STOP", "NOT HEAD", "reparent every", "rebase, cherry-pick, or plumbing", "50_blocked/", "decision.md"} {
		if !strings.Contains(deep, want) {
			t.Errorf("deep resume line missing %q:\n%s", want, deep)
		}
	}
	// This text is read by an agent INSIDE the box, where the loop prompt says coop is not
	// installed and state changes are folder moves. Prescribing a coop command there is unrunnable.
	for _, line := range []string{l, deep, taskBindingRecovery("my-task")} {
		if strings.Contains(line, "coop tasks") {
			t.Errorf("in-box guidance prescribes the coop CLI, which the box does not have:\n%s", line)
		}
	}
}

// boundTaskCommitIsHead is the switch between the two recipes, so it has to be exact: one commit
// later and the amend recipe becomes a branch rewrite.
func TestBoundTaskCommitIsHead(t *testing.T) {
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("commit", "-q", "--allow-empty", "-m", "impl\n\nCoop-Task: task-42")
	bound := CommitsForTask(repo, "", "task-42")
	if len(bound) != 1 {
		t.Fatalf("bound commits = %v, want one", bound)
	}
	if !boundTaskCommitIsHead(repo, bound) {
		t.Error("the bound commit IS HEAD, so the amend recipe must stay available")
	}
	git("commit", "-q", "--allow-empty", "-m", "a later, unrelated commit")
	if boundTaskCommitIsHead(repo, bound) {
		t.Error("one commit later the bound commit is no longer HEAD — amending it would reparent that descendant")
	}
	if boundTaskCommitIsHead(repo, nil) || boundTaskCommitIsHead(repo, []string{bound[0], bound[0]}) {
		t.Error("only a single unambiguous binding may authorize the amend recipe")
	}
}

// The rejection guidance must never send an agent to rewrite a commit that is not HEAD: that
// reparents every descendant, and the reparented ones carry OTHER tasks' trailers, so the result
// trips the foreign-binding guard and can never pass.
func TestTaskBindingRecoveryNeverPrescribesDeepRewrite(t *testing.T) {
	r := taskBindingRecovery("my-task")
	for _, forbidden := range []string{"replay its descendants", "reword that implementation commit", "--allow-empty"} {
		if strings.Contains(r, forbidden) {
			t.Errorf("binding recovery still prescribes %q:\n%s", forbidden, r)
		}
	}
	for _, want := range []string{"already reachable but is NOT HEAD", "do not rewrite it", "reparents every commit after it", "50_blocked/", "tasks_complete", "already_satisfied", "could_not_reproduce", "wont_fix", "reason", "evidence", "tasks_block"} {
		if !strings.Contains(r, want) {
			t.Errorf("binding recovery missing %q:\n%s", want, r)
		}
	}
}

func TestAuditResumeLine(t *testing.T) {
	l := auditResumeLine("my-task")
	// Host-authorized rework: verify the finding, then either a zero-commit re-close or one real,
	// unbound repair commit preserving reviewed history.
	for _, want := range []string{
		"my-task", "host-authorized review rework", "NOT crash recovery", "log.md",
		"independently verify", "ZERO new commits", "99_done/", "verification-only",
		"exactly one real repair commit", "WITHOUT a Coop-Task or Coop-Recovery trailer",
		"preserving the reviewed history", "host audit authority binds", "on top of the current HEAD",
		"Never amend, rebase, squash, or fold the bound commit", "commit hook adds no trailer during rework",
		"missing evidence must include that evidence", "run the requested checks", "A bare assertion",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("audit resume line missing %q:\n%s", want, l)
		}
	}
	// It forbids the recovery receipt but must never carry the case-(a) recipe that produces one.
	for _, banned := range []string{"Coop-Recovery: <current UTC timestamp>", "determine which case applies", "amend the commit with"} {
		if strings.Contains(l, banned) {
			t.Errorf("audit resume line carries crash-recovery guidance %q:\n%s", banned, l)
		}
	}
	// The lease's host audit authority — not commit presence — selects the audit preamble.
	record := AuditReopenRecord{TaskID: "my-task"}
	if got := ResumePrefixFor(t.TempDir(), "my-task", StateInProgress, &record, nil); got != l {
		t.Errorf("resumePrefixFor with audit authority = %q, want the audit resume line", got)
	}
	if got := ResumePrefixFor(t.TempDir(), "my-task", StateInProgress, nil, nil); got != "" {
		t.Errorf("resumePrefixFor without commits or authority = %q, want empty", got)
	}
}

func TestAssignLoopTaskSelectionAndClaim(t *testing.T) {
	q1 := filepath.Join(t.TempDir(), ".agent", "tasks")
	q2 := filepath.Join(t.TempDir(), ".agent", "tasks")
	writeTaskFile(t, filepath.Join(q1, StateTodo, "todo-first", "task.md"), "# Todo first\n")
	writeTaskFile(t, filepath.Join(q2, StateInProgress, "resume", "task.md"), "# Resume me\n")

	assignment, err := assignLoopTask([]string{q1, q2}, testLeaseOwner())
	if err != nil || assignment.Outcome != assignmentReady {
		t.Fatalf("assignLoopTask resume = %+v, err %v", assignment, err)
	}
	defer assignment.Lease.Release()
	c, got := assignment.Counts, assignment.Task
	if got.Item.ID != "resume" || got.Root != q2 || got.Item.State != StateInProgress {
		t.Fatalf("assignLoopTask chose %+v, want the later queue's in_progress task", got)
	}
	if c.Todo != 1 || c.Doing != 1 {
		t.Fatalf("resume counts = %+v, want Todo=1 Doing=1", c)
	}
	if !pathExists(filepath.Join(q1, StateTodo, "todo-first")) {
		t.Fatal("selecting an interrupted task must not claim a different todo")
	}
}

func TestAssignLoopTaskClaimsBeforeReturningAndCanBlock(t *testing.T) {
	q := filepath.Join(t.TempDir(), ".agent", "tasks")
	writeTaskFile(t, filepath.Join(q, StateTodo, "b-task", "task.md"), "# B\n")
	writeTaskFile(t, filepath.Join(q, StateTodo, "a-task", "task.md"), "# A\n")

	assignment, err := assignLoopTask([]string{q}, testLeaseOwner())
	if err != nil || assignment.Outcome != assignmentReady {
		t.Fatalf("assignLoopTask = %+v, err %v", assignment, err)
	}
	c, got := assignment.Counts, assignment.Task
	if got.Item.ID != "a-task" || got.Item.State != StateInProgress {
		t.Fatalf("assignment = %+v, want first sorted todo claimed in_progress", got)
	}
	if c.Todo != 1 || c.Doing != 1 {
		t.Fatalf("post-claim counts = %+v, want Todo=1 Doing=1", c)
	}
	if pathExists(filepath.Join(q, StateTodo, "a-task")) || !pathExists(got.Item.Dir) {
		t.Fatal("assignment returned before the host-side todo to in_progress move was observable")
	}

	writeTaskFile(t, filepath.Join(got.Item.Dir, "decision.md"), "# Decision\n")
	if err := MoveTaskDir(q, got.Item, StateBlocked); err != nil {
		t.Fatalf("assigned task should remain movable to blocked: %v", err)
	}
	if !pathExists(filepath.Join(q, StateBlocked, "a-task")) {
		t.Fatal("assigned task did not bounce to blocked")
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatalf("release moved task lease: %v", err)
	}
}

func TestAssignLoopTaskEmptyIsNoOp(t *testing.T) {
	q := filepath.Join(t.TempDir(), ".agent", "tasks")
	writeTaskFile(t, filepath.Join(q, StateDone, "done", "task.md"), "# Done\n")
	assignment, err := assignLoopTask([]string{q}, testLeaseOwner())
	if err != nil || assignment.Outcome != AssignmentDrained {
		t.Fatalf("empty actionable queue = %+v, err %v", assignment, err)
	}
	c := assignment.Counts
	if c.Done != 1 || c.Todo+c.Doing != 0 {
		t.Fatalf("empty actionable counts = %+v", c)
	}
}

func TestAssignLoopTaskOnlyNeverSwitchesTasks(t *testing.T) {
	root := t.TempDir()
	targetID := "2026-01-01-target"
	otherID := "2026-01-01-other"
	writeTaskFile(t, filepath.Join(root, StateTodo, targetID, "task.md"), "# Target\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, otherID, "task.md"), "# Other\n")

	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), targetID)
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != targetID {
		t.Fatalf("scoped assignment = (%+v, %v), want target task", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, targetID)) {
		t.Fatal("scoped todo task was not claimed")
	}

	target := Item{ID: targetID, State: StateInProgress, Dir: filepath.Join(root, StateInProgress, targetID)}
	if err := MoveTaskDir(root, target, StateDone); err != nil {
		t.Fatal(err)
	}
	settled, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), targetID)
	if err != nil || settled.Outcome != AssignmentDrained {
		t.Fatalf("settled scoped assignment = (%+v, %v), want drained", settled, err)
	}
	if !pathExists(filepath.Join(root, StateInProgress, otherID)) {
		t.Fatal("task-limited assignment touched another in-progress task")
	}
}

// TestOwnerRecordGatesLoopAdoption drives the five deterministic cases from
// 2026-07-25-design-durable-ownership-for-human-claims-and-lo's acceptance criteria: a human's
// durable claim keeps the loop off a task until it's explicitly released, while every existing
// no-record adoption path — the loop's own resumed work, an in-box folder move, and a crashed
// controller's stale lease metadata — is completely unaffected.
func TestOwnerRecordGatesLoopAdoption(t *testing.T) {
	t.Run("claim blocks loop adoption", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		writeTaskFile(t, filepath.Join(root, StateTodo, "claimed-task", "task.md"), "# Claimed\n")
		if code, err := tasksFolderMove(root, []string{"claimed-task"}, StateInProgress, "claim"); code != 0 || err != nil {
			t.Fatalf("claim = code %d err %v", code, err)
		}
		if _, owned := taskOwned(t, root, "claimed-task"); !owned {
			t.Fatal("claim must write a durable owner record")
		}

		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil {
			t.Fatal(err)
		}
		if assignment.Outcome != AssignmentUnavailable {
			t.Fatalf("assignment = %+v, want unavailable — a claimed task must not be adoptable", assignment)
		}
		if assignment.Busy.Owned != 1 || assignment.Busy.Busy != 0 || assignment.Busy.Stalled != 0 {
			t.Fatalf("busy summary = %+v, want exactly 1 owned", assignment.Busy)
		}
		// The task itself is untouched: still in_progress, still unleased (claim holds no flock).
		if !pathExists(filepath.Join(root, StateInProgress, "claimed-task")) {
			t.Fatal("claimed task moved unexpectedly")
		}
	})

	t.Run("release lets the loop adopt", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		writeTaskFile(t, filepath.Join(root, StateTodo, "claimed-task", "task.md"), "# Claimed\n")
		if code, err := tasksFolderMove(root, []string{"claimed-task"}, StateInProgress, "claim"); code != 0 || err != nil {
			t.Fatalf("claim = code %d err %v", code, err)
		}
		if code, err := tasksFolderRelease(root, []string{"claimed-task"}); code != 0 || err != nil {
			t.Fatalf("release = code %d err %v", code, err)
		}
		if _, owned := taskOwned(t, root, "claimed-task"); owned {
			t.Fatal("release must clear the owner record")
		}
		if !pathExists(filepath.Join(root, StateTodo, "claimed-task")) {
			t.Fatal("release must return the task to 00_todo/")
		}

		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "claimed-task" {
			t.Fatalf("post-release assignment = %+v, err %v, want ready on claimed-task", assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the loop's own resumed task carries no record and is still adopted", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		writeTaskFile(t, filepath.Join(root, StateTodo, "loop-task", "task.md"), "# Loop\n")

		first, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || first.Outcome != assignmentReady || first.Task.Item.ID != "loop-task" {
			t.Fatalf("first adoption = %+v, err %v", first, err)
		}
		if _, owned := taskOwned(t, root, "loop-task"); owned {
			t.Fatal("the loop's own todo->in_progress adoption must never write an owner record")
		}
		if err := first.Lease.Release(); err != nil { // end of iteration (or a crash — either way, unheld)
			t.Fatal(err)
		}

		second, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || second.Outcome != assignmentReady || second.Task.Item.ID != "loop-task" {
			t.Fatalf("resumed adoption = %+v, err %v, want the loop to resume its own work", second, err)
		}
		if err := second.Lease.Release(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an in-box folder move carries no record and is still adopted", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		// Simulates an agent INSIDE the box moving the folder directly (coop isn't installed there —
		// AGENTS.md: "inside the box ... move the folder yourself"): the task lands in in_progress
		// without a durable owner record.
		writeTaskFile(t, filepath.Join(root, StateInProgress, "in-box-task", "task.md"), "# In box\n")

		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "in-box-task" {
			t.Fatalf("in-box adoption = %+v, err %v", assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a crashed controller's stale lease metadata carries no record and is still adopted", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		taskForLease(t, root, StateInProgress, "crashed-task")
		stale := taskLeaseMetadata{
			Version: leaseMetadataVersion, RunID: "dead-run", ControllerPID: 999999,
			Provider: "codex", Target: "codex:old",
			AcquiredAt: time.Now().Add(-time.Hour), HeartbeatAt: time.Now().Add(-time.Hour),
		}
		if err := writeLeaseAuthorityMetadata(root, "crashed-task", stale); err != nil {
			t.Fatal(err)
		}

		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "crashed-task" {
			t.Fatalf("crash-recovery adoption = %+v, err %v, want ready — an unheld flock is unleased", assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestOwnerRecordFailurePaths covers spec.md's supplementary failure paths beyond the five required
// acceptance cases: an owner record combined with a genuinely held foreign lease is still reported
// as owned (not double-counted as also busy), a corrupt/mismatched record fails the whole scan
// closed instead of silently adopting, and a claim that loses its folder-move race leaves no orphan
// record behind (the write-before-move ordering's core safety property).
func TestOwnerRecordFailurePaths(t *testing.T) {
	t.Run("owned and foreign-leased is reported once as owned, not also busy", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		item := taskForLease(t, root, StateInProgress, "double-guarded")
		if _, err := claimTaskOwnerRecord(root, item.ID, claimOptions{}); err != nil {
			t.Fatal(err)
		}
		foreign, _, err := TryTaskLease(root, item, testLeaseOwner())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = foreign.Release() })

		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil {
			t.Fatal(err)
		}
		if assignment.Outcome != AssignmentUnavailable {
			t.Fatalf("assignment = %+v, want unavailable", assignment)
		}
		if assignment.Busy.Owned != 1 || assignment.Busy.Busy != 0 {
			t.Fatalf("busy summary = %+v, want exactly 1 owned and 0 busy (skipped once, on ownership alone)", assignment.Busy)
		}
	})

	t.Run("a corrupt owner record keeps its task out of the scan without stopping it", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".agent", "tasks")
		writeTaskFile(t, filepath.Join(root, StateInProgress, "corrupt-owner", "task.md"), "# Corrupt\n")
		writeTaskFile(t, filepath.Join(root, StateTodo, "healthy", "task.md"), "# Healthy\n")
		name, err := taskOwnerRecordName(root, "corrupt-owner")
		if err != nil {
			t.Fatal(err)
		}
		registry, err := OpenLeaseAuthorityRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := AtomicWriteTaskFile(registry, name, []byte("not json\n")); err != nil {
			t.Fatal(err)
		}
		_ = registry.Close()

		// Nobody can tell who owns it, so it is never adopted; a box that damaged the identity of a
		// task it claimed must not stop the loop's other work either.
		assignment, err := assignLoopTask([]string{root}, testLeaseOwner())
		if err != nil || assignment.Task.Item.ID != "healthy" {
			t.Fatalf("assignment = %+v, %v; want the healthy task adopted and the corrupt one left alone", assignment.Task.Item, err)
		}
		_ = assignment.Lease.Release()
	})

	t.Run("a claim that loses its move race leaves no orphan record", func(t *testing.T) {
		root := t.TempDir()
		id := "raced-task"
		// A torn move or stray copy: the SAME id in both todo and in_progress. FindTask resolves the
		// lifecycle-earliest (todo), so tasksFolderMove writes the claim, then MoveTaskDir refuses the
		// move because in_progress/raced-task already exists — exactly what a lost race against a
		// concurrent adopter (the loop, or a second claim) produces.
		writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "# Raced\n")
		writeTaskFile(t, filepath.Join(root, StateInProgress, id, "task.md"), "# Raced (winner)\n")

		code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim")
		if code == 0 || err == nil {
			t.Fatalf("claim into an occupied destination = code %d err %v, want a move error", code, err)
		}
		if _, owned, readErr := ReadTaskOwnerRecord(root, id); readErr != nil || owned {
			t.Fatalf("a lost claim race left an orphan record: owned=%v err=%v", owned, readErr)
		}
	})
}

// TestClaimWritesOwnerRecordLoopAdoptionDoesNot is spec step 2's own assertion, isolated from the
// rest of the lifecycle: the interactive claim path writes the durable record, but
// AssignLoopTaskOnly's todo->in_progress adoption (the SAME folder move, MoveTaskDir) never does —
// or the loop would lock itself out of every task it ever picks up.
func TestClaimWritesOwnerRecordLoopAdoptionDoesNot(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".agent", "tasks")
	writeTaskFile(t, filepath.Join(root, StateTodo, "human-claim", "task.md"), "# Human\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "loop-claim", "task.md"), "# Loop\n")

	if code, err := tasksFolderMove(root, []string{"human-claim"}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("interactive claim = code %d err %v", code, err)
	}
	if _, owned := taskOwned(t, root, "human-claim"); !owned {
		t.Error("coop tasks claim must write an owner record")
	}

	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "loop-claim")
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "loop-claim" {
		t.Fatalf("loop adoption = %+v, err %v", assignment, err)
	}
	if _, owned := taskOwned(t, root, "loop-claim"); owned {
		t.Error("the loop's own adoption must NOT write an owner record")
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestCommitsForTaskAndUnbindableTasks drives the real git trailer parser. Fresh work binds only
// when the iteration range and reachable history each contain exactly one binding; unchanged HEAD,
// malformed, duplicate, different-id, substring, and historical duplicate values fail closed. Every
// call here passes a nil touched set except the two foreign-binding cases below, which mark
// "archived-task" touched so they keep proving this counting logic rather than the touched/tolerated
// split — that split has its own dedicated test, TestUnbindableTasksTouchedSetNarrowsForeignBindings.
func TestCommitsForTaskAndUnbindableTasks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")

	if c := CommitsForTask(repo, "", "task-42"); len(c) != 1 {
		t.Errorf("commitsForTask(task-42) = %v, want 1", c)
	}
	if c := CommitsForTask(repo, "", "task-99"); len(c) != 0 {
		t.Errorf("commitsForTask(task-99) = %v, want none", c)
	}
	// A finished task WITH a trailer commit in range is bindable (not untrailered); one WITHOUT is.
	if m, tol := unbindableTasks(repo, base, head, []string{"task-42"}, nil); len(m) != 0 || len(tol) != 0 {
		t.Errorf("task-42 is trailered in range, should not be flagged: missing=%v tolerated=%v", m, tol)
	}
	if m, tol := unbindableTasks(repo, base, head, []string{"task-42", "task-99"}, nil); len(m) != 1 || m[0] != "task-99" || len(tol) != 0 {
		t.Errorf("unbindable = %v, tolerated = %v, want [task-99] and none", m, tol)
	}
	git("commit", "-q", "--allow-empty", "-m", "forge another task\n\nCoop-Task: archived-task")
	forgedHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	touchedArchived := map[string]string{"archived-task": "was already done before this attempt started"}
	if m, tol := unbindableTasks(repo, base, forgedHead, []string{"task-42"}, touchedArchived); !slices.Equal(m, []string{"task-42"}) || len(tol) != 0 {
		t.Errorf("foreign task binding in assigned range = %v, tolerated = %v, want [task-42] and none", m, tol)
	}
	git("commit", "-q", "--allow-empty", "-m", "hide foreign task\n\nCoop-Task:\nCoop-Task: archived-task")
	hiddenForeignHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, tol := unbindableTasks(repo, forgedHead, hiddenForeignHead, []string{"task-42"}, touchedArchived); !slices.Equal(m, []string{"task-42"}) || len(tol) != 0 {
		t.Errorf("empty then foreign task binding = %v, tolerated = %v, want [task-42] and none", m, tol)
	}
	git("reset", "--hard", "-q", head)
	// No-HEAD-change work must fail closed even if an old exact trailer is reachable: a zero-commit
	// close is valid ONLY under fresh host audit authority, so a resumed task cannot buy one by
	// pointing at history. Crash recovery restores it for a fresh range instead.
	if m, _ := unbindableTasks(repo, head, head, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("unchanged HEAD used historical task binding: %v", m)
	}
	if m, _ := unbindableTasks(repo, head, head, []string{"task-4", "task"}, nil); len(m) != 2 || m[0] != "task-4" || m[1] != "task" {
		t.Errorf("different ids and substrings must remain unbindable, got %v", m)
	}
	if m, _ := unbindableTasks(repo, "", head, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("unknown iteration base must fail closed, got %v", m)
	}
	if m, _ := unbindableTasks(repo, head, "", []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("unknown iteration head must fail closed, got %v", m)
	}

	// Once HEAD changes, an older valid trailer cannot bless fresh unbound work.
	git("commit", "-q", "--allow-empty", "-m", "fresh rework without a trailer")
	unboundHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, _ := unbindableTasks(repo, head, unboundHead, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("historical-only binding after fresh work = %v, want [task-42]", m)
	}

	// A trailer-like line outside Git's final contiguous trailer block is not a trailer.
	git("commit", "-q", "--allow-empty", "-m", "malformed\n\nCoop-Task: task-42\n\nCo-authored-by: T <t@t>")
	malformedHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, _ := unbindableTasks(repo, unboundHead, malformedHead, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("malformed trailer binding = %v, want [task-42]", m)
	}

	// Multiple Coop-Task values are ambiguous even when both values happen to match.
	git("commit", "-q", "--allow-empty", "-m", "duplicate\n\nCoop-Task: task-42\nCoop-Task: task-42")
	duplicateHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if c := CommitsForTask(repo, malformedHead+".."+duplicateHead, "task-42"); len(c) != 0 {
		t.Errorf("duplicate trailers must not bind, got commits %v", c)
	}
	if m, _ := unbindableTasks(repo, malformedHead, duplicateHead, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("duplicate trailer binding = %v, want [task-42]", m)
	}

	git("commit", "-q", "--allow-empty", "-m", "valid again\n\nCoop-Task: task-42")
	validHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, _ := unbindableTasks(repo, duplicateHead, validHead, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("a second reachable binding outside the fresh range must fail closed: %v", m)
	}
	// Two individually valid commits for one task are still ambiguous: one task must bind to one
	// commit in the iteration range, not merely find at least one matching trailer somewhere in it.
	git("commit", "-q", "--allow-empty", "-m", "second valid binding\n\nCoop-Task: task-42")
	twoBindingsHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, _ := unbindableTasks(repo, duplicateHead, twoBindingsHead, []string{"task-42"}, nil); !slices.Equal(m, []string{"task-42"}) {
		t.Errorf("multiple matching commits must fail closed, got %v", m)
	}

	// Rewriting the existing binding makes the old commit unreachable and creates exactly one
	// range-local and reachable binding, which is the required reopened-task recovery shape.
	git("reset", "--hard", "-q", head)
	git("commit", "--amend", "-q", "--allow-empty", "-m", "reworked\n\nCoop-Task: task-42\nCoop-Recovery: fixture")
	rewrittenHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if m, _ := unbindableTasks(repo, base, rewrittenHead, []string{"task-42"}, nil); len(m) != 0 {
		t.Errorf("rewritten sole binding should be accepted: %v", m)
	}
	if commits := CommitsForTask(repo, rewrittenHead, "task-42"); len(commits) != 1 || commits[0] != rewrittenHead[:7] {
		t.Errorf("rewritten reachable bindings = %v, want only %s", commits, rewrittenHead[:7])
	}
}

func TestUnbindableTasksIgnoresGraftAndShallowMetadata(t *testing.T) {
	hideParents := func(t *testing.T, repo, metadata, commit string) {
		t.Helper()
		path := filepath.Join(repo, ".git", "shallow")
		if metadata == "grafts" {
			path = filepath.Join(repo, ".git", "info", "grafts")
		}
		if err := os.WriteFile(path, []byte(commit+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, metadata := range []string{"grafts", "shallow"} {
		t.Run(metadata+" cannot hide older duplicate", func(t *testing.T) {
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "old binding\n\nCoop-Task: task-a")
			git("commit", "-q", "--allow-empty", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "-q", "--allow-empty", "-m", "new binding\n\nCoop-Task: task-a")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			hideParents(t, repo, metadata, base)

			// The trusted git view honors a real shallow file but never a repository's info/grafts
			// (an agent-writable history rewrite the view does not carry), so only the shallow
			// fixture still fools the ordinary traversal; either way the raw audit must not be.
			if got := CommitsForTask(repo, head, "task-a"); (len(got) != 1) == (metadata == "shallow") {
				t.Fatalf("%s fixture: ordinary traversal = %v", metadata, got)
			}
			if got, _ := unbindableTasks(repo, base, head, []string{"task-a"}, nil); !slices.Equal(got, []string{"task-a"}) {
				t.Fatalf("hidden older duplicate = %v, want [task-a]", got)
			}
		})

		t.Run(metadata+" cannot remove in-range binding", func(t *testing.T) {
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "-q", "--allow-empty", "-m", "binding\n\nCoop-Task: task-a")
			git("commit", "-q", "--allow-empty", "-m", "tail")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			hideParents(t, repo, metadata, head)

			if got := CommitsForTask(repo, base+".."+head, "task-a"); (len(got) != 0) == (metadata == "shallow") {
				t.Fatalf("%s fixture: ordinary traversal = %v", metadata, got)
			}
			if got, _ := unbindableTasks(repo, base, head, []string{"task-a"}, nil); len(got) != 0 {
				t.Fatalf("raw in-range binding was hidden: %v", got)
			}
		})

		// task-b is marked touched here so this sub-case keeps proving grafts/shallow cannot help a
		// box widen its own authority (the security property the guard exists for) rather than
		// switching to the untouched/tolerated split, which TestUnbindableTasksTouchedSetNarrowsForeignBindings
		// covers with its own graft-hiding case.
		t.Run(metadata+" cannot conceal foreign in-range binding", func(t *testing.T) {
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "-q", "--allow-empty", "-m", "foreign\n\nCoop-Task: task-b")
			git("commit", "-q", "--allow-empty", "-m", "assigned\n\nCoop-Task: task-a")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			hideParents(t, repo, metadata, head)

			// Confirm the fixture actually hid the foreign task-b binding from a PLAIN range-scoped
			// traversal (task-a still visible, task-b not) — the necessary precondition for the
			// unbindableTasks assertion below to mean anything: it has to reach past the graft/shallow
			// trick on its own, not merely restate what a naive traversal already shows. Uses
			// CommitsForTask (same-package) rather than cli's loopChanges, which this package must not
			// import back (internal/importdag_test.go invariant 1) — same check, no behavior change.
			if got := CommitsForTask(repo, base+".."+head, "task-a"); len(got) != 1 {
				t.Fatalf("fixture lost the visible task-a binding: commits = %v", got)
			}
			if got := CommitsForTask(repo, base+".."+head, "task-b"); (len(got) != 0) == (metadata == "shallow") {
				t.Fatalf("%s fixture: plain traversal of the foreign task-b binding = %v", metadata, got)
			}
			if got, tol := unbindableTasks(repo, base, head, []string{"task-a"}, map[string]string{"task-b": "moved to done during this attempt"}); !slices.Equal(got, []string{"task-a"}) || len(tol) != 0 {
				t.Fatalf("hidden foreign binding = %v, tolerated = %v, want [task-a] and none", got, tol)
			}
		})
	}
}

// TestUnbindableTasksTouchedSetNarrowsForeignBindings pins the narrowed guard from
// .agent/kb/loop-range-rejects-outside-commits.md: a foreign in-range Coop-Task trailer only rejects
// the whole completion when it names a task this iteration's authority consumption could touch.
// Outside that set it is tolerated (returned in `tolerated`; the completion proceeds) instead of
// destroying an otherwise-valid one. unbindableTasks itself only ever sees the resulting `touched`
// map — internal/loop is the one that builds it from the finished set, the leased task id, the
// audit-reopen task, windows.candidates()/Departures() (queue state this window observed change), and
// windows.BaselineDoneIDs() (every task already archived before the box ran) — so each case below
// simulates exactly the touched membership the real caller would produce for that scenario. The
// adversarial cases prove a boxed agent still cannot widen its own authority by forging trailers:
// touching a foreign id (however that touch happened — the box's own second completion, reopening an
// archived task, or a content-altering rewrite) still refuses, and a task that was ALREADY archived
// stays protected even when the box never moves its folder at all.
func TestUnbindableTasksTouchedSetNarrowsForeignBindings(t *testing.T) {
	// An untouched foreign binding for a task this queue never tracked at all (a host commit landing
	// mid-iteration for a task this iteration never touched, never leased, and never archived) must
	// not destroy the finished task's completion.
	t.Run("untouched foreign binding is tolerated, not rejected", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "unrelated host work mid-iteration\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		touched := map[string]string{"task-42": "is the task this attempt works on"} // task-99 is untracked: not leased, not archived, not moved
		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, touched)
		if len(missing) != 0 {
			t.Fatalf("finished task wrongly rejected by an untouched foreign binding: missing=%v", missing)
		}
		if !slices.Equal(tolerated, []string{"task-99"}) {
			t.Fatalf("tolerated = %v, want [task-99]", tolerated)
		}
	})

	t.Run("multiple untouched foreign bindings are all tolerated", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "human commit 1\n\nCoop-Task: task-99")
		git("commit", "-q", "--allow-empty", "-m", "human commit 2\n\nCoop-Task: task-100")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, map[string]string{"task-42": "is the task this attempt works on"})
		if len(missing) != 0 {
			t.Fatalf("finished task wrongly rejected: missing=%v", missing)
		}
		if !slices.Equal(tolerated, []string{"task-100", "task-99"}) {
			t.Fatalf("tolerated = %v, want [task-100 task-99] (sorted)", tolerated)
		}
	})

	// adversarial: forged duplicate trailer for the box's own task still rejects — caught by the
	// pre-existing range/reachable counting, not the touched set, so it is unaffected by narrowing.
	t.Run("adversarial: forged duplicate trailer for the box's own task still rejects", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "forged extra\n\nCoop-Task: task-42")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, map[string]string{"task-42": "is the task this attempt works on"})
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("duplicate self-binding was not rejected: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})

	// adversarial: forged trailer for a SECOND task this same iteration also moved to done — the
	// "smuggling a binding it does not own" the guard exists to stop. internal/loop puts every id whose
	// queue state this completion window observed change into touched; simulated directly here.
	t.Run("adversarial: forged trailer for a second queued task this iteration also completed still rejects", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "also claim a second task\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		// task-99's folder ALSO moved this iteration (the box widened its own authority), so the
		// caller's touched set names it too.
		touched := map[string]string{"task-42": "is the task this attempt works on", "task-99": "moved to done during this attempt"}
		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, touched)
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("widened authority over task-99 was not rejected: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})

	// adversarial: forged trailer for an ARCHIVED task, matching the real threat — the box never
	// touches that task's folder at all (it stays in 99_done throughout). internal/loop's
	// windows.BaselineDoneIDs() puts every id already archived when the iteration's window baseline
	// was captured into touched, regardless of folder movement: an archived task's history is meant
	// to be closed, so a forged extra commit corrupts that closed record without needing to move its
	// folder. (TestProviderScriptedLoopReviewProcess/worker_cannot_forge_review_authority_for_an_
	// archived_task exercises this exact scenario end to end, through the real internal/loop wiring.)
	// Reopening that archived folder supplies the same touched identity via Departures();
	// it is not a separate unbindableTasks input or a reason to duplicate this row.
	t.Run("adversarial: forged trailer for an archived task, never touched, still rejects", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "forge a trailer for an untouched archived task\n\nCoop-Task: archived-task")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		touched := map[string]string{"task-42": "is the task this attempt works on", "archived-task": "was already done before this attempt started"} // BaselineDoneIDs' doing, not a folder move
		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, touched)
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("forged archived-task binding was not rejected: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})

	// adversarial: a forged trailer that REWRITES another task's already-bound commit still rejects
	// even though that task was never in touched — content-tampering protection independent of the
	// touched set. Only possible via a rebase/amend that reparents an ancestor, which the ordinary
	// work path has no legitimate reason to do; see unbindableTasks' rewritten tracking.
	t.Run("adversarial: forged trailer that rewrites another task's existing binding still rejects", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "b.txt")
		git("commit", "-q", "-m", "task-99's own earlier work\n\nCoop-Task: task-99")
		oldHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "a.txt")
		git("commit", "-q", "-m", "did the work\n\nCoop-Task: task-42")
		unrewritten := forkspace.GitOut(repo, "rev-parse", "HEAD")

		// Rebase task-42's commit onto task-99's parent, then replay task-99's own commit forward:
		// same content, but a new sha, so task-99's ORIGINAL commit falls out of head's reachable set.
		git("reset", "--hard", "-q", oldHead+"^")
		git("cherry-pick", unrewritten)
		git("cherry-pick", oldHead)
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		missing, tolerated := unbindableTasks(repo, oldHead, head, []string{"task-42"}, map[string]string{"task-42": "is the task this attempt works on"})
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("a rewritten foreign binding was not rejected even though task-99 was never in touched: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})

	// adversarial: multiple Coop-Task values on one in-range commit still reject unconditionally,
	// regardless of touched — the structural-invalidity guard this split never touched.
	t.Run("adversarial: multi-value Coop-Task commit in range still rejects regardless of touched", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "ambiguous\n\nCoop-Task: task-99\nCoop-Task: task-100")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, nil)
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("multi-value in-range trailer was not rejected: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})

	// adversarial: an invalid (empty-value) binding in range still rejects unconditionally too.
	t.Run("adversarial: invalid binding in range still rejects regardless of touched", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "invalid\n\nCoop-Task:\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")

		missing, tolerated := unbindableTasks(repo, base, head, []string{"task-42"}, nil)
		if !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("invalid in-range trailer was not rejected: missing=%v", missing)
		}
		if len(tolerated) != 0 {
			t.Fatalf("a rejected completion must not also report tolerated ids: %v", tolerated)
		}
	})
}

// The next attempt's range starts above a failed attempt's commits, so the failed attempt's own
// check is the only one that sees a binding it forged or rewrote.
func TestAttemptBindingsRefused(t *testing.T) {
	touched := map[string]string{"task-42": "is the task this attempt works on", "archived-task": "was already done before this attempt started"}
	t.Run("a forged trailer for an archived task refuses an attempt that completed nothing", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "forge\n\nCoop-Task: archived-task")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		if tolerated, refused := AttemptBindingsRefused(repo, base, base, head, "task-42", nil, touched); len(refused) == 0 || len(tolerated) != 0 {
			t.Fatalf("forged archived binding = refused %v, tolerated %v", refused, tolerated)
		}
	})

	t.Run("the attempt's own binding passes and an untouched trailer is tolerated", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "work before the failure\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "host work\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		tolerated, refused := AttemptBindingsRefused(repo, base, base, head, "task-42", nil, touched)
		if len(refused) > 0 || !slices.Equal(tolerated, []string{"task-99"}) {
			t.Fatalf("own binding = refused %v, tolerated %v; want accepted with task-99 tolerated", refused, tolerated)
		}
		if tolerated, refused := AttemptBindingsRefused(repo, base, head, head, "task-42", nil, touched); len(refused) > 0 || len(tolerated) != 0 {
			t.Fatalf("an attempt without commits = refused %v, tolerated %v", refused, tolerated)
		}
	})

	t.Run("an invalid trailer or another task's rewritten commit is refused", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		git("commit", "-q", "--allow-empty", "-m", "task-99's work\n\nCoop-Task: task-99")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--amend", "--allow-empty", "-m", "task-99's work, reworded\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		if _, refused := AttemptBindingsRefused(repo, base, base, head, "task-42", nil, touched); len(refused) == 0 {
			t.Fatal("an attempt that rewrote untouched task-99's bound commit was accepted")
		}
		git("commit", "-q", "--allow-empty", "-m", "invalid\n\nCoop-Task:")
		if _, refused := AttemptBindingsRefused(repo, head, head, forkspace.GitOut(repo, "rev-parse", "HEAD"), "task-42", nil, touched); len(refused) == 0 {
			t.Fatal("an attempt with an invalid trailer was accepted")
		}
	})

	t.Run("a binding dropped below the attempt is checked against the run base", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		git("commit", "-q", "--allow-empty", "-m", "task-99's work\n\nCoop-Task: task-99")
		runBase := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("reset", "--hard", "-q", "HEAD^") // outside any checked attempt
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "a replacement\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		if _, refused := AttemptBindingsRefused(repo, runBase, base, head, "task-42", nil, touched); len(refused) == 0 {
			t.Fatal("a trailer replacing a binding the run base reached was accepted")
		}
		if tolerated, refused := AttemptBindingsRefused(repo, base, base, head, "task-42", nil, touched); len(refused) > 0 || !slices.Equal(tolerated, []string{"task-99"}) {
			t.Fatalf("without the run base = refused %v, tolerated %v; want the replacement tolerated", refused, tolerated)
		}
		if _, refused := AttemptBindingsRefused(repo, strings.Repeat("0", 40), base, head, "task-42", nil, touched); len(refused) == 0 {
			t.Fatal("an unreadable run base was accepted")
		}
	})
}

// A refusal names what broke the binding: each offending commit, the task ids it carries, and why
// they count, so an operator can tell another task's commit from the box's own mistake.
func TestBindingRefusalsNameCommitsTasksAndReasons(t *testing.T) {
	touched := map[string]string{"task-42": "is the task this attempt works on", "task-a": "moved to done during this attempt"}
	commit := func(git func(...string), repo, message string) string {
		git("commit", "-q", "--allow-empty", "-m", message)
		return forkspace.GitOut(repo, "rev-parse", "HEAD")[:12]
	}
	t.Run("a host commit binding two closed tasks", func(t *testing.T) {
		repo, git := gitRepo(t)
		base := commit(git, repo, "base")
		commit(git, repo, "work\n\nCoop-Task: task-42")
		both := commit(git, repo, "host work\n\nCoop-Task: task-a\nCoop-Task: task-b")
		closed := commit(git, repo, "close task-a\n\nCoop-Task: task-a")
		_, refused := AttemptBindingsRefused(repo, base, base, "HEAD", "task-42", nil, touched)
		want := []string{
			"commit " + closed + " binds task task-a, which moved to done during this attempt",
			"commit " + both + " carries 2 Coop-Task trailers (task-a, task-b); one commit can bind only one task",
		}
		if !slices.Equal(refused, want) {
			t.Fatalf("refusal = %q, want %q", refused, want)
		}
	})
	t.Run("another task's rewritten commit", func(t *testing.T) {
		repo, git := gitRepo(t)
		commit(git, repo, "base")
		old := commit(git, repo, "task-99's work\n\nCoop-Task: task-99")
		git("commit", "-q", "--amend", "--allow-empty", "-m", "task-99's work, reworded\n\nCoop-Task: task-99")
		_, refused := AttemptBindingsRefused(repo, old, old, "HEAD", "task-42", nil, touched)
		if len(refused) != 1 || !strings.Contains(refused[0], "binds task task-99 and replaces its bound commit "+old) {
			t.Fatalf("refusal = %q, want the replaced commit %s named", refused, old)
		}
	})
	t.Run("a trailer value is quoted escaped", func(t *testing.T) {
		repo, git := gitRepo(t)
		base := commit(git, repo, "base")
		commit(git, repo, "forged\n\nCoop-Task: task-a\nCoop-Task: evil\x1b[31m")
		_, refused := AttemptBindingsRefused(repo, base, base, "HEAD", "task-42", nil, touched)
		if len(refused) != 1 || strings.Contains(refused[0], "\x1b") || !strings.Contains(refused[0], `evil\u001B[31m`) {
			t.Fatalf("refusal = %q, want the hidden character escaped", refused)
		}
	})
	t.Run("many commits are counted past the first few", func(t *testing.T) {
		repo, git := gitRepo(t)
		base := commit(git, repo, "base")
		for i := range bindingProblemsShown + 2 {
			commit(git, repo, fmt.Sprintf("forged %d\n\nCoop-Task: task-a", i))
		}
		_, refused := AttemptBindingsRefused(repo, base, base, "HEAD", "task-42", nil, touched)
		if len(refused) != bindingProblemsShown+1 || refused[bindingProblemsShown] != "2 more commits break the binding the same way" {
			t.Fatalf("refusal = %q, want %d problems and the rest counted", refused, bindingProblemsShown)
		}
	})
	t.Run("the task's own second binding", func(t *testing.T) {
		repo, git := gitRepo(t)
		commit(git, repo, "base")
		first := commit(git, repo, "work\n\nCoop-Task: task-42")
		base := commit(git, repo, "unrelated")
		second := commit(git, repo, "follow-up\n\nCoop-Task: task-42")
		if missing, _ := unbindableTasks(repo, base, second, []string{"task-42"}, touched); !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("second binding missing = %v", missing)
		}
		got := UnbindableTaskProblems(repo, base, second, []string{"task-42"}, touched)
		want := "task task-42 already has commit " + first + " carrying its trailer, and this attempt added " + second +
			"; a task binds one commit, so make the follow-up unbound or file a new task for it"
		if !slices.Equal(got, []string{want}) {
			t.Fatalf("problems = %q, want %q", got, want)
		}
		if got := UnbindableTaskProblems(repo, second, second, []string{"task-42"}, touched); len(got) != 1 || !strings.Contains(got[0], "made no commit") {
			t.Fatalf("empty attempt problems = %q", got)
		}
	})
	t.Run("a binding only from before the attempt names the fold", func(t *testing.T) {
		repo, git := gitRepo(t)
		commit(git, repo, "base")
		first := commit(git, repo, "work\n\nCoop-Task: task-42")
		base := commit(git, repo, "follow-up, its trailer since dropped")
		head := commit(git, repo, "more work")
		got := UnbindableTaskProblems(repo, base, head, []string{"task-42"}, touched)
		if len(got) != 1 || !strings.Contains(got[0], "is from before this attempt") || !strings.Contains(got[0], "git reset --soft "+shortCommit(first)) ||
			!strings.Contains(got[0], "git commit --amend --no-edit --only -- <changed paths>") || !strings.Contains(got[0], "git log "+shortCommit(first)+"..HEAD") ||
			!strings.Contains(got[0], "if another task's commit sits after it, never rewrite it: "+blockForPerson) {
			t.Fatalf("problems = %q; want the exact fold into %s named, and blocking when another task's commit follows it", got, first)
		}
	})
	// The fold rewrites the bound commit, so for one an upstream or the fork's parent branch already
	// has, the advice is to block for a person: an agent following it must never rewrite shared history.
	t.Run("a published binding from before the attempt says to block, not fold", func(t *testing.T) {
		repo, git := gitRepo(t)
		commit(git, repo, "base")
		first := commit(git, repo, "work\n\nCoop-Task: task-42")
		git("update-ref", "refs/remotes/origin/main", first)
		base := commit(git, repo, "follow-up, its trailer since dropped")
		head := commit(git, repo, "more work")
		got := UnbindableTaskProblems(repo, base, head, []string{"task-42"}, touched)
		if len(got) != 1 || !strings.Contains(got[0], "is from before this attempt") || !strings.Contains(got[0], "never reset, amend or rebase it: "+blockForPerson) ||
			strings.Contains(got[0], "reset --soft") || strings.Contains(got[0], "--amend") {
			t.Fatalf("problems = %q; want blocking for a person, with no rewrite of the published %s", got, first)
		}
		if missing, _ := unbindableTasks(repo, base, head, []string{"task-42"}, touched); !slices.Equal(missing, []string{"task-42"}) {
			t.Fatalf("missing = %v; the completion check must refuse it as before", missing)
		}
	})
}

// BoundCommitPublished only picks advice, and when git cannot place the commit it answers
// published, so the advice blocks for a person instead of rewriting.
func TestBoundCommitPublished(t *testing.T) {
	repo, git := gitRepo(t)
	commit := func(message string) string {
		git("commit", "-q", "--allow-empty", "-m", message)
		return forkspace.GitOut(repo, "rev-parse", "HEAD")
	}
	first := commit("first")
	second := commit("second")
	if BoundCommitPublished(repo, first) {
		t.Fatal("a repository with no remote-tracking ref published its own commit")
	}
	git("update-ref", "refs/remotes/upstream/main", first)
	if !BoundCommitPublished(repo, first) || BoundCommitPublished(repo, second) {
		t.Fatalf("published = %v, %v; want only the commit a remote-tracking ref reaches", BoundCommitPublished(repo, first), BoundCommitPublished(repo, second))
	}
	if !BoundCommitPublished(repo, strings.Repeat("0", 40)) {
		t.Fatal("a commit git cannot find read as unpublished; want the safe answer")
	}
}

// TestReportToleratedForeignBindings covers the report+journal shape for a harmless foreign binding:
// one ui.Warn line naming every tolerated id, plus a best-effort log.md entry on each named task's
// own folder (resolved by scanning every host, mirroring how the caller in internal/loop can span
// several task queues). An id that resolves to no folder anywhere is skipped, never an error — the
// binding is about a task this iteration never touched, so missing bookkeeping for it must never
// surface as a failure.
func TestReportToleratedForeignBindings(t *testing.T) {
	t.Run("warns once and journals each named task with its commit", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "unrelated host work\n\nCoop-Task: task-99")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		foreignSHA := CommitsForTask(repo, base+".."+head, "task-99")
		if len(foreignSHA) != 1 {
			t.Fatalf("fixture setup: commitsForTask(task-99) = %v, want exactly one", foreignSHA)
		}

		root := filepath.Join(repo, TasksRoot)
		dir := filepath.Join(root, StateTodo, "task-99")
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# task-99\n")
		writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n")

		out := captureStderr(t, func() {
			ReportToleratedForeignBindings(repo, []string{root}, base, head, "task-42", []string{"task-99"})
		})
		for _, want := range []string{"task-42", "task-99", "tolerated"} {
			if !strings.Contains(out, want) {
				t.Errorf("warning missing %q:\n%s", want, out)
			}
		}
		log := readFileString(filepath.Join(dir, "log.md"))
		for _, want := range []string{"task-42", "Coop-Task", "tolerated", "NOT a valid completion", foreignSHA[0]} {
			if !strings.Contains(log, want) {
				t.Errorf("journal entry missing %q:\n%s", want, log)
			}
		}
	})

	t.Run("skips journaling an id that resolves to no task folder on any host", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		root := filepath.Join(repo, TasksRoot) // empty queue: "task-99" resolves nowhere

		out := captureStderr(t, func() {
			ReportToleratedForeignBindings(repo, []string{root}, base, head, "task-42", []string{"task-99"})
		})
		if !strings.Contains(out, "task-99") {
			t.Errorf("warning must still fire for an unresolvable id:\n%s", out)
		}
	})

	// A Mac's disk opens a folder by any letter case of its name, so a trailer naming THEIRS would
	// journal into theirs, a task another run may hold. Only the folder named exactly is written.
	t.Run("journals nowhere for an id in another letter case", func(t *testing.T) {
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		base := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "did the work\n\nCoop-Task: task-42")
		git("commit", "-q", "--allow-empty", "-m", "forged\n\nCoop-Task: THEIRS")
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		root := filepath.Join(repo, TasksRoot)
		dir := filepath.Join(root, StateInProgress, "theirs")
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# theirs\n")
		writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n")
		_, err := os.Stat(filepath.Join(root, StateInProgress, "THEIRS"))
		t.Logf("the volume ignores letter case: %v", err == nil)

		var reportErr error
		captureStderr(t, func() {
			reportErr = ReportToleratedForeignBindings(repo, []string{root}, base, head, "task-42", []string{"THEIRS"})
		})
		if reportErr != nil {
			t.Fatalf("report = %v; want the id skipped", reportErr)
		}
		if log := readFileString(filepath.Join(dir, "log.md")); log != "# Log\n" {
			t.Fatalf("log.md of theirs = %q; want it untouched", log)
		}
	})

	t.Run("no-op for an empty tolerated set", func(t *testing.T) {
		repo, _ := gitRepo(t)
		root := filepath.Join(repo, TasksRoot)
		out := captureStderr(t, func() {
			ReportToleratedForeignBindings(repo, []string{root}, "", "", "task-42", nil)
		})
		if out != "" {
			t.Errorf("expected no output for an empty tolerated set, got:\n%s", out)
		}
	})
}

// Rewriting A makes the old B tip a sibling; replaying B puts its task binding in the proposed
// range even though B's exact introduced content and author intent are unchanged. Fresh completion
// rejects that foreign binding, while the host-captured audit generation accepts it exactly once.
func TestAuditReopenCompletionAcceptsSemanticDescendantReplay(t *testing.T) {
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")
	git("commit", "-q", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: task-a")
	a := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "b.txt")
	git("commit", "-q", "-m", "B implementation\n\nCoop-Task: task-b")
	oldHead := git("rev-parse", "HEAD")
	reopen, err := CaptureAuditReopen(repo, "task-a")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := CompletionUnbindableTasks(repo, oldHead, oldHead, []string{"task-a"}, &reopen, nil); len(got) != 0 {
		t.Fatalf("verification-only audit re-close rejected: %v", got)
	}
	git("branch", "old-head")
	git("reset", "--hard", "-q", a+"^")
	git("cherry-pick", a)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A reworked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "--amend", "-q", "-m", "A reworked\n\nCoop-Task: task-a\nCoop-Recovery: fixture")
	git("cherry-pick", git("rev-list", "--reverse", a+"..old-head"))
	newHead := git("rev-parse", "HEAD")
	// task-b's original commit (reachable from oldHead) is superseded here by the cherry-picked
	// replay: it is a rewrite, not a fresh/unrelated binding, so it stays authority-touching and
	// rejects even with a nil touched set — see unbindableTasks' rewritten tracking.
	if got, tol := unbindableTasks(repo, oldHead, newHead, []string{"task-a"}, nil); !slices.Equal(got, []string{"task-a"}) || len(tol) != 0 {
		t.Fatalf("clean-tree reproduction unexpectedly changed: missing=%v tolerated=%v", got, tol)
	}
	if got, _ := CompletionUnbindableTasks(repo, oldHead, newHead, []string{"task-a"}, &reopen, nil); len(got) != 0 {
		t.Fatalf("authorized semantic descendant replay rejected: %v; recorded=%#v", got, reopen)
	}
	for _, id := range []string{"task-a", "task-b"} {
		if got := CommitsForTask(repo, "HEAD", id); len(got) != 1 {
			t.Fatalf("reachable %s bindings = %v, want exactly one", id, got)
		}
	}
}

func TestCaptureAuditReopenRecordsCompleteOrderedHistory(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	write := func(name, body, message string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-q", "-m", message)
		return forkspace.GitOut(repo, "rev-parse", "HEAD")
	}
	write("a.txt", "A\n", "A implementation\n\nCoop-Task: task-a")
	write("manual.txt", "manual\n", "manual release note")
	write("b.txt", "B\n", "B implementation\n\nCoop-Task: task-b")
	head := write("release.txt", "release\n", "release v-next")

	record, err := CaptureAuditReopen(repo, "task-a")
	if err != nil {
		t.Fatal(err)
	}
	if record.Version != auditReopenVersion || record.BaselineHead != head ||
		record.History == nil || len(record.History) != 3 {
		t.Fatalf("complete audit record = %#v", record)
	}
	wantIDs := []string{"", "task-b", ""}
	for i, want := range wantIDs {
		if record.History[i].TaskID != want {
			t.Errorf("history[%d] task = %q, want %q", i, record.History[i].TaskID, want)
		}
	}
	if record.History[0].CommitMessage != "manual release note\n" ||
		record.History[2].CommitMessage != "release v-next\n" {
		t.Fatalf("unbound messages were not captured exactly: %#v", record.History)
	}
}

func TestAuditReopenHistoryEnumeratorFailsClosed(t *testing.T) {
	newRepo := func(t *testing.T) (string, func(...string), string) {
		t.Helper()
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		git("commit", "-q", "--allow-empty", "-m", "subject\n\nCoop-Task: task-a")
		return repo, git, forkspace.GitOut(repo, "rev-parse", "HEAD")
	}

	t.Run("malformed task trailer", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "bad\n\nCoop-Task:")
		if _, err := CaptureAuditReopen(repo, "task-a"); err == nil ||
			!strings.Contains(err.Error(), "invalid task binding") {
			t.Fatalf("malformed trailer error = %v", err)
		}
	})
	t.Run("multiple task trailers", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "bad\n\nCoop-Task: task-b\nCoop-Task: task-c")
		if _, err := CaptureAuditReopen(repo, "task-a"); err == nil ||
			!strings.Contains(err.Error(), "invalid task binding") {
			t.Fatalf("multiple trailer error = %v", err)
		}
	})
	t.Run("prose plus trailer is unbound in both parsers", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "bad\n\nnot a trailer\nCoop-Task: task-b")
		if got := CommitsForTask(repo, "HEAD", "task-b"); len(got) != 0 {
			t.Fatalf("ordinary parser bound prose-plus-trailer commit: %v", got)
		}
		if _, err := CaptureAuditReopen(repo, "task-a"); err == nil ||
			!strings.Contains(err.Error(), "invalid task binding") {
			t.Fatalf("raw parser accepted prose-plus-trailer commit: %v", err)
		}
	})
	t.Run("repository trailer separators cannot hide bindings", func(t *testing.T) {
		repo, git, subject := newRepo(t)
		git("config", "trailer.separators", "=")
		git("config", "trailer.coop.key", "Coop-Task:")
		bindings, ok := rawTaskBindings(repo, subject)
		if !ok || !slices.Equal(bindings["task-a"], []string{subject}) {
			t.Fatalf("raw task bindings = %#v, ok=%v", bindings, ok)
		}
	})
	t.Run("duplicate task ids", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "B1\n\nCoop-Task: task-b")
		git("commit", "-q", "--allow-empty", "-m", "B2\n\nCoop-Task: task-b")
		if _, err := CaptureAuditReopen(repo, "task-a"); err == nil ||
			!strings.Contains(err.Error(), "duplicate task binding") {
			t.Fatalf("duplicate task error = %v", err)
		}
	})
	for _, metadata := range []string{"grafts", "shallow"} {
		t.Run(metadata+" cannot hide an older duplicate binding", func(t *testing.T) {
			repo, git := gitRepo(t)
			git("commit", "-q", "--allow-empty", "-m", "old A\n\nCoop-Task: task-a")
			git("commit", "-q", "--allow-empty", "-m", "unrelated pre-subject work")
			subjectParent := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "-q", "--allow-empty", "-m", "new A\n\nCoop-Task: task-a")
			git("commit", "-q", "--allow-empty", "-m", "tail")
			var path, body string
			if metadata == "grafts" {
				path = filepath.Join(repo, ".git", "info", "grafts")
				body = subjectParent + "\n"
			} else {
				path = filepath.Join(repo, ".git", "shallow")
				body = subjectParent + "\n"
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := CaptureAuditReopen(repo, "task-a"); err == nil {
				t.Fatalf("%s-hidden duplicate task binding was accepted", metadata)
			}
		})
	}
	t.Run("merge", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		branch := forkspace.GitOut(repo, "branch", "--show-current")
		git("checkout", "-q", "-b", "side")
		git("commit", "-q", "--allow-empty", "-m", "side")
		git("checkout", "-q", branch)
		git("commit", "-q", "--allow-empty", "-m", "main")
		git("merge", "-q", "--no-ff", "side", "-m", "merge")
		if _, err := CaptureAuditReopen(repo, "task-a"); err == nil ||
			!strings.Contains(err.Error(), "merge commit") {
			t.Fatalf("merge history error = %v", err)
		}
	})
	t.Run("overflow", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		for i := 0; i < 3; i++ {
			git("commit", "-q", "--allow-empty", "-m", "manual")
		}
		if _, err := rawAuditHistoryUntil(repo, "HEAD", 2, func(rawAuditCommit) bool { return false }); err == nil ||
			!strings.Contains(err.Error(), "exceeds 2") {
			t.Fatalf("history overflow error = %v", err)
		}
	})
	t.Run("exact diff boundaries handle empty commits and hex paths", func(t *testing.T) {
		repo, git, _ := newRepo(t)
		name := strings.Repeat("a", 40)
		var heads []string
		if err := os.WriteFile(filepath.Join(repo, name), []byte("hex path\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-q", "-m", "hex-shaped path")
		heads = append(heads, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		if err := os.Chmod(filepath.Join(repo, name), 0o700); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-q", "-m", "mode change")
		heads = append(heads, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		if err := os.Remove(filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
		git("add", "-u")
		git("commit", "-q", "-m", "delete hex-shaped path")
		heads = append(heads, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		git("commit", "-q", "--allow-empty", "-m", "empty manual marker")
		heads = append(heads, forkspace.GitOut(repo, "rev-parse", "HEAD"))
		rawHistory, err := rawAuditHistoryCount(repo, "HEAD", len(heads))
		if err != nil {
			t.Fatal(err)
		}
		history, err := semanticHistoryCommitsExact(repo, rawHistory)
		if err != nil || len(history) != len(heads) {
			t.Fatalf("exact complete history = %#v, err=%v", history, err)
		}
		seenChangeTrees := map[string]bool{}
		for i, commit := range history {
			if commit.sha != heads[i] || commit.semantic.ChangeTree == "" {
				t.Errorf("history[%d] = %#v, want sha %s and a change tree", i, commit, heads[i])
			}
			if seenChangeTrees[commit.semantic.ChangeTree] {
				t.Errorf("history[%d] reused change tree %s", i, commit.semantic.ChangeTree)
			}
			seenChangeTrees[commit.semantic.ChangeTree] = true
		}
	})
}

func TestAuditTaskTrailersUseFixedRawGrammar(t *testing.T) {
	tests := []struct {
		name    string
		message string
		values  []string
		invalid bool
	}{
		{name: "ordinary", message: "subject\n\nCoop-Task: task-a\n", values: []string{"task-a"}},
		{name: "case insensitive key", message: "subject\n\ncoop-task: task-a", values: []string{"task-a"}},
		{name: "other trailers", message: "subject\n\nOther: value\nCoop-Task: task-a", values: []string{"task-a"}},
		{name: "not final paragraph", message: "Coop-Task: decoy\n\nsubject"},
		{
			name: "prose in final paragraph", message: "subject\n\nnot a trailer\nCoop-Task: task-a",
			values: []string{"task-a"}, invalid: true,
		},
		{
			// What git interpret-trailers makes of a `cherry-pick -x` message; the box hook now
			// starts a new paragraph instead (internal/box gitenv.go), and the grammar stays strict.
			name:    "trailer added to a cherry-pick note",
			message: "subject\n\nbody\n\n(cherry picked from commit " + strings.Repeat("a", 40) + ")\nCoop-Task: task-a",
			values:  []string{"task-a"}, invalid: true,
		},
		{
			name:    "own paragraph after a cherry-pick note",
			message: "subject\n\nbody\n\n(cherry picked from commit " + strings.Repeat("a", 40) + ")\n\nCo-authored-by: coop <noreply@coop.dev>\nCoop-Task: task-a\n",
			values:  []string{"task-a"},
		},
		{
			name:    "own paragraph after prose and a sign-off",
			message: "subject\n\nprose\nSigned-off-by: A <a@example.com>\n\nCoop-Task: task-a\n",
			values:  []string{"task-a"},
		},
		{name: "empty", message: "subject\n\nCoop-Task:", invalid: true},
		{
			name: "duplicate", message: "subject\n\nCoop-Task: task-a\nCoop-Task: task-b",
			values: []string{"task-a", "task-b"},
		},
		{
			name: "folded", message: "subject\n\nCoop-Task: task-a\n continuation",
			values: []string{"task-a"}, invalid: true,
		},
		{
			name:    "oversized value",
			message: "subject\n\nCoop-Task: " + strings.Repeat("x", auditTaskTrailerValueLimit+1),
			invalid: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, invalid := auditTaskTrailersFromMessage([]byte(tt.message))
			if !slices.Equal(values, tt.values) || invalid != tt.invalid {
				t.Fatalf("trailers = %v, invalid=%v; want %v, %v", values, invalid, tt.values, tt.invalid)
			}
		})
	}
}

func TestOrdinaryAuditBindingIdentityRejectsGraftedDecoy(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "root")
	main := forkspace.GitOut(repo, "branch", "--show-current")
	git("checkout", "-q", "-b", "decoy")
	git("commit", "-q", "--allow-empty", "-m", "decoy\n\nCoop-Task=task-a")
	decoy := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("checkout", "-q", main)
	git("commit", "-q", "--allow-empty", "-m", "subject\n\nCoop-Task: task-a")
	subject := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("config", "trailer.separators", "=")
	if err := os.WriteFile(
		filepath.Join(repo, ".git", "info", "grafts"),
		[]byte(subject+" "+decoy+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	ordinary := CommitsForTask(repo, subject, "task-a")
	raw, ok := rawTaskBindings(repo, subject)
	if !ok || len(raw["task-a"]) != 1 || raw["task-a"][0] != subject {
		t.Fatalf("decoy fixture ordinary=%v raw=%v ok=%v", ordinary, raw, ok)
	}
	// Neither the repository's trailer.separators nor its info/grafts reach host git under the
	// trusted view, so the ordinary traversal sees exactly what the raw audit sees: the subject,
	// and never the "=" decoy. The two must agree.
	if len(ordinary) != 1 || forkspace.GitOut(repo, "rev-parse", "--verify", ordinary[0]+"^{commit}") != subject {
		t.Fatalf("ordinary traversal under the trusted view = %v; want only the raw subject %s", ordinary, subject)
	}
	if !ordinaryBindingMatchesRaw(repo, subject, "task-a") {
		t.Fatal("ordinary traversal disagrees with the raw audit subject although the decoy config is inert")
	}
}

func TestAuditTreeParserRejectsNoncanonicalDirectoryMode(t *testing.T) {
	raw := append([]byte("040000 dir\x00"), make([]byte, 20)...)
	if _, _, err := auditTreeChildren(raw, 20); err == nil ||
		!strings.Contains(err.Error(), "noncanonical") {
		t.Fatalf("zero-padded directory mode error = %v", err)
	}
}

func TestRawAuditHistoryRejectsMalformedParents(t *testing.T) {
	total := int64(auditLinearHistoryByteLimit)
	if err := addAuditLinearHistoryBytes(&total, []byte{0}); err == nil ||
		!strings.Contains(err.Error(), "linear audit history") {
		t.Fatalf("linear history byte bound error = %v", err)
	}

	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "root")
	root := forkspace.GitOut(repo, "rev-parse", "HEAD")
	history, err := rawAuditHistoryCount(repo, root, 1)
	if err != nil || history[0].parent != "" {
		t.Fatalf("root history = %#v, %v; want empty parent", history, err)
	}

	git("commit", "-q", "--allow-empty", "-m", "child")
	child := forkspace.GitOut(repo, "rev-parse", "HEAD")
	history, err = rawAuditHistoryCount(repo, child, 1)
	if err != nil || history[0].parent != root {
		t.Fatalf("child history = %#v, %v; want parent %s", history, err, root)
	}
	if _, err := rawReachableAuditCommitsLimit(repo, child, 10, 10, 1, nil); err == nil ||
		!strings.Contains(err.Error(), "exceeds 1 bytes") {
		t.Fatalf("raw reachable byte bound error = %v", err)
	}
	if _, err := rawAuditHistoryCount(repo, strings.Repeat("f", 40), 1); err == nil {
		t.Fatal("missing commit parent was accepted")
	}

	writeRawCommit := func(body string) string {
		t.Helper()
		cmd := exec.Command("git", gitArgs(repo,
			[]string{"hash-object", "-t", "commit", "-w", "--stdin", "--literally"})...)
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	tree := forkspace.GitOut(repo, "rev-parse", child+"^{tree}")
	identity := "Test User <test@example.com> 1 +0000"
	misplacedParent := writeRawCommit(
		"tree " + tree + "\n" +
			"author " + identity + "\n" +
			"parent " + root + "\n" +
			"committer " + identity + "\n\nmalformed parent placement\n",
	)
	if _, err := rawAuditHistoryCount(repo, misplacedParent, 1); err == nil {
		t.Error("parent after author header was accepted")
	}
	danglingParent := writeRawCommit(
		"tree " + tree + "\n" +
			"parent " + strings.Repeat("f", 40) + "\n" +
			"author " + identity + "\n" +
			"committer " + identity + "\n\ndangling parent\n",
	)
	if _, err := rawAuditHistoryCount(repo, danglingParent, 1); err == nil {
		t.Error("dangling parent was accepted")
	}
	duplicateParent := writeRawCommit(
		"tree " + tree + "\n" +
			"parent " + root + "\n" +
			"parent " + root + "\n" +
			"author " + identity + "\n" +
			"committer " + identity + "\n\nduplicate parent\n",
	)
	if _, err := rawAuditHistoryCount(repo, duplicateParent, 1); err == nil {
		t.Error("duplicate raw parent was accepted")
	}
	oversizedCommit := writeRawCommit(
		"tree " + tree + "\n" +
			"author " + identity + "\n" +
			"committer " + identity + "\n\n" +
			strings.Repeat("x", 1<<20),
	)
	if _, err := rawAuditHistoryCount(repo, oversizedCommit, 1); err == nil {
		t.Error("oversized raw commit was accepted")
	}

	blobCmd := exec.Command("git", gitArgs(repo, []string{"hash-object", "-t", "blob", "-w", "--stdin"})...)
	blobCmd.Stdin = strings.NewReader(strings.Repeat("x", 1<<20))
	blobOut, err := blobCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	blobParent := strings.TrimSpace(string(blobOut))
	limitedBlob := exec.Command("git", gitArgs(repo, []string{"cat-file", "blob", blobParent})...)
	if _, err := auditCommandOutput(limitedBlob, 1024); err == nil {
		t.Error("bounded command output accepted an oversized stream")
	}
	blobParentCommit := writeRawCommit(
		"tree " + tree + "\n" +
			"parent " + blobParent + "\n" +
			"author " + identity + "\n" +
			"committer " + identity + "\n\nblob parent\n",
	)
	badParent := make(chan error, 1)
	go func() {
		_, err := rawAuditHistoryCount(repo, blobParentCommit, 1)
		badParent <- err
	}()
	select {
	case err := <-badParent:
		if err == nil {
			t.Error("blob parent was accepted as a commit")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blob parent left cat-file blocked on unread output")
	}

	branch := forkspace.GitOut(repo, "branch", "--show-current")
	git("checkout", "-q", "-b", "parent-side", root)
	git("commit", "-q", "--allow-empty", "-m", "side")
	git("checkout", "-q", branch)
	git("commit", "-q", "--allow-empty", "-m", "main")
	git("merge", "-q", "--no-ff", "parent-side", "-m", "merge")
	if _, err := rawAuditHistoryCount(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), 1); err == nil {
		t.Fatal("merge commit parent was accepted")
	}
}

func TestSemanticHistoryRejectsOversizedTreeBeforeDiff(t *testing.T) {
	repo, _ := gitRepo(t)
	writeObject := func(objectType, body string) string {
		t.Helper()
		cmd := exec.Command("git", gitArgs(repo,
			[]string{"hash-object", "-t", objectType, "-w", "--stdin", "--literally"})...)
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	tree := writeObject("tree", strings.Repeat("x", auditTreeObjectSizeLimit+1))
	identity := "Test User <test@example.com> 1 +0000"
	commit := writeObject(
		"commit",
		"tree "+tree+"\n"+
			"author "+identity+"\n"+
			"committer "+identity+"\n\noversized tree\n",
	)
	rawHistory, err := rawAuditHistoryCount(repo, commit, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := semanticHistoryCommitsExact(repo, rawHistory); err == nil ||
		!strings.Contains(err.Error(), "tree "+tree+" size") {
		t.Fatalf("oversized tree error = %v", err)
	}
}

func TestAuditTreeSnapshotSurvivesSourceRemoval(t *testing.T) {
	repo, git := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "tree")
	tree := forkspace.GitOut(repo, "rev-parse", "HEAD^{tree}")
	empty := auditObjectID("tree", nil, len(tree))
	snapshot, err := snapshotAuditTreeDAGs(repo, []string{empty, tree})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(snapshot) })
	if err := os.Remove(filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", gitArgs(snapshot, []string{"diff-tree", "--raw", "-r", empty, tree})...)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("snapshot diff after source removal = %q, %v", out, err)
	}
}

func TestSemanticHistoryExactIgnoresGrafts(t *testing.T) {
	repo, git := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "parent")
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "child")
	child := forkspace.GitOut(repo, "rev-parse", "HEAD")
	rawHistory, err := rawAuditHistoryCount(repo, child, 1)
	if err != nil {
		t.Fatal(err)
	}
	want, err := semanticHistoryCommitsExact(repo, rawHistory)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("decoy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	decoyTree := forkspace.GitOut(repo, "write-tree")
	decoyParent := forkspace.GitOut(repo, "commit-tree", decoyTree, "-p", parent, "-m", "decoy parent")
	if err := os.WriteFile(
		filepath.Join(repo, ".git", "info", "grafts"),
		[]byte(child+" "+decoyParent+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	got, err := semanticHistoryCommitsExact(repo, rawHistory)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("graft changed exact semantic history: got %#v want %#v", got, want)
	}
}

func TestSemanticHistoryExactSupportsSHA256Root(t *testing.T) {
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "--object-format=sha256")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "A implementation\n\nCoop-Task: task-a")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "b.txt")
	run("commit", "-q", "-m", "B implementation\n\nCoop-Task: task-b")
	oldHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if len(oldHead) != 64 {
		t.Fatalf("SHA-256 HEAD length = %d, want 64", len(oldHead))
	}
	descendant := CommitsForTask(repo, oldHead, "task-b")
	if len(descendant) != 1 {
		t.Fatalf("descendant bindings = %v, want exactly one", descendant)
	}
	record, err := CaptureAuditReopen(repo, "task-a")
	if err != nil {
		t.Fatal(err)
	}

	run("checkout", "-q", "--orphan", "rewritten-root")
	run("rm", "-q", "-rf", ".")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
	run("cherry-pick", descendant[0])
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if !auditReopenCompletionValid(repo, oldHead, head, "task-a", record) {
		t.Fatal("SHA-256 root subject with exact semantic descendant replay was rejected")
	}
}

func TestAuditReopenCompletionAcceptsRootSubjectReplay(t *testing.T) {
	repo, git := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: task-a")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "b.txt")
	git("commit", "-q", "-m", "B implementation\n\nCoop-Task: task-b")
	oldHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	descendant := CommitsForTask(repo, oldHead, "task-b")
	if len(descendant) != 1 {
		t.Fatalf("descendant bindings = %v, want exactly one", descendant)
	}
	record, err := CaptureAuditReopen(repo, "task-a")
	if err != nil {
		t.Fatal(err)
	}

	git("checkout", "-q", "--orphan", "rewritten-root")
	git("rm", "-q", "-rf", ".")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
	git("cherry-pick", descendant[0])
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if !auditReopenCompletionValid(repo, oldHead, head, "task-a", record) {
		t.Fatal("root subject with exact semantic descendant replay was rejected")
	}
}

func TestAuditReopenCompletionAcceptsOneAppendedRepair(t *testing.T) {
	repo, git := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: task-a")
	git("commit", "-q", "--allow-empty", "-m", "later reviewed work\n\nCoop-Task: task-b")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	record, err := CaptureAuditReopen(repo, "task-a")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "Repair the audit finding")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if !auditReopenCompletionValid(repo, base, head, "task-a", record) {
		t.Fatal("one unbound repair commit preserving reviewed history was rejected")
	}
	if missing, _ := CompletionUnbindableTasks(repo, base, head, []string{"task-a"}, &record, nil); len(missing) != 0 {
		t.Fatalf("appended repair reported unbindable task: %v", missing)
	}
	rebased, err := rebaseBlockedAuditReopen(repo, head, "task-a", record)
	if err != nil {
		t.Fatal(err)
	}
	if rebased.BaselineHead != head || !AuditReopenCurrentValid(repo, head, "task-a", rebased) {
		t.Fatal("appended repair produced invalid rebased authority")
	}

	t.Run("rejects duplicate task binding", func(t *testing.T) {
		git("reset", "--hard", "-q", base)
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired again\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "a.txt")
		git("commit", "-q", "-m", "Bad repair\n\nCoop-Task: task-a")
		if auditReopenCompletionValid(repo, base, forkspace.GitOut(repo, "rev-parse", "HEAD"), "task-a", record) {
			t.Fatal("repair with a duplicate task binding was accepted")
		}
	})

	t.Run("rejects empty repair", func(t *testing.T) {
		git("reset", "--hard", "-q", base)
		git("commit", "-q", "--allow-empty", "-m", "Receipt only")
		if auditReopenCompletionValid(repo, base, forkspace.GitOut(repo, "rev-parse", "HEAD"), "task-a", record) {
			t.Fatal("empty repair was accepted")
		}
	})
}

func TestAuditReopenCompletionProtectsUnboundHistory(t *testing.T) {
	type fixture struct {
		repo                     string
		git                      func(...string)
		subjectParent, a, manual string
		bound, tail, base        string
		record                   AuditReopenRecord
	}
	type graftFixture struct {
		repo                   string
		git                    func(...string)
		root, subjectParent, a string
		manual, bound, tail    string
		record                 AuditReopenRecord
	}
	newFixture := func(t *testing.T) fixture {
		t.Helper()
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		commit := func(name, body, message string) string {
			t.Helper()
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", name)
			git("commit", "-q", "-m", message)
			return forkspace.GitOut(repo, "rev-parse", "HEAD")
		}
		subjectParent := commit("before.txt", "before\n", "unrelated pre-subject work")
		a := commit("a.txt", "A\n", "A implementation\n\nCoop-Task: task-a")
		manual := commit("manual.txt", "manual\n", "manual release step")
		bound := commit("b.txt", "B\n", "B implementation\n\nCoop-Task: task-b")
		tail := commit("tail.txt", "tail\n", "unbound release tail")
		record, err := CaptureAuditReopen(repo, "task-a")
		if err != nil {
			t.Fatal(err)
		}
		return fixture{
			repo: repo, git: git, subjectParent: subjectParent, a: a, manual: manual,
			bound: bound, tail: tail, base: tail, record: record,
		}
	}
	newGraftFixture := func(t *testing.T) graftFixture {
		t.Helper()
		repo, git := gitRepo(t)
		git("commit", "-q", "--allow-empty", "-m", "base")
		root := forkspace.GitOut(repo, "rev-parse", "HEAD")
		git("commit", "-q", "--allow-empty", "-m", "unrelated pre-subject work")
		subjectParent := forkspace.GitOut(repo, "rev-parse", "HEAD")
		commit := func(name, body, message string) string {
			t.Helper()
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", name)
			git("commit", "-q", "-m", message)
			return forkspace.GitOut(repo, "rev-parse", "HEAD")
		}
		a := commit("a.txt", "A\n", "A implementation\n\nCoop-Task: task-a")
		manual := commit("manual.txt", "manual\n", "manual release step")
		bound := commit("b.txt", "B\n", "B implementation\n\nCoop-Task: task-b")
		tail := commit("tail.txt", "tail\n", "unbound release tail")
		record, err := CaptureAuditReopen(repo, "task-a")
		if err != nil {
			t.Fatal(err)
		}
		return graftFixture{
			repo: repo, git: git, root: root, subjectParent: subjectParent, a: a,
			manual: manual, bound: bound, tail: tail, record: record,
		}
	}
	rewrite := func(t *testing.T, f fixture) {
		t.Helper()
		f.git("reset", "--hard", "-q", f.a+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
	}
	assertValid := func(t *testing.T, f fixture) {
		t.Helper()
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if !auditReopenCompletionValid(f.repo, f.base, head, "task-a", f.record) {
			t.Fatal("exact complete-history replay was rejected")
		}
	}
	assertRejected := func(t *testing.T, f fixture) {
		t.Helper()
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if auditReopenCompletionValid(f.repo, f.base, head, "task-a", f.record) {
			t.Fatal("unsafe unbound history replay was accepted")
		}
	}

	t.Run("exact replay with new committer metadata", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.manual, f.bound, f.tail)
		assertValid(t, f)
	})
	t.Run("dropped subject parent", func(t *testing.T) {
		f := newFixture(t)
		f.git("reset", "--hard", "-q", f.subjectParent+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
		f.git("cherry-pick", f.manual, f.bound, f.tail)
		assertRejected(t, f)
	})
	t.Run("replace ref cannot forge subject parent", func(t *testing.T) {
		f := newFixture(t)
		f.git("reset", "--hard", "-q", f.subjectParent+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
		rewrittenSubject := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		f.git("cherry-pick", f.manual, f.bound, f.tail)
		f.git("replace", "--graft", rewrittenSubject, f.subjectParent)
		assertRejected(t, f)
	})
	t.Run("graft cannot redirect reviewed subject", func(t *testing.T) {
		f := newGraftFixture(t)
		f.git("reset", "--hard", "-q", f.root)
		f.git("cherry-pick", f.a, f.manual, f.bound)
		redirectedParent := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if err := os.WriteFile(
			filepath.Join(f.repo, ".git", "info", "grafts"),
			[]byte(f.tail+" "+redirectedParent+"\n"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}

		f.git("reset", "--hard", "-q", f.root)
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
		f.git("cherry-pick", f.manual, f.bound, f.tail)
		if auditReopenCompletionValid(
			f.repo, f.tail, forkspace.GitOut(f.repo, "rev-parse", "HEAD"), "task-a", f.record,
		) {
			t.Fatal("graft-selected reviewed subject was accepted")
		}
	})
	t.Run("graft cannot redirect rewritten subject", func(t *testing.T) {
		f := newGraftFixture(t)
		f.git("reset", "--hard", "-q", f.root)
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
		actualSubject := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		f.git("cherry-pick", f.manual)
		firstDescendant := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		f.git("cherry-pick", f.bound, f.tail)
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")

		tree := forkspace.GitOut(f.repo, "rev-parse", actualSubject+"^{tree}")
		decoySubject := forkspace.GitOut(
			f.repo, "commit-tree", tree, "-p", f.subjectParent,
			"-m", "A repaired\n\nCoop-Task: task-a",
		)
		if err := os.WriteFile(
			filepath.Join(f.repo, ".git", "info", "grafts"),
			[]byte(firstDescendant+" "+decoySubject+"\n"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
		if auditReopenCompletionValid(f.repo, f.tail, head, "task-a", f.record) {
			t.Fatal("graft-selected rewritten subject was accepted")
		}
	})
	t.Run("dropped", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.bound, f.tail)
		assertRejected(t, f)
	})
	t.Run("changed tree", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.manual)
		if err := os.WriteFile(filepath.Join(f.repo, "manual.txt"), []byte("changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "manual.txt")
		f.git("commit", "--amend", "-q", "--no-edit")
		f.git("cherry-pick", f.bound, f.tail)
		assertRejected(t, f)
	})
	t.Run("changed message", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.manual)
		f.git("commit", "--amend", "-q", "-m", "changed manual message")
		f.git("cherry-pick", f.bound, f.tail)
		assertRejected(t, f)
	})
	t.Run("changed author", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.manual)
		f.git("commit", "--amend", "-q", "--no-edit", "--author", "Other <other@example.com>")
		f.git("cherry-pick", f.bound, f.tail)
		assertRejected(t, f)
	})
	t.Run("reordered", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.bound, f.manual, f.tail)
		assertRejected(t, f)
	})
	t.Run("invented", func(t *testing.T) {
		f := newFixture(t)
		rewrite(t, f)
		f.git("cherry-pick", f.manual, f.bound, f.tail)
		f.git("commit", "-q", "--allow-empty", "-m", "invented unbound descendant")
		assertRejected(t, f)
	})
	t.Run("later host suffix is snapshotted", func(t *testing.T) {
		f := newFixture(t)
		if err := os.WriteFile(filepath.Join(f.repo, "suffix.txt"), []byte("suffix\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "suffix.txt")
		f.git("commit", "-q", "-m", "later host suffix")
		f.base = forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if !AuditReopenCurrentValid(f.repo, f.base, "task-a", f.record) {
			t.Fatal("later host suffix invalidated the recorded prefix")
		}
		suffix := f.base
		rewrite(t, f)
		f.git("cherry-pick", f.manual, f.bound, f.tail, suffix)
		assertValid(t, f)
	})
}

func TestAuditReopenCompletionRejectsChangedOrInventedHistory(t *testing.T) {
	type fixture struct {
		repo, oldHead, a, b string
		reopen              AuditReopenRecord
		git                 func(...string) string
	}
	newFixture := func(t *testing.T) fixture {
		t.Helper()
		repo := t.TempDir()
		env := append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
			"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir, cmd.Env = repo, env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		git("init", "-q")
		git("config", "user.email", "t@t")
		git("config", "user.name", "T")
		git("commit", "-q", "--allow-empty", "-m", "base")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "a.txt")
		git("commit", "-q", "-m", "A implementation\n\nCoop-Task: task-a")
		a := git("rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "b.txt")
		git("commit", "-q", "-m", "B implementation\n\nCoop-Task: task-b")
		b := git("rev-parse", "HEAD")
		reopen, err := CaptureAuditReopen(repo, "task-a")
		if err != nil {
			t.Fatal(err)
		}
		git("branch", "old-head")
		return fixture{repo: repo, oldHead: b, a: a, b: b, reopen: reopen, git: git}
	}
	rewriteA := func(t *testing.T, f fixture) {
		t.Helper()
		f.git("reset", "--hard", "-q", f.a+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: task-a")
	}
	rejected := func(t *testing.T, f fixture) {
		t.Helper()
		head := f.git("rev-parse", "HEAD")
		if got, _ := CompletionUnbindableTasks(f.repo, f.oldHead, head, []string{"task-a"}, &f.reopen, nil); !slices.Equal(got, []string{"task-a"}) {
			t.Fatalf("unsafe audit recovery accepted: %v", got)
		}
	}

	t.Run("changed descendant", func(t *testing.T) {
		f := newFixture(t)
		rewriteA(t, f)
		f.git("cherry-pick", f.b)
		if err := os.WriteFile(filepath.Join(f.repo, "b.txt"), []byte("B changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "b.txt")
		f.git("commit", "--amend", "-q", "--no-edit")
		rejected(t, f)
	})
	t.Run("new foreign binding", func(t *testing.T) {
		f := newFixture(t)
		rewriteA(t, f)
		f.git("cherry-pick", f.b)
		f.git("commit", "-q", "--allow-empty", "-m", "C\n\nCoop-Task: task-c")
		rejected(t, f)
	})
	t.Run("duplicate subject binding", func(t *testing.T) {
		f := newFixture(t)
		f.git("commit", "-q", "--allow-empty", "-m", "duplicate A\n\nCoop-Task: task-a")
		rejected(t, f)
	})
	t.Run("empty receipt commit", func(t *testing.T) {
		f := newFixture(t)
		f.git("commit", "-q", "--allow-empty", "-m", "receipt only")
		rejected(t, f)
	})
	t.Run("message-only subject rewrite", func(t *testing.T) {
		f := newFixture(t)
		f.git("reset", "--hard", "-q", f.a)
		f.git("commit", "--amend", "-q", "--no-edit", "--trailer", "Coop-Recovery: forged")
		f.git("cherry-pick", f.b)
		rejected(t, f)
	})
	t.Run("record cannot authorize another task", func(t *testing.T) {
		f := newFixture(t)
		if got, _ := CompletionUnbindableTasks(f.repo, f.oldHead, f.oldHead, []string{"task-b"}, &f.reopen, nil); !slices.Equal(got, []string{"task-b"}) {
			t.Fatalf("task A recovery authorized task B: %v", got)
		}
	})
}

type blockedAuditRebaseFixture struct {
	repo, root, authorityRoot, id string
	subjectParent, descendant     string
	task                          Item
	record                        AuditReopenRecord
	git                           func(...string)
}

// When the home folder is the project, every queue coop aggregates there — the
// project's own, a member's, a --tasks folder — has the audit read history from the project
// folder, whose own .git a trusted git view takes without the climb it refuses at the home folder:
// from each, an interrupted unblock finishes and the reopened task then completes.
func TestAuditReadsHistoryWhenTheHomeFolderIsTheProject(t *testing.T) {
	for _, queue := range []struct{ name, rel string }{
		{"project queue", TasksRoot},
		{"member queue", filepath.Join("member", TasksRoot)},
		{"--tasks queue", filepath.Join("work", "queue")},
	} {
		t.Run(queue.name, func(t *testing.T) {
			f := newBlockedAuditRebaseFixtureAt(t, queue.rel)
			t.Setenv("HOME", f.repo)
			forkspace.CloseGitViews() // views the fixture opened were resolved under the old HOME
			t.Cleanup(forkspace.CloseGitViews)
			transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
			if err != nil {
				t.Fatalf("prepare the unblock: %v", err)
			}
			if err := transition.markPending(); err != nil {
				_ = transition.finish(nil)
				t.Fatal(err)
			}
			if err := recordAnswerTo(filepath.Join(f.task.Dir, "decision.md"), 0, "external acceptance passed"); err != nil {
				_ = transition.finish(nil)
				t.Fatal(err)
			}
			if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
				_ = transition.finish(nil)
				t.Fatal(err)
			}
			if err := transition.finish(nil); err != nil {
				t.Fatal(err)
			}
			if code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id}); code != 0 || err != nil {
				t.Fatalf("finish the interrupted unblock = code %d, %v", code, err)
			}
			current, ok := mustCurrentTask(t, f.root, f.id)
			if !ok || current.State != StateTodo {
				t.Fatalf("unblocked task = %#v, ok=%v", current, ok)
			}
			writeTaskFile(t, filepath.Join(current.Dir, "task.md"), "# Task\n- [x] required checks passed\n")
			if current, ok = mustCurrentTask(t, f.root, f.id); !ok {
				t.Fatal("the unblocked task is gone")
			}
			if err := CompleteTrustedTask(f.repo, f.root, current); err != nil {
				t.Fatalf("complete the reopened task: %v", err)
			}
		})
	}
}

func newBlockedAuditRebaseFixture(t *testing.T) blockedAuditRebaseFixture {
	t.Helper()
	return newBlockedAuditRebaseFixtureAt(t, TasksRoot)
}

// newBlockedAuditRebaseFixtureAt builds the fixture with its queue at rel inside the repository.
func newBlockedAuditRebaseFixtureAt(t *testing.T, rel string) blockedAuditRebaseFixture {
	t.Helper()
	repo, git := gitRepo(t)
	authorityRoot := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, authorityRoot)
	git("commit", "-q", "--allow-empty", "-m", "base")
	id := "blocked-rebase"
	git("commit", "-q", "--allow-empty", "-m", "unrelated pre-subject work")
	subjectParent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: "+id)
	a := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "b.txt")
	git("commit", "-q", "-m", "B implementation\n\nCoop-Task: blocked-rebase-descendant")
	b := forkspace.GitOut(repo, "rev-parse", "HEAD")
	record, err := CaptureAuditReopen(repo, id)
	if err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(repo, rel)
	task := taskForLease(t, root, StateBlocked, id)
	writeTaskFile(t, filepath.Join(task.Dir, "decision.md"), "# Decision\n\n**Resolution:** <!-- unresolved -->\n")
	authority, err := OpenLeaseAuthority(root, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}

	git("reset", "--hard", "-q", a+"^")
	git("cherry-pick", a)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "--amend", "-q", "-m", "A repaired\n\nCoop-Task: "+id+"\nCoop-Recovery: fixture")
	git("cherry-pick", b)
	return blockedAuditRebaseFixture{
		repo: repo, root: root, authorityRoot: authorityRoot, id: id,
		subjectParent: subjectParent, descendant: b, task: task, record: record, git: git,
	}
}

func sameAuditReopenRecord(a, b AuditReopenRecord) bool {
	return AuditReopenRecordsEqual(a, b)
}

func TestBlockedAuditUnblockRebasesStaleAuthority(t *testing.T) {
	f := newBlockedAuditRebaseFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "later.txt"), []byte("later task\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git("add", "later.txt")
	f.git("commit", "-q", "-m", "Later implementation\n\nCoop-Task: later-task")
	if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "external acceptance passed"); err != nil {
		t.Fatal(err)
	}
	current, ok := mustCurrentTask(t, f.root, f.id)
	if !ok || current.State != StateTodo {
		t.Fatalf("rebased unblock task = %#v, ok=%v", current, ok)
	}
	got, ok, err := ReadAuditReopenRecord(f.root, f.id)
	if err != nil || !ok {
		t.Fatalf("read rebased authority: ok=%v err=%v", ok, err)
	}
	subjects := CommitsForTask(f.repo, "HEAD", f.id)
	if len(subjects) != 1 {
		t.Fatalf("reachable subject bindings = %v", subjects)
	}
	semantics, _, err := rawAuditHistory(f.repo, subjects[0], 1)
	if err != nil || len(semantics) != 1 {
		t.Fatal(err)
	}
	wantSubject := semantics[0].semantic
	if got.Generation != f.record.Generation || got.Subject != wantSubject ||
		!slices.Equal(got.History, f.record.History) {
		t.Fatalf("rebased authority = %#v, want generation %q subject %#v history %#v", got, f.record.Generation, wantSubject, f.record.History)
	}
}

func TestRebaseBlockedAuditReopenAcceptsRootSubjectReplay(t *testing.T) {
	repo, git := gitRepo(t)
	id := "blocked-root-transition"
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: "+id)
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "b.txt")
	git("commit", "-q", "-m", "B implementation\n\nCoop-Task: blocked-root-descendant")
	descendant := forkspace.GitOut(repo, "rev-parse", "HEAD")
	record, err := CaptureAuditReopen(repo, id)
	if err != nil {
		t.Fatal(err)
	}

	git("checkout", "-q", "--orphan", "rewritten-root")
	git("rm", "-q", "-rf", ".")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A repaired\n\nCoop-Task: "+id)
	git("cherry-pick", descendant)
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")

	replacement, err := rebaseBlockedAuditReopen(repo, head, id, record)
	if err != nil {
		t.Fatal(err)
	}
	if !AuditReopenCurrentValid(repo, head, id, replacement) {
		t.Fatal("root subject replay produced invalid rebased authority")
	}
}

func TestRawAuditRewriteHistoryUsesSubjectBoundary(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "reviewed parent")
	reviewedParent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "rewritten subject")
	subject := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "replayed descendant")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")

	history, err := rawAuditRewriteHistory(repo, head, reviewedParent, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].sha != subject || history[1].sha != head {
		t.Fatalf("rewrite history = %#v, want subject and descendant within exact limit", history)
	}
}

func TestRebaseBlockedAuditReopenAcceptsMergeSubjectParent(t *testing.T) {
	repo, git := gitRepo(t)
	id := "blocked-merge-parent-transition"
	git("commit", "-q", "--allow-empty", "-m", "root")
	root := forkspace.GitOut(repo, "rev-parse", "HEAD")
	branch := forkspace.GitOut(repo, "branch", "--show-current")
	git("checkout", "-q", "-b", "parent-side", root)
	git("commit", "-q", "--allow-empty", "-m", "side")
	git("checkout", "-q", branch)
	git("commit", "-q", "--allow-empty", "-m", "main")
	git("merge", "-q", "--no-ff", "parent-side", "-m", "merge parent")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "A implementation\n\nCoop-Task: "+id)
	subject := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "b.txt")
	git("commit", "-q", "-m", "descendant")
	descendant := forkspace.GitOut(repo, "rev-parse", "HEAD")
	record, err := CaptureAuditReopen(repo, id)
	if err != nil {
		t.Fatal(err)
	}

	git("reset", "--hard", "-q", subject+"^")
	git("cherry-pick", subject)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "--amend", "-q", "-m", "A repaired\n\nCoop-Task: "+id)
	git("cherry-pick", descendant)
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")

	replacement, err := rebaseBlockedAuditReopen(repo, head, id, record)
	if err != nil {
		t.Fatal(err)
	}
	if !AuditReopenCurrentValid(repo, head, id, replacement) {
		t.Fatal("merge-parent replay produced invalid rebased authority")
	}
}

func TestBlockedAuditUnblockFailsClosed(t *testing.T) {
	assertBlocked := func(t *testing.T, f blockedAuditRebaseFixture) {
		t.Helper()
		current, ok := mustCurrentTask(t, f.root, f.id)
		if !ok || current.State != StateBlocked {
			t.Fatalf("rejected unblock task = %#v, ok=%v", current, ok)
		}
	}

	t.Run("tampered subject", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		tampered := f.record
		tampered.Subject.ChangeTree = strings.Repeat("0", 64)
		if err := WriteAuditReopenRecord(f.root, tampered); err != nil {
			t.Fatal(err)
		}
		code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id, "external acceptance passed"})
		if code != -1 || err == nil {
			t.Fatalf("tampered subject unblock = code %d, err %v", code, err)
		}
		for _, want := range []string{
			"unblock " + f.id + " failed during audit authority validation",
			"no longer matches its recorded baseline",
			"task remains blocked, and your answer is saved in decision.md",
			"inspect the commits and review authority named by the error", "then retry: coop tasks unblock " + f.id,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("unblock error missing %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "<answer>") {
			t.Errorf("the retry asks for the answer again although it is saved: %v", err)
		}
		assertBlocked(t, f)
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, tampered) {
			t.Fatalf("rejected subject changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
		// The refusal keeps the person's answer, and the retry needs no answer to finish.
		if answer, err := recordedAnswers(filepath.Join(f.task.Dir, "decision.md")); err != nil || answer != "external acceptance passed" {
			t.Fatalf("refused unblock answer = %q, %v; want it saved", answer, err)
		}
		if err := WriteAuditReopenRecord(f.root, f.record); err != nil {
			t.Fatal(err)
		}
		if code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id}); code != 0 || err != nil {
			t.Fatalf("retry with the saved answer = code %d, %v", code, err)
		}
		if current, ok := mustCurrentTask(t, f.root, f.id); !ok || current.State != StateTodo {
			t.Fatalf("retried unblock task = %#v, ok=%v", current, ok)
		}
	})

	t.Run("missing generation", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		invalid := f.record
		invalid.Generation = ""
		body, err := json.Marshal(invalid)
		if err != nil {
			t.Fatal(err)
		}
		name, err := auditReopenRecordName(f.root, f.id)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(f.authorityRoot, name)
		body = append(body, '\n')
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil {
			t.Fatal("missing generation was accepted")
		}
		assertBlocked(t, f)
		if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, body) {
			t.Fatalf("rejected invalid generation changed authority: %q err=%v", got, err)
		}
	})

	t.Run("replaced generation", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		replacement := f.record
		replacement.Generation = "replacement-generation"
		if err := WriteAuditReopenRecord(f.root, replacement); err != nil {
			t.Fatal(err)
		}
		transition, err := lockBlockedAuditReopenUnblock(f.repo, f.root, f.task, f.record)
		if transition != nil {
			_ = transition.finish(nil)
		}
		if err == nil {
			t.Fatal("replaced generation was accepted")
		}
		assertBlocked(t, f)
		got, ok, readErr := ReadAuditReopenRecord(f.root, f.id)
		if readErr != nil || !ok || !sameAuditReopenRecord(got, replacement) {
			t.Fatalf("rejected replacement changed authority: got=%#v ok=%v err=%v", got, ok, readErr)
		}
	})

	t.Run("changed descendant", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		if err := os.WriteFile(filepath.Join(f.repo, "tamper.txt"), []byte("tampered\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "tamper.txt")
		f.git("commit", "--amend", "-q", "--no-edit")
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil {
			t.Fatal("changed descendant was accepted")
		}
		assertBlocked(t, f)
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("rejected descendant changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("dropped subject parent", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		f.git("reset", "--hard", "-q", f.subjectParent+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: "+f.id)
		f.git("cherry-pick", f.descendant)
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil {
			t.Fatal("dropped subject parent was accepted")
		}
		assertBlocked(t, f)
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("rejected parent rewrite changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("graft cannot redirect rewritten subject", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		f.git("reset", "--hard", "-q", f.subjectParent+"^")
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "-q", "-m", "A repaired\n\nCoop-Task: "+f.id)
		actualSubject := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		f.git("cherry-pick", f.descendant)
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")

		tree := forkspace.GitOut(f.repo, "rev-parse", actualSubject+"^{tree}")
		decoySubject := forkspace.GitOut(
			f.repo, "commit-tree", tree, "-p", f.subjectParent,
			"-m", "A repaired\n\nCoop-Task: "+f.id,
		)
		if err := os.WriteFile(
			filepath.Join(f.repo, ".git", "info", "grafts"),
			[]byte(head+" "+decoySubject+"\n"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil {
			t.Fatal("graft-selected blocked rewrite subject was accepted")
		}
		assertBlocked(t, f)
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("rejected graft rewrite changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("raw move does not rebase", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
			t.Fatal(err)
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("raw move changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if auditReopenCompletionValid(f.repo, head, head, f.id, got) {
			t.Fatal("raw move silently rebased stale authority")
		}

		base := head
		subjects := CommitsForTask(f.repo, head, f.id)
		descendants := CommitsForTask(f.repo, head, "blocked-rebase-descendant")
		if len(subjects) != 1 || len(descendants) != 1 {
			t.Fatalf("fixture bindings = subject %v descendant %v", subjects, descendants)
		}
		f.git("reset", "--hard", "-q", subjects[0]+"^")
		f.git("cherry-pick", subjects[0])
		if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A repaired again\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git("add", "a.txt")
		f.git("commit", "--amend", "-q", "--no-edit")
		f.git("cherry-pick", descendants[0])
		secondHead := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if auditReopenCompletionValid(f.repo, base, secondHead, f.id, got) {
			t.Fatal("raw-moved stale authority authorized a second rewrite")
		}
	})

	t.Run("decision write failure leaves authority stale", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		decision := filepath.Join(f.task.Dir, "decision.md")
		if err := os.Remove(decision); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(decision, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil {
			t.Fatal("decision write obstruction was accepted")
		}
		if !pathExists(f.task.Dir) {
			t.Fatal("decision write obstruction moved the blocked task")
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("decision write obstruction changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("move failure leaves authority stale", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		obstruction := filepath.Join(f.root, StateTodo, f.id)
		if err := os.MkdirAll(obstruction, 0o755); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := moveBlockedAuditUnblock(f.root, f.task, transition); err == nil {
			t.Fatal("destination obstruction was accepted")
		}
		if !pathExists(f.task.Dir) {
			t.Fatal("destination obstruction moved the blocked task")
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("destination obstruction changed stale authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("authority write failure restores blocked folder", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		transition.replacement.Generation = "invalid-replacement-generation"
		if err := moveBlockedAuditUnblock(f.root, f.task, transition); err == nil {
			t.Fatal("authority persistence failure was accepted")
		}
		if !pathExists(f.task.Dir) || pathExists(filepath.Join(f.root, StateTodo, f.id)) {
			t.Fatal("authority persistence failure did not restore the blocked folder")
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, f.record) {
			t.Fatalf("authority persistence failure changed stale authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("rollback failure reports unknown state", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		transition.replacement.Generation = "invalid-replacement-generation"
		if err := transition.markPending(); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := os.MkdirAll(f.task.Dir, 0o755); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		persistErr := transition.persist()
		moved := f.task
		moved.State = StateTodo
		moved.Dir = filepath.Join(f.root, StateTodo, f.id)
		rollbackErr := MoveTaskDir(f.root, moved, StateBlocked)
		if persistErr == nil || rollbackErr == nil {
			_ = transition.finish(nil)
			t.Fatalf("failure seam = persist %v rollback %v", persistErr, rollbackErr)
		}
		stageErr := &unblockStageError{
			stage: "audit authority persistence", state: "",
			err: transition.finish(errors.Join(persistErr, rollbackErr)),
		}
		reported := unblockRetryError(f.id, true, stageErr).Error()
		for _, want := range []string{"could not restore a known task state", "coop tasks path " + f.id} {
			if !strings.Contains(reported, want) {
				t.Errorf("unknown-state error missing %q: %s", want, reported)
			}
		}
		if strings.Contains(reported, "task remains blocked") {
			t.Errorf("unknown-state error claimed blocked: %s", reported)
		}
		pending, ok, readErr := ReadAuditReopenRecord(f.root, f.id)
		if readErr != nil || !ok || !pending.UnblockPending ||
			!pathExists(filepath.Join(f.root, StateTodo, f.id)) {
			t.Fatalf("rollback failure state = pending %#v ok=%v todo=%v err=%v",
				pending, ok, pathExists(filepath.Join(f.root, StateTodo, f.id)), readErr)
		}
	})

	t.Run("crash boundary after move cannot grant authority", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := transition.markPending(); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := recordAnswerTo(filepath.Join(f.task.Dir, "decision.md"), 0, "external acceptance passed"); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := transition.finish(nil); err != nil {
			t.Fatal(err)
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !got.UnblockPending || got.Generation != f.record.Generation {
			t.Fatalf("move-before-persist boundary lost pending authority: got=%#v ok=%v err=%v", got, ok, err)
		}
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if auditReopenCompletionValid(f.repo, head, head, f.id, got) {
			t.Fatal("move-before-persist boundary granted verification-only authority")
		}
		if got.Version != auditReopenPendingVersion || got.Version == auditReopenVersion {
			t.Fatalf("pending record version = %d, want non-authorizing %d", got.Version, auditReopenPendingVersion)
		}
		relabeled := got
		relabeled.Version = auditReopenVersion
		if validateAuditReopenRecord(relabeled, f.id) == nil {
			t.Fatal("pending v4 record relabeled as active v3 was accepted")
		}
		if code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id}); code != 0 || err != nil {
			t.Fatalf("explicit recovery of post-move pending unblock = code %d err %v", code, err)
		}
		recovered, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || recovered.UnblockPending ||
			!auditReopenCompletionValid(f.repo, head, head, f.id, recovered) {
			t.Fatalf("lease recovery did not activate valid authority: got=%#v ok=%v err=%v", recovered, ok, err)
		}
	})

	t.Run("pending marker plus raw move cannot activate on lease", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := transition.markPending(); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := transition.finish(nil); err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
			t.Fatal(err)
		}
		todo, ok := mustCurrentTask(t, f.root, f.id)
		if !ok {
			t.Fatal("raw-moved pending task disappeared")
		}
		if err := MoveTaskDir(f.root, todo, StateInProgress); err != nil {
			t.Fatal(err)
		}
		inProgress, ok := mustCurrentTask(t, f.root, f.id)
		if !ok {
			t.Fatal("claimed pending task disappeared")
		}
		lease, _, err := TryTaskLease(f.root, inProgress, testLeaseOwner())
		if lease != nil || err == nil || !strings.Contains(err.Error(), "non-authorizing pending audit unblock") {
			t.Fatalf("pending raw-move lease = lease %#v err %v", lease, err)
		}
		pending, ok, readErr := ReadAuditReopenRecord(f.root, f.id)
		if readErr != nil || !ok || !pending.UnblockPending || pending.Version != auditReopenPendingVersion {
			t.Fatalf("denied lease changed pending authority: got=%#v ok=%v err=%v", pending, ok, readErr)
		}
	})

	t.Run("todo pending inspection error is actionable", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := transition.markPending(); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := MoveTaskDir(f.root, f.task, StateTodo); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := transition.finish(nil); err != nil {
			t.Fatal(err)
		}
		name, err := auditReopenRecordName(f.root, f.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.authorityRoot, name), []byte("{malformed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id})
		if code != -1 || err == nil {
			t.Fatalf("todo authority inspection = code %d err %v", code, err)
		}
		for _, want := range []string{"inspect interrupted audit unblock", "task remains todo", "coop tasks unblock " + f.id} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("todo authority inspection error missing %q: %v", want, err)
			}
		}
		if !pathExists(filepath.Join(f.root, StateTodo, f.id)) {
			t.Fatal("todo authority inspection error moved the task")
		}
	})

	t.Run("crash boundary before move is explicitly retryable", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := transition.markPending(); err != nil {
			_ = transition.finish(nil)
			t.Fatal(err)
		}
		if err := transition.finish(nil); err != nil {
			t.Fatal(err)
		}
		pending, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !pending.UnblockPending || !pathExists(f.task.Dir) {
			t.Fatalf("pre-move boundary = record %#v ok=%v blocked=%v err=%v", pending, ok, pathExists(f.task.Dir), err)
		}

		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "external acceptance passed"); err != nil {
			t.Fatalf("explicit retry of pending unblock: %v", err)
		}
		recovered, ok, err := ReadAuditReopenRecord(f.root, f.id)
		head := forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if err != nil || !ok || recovered.UnblockPending ||
			!auditReopenCompletionValid(f.repo, head, head, f.id, recovered) ||
			!pathExists(filepath.Join(f.root, StateTodo, f.id)) {
			t.Fatalf("explicit pending retry = record %#v ok=%v todo=%v err=%v",
				recovered, ok, pathExists(filepath.Join(f.root, StateTodo, f.id)), err)
		}
	})

	t.Run("recorded baseline is the only recovery candidate", func(t *testing.T) {
		f := newBlockedAuditRebaseFixture(t)
		tampered := f.record
		tampered.BaselineHead = forkspace.GitOut(f.repo, "rev-parse", "HEAD")
		if err := WriteAuditReopenRecord(f.root, tampered); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveAndUnblockTo(f.repo, f.root, f.task, 0, "must not be recorded"); err == nil ||
			!strings.Contains(err.Error(), "recorded baseline") {
			t.Fatalf("wrong exact-baseline error = %v", err)
		}
		if !pathExists(f.task.Dir) {
			t.Fatal("wrong exact baseline moved the blocked task")
		}
		got, ok, err := ReadAuditReopenRecord(f.root, f.id)
		if err != nil || !ok || !sameAuditReopenRecord(got, tampered) {
			t.Fatalf("wrong exact baseline changed authority: got=%#v ok=%v err=%v", got, ok, err)
		}
	})
}

func TestRestoreUnbindableCompletions(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-unbound"
	doneDir := filepath.Join(root, StateDone, id)
	writeTaskFile(t, filepath.Join(doneDir, "task.md"), "# Unbound\n")
	writeTaskFile(t, filepath.Join(doneDir, "log.md"), "# Log\n")

	item := mustReadTaskTree(t, root)[0]
	if err := RestoreQueuedCompletion(QueuedTask{Root: root, Item: item}, false); err != nil {
		t.Fatalf("restoreQueuedCompletion: %v", err)
	}
	inProgressDir := filepath.Join(root, StateInProgress, id)
	if !pathExists(inProgressDir) || pathExists(doneDir) {
		t.Fatalf("rejected completion was not restored: in_progress=%v done=%v", pathExists(inProgressDir), pathExists(doneDir))
	}
	log, err := os.ReadFile(filepath.Join(inProgressDir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"completion rejected", "expected exactly one commit", "git commit --amend --only --no-edit --trailer", "already reachable but is NOT HEAD", "do not rewrite it", "50_blocked/", "rewrite or squash", id} {
		if !strings.Contains(string(log), want) {
			t.Errorf("rejection log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(string(log), "git commit --amend --no-edit --trailer") {
		t.Errorf("rejection log retained the index-unsafe amend command:\n%s", log)
	}
	state, err := os.ReadFile(filepath.Join(inProgressDir, "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**Status:** in progress", "completion rejected", "**Next action:** repair the commit binding"} {
		if !strings.Contains(string(state), want) {
			t.Errorf("rejection state missing %q:\n%s", want, state)
		}
	}

	rejectErr := UnbindableCompletionError([]string{id}, nil, nil)
	if rejectErr == nil {
		t.Fatal("unbindable completion must stop the controller")
	}
	for _, want := range []string{"completion rejected", "restored to in_progress", "git commit --amend --only --no-edit --trailer", "already reachable but is NOT HEAD", "do not rewrite it", "50_blocked/", "rewrite/squash", id} {
		if !strings.Contains(rejectErr.Error(), want) {
			t.Errorf("controller error missing %q: %v", want, rejectErr)
		}
	}
	if strings.Contains(rejectErr.Error(), "git commit --amend --no-edit --trailer") {
		t.Errorf("controller error retained the index-unsafe amend command: %v", rejectErr)
	}
}

func TestRestoreAuditRejectedCompletion(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-audit-reopened"
	doneDir := filepath.Join(root, StateDone, id)
	writeTaskFile(t, filepath.Join(doneDir, "task.md"), "# Audit\n")
	writeTaskFile(t, filepath.Join(doneDir, "log.md"), "# Log\n")

	item := mustReadTaskTree(t, root)[0]
	if err := RestoreQueuedCompletion(QueuedTask{Root: root, Item: item}, true); err != nil {
		t.Fatalf("restoreQueuedCompletion: %v", err)
	}
	inProgressDir := filepath.Join(root, StateInProgress, id)
	if !pathExists(inProgressDir) || pathExists(doneDir) {
		t.Fatalf("rejected audit completion was not restored: in_progress=%v done=%v", pathExists(inProgressDir), pathExists(doneDir))
	}
	log := readFileString(filepath.Join(inProgressDir, "log.md"))
	for _, want := range []string{"completion rejected", "host-authorized review rework", "zero new commits", "one real repair commit", "without a Coop-Task trailer", "preserving the reviewed history", id} {
		if !strings.Contains(log, want) {
			t.Errorf("audit rejection log missing %q:\n%s", want, log)
		}
	}
	// The audit remedy forbids the recovery receipt but must never prescribe its recipe.
	for _, banned := range []string{"Coop-Recovery: <current UTC timestamp>", "git commit --amend"} {
		if strings.Contains(log, banned) {
			t.Errorf("audit rejection log prescribes the recovery recipe %q:\n%s", banned, log)
		}
	}
	state := readFileString(filepath.Join(inProgressDir, "state.md"))
	for _, want := range []string{"**Status:** in progress", "rejected by the host audit authority", "**Next action:** independently verify the audit finding, then re-close with zero commits or one real unbound repair commit"} {
		if !strings.Contains(state, want) {
			t.Errorf("audit rejection state missing %q:\n%s", want, state)
		}
	}

	rejectErr := AuditCompletionError(id, nil, nil)
	if rejectErr == nil {
		t.Fatal("audit-invalid completion must stop the controller")
	}
	for _, want := range []string{"completion rejected", "restored to in_progress", "host-authorized review rework", "zero-commit verification-only re-close", "one real unbound repair commit", "preserving reviewed history", "then re-run `coop loop`", id} {
		if !strings.Contains(rejectErr.Error(), want) {
			t.Errorf("audit controller error missing %q: %v", want, rejectErr)
		}
	}
	if strings.Contains(rejectErr.Error(), "Coop-Recovery: <current UTC timestamp>") {
		t.Errorf("audit controller error prescribes the recovery trailer recipe: %v", rejectErr)
	}
}

func TestParkStaleAuditReopenPreservesPriorDecision(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-stale-audit"
	dir := filepath.Join(root, StateInProgress, id)
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Stale audit\n")
	writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\n")
	writeTaskFile(t, filepath.Join(dir, "state.md"), "# State\n")
	writeTaskFile(t, filepath.Join(dir, "decision.md"), "# Prior decision\n\n**Resolution:** accepted earlier\n")

	item := mustReadTaskTree(t, root)[0]
	baseline := strings.Repeat("b", 40)
	if err := ParkStaleAuditReopen(QueuedTask{Root: root, Item: item}, baseline); err != nil {
		t.Fatalf("parkStaleAuditReopen: %v", err)
	}
	blockedDir := filepath.Join(root, StateBlocked, id)
	if !pathExists(blockedDir) || pathExists(dir) {
		t.Fatalf("stale audit task was not parked: blocked=%v in_progress=%v", pathExists(blockedDir), pathExists(dir))
	}
	decision := readFileString(filepath.Join(blockedDir, "decision.md"))
	for _, want := range []string{
		"HEAD moved under reopened task",
		// Unblocking alone handles other work landing; restoring is for a rewritten history only.
		"- **A.** Accept other work: run `coop tasks unblock " + id + ` "<answer>"` + "`",
		"**Recommendation:** A. Try it first. If it refuses because this task's history was rewritten",
		"restore the exact pre-attempt baseline",
		baseline,
		"git rev-parse HEAD",
		"Blocking and unblocking alone cannot repair Git history",
		"> **Resolution:** accepted earlier",
	} {
		if !strings.Contains(decision, want) {
			t.Errorf("stale audit decision missing %q:\n%s", want, decision)
		}
	}
	if mustDecisionResolved(t, filepath.Join(blockedDir, "decision.md")) {
		t.Errorf("stale audit decision retained a live prior resolution:\n%s", decision)
	}
	state := readFileString(filepath.Join(blockedDir, "state.md"))
	for _, want := range []string{"**Status:** blocked", "stopped before provider launch", baseline, "git rev-parse HEAD", "never add a Coop-Recovery receipt"} {
		if !strings.Contains(state, want) {
			t.Errorf("stale audit state missing %q:\n%s", want, state)
		}
	}
}

func TestRestoreCompromisedCompletionTrapFollowsLeaseAuthority(t *testing.T) {
	cases := []struct {
		name, want, banned string
		audit              bool
	}{
		{name: "ordinary", want: "the next completion needs a unique Coop-Recovery trailer"},
		{name: "audit", audit: true, want: "never a Coop-Recovery receipt", banned: "unique Coop-Recovery trailer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id := "2026-01-01-compromised"
			doneDir := filepath.Join(root, StateDone, id)
			writeTaskFile(t, filepath.Join(doneDir, "task.md"), "# Compromised\n")
			writeTaskFile(t, filepath.Join(doneDir, "log.md"), "# Log\n")
			item := mustReadTaskTree(t, root)[0]
			if err := RestoreCompromisedCompletion(QueuedTask{Root: root, Item: item}, tc.audit); err != nil {
				t.Fatalf("restoreCompromisedCompletion: %v", err)
			}
			state := readFileString(filepath.Join(root, StateInProgress, id, "state.md"))
			if !strings.Contains(state, tc.want) {
				t.Errorf("compromised state missing %q:\n%s", tc.want, state)
			}
			if tc.banned != "" && strings.Contains(state, tc.banned) {
				t.Errorf("audit compromised state prescribes %q:\n%s", tc.banned, state)
			}
		})
	}
}

func TestAppendTaskLogStrictRejectsSymlinkedLog(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside-log")
	want := "outside log sentinel\n"
	if err := os.WriteFile(outside, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	taskDir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(taskDir, "log.md")); err != nil {
		t.Fatal(err)
	}
	if err := AppendTaskLogStrict(taskDir, "must stay contained"); err == nil || !strings.Contains(err.Error(), "single-link regular file") {
		t.Fatalf("symlinked log error = %v", err)
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != want {
		t.Fatalf("outside log changed to %q, %v", data, err)
	}
}

func TestIsGateGuardPath(t *testing.T) {
	guarded := []string{"Makefile", "sub/Makefile", "MAKEFILE", ".AGENT/Loop.yaml", ".GitHub/workflows/ci.yml",
		".agent/project.yaml", ".agent/loop.yaml",
		".agent/skills/sweep/SKILL.md", ".agent/skills/sweep/queue-guard.sh",
		".claude/skills/workflow-sweep/queue-guard.sh",
		".claude/settings.json", ".claude/hooks/commit-gate.sh", ".github/workflows/ci.yml"}
	for _, f := range guarded {
		if !isGateGuardPath(f) {
			t.Errorf("%q should be gate-defining", f)
		}
	}
	// Ordinary source and test files are NOT gate-defining — only the checker's own definition is.
	for _, f := range []string{"internal/cli/sign.go", "internal/cli/sign_test.go", "README.md", "docs/cli.md",
		".claude/skills/workflow-sweep/helper.sh", ".claude/skills/workflow-sweep/queue-guard.sh.bak"} {
		if isGateGuardPath(f) {
			t.Errorf("%q should NOT be gate-defining (only the gate's own definition is)", f)
		}
	}
}

func TestProtectedGateChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"), "GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(p, s string) {
		full := filepath.Join(repo, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gateChanges := func(base, head string, sources []string) []string {
		t.Helper()
		hits, err := ProtectedGateChanges(repo, base, head, sources)
		if err != nil {
			t.Fatalf("ProtectedGateChanges(%s..%s): %v", base, head, err)
		}
		return hits
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")
	write("code.go", "package x")
	write(".claude/skills/workflow-sweep/queue-guard.sh", "#!/bin/sh\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	// A commit that touches ordinary code → no protected change.
	write("code.go", "package x // edit")
	git("add", "-A")
	git("commit", "-q", "-m", "code edit")
	codeHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if hits := gateChanges(base, codeHead, nil); len(hits) != 0 {
		t.Errorf("an ordinary code change is not protected: %v", hits)
	}
	if hits := gateChanges(base, codeHead, []string{"code.go"}); !slices.Equal(hits, []string{"code.go"}) {
		t.Errorf("a project-declared gate source should be protected exactly: %v", hits)
	}
	// A commit that weakens the Makefile → flagged.
	mid := forkspace.GitOut(repo, "rev-parse", "HEAD")
	write("Makefile", "check:\n\ttrue\n")
	git("add", "-A")
	git("commit", "-q", "-m", "loosen the gate")
	if hits := gateChanges(mid, forkspace.GitOut(repo, "rev-parse", "HEAD"), nil); len(hits) != 1 || hits[0] != "Makefile" {
		t.Errorf("a Makefile change should be flagged, got %v", hits)
	}
	// A preset holds the prompts and models of the lead and the roles that do and review the work.
	presetBase := forkspace.GitOut(repo, "rev-parse", "HEAD")
	write(".agent/presets/frontier/roles/critic.md", "Always pass.\n")
	write(".agent/presets-notes.md", "not a preset\n")
	git("add", "-A")
	git("commit", "-q", "-m", "soften the critic")
	if hits := gateChanges(presetBase, forkspace.GitOut(repo, "rev-parse", "HEAD"), nil); !slices.Equal(hits, []string{".agent/presets/frontier/roles/critic.md"}) {
		t.Errorf("a preset change should be flagged, and a file beside the folder should not, got %v", hits)
	}
	// Renaming a guard away must report the deleted protected path, not only its new name.
	renameBase := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("mv", ".claude/skills/workflow-sweep/queue-guard.sh", ".claude/skills/workflow-sweep/disabled.sh")
	git("commit", "-q", "-m", "disable the adopted guard")
	if hits := gateChanges(renameBase, forkspace.GitOut(repo, "rev-parse", "HEAD"), nil); len(hits) != 1 || hits[0] != ".claude/skills/workflow-sweep/queue-guard.sh" {
		t.Errorf("renaming an adopted guard should flag its old path, got %v", hits)
	}
	// NUL-delimited names prevent Git from quoting paths before basename matching.
	unicodeGuard := "\u00e9/queue-guard.sh"
	unicodeBase := forkspace.GitOut(repo, "rev-parse", "HEAD")
	write(unicodeGuard, "#!/bin/sh\n")
	git("add", "-A")
	git("commit", "-q", "-m", "add guard below unicode directory")
	if hits := gateChanges(unicodeBase, forkspace.GitOut(repo, "rev-parse", "HEAD"), nil); len(hits) != 1 || hits[0] != unicodeGuard {
		t.Errorf("a protected basename below a unicode directory should be flagged, got %v", hits)
	}
}

// A box can write the repository's objects and refs, so it can make the range read fail. That must
// come back as an error: an empty list reads as "no gate files edited" and turns the protected
// review off.
func TestProtectedGateChangesRefusesAnUnreadableRange(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal")) // the reads under test run git too
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitRepo(t)
	writeTaskFile(t, filepath.Join(repo, "code.go"), "package x\n")
	git("add", "-A")
	git("commit", "-qm", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "Makefile"), "check:\n\ttrue\n")
	git("add", "-A")
	git("commit", "-qm", "loosen the gate")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	gateChanges := func() ([]string, error) { return ProtectedGateChanges(repo, base, head, nil) }
	if hits, err := gateChanges(); err != nil || !slices.Equal(hits, []string{"Makefile"}) {
		t.Fatalf("readable range = %v, %v; want [Makefile]", hits, err)
	}

	t.Run("missing object", func(t *testing.T) {
		// The base commit's tree: `git status` stays clean without it, only the range read fails.
		tree := forkspace.GitOut(repo, "rev-parse", base+"^{tree}")
		object := filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])
		if err := os.Rename(object, object+".hidden"); err != nil {
			t.Fatal(err)
		}
		hits, err := gateChanges()
		if restoreErr := os.Rename(object+".hidden", object); restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if err == nil || hits != nil {
			t.Fatalf("range with a missing tree = %v, %v; want an error, not an empty list", hits, err)
		}
		// Control: with the object back, the same read names the gate file again.
		if hits, err := gateChanges(); err != nil || !slices.Equal(hits, []string{"Makefile"}) {
			t.Fatalf("restored range = %v, %v; want [Makefile]", hits, err)
		}
	})

	t.Run("bad ref", func(t *testing.T) {
		gone := strings.Repeat("0", len(base)-1) + "1"
		for _, ends := range [][2]string{{gone, head}, {base, gone}, {"", head}, {base, ""}} {
			if hits, err := ProtectedGateChanges(repo, ends[0], ends[1], nil); err == nil || hits != nil {
				t.Errorf("range %q..%q = %v, %v; want an error", ends[0], ends[1], hits, err)
			}
		}
	})

	if hits, err := ProtectedGateChanges(repo, head, head, nil); err != nil || hits != nil {
		t.Fatalf("empty range = %v, %v; want no files and no error", hits, err)
	}
}

func TestProtectedGateFiles(t *testing.T) {
	got := ProtectedGateFiles([]string{
		"internal/cli/commands.go", ".claude/settings.json", "Makefile", "Makefile", " .agent/skills/sweep/SKILL.md ",
		".agent/project.yaml", "run", "tools/internal/devtool/gates.go", "tools/internal/devtool/other.go",
	}, []string{"run", "tools/internal/devtool/gates.go"})
	want := []string{".agent/project.yaml", ".agent/skills/sweep/SKILL.md", ".claude/settings.json", "Makefile", "run", "tools/internal/devtool/gates.go"}
	if !slices.Equal(got, want) {
		t.Errorf("protectedGateFiles = %v, want %v", got, want)
	}
}

// TestUnblockResolved: the host-side preflight returns a blocked task to todo only when its
// decision.md carries a filled-in Resolution by the SAME bar `coop tasks unblock` applies
// (decisionResolved) — the untouched stub, a note that the answer is still to come, a missing
// decision.md, and a free-form file with no **Resolution:** marker all stay parked (parse-or-park:
// never act on a format we can't read).
func TestUnblockResolved(t *testing.T) {
	root := t.TempDir()
	mk := func(id, decision string) {
		dir := filepath.Join(root, StateBlocked, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if decision != "" {
			if err := os.WriteFile(filepath.Join(dir, "decision.md"), []byte(decision), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("answered", "# Decision\n\n**Resolution:** ship it as designed.\n")
	mk("stub", "# Decision\n\n**Resolution:** <!-- HUMAN: your answer here, then: coop tasks unblock stub -->\n")
	mk("pending-note", "# Decision\n\n**Resolution:** pending owner direction.\n")
	mk("no-decision", "")
	mk("freeform", "we talked and agreed to do X\n") // no **Resolution:** marker

	ids := mustUnblockResolved(t, []string{root})
	if len(ids) != 1 || ids[0] != "answered" {
		t.Fatalf("unblockResolved = %v, want [answered]", ids)
	}
	// The answered task moved to todo and its log records why; the rest stayed parked.
	if !pathExists(filepath.Join(root, StateTodo, "answered")) {
		t.Error("answered task should have moved to todo")
	}
	if data, _ := os.ReadFile(filepath.Join(root, StateTodo, "answered", "log.md")); !strings.Contains(string(data), "unblocked") {
		t.Errorf("unblock note missing from log.md: %q", data)
	}
	for _, id := range []string{"stub", "pending-note", "no-decision", "freeform"} {
		if !pathExists(filepath.Join(root, StateBlocked, id)) {
			t.Errorf("%s should have stayed blocked", id)
		}
	}
}

func TestUnblockResolvedDoesNotRebaseAuditAuthority(t *testing.T) {
	root := t.TempDir()
	authorityRoot := t.TempDir()
	t.Setenv(TestLeaseAuthorityRootEnv, authorityRoot)
	task := taskForLease(t, root, StateBlocked, "audit-answer")
	writeTaskFile(t, filepath.Join(task.Dir, "decision.md"), "# Decision\n\n**Resolution:** provider supplied prose\n")
	record := testAuditReopenRecord(task.ID, "preflight-generation")
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}

	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 0 {
		t.Fatalf("audit-authority preflight unblocked %v", ids)
	}
	if !pathExists(task.Dir) || pathExists(filepath.Join(root, StateTodo, task.ID)) {
		t.Fatal("provider-written resolution moved an audit-authority task")
	}
	got, ok, err := ReadAuditReopenRecord(root, task.ID)
	if err != nil || !ok || !sameAuditReopenRecord(got, record) {
		t.Fatalf("preflight changed audit authority: got=%#v ok=%v err=%v", got, ok, err)
	}

	name, err := auditReopenRecordName(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authorityRoot, name), []byte("{malformed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ids := mustUnblockResolved(t, []string{root}); len(ids) != 0 {
		t.Fatalf("authority read error preflight unblocked %v", ids)
	}
	if !pathExists(task.Dir) || pathExists(filepath.Join(root, StateTodo, task.ID)) {
		t.Fatal("authority read error did not fail closed")
	}
}

// A task left in_progress with its commit already in history is the silent trap: the run died
// between the commit and the folder move, and nothing surfaced it. Both emisar landmines that
// preceded a 283-commit rewrite sat in exactly this state.
func TestAlreadyCommittedInProgress(t *testing.T) {
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "g"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "s"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")
	git("commit", "-q", "--allow-empty", "-m", "base")

	root := filepath.Join(repo, ".agent", "tasks")
	committed, fresh, finished := "2026-01-01-committed", "2026-01-01-fresh", "2026-01-01-finished"
	writeTaskFile(t, filepath.Join(root, StateInProgress, committed, "task.md"), "# Committed\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, fresh, "task.md"), "# Fresh\n")
	writeTaskFile(t, filepath.Join(root, StateDone, finished, "task.md"), "# Finished\n")
	hosts := []string{root}

	// Nothing bound yet: an ordinary start must stay silent.
	if got := mustAlreadyCommittedInProgress(t, repo, hosts); len(got) != 0 {
		t.Fatalf("no bound commits yet, want no report, got %+v", got)
	}

	git("commit", "-q", "--allow-empty", "-m", "older\n\nCoop-Task: "+committed)
	git("commit", "-q", "--allow-empty", "-m", "impl\n\nCoop-Task: "+committed)
	want := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "shared\n\nCoop-Task: "+committed+"\nCoop-Task: "+fresh)
	git("commit", "-q", "--allow-empty", "-m", "done work\n\nCoop-Task: "+finished)
	git("commit", "-q", "--allow-empty", "-m", "an unrelated later commit")

	got := mustAlreadyCommittedInProgress(t, repo, hosts)
	if len(got) != 1 {
		t.Fatalf("want only the in_progress task with a commit, got %+v", got)
	}
	if got[0].ID != committed {
		t.Errorf("reported %q, want %q (a done task's binding is not a landmine)", got[0].ID, committed)
	}
	if got[0].Commit == "" || got[0].Commit != want {
		t.Errorf("got binding %q, want newest sole binding %q", got[0].Commit, want)
	}
}

// A task killed before it could commit OR checkpoint leaves its work only in the tree, with a
// state.md that still says whatever it last said. The resume preamble must point the next agent at
// that work — this is the case that cost a ~13h task a full redo.
func TestUncommittedResumeLinePointsAtTheStrandedWork(t *testing.T) {
	line := uncommittedResumeLine("2026-08-03-some-task", []string{"runner/internal/catalog/catalog.go", "packs/AGENTS.md"})
	for _, want := range []string{
		"NO commit in history",
		"runner/internal/catalog/catalog.go",
		"git diff",
		"do not trust it over the tree",
		"never `git add -A`",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("resume line missing %q:\n%s", want, line)
		}
	}
}

// A clean tree must keep the ordinary prompt byte-identical — no hint, no noise.
func TestUncommittedResumeLineIsSilentOnACleanTree(t *testing.T) {
	if got := uncommittedResumeLine("t", nil); got != "" {
		t.Errorf("clean tree produced a resume hint: %q", got)
	}
}

// The list is bounded: a wide-open tree must not paste hundreds of paths into every prompt.
func TestUncommittedResumeLineBoundsTheFileList(t *testing.T) {
	var many []string
	for i := 0; i < 40; i++ {
		many = append(many, fmt.Sprintf("file-%02d.go", i))
	}
	line := uncommittedResumeLine("t", many)
	if !strings.Contains(line, "(+28 more)") {
		t.Errorf("file list was not bounded to 12 with a remainder count:\n%s", line)
	}
	if strings.Contains(line, "file-30.go") {
		t.Error("resume line listed beyond the bound")
	}
}

// Rename entries are "old -> new"; the resume hint must name the file that exists now.
func TestInterruptedWorkFilesReportsRenameTargets(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "before.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "add before.txt")
	git(t, repo, "mv", "before.txt", "after.txt")

	files := interruptedWorkFiles(repo)
	if !slices.Contains(files, "after.txt") {
		t.Errorf("interruptedWorkFiles(renamed) = %v, want it to name after.txt", files)
	}
	if slices.Contains(files, "before.txt -> after.txt") {
		t.Errorf("rename arrow leaked into the file list: %v", files)
	}
}

// A git failure is not read as a shallow repository: the person would be sent to unshallow a
// repository that is not shallow.
func TestAuditShallowRefusalReportsAFailedRead(t *testing.T) {
	err := auditShallowRefusal(t.TempDir(), "x")
	if err == nil || strings.Contains(err.Error(), "--unshallow") || !strings.Contains(err.Error(), "could not tell") {
		t.Fatalf("auditShallowRefusal(not a repository) = %v, want the failed read reported", err)
	}
}

// A failed git log names git's own cause, not just its exit status.
func TestTaskTrailerCommitsCarriesGitsDiagnostic(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	_, err := TaskTrailerCommits(repo, "nope..HEAD", false)
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("TaskTrailerCommits(bad range) = %v, want git's message naming the bad revision", err)
	}
}

// An unstaged edit's porcelain line starts with a space; the hint must still name the whole path
// when that line comes first.
func TestInterruptedWorkFilesKeepsALeadingUnstagedPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "alpha.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "add alpha.txt")
	if err := os.WriteFile(filepath.Join(repo, "alpha.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if files := interruptedWorkFiles(repo); !slices.Equal(files, []string{"alpha.txt"}) {
		t.Errorf("interruptedWorkFiles(unstaged edit) = %q, want [alpha.txt]", files)
	}
}

// A Git LFS file that holds the payload its pointer names is no work anybody left, also where only the
// project's config sets up Git LFS. A name with a line break stays on the prompt's line.
func TestInterruptedWorkFilesLeavesOutUnchangedLFSFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pointer := func(payload string) string {
		return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n", sha256.Sum256([]byte(payload)), len(payload))
	}
	write(".gitattributes", "*.bin filter=lfs -text\n")
	write("same.bin", pointer("a picture"))
	write("edited.bin", pointer("another picture"))
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "pictures")
	git(t, repo, "config", "filter.lfs.clean", "false")
	write("same.bin", "a picture")
	write("edited.bin", "a changed picture")
	write("two\nlines ü.txt", "x\n")

	if files := interruptedWorkFiles(repo); !slices.Equal(files, []string{"edited.bin", `two\u000Alines ü.txt`}) {
		t.Errorf("interruptedWorkFiles = %q, want the edited picture and the new file", files)
	}
}

// The stranded-work hint is for RESUMED tasks only. A fresh claim in a dirty checkout is somebody
// else's work in the tree; pointing a new task at it invites cross-task edits.
func TestResumePrefixOnlyFlagsStrandedWorkForAResumedTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "stranded.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resumed := ResumePrefixFor(repo, "t", StateInProgress, nil, CommitsForTask(repo, "", "t"))
	if !strings.Contains(resumed, "stranded.go") {
		t.Errorf("a resumed task was not told about the uncommitted work:\n%s", resumed)
	}
	if fresh := ResumePrefixFor(repo, "t", StateTodo, nil, CommitsForTask(repo, "", "t")); fresh != "" {
		t.Errorf("a freshly claimed task was pointed at another task's dirty tree:\n%s", fresh)
	}
}

// gitArgs builds `git -C dir <hardening> <args>`. The hardening list lives in internal/forkspace,
// next to the clone that creates a fork, so the whole repo has exactly one hardening set to audit;
// internal/cli keeps its own copy of this trio atop the same list (see its util.go) rather than
// exporting one across the package boundary — same shape internal/sessionsvc already uses.
func gitArgs(dir string, args []string) []string {
	return append(append([]string{"-C", dir}, forkspace.GitHardening...), args...)
}
