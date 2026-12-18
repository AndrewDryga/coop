package tasks

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork's loop can accept a task's completion and then stop before its final review gives a
// verdict: the reviewer's provider failed, or the worker was killed. The next run takes the fork's
// copy of the task back out of done (prepareForkProjection), and until 2026-12-13 it did so with
// no authority. The review was then dropped as one that left the archive, and the next worker
// found its own accepted commit at HEAD with no way to close over it: a new binding needs a new
// commit, an outcome is refused for a commit at HEAD, and the one recipe left rewrote the commit
// the host had accepted.
//
// So the restore grants the review-reopen authority a verification-only re-close already uses,
// when the host's own records prove the history is exactly what it accepted. The re-close goes
// back to the final review like any other.

// interruptedCompletionReopen is that authority for the done task id of queue, a fork's copy of
// its queue in workspace, or false when anything the host recorded no longer holds. The caller
// holds the task's authority lock, authority. Every condition reads a host-only record or Git
// history; nothing in the task folder, which a box writes, is evidence:
//
//   - the completion receipt on the authority file is the one the pending final review recorded
//     for this exact task instance, so the host accepted this completion and no later attempt
//     replaced it;
//   - that review reached no verdict (it is neither reopened nor half-published) and no other
//     authority exists;
//   - HEAD is the commit the host recorded as the end of the accepted attempt, so no commit was
//     added, removed or rewritten since;
//   - that commit is the task's one binding, read both raw and by Git (captureReviewReopen);
//   - it is the commit the completion was accepted at (PendingReviewRecord.Accepted): the same
//     change, author and message for this task over the same tree. The end above is not enough,
//     because a writable review pins it to wherever the reviewer's box left HEAD, also when the
//     host then refuses that history, so a reviewer could amend the task's commit and have the
//     amended one named here.
//
// A binding below HEAD gets nothing here: such a task already closes with a no-change outcome.
func interruptedCompletionReopen(workspace, queue, id string, authority *os.File) (AuditReopenRecord, bool) {
	current, ok, err := CurrentTask(queue, id)
	if err != nil || !ok || current.State != StateDone {
		return AuditReopenRecord{}, false
	}
	receipt, ok := readLeaseCompletionReceipt(authority, current.Dir)
	if !ok {
		return AuditReopenRecord{}, false
	}
	return acceptedCompletionReopen(workspace, queue, current, receipt.Nonce)
}

// changedArchiveCompletionReopen is the same authority for a task a review's audit takes back
// because its archived folder changed while the review ran (restoreChangedReviewArchive). That
// audit removes the task's receipt before it restores the folder, so the receipt cannot be read
// here. cleared is the nonce the audit itself read on the authority file for this folder, under
// this lock, and then removed (clearTaskCompletionReceiptIfMatches): the proof the receipt gave.
// The lock was released in between, so the authority file must still be empty, since a receipt
// written since belongs to another completion. Every other condition is
// interruptedCompletionReopen's. The changed folder refuses nothing, there as here: a box writes
// it, so it is evidence of nothing.
func changedArchiveCompletionReopen(workspace, queue, id, cleared string, authority *os.File) (AuditReopenRecord, bool) {
	current, ok, err := CurrentTask(queue, id)
	if err != nil || !ok || current.State != StateDone || cleared == "" || authority == nil {
		return AuditReopenRecord{}, false
	}
	if info, err := authority.Stat(); err != nil || info.Size() != 0 {
		return AuditReopenRecord{}, false
	}
	return acceptedCompletionReopen(workspace, queue, current, cleared)
}

// acceptedCompletionReopen checks every condition but the receipt's presence for the done task
// current. receipt is the nonce of the completion receipt its caller proved for that folder.
func acceptedCompletionReopen(workspace, queue string, current Item, receipt string) (AuditReopenRecord, bool) {
	id := current.ID
	review, ok, err := readPendingReviewRecord(queue, id)
	if err != nil || !ok || review.Prepared || review.Phase == PendingReviewReopened || review.TaggedRepair != nil ||
		review.Fingerprint.Receipt != receipt {
		return AuditReopenRecord{}, false
	}
	instance, err := ReadTaskInstance(queue, current)
	if err != nil || !sameTaskInstance(instance, review.Task) {
		return AuditReopenRecord{}, false
	}
	if reviewed, err := canonicalPendingReviewWorkspace(workspace); err != nil || reviewed != review.Plan.Workspace {
		return AuditReopenRecord{}, false
	}
	if _, exists, err := ReadAuditReopenRecord(queue, id); err != nil || exists {
		return AuditReopenRecord{}, false
	}
	head := forkspace.GitOut(workspace, "rev-parse", "--verify", "HEAD^{commit}")
	if !validAuditReopenHead(head) || review.EndHead != head {
		return AuditReopenRecord{}, false
	}
	bindings, ok := rawTaskBindings(workspace, head)
	if !ok || len(bindings[id]) != 1 || bindings[id][0] != head {
		return AuditReopenRecord{}, false
	}
	reopen, err := captureReviewReopen(workspace, id)
	if err != nil || reopen.BaselineHead != head || reopen.ReviewedHead != "" || len(reopen.History) != 0 {
		return AuditReopenRecord{}, false
	}
	// EndHead follows HEAD after a writable review, also one the host refused, so HEAD must still be
	// what the completion was accepted at: the same commit for this task over the same checkout.
	tree, err := auditCommitTree(workspace, head)
	if err != nil || review.Accepted == nil || review.Accepted.Subject != reopen.Subject || review.Accepted.Tree != tree {
		return AuditReopenRecord{}, false
	}
	reopen.Interrupted = true
	if review.ReclosedWithoutCommit {
		// The interrupted review was judging a re-close that answered this finding with no commit.
		// The next unchanged re-close is that same answer, so a reviewer repeating the finding still
		// reaches a person (PrepareReviewReopen) instead of starting the count again.
		reopen.Finding = review.Finding
	}
	return reopen, true
}

// restoreInterruptedProjection moves the fork's done copy of task id back to in progress and, when
// the host's records prove it accepted the commit at HEAD (interruptedCompletionReopen), returns
// the authority it recorded for closing over that commit again. Everything is decided and written
// under the task's authority lock, taken without waiting, so no lease can start in between and no
// other lock is ever waited for while it is held.
//
// The folder moves first. A stop between the move and the record leaves what every restore left
// before this authority existed, a task in progress with none, and never an archived task carrying
// authority nobody used.
func restoreInterruptedProjection(projection *os.Root, workspace, queue, id string) (*AuditReopenRecord, error) {
	restore := func() error { return moveProjectedTask(projection, StateDone, StateInProgress, id) }
	authority, err := lockLeaseAuthorityExclusive(queue, id, false)
	if err != nil {
		// No authority file: the host never accepted a completion. A busy one: a controller holds
		// the task. The host can vouch for nothing either way.
		return nil, restore()
	}
	reopen, granted := interruptedCompletionReopen(workspace, queue, id, authority)
	if err := restore(); err != nil {
		return nil, errors.Join(err, unlockLeaseFile(authority))
	}
	if !granted {
		return nil, unlockLeaseFile(authority)
	}
	if err := errors.Join(WriteAuditReopenRecord(queue, reopen), unlockLeaseFile(authority)); err != nil {
		return nil, err
	}
	return &reopen, nil
}

// A task stuck before that fix has no accepted commit in its pending-review record
// (PendingReviewRecord.Accepted), so the restore never grants it anything. A person who checked the
// commit at the fork's HEAD vouches for it instead, through coop tasks unblock at a terminal, and the
// fork's copy gets the same record the restore writes. The next attempt then closes over that commit
// and its final review runs as for any other close.

// errAcceptForkHeadNeedsTerminal keeps that acceptance a person's tool, as errFromForkNeedsTerminal
// keeps done --from-fork one.
var errAcceptForkHeadNeedsTerminal = &ui.UsageError{
	Headline: "coop tasks unblock on a fork's task in progress needs a person at a terminal",
	Cause:    "It accepts the commit at the fork's HEAD as the task's work.\nAn agent leaves a fork's tasks to the fork.",
}

// acceptForkHeadCommit records a person's acceptance of the commit at the HEAD of the fork that holds
// task, which is in progress, and returns that commit. It refuses unless the fork is stopped with
// nothing pending (landedForkAssignment), its copy of the task is in progress with no lease, no
// reopen record and no accepted completion, and HEAD is the task's one binding, made after the fork
// took the task.
func acceptForkHeadCommit(project, root string, task Item, owner ForkTaskOwner) (string, error) {
	id, name := ui.SafeInline(task.ID), owner.Fork.Name
	refused := func(cause string, rows ...[2]string) error {
		return ui.CommandFailed("Could not accept fork "+name+"'s commit for "+id, cause, rows...)
	}
	unlock, locked := forkspace.TryLockState(project, name)
	if !locked {
		return "", refused("Another co:op command is using the fork.", [2]string{"Try again when it finishes:", "coop tasks unblock " + id})
	}
	defer unlock()
	if _, err := landedForkAssignment(project, owner, refused); err != nil {
		return "", err
	}
	queue, err := forkProjectionQueue(project, owner)
	if err != nil {
		return "", err
	}
	authority, err := lockLeaseAuthorityExclusive(queue, task.ID, false)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", refused("co:op has no record of fork " + name + " working on the task.")
	case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
		return "", refused("A worker holds the fork's copy of the task.")
	case err != nil:
		return "", err
	}
	commit, err := acceptForkHeadLocked(project, root, queue, task.ID, owner, refused)
	return commit, errors.Join(err, unlockLeaseFile(authority))
}

// acceptForkHeadLocked is acceptForkHeadCommit's checks and write, under the fork's lifecycle lock
// and the task's authority lock on the fork's queue.
func acceptForkHeadLocked(project, root, queue, id string, owner ForkTaskOwner, refused func(string, ...[2]string) error) (string, error) {
	if current, ok, err := CurrentTask(queue, id); err != nil {
		return "", err
	} else if !ok || current.State != StateInProgress {
		return "", refused("The fork's copy of the task is not in progress.")
	}
	for _, q := range []string{root, queue} {
		if _, exists, err := ReadAuditReopenRecord(q, id); err != nil {
			return "", err
		} else if exists {
			return "", refused("A review or a person already reopened the task, and the fork's loop goes on from that.")
		}
	}
	if review, ok, err := readPendingReviewRecord(queue, id); err != nil {
		return "", err
	} else if ok && review.Accepted != nil {
		return "", refused("co:op recorded the commit it accepted for the task, and the fork's loop closes over that commit.",
			[2]string{"Resume it:", "coop fork " + owner.Fork.Name + " --loop -d"})
	}
	workspace := forkspace.Workspace(project, owner.Fork.Name)
	head := forkspace.GitOut(workspace, "rev-parse", "--verify", "HEAD^{commit}")
	if !validAuditReopenHead(head) {
		return "", refused("co:op could not read the fork's HEAD.")
	}
	bindings, ok := rawTaskBindings(workspace, head)
	if !ok {
		return "", refused("co:op could not read the fork's history.")
	}
	trailer := CoopTaskTrailer + ": " + id
	if shas := bindings[id]; len(shas) != 1 || shas[0] != head {
		return "", refused(fmt.Sprintf("The fork's HEAD %s is not the one commit carrying %q.", shortCommit(head), trailer))
	}
	// A commit the fork was handed with the task is not one this task made in the fork.
	if started, ok := reachableCommits(workspace, owner.BaselineHead); !ok {
		return "", refused("co:op could not read the fork's history.")
	} else if started[head] {
		return "", refused(fmt.Sprintf("The fork's HEAD %s was already there when the fork took the task.", shortCommit(head)))
	}
	reopen, err := captureReviewReopen(workspace, id)
	if err != nil || reopen.BaselineHead != head || reopen.ReviewedHead != "" || len(reopen.History) != 0 {
		return "", refused(fmt.Sprintf("The fork's HEAD %s is not the one commit carrying %q.", shortCommit(head), trailer))
	}
	reopen.Interrupted = true
	return head, WriteAuditReopenRecord(queue, reopen)
}
